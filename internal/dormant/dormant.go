package dormant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/fliaping/sandloom/internal/archive"
	"github.com/fliaping/sandloom/internal/blobstore"
	"github.com/fliaping/sandloom/internal/templates"
	"github.com/fliaping/sandloom/internal/workspace"
)

const ManifestVersion = 1

var SnapshotParts = []string{"workspace", "home", "envs"}

type PartInfo struct {
	Digest    string `json:"digest"`
	SizeBytes int64  `json:"size_bytes"`
}

type Manifest struct {
	Version    int                 `json:"version"`
	SandboxID  string              `json:"sandbox_id"`
	Generation int64               `json:"generation"`
	Nonce      string              `json:"nonce"`
	CreatedAt  float64             `json:"created_at"`
	Parts      map[string]PartInfo `json:"parts"`
}

func SnapshotPrefix(sandboxID string) string { return fmt.Sprintf("checkpoints/%s/dormant", sandboxID) }
func ManifestKey(sandboxID string) string    { return SnapshotPrefix(sandboxID) + "/manifest.json" }
func PartKey(sandboxID, nonce, part string) string {
	return fmt.Sprintf("%s/%s/%s.tar.gz", SnapshotPrefix(sandboxID), nonce, part)
}

func ReadManifest(ctx context.Context, store blobstore.ObjectStore, sandboxID string) (*Manifest, error) {
	if store == nil {
		return nil, nil
	}
	tmpDir, err := os.MkdirTemp("", "dormant-read-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	dst := filepath.Join(tmpDir, "manifest.json")
	if err := store.DownloadTo(ctx, ManifestKey(sandboxID), dst); err != nil {
		if errors.Is(err, blobstore.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	raw, err := os.ReadFile(dst)
	if err != nil {
		return nil, nil
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil
	}
	if m.SandboxID != sandboxID || m.Nonce == "" || m.Parts == nil {
		return nil, nil
	}
	return &m, nil
}

func WriteSnapshot(
	ctx context.Context,
	store blobstore.ObjectStore,
	sandboxID string,
	generation int64,
	root, stagingRoot string,
	limits archive.Limits,
	partsToArchive []string,
) (*Manifest, error) {
	if len(partsToArchive) == 0 {
		partsToArchive = SnapshotParts
	}
	prev, err := ReadManifest(ctx, store, sandboxID)
	if err != nil {
		return nil, err
	}
	nonce := strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
		return nil, err
	}
	scratch, err := os.MkdirTemp(stagingRoot, "dormant-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)

	parts := make(map[string]PartInfo)
	uploaded := make([]string, 0, len(partsToArchive))
	cleanupUploaded := func() {
		for _, p := range uploaded {
			_ = store.Delete(context.Background(), PartKey(sandboxID, nonce, p))
		}
	}

	for _, part := range partsToArchive {
		if st, err := os.Stat(filepath.Join(root, part)); err != nil || !st.IsDir() {
			continue
		}
		archPath := filepath.Join(scratch, part+".tar.gz")
		fd, err := workspace.OpenDirectory(root, []string{part}, false, nil)
		if err != nil {
			cleanupUploaded()
			return nil, errors.New("SANDBOX_SNAPSHOT_FAILED")
		}
		digest, size, snapErr := archive.SnapshotFD(fd, archPath, limits)
		_ = unix.Close(fd)
		if snapErr != nil {
			cleanupUploaded()
			return nil, errors.New("SANDBOX_SNAPSHOT_FAILED")
		}
		if _, err := store.UploadFile(ctx, PartKey(sandboxID, nonce, part), archPath); err != nil {
			cleanupUploaded()
			return nil, err
		}
		uploaded = append(uploaded, part)
		parts[part] = PartInfo{Digest: digest, SizeBytes: size}
		_ = os.Remove(archPath)
	}

	manifest := &Manifest{
		Version:    ManifestVersion,
		SandboxID:  sandboxID,
		Generation: generation,
		Nonce:      nonce,
		CreatedAt:  float64(time.Now().UnixNano()) / 1e9,
		Parts:      parts,
	}
	doc := filepath.Join(scratch, "manifest.json")
	raw, err := json.Marshal(manifest)
	if err != nil {
		cleanupUploaded()
		return nil, err
	}
	if err := os.WriteFile(doc, raw, 0o600); err != nil {
		cleanupUploaded()
		return nil, err
	}
	if _, err := store.UploadFile(ctx, ManifestKey(sandboxID), doc); err != nil {
		cleanupUploaded()
		return nil, err
	}
	if prev != nil {
		deleteParts(ctx, store, sandboxID, prev)
	}
	return manifest, nil
}

func RestoreSnapshot(
	ctx context.Context,
	store blobstore.ObjectStore,
	sandboxID, destination string,
	uid int,
	maxExtractBytes *int64,
) (*Manifest, error) {
	manifest, err := ReadManifest(ctx, store, sandboxID)
	if err != nil || manifest == nil {
		return nil, err
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return nil, err
	}
	scratch, err := os.MkdirTemp(filepath.Dir(destination), "restore-scratch-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)

	allowedParts := map[string]struct{}{"workspace": {}, "home": {}, "envs": {}}
	partNames := make([]string, 0, len(manifest.Parts))
	for p := range manifest.Parts {
		partNames = append(partNames, p)
	}
	sort.Strings(partNames)

	for _, part := range partNames {
		if _, ok := allowedParts[part]; !ok {
			return nil, errors.New("SANDBOX_SNAPSHOT_FAILED")
		}
		details := manifest.Parts[part]
		archPath := filepath.Join(scratch, part+".tar.gz")
		if err := store.DownloadTo(ctx, PartKey(sandboxID, manifest.Nonce, part), archPath); err != nil {
			return nil, err
		}
		actual, err := templates.DigestOfFile(archPath)
		if err != nil || actual != details.Digest {
			return nil, errors.New("SANDBOX_SNAPSHOT_FAILED")
		}
		if _, err := templates.ExtractArchive(archPath, filepath.Join(destination, part), maxExtractBytes); err != nil {
			return nil, errors.New("SANDBOX_SNAPSHOT_FAILED")
		}
		_ = os.Remove(archPath)
	}
	for _, name := range []string{"workspace", "home", "cache", "envs", "logs"} {
		if err := os.MkdirAll(filepath.Join(destination, name), 0o700); err != nil {
			return nil, err
		}
	}
	if err := ChownTree(destination, uid); err != nil {
		return nil, err
	}
	return manifest, nil
}

// ChownTree hands a restored tree to uid using Lchown (never following symlinks).
func ChownTree(root string, uid int) error {
	if os.Geteuid() != 0 {
		return nil
	}
	if err := os.Lchown(root, uid, uid); err != nil {
		return err
	}
	return filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		return os.Lchown(p, uid, uid)
	})
}

func DeleteSnapshot(ctx context.Context, store blobstore.ObjectStore, sandboxID string) (bool, error) {
	manifest, err := ReadManifest(ctx, store, sandboxID)
	if err != nil || manifest == nil {
		return false, err
	}
	if err := store.Delete(ctx, ManifestKey(sandboxID)); err != nil {
		return false, err
	}
	deleteParts(ctx, store, sandboxID, manifest)
	return true, nil
}

func deleteParts(ctx context.Context, store blobstore.ObjectStore, sandboxID string, manifest *Manifest) {
	for part := range manifest.Parts {
		_ = store.Delete(ctx, PartKey(sandboxID, manifest.Nonce, part))
	}
}
