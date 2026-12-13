package templates

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/fliaping/sandloom/internal/archive"
	"github.com/fliaping/sandloom/internal/blobstore"
)

const (
	MountRoot  = "/envs"
	CatalogKey = "templates/catalog.json"
)

var (
	namePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// TemplateError maps to HTTP 400.
type TemplateError struct {
	Msg string
}

func (e *TemplateError) Error() string { return e.Msg }

func ValidateName(name string) error {
	if name == "." || name == ".." {
		return &TemplateError{Msg: fmt.Sprintf("invalid template name %q", name)}
	}
	if !namePattern.MatchString(name) {
		return &TemplateError{Msg: fmt.Sprintf("invalid template name %q: expected lowercase alphanumerics, '.', '_' or '-', up to 64 characters", name)}
	}
	return nil
}

func ValidateDigest(digest string) error {
	if !digestPattern.MatchString(digest) {
		return &TemplateError{Msg: fmt.Sprintf("invalid template digest %q: expected 'sha256:<64 hex>'", digest)}
	}
	return nil
}

func ObjectKeyFor(name, digest string) string {
	return fmt.Sprintf("templates/%s/%s.tar.gz", name, strings.ReplaceAll(digest, ":", "-"))
}

func DigestOfFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 1024*1024)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

type Ref struct {
	Name   string
	Digest string
}

func ParseRef(raw string) (Ref, error) {
	text := strings.TrimSpace(raw)
	name, digest, hasAt := strings.Cut(text, "@")
	if err := ValidateName(name); err != nil {
		return Ref{}, err
	}
	if hasAt {
		if err := ValidateDigest(digest); err != nil {
			return Ref{}, err
		}
	}
	return Ref{Name: name, Digest: digest}, nil
}

func (r Ref) MountTarget() string { return MountRoot + "/" + r.Name }

func (r Ref) String() string {
	if r.Digest == "" {
		return r.Name
	}
	return r.Name + "@" + r.Digest
}

type Record struct {
	Name            string            `json:"name"`
	Digest          string            `json:"digest"`
	SizeBytes       int64             `json:"size_bytes"`
	MountTarget     string            `json:"mount_target"`
	CreatedAt       float64           `json:"created_at"`
	Description     string            `json:"description"`
	SourceSandboxID *string           `json:"source_sandbox_id"`
	Labels          map[string]string `json:"labels"`
}

func (r Record) Ref() Ref { return Ref{Name: r.Name, Digest: r.Digest} }

func (r Record) ObjectKey() string { return ObjectKeyFor(r.Name, r.Digest) }

func normalizeRecord(r Record) Record {
	if r.MountTarget == "" {
		r.MountTarget = MountRoot + "/" + r.Name
	}
	if r.Labels == nil {
		r.Labels = map[string]string{}
	}
	return r
}

func ArchiveDirectory(dirFD int, destination string, limits archive.Limits) (string, int64, error) {
	digest, size, err := archive.SnapshotFD(dirFD, destination, limits)
	if err != nil {
		var ae *archive.ArchiveError
		if errors.As(err, &ae) {
			return "", 0, &TemplateError{Msg: ae.Msg}
		}
		if errors.Is(err, unix.ENOTDIR) {
			return "", 0, &TemplateError{Msg: "template source is not a directory or traverses a symlink"}
		}
		return "", 0, &TemplateError{Msg: "template snapshot could not be completed; source may have changed"}
	}
	return digest, size, nil
}

// ExtractArchive safely extracts a tar.gz into destination enforcing all Sandloom tar security rules.
func ExtractArchive(archivePath, destination string, maxBytes *int64) (int64, error) {
	if err := os.MkdirAll(destination, 0o755); err != nil {
		return 0, err
	}
	root, err := filepath.EvalSymlinks(destination)
	if err != nil {
		root, err = filepath.Abs(destination)
		if err != nil {
			return 0, err
		}
	}

	f, err := os.Open(archivePath)
	if err != nil {
		return 0, &TemplateError{Msg: fmt.Sprintf("cannot open template archive: %v", err)}
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, &TemplateError{Msg: fmt.Sprintf("invalid gzip archive: %v", err)}
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, &TemplateError{Msg: fmt.Sprintf("corrupt tar archive: %v", err)}
		}
		if hdr.Typeflag == tar.TypeChar || hdr.Typeflag == tar.TypeBlock || hdr.Typeflag == tar.TypeFifo {
			return 0, &TemplateError{Msg: fmt.Sprintf("template archive contains a device or FIFO entry: %s", hdr.Name)}
		}
		if strings.HasPrefix(hdr.Name, "/") || filepath.IsAbs(hdr.Name) {
			return 0, &TemplateError{Msg: fmt.Sprintf("template archive contains an absolute path: %s", hdr.Name)}
		}
		cleaned := filepath.Clean(hdr.Name)
		if cleaned == "." {
			continue
		}
		target := filepath.Join(root, cleaned)
		if !withinRoot(root, target) {
			return 0, &TemplateError{Msg: fmt.Sprintf("template archive escapes its destination: %s", hdr.Name)}
		}

		total += hdr.Size
		if maxBytes != nil && total > *maxBytes {
			return 0, &TemplateError{Msg: fmt.Sprintf("template expands to more than %d bytes; refusing to extract", *maxBytes)}
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			mode := os.FileMode(hdr.Mode & 0o777)
			if mode == 0 {
				mode = 0o755
			}
			if err := os.MkdirAll(target, mode); err != nil {
				return 0, err
			}
			_ = os.Chmod(target, mode)

		case tar.TypeSymlink:
			// Absolute symlink targets ARE allowed (e.g. virtualenv python3 -> /usr/local/bin/python3).
			if !filepath.IsAbs(hdr.Linkname) {
				resolved := filepath.Clean(filepath.Join(filepath.Dir(target), hdr.Linkname))
				if !withinRoot(root, resolved) {
					return 0, &TemplateError{Msg: fmt.Sprintf("template archive contains a link escaping its destination: %s -> %s", hdr.Name, hdr.Linkname)}
				}
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return 0, err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return 0, err
			}

		case tar.TypeLink:
			if filepath.IsAbs(hdr.Linkname) {
				return 0, &TemplateError{Msg: fmt.Sprintf("template archive contains an absolute hard link: %s -> %s", hdr.Name, hdr.Linkname)}
			}
			resolved := filepath.Clean(filepath.Join(root, hdr.Linkname))
			if !withinRoot(root, resolved) {
				return 0, &TemplateError{Msg: fmt.Sprintf("template archive contains a link escaping its destination: %s -> %s", hdr.Name, hdr.Linkname)}
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return 0, err
			}
			_ = os.Remove(target)
			if err := os.Link(resolved, target); err != nil {
				return 0, err
			}

		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return 0, err
			}
			mode := os.FileMode(hdr.Mode & 0o777) // strips setuid/setgid/sticky
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if err != nil {
				return 0, err
			}
			var r io.Reader = tr
			if maxBytes != nil {
				rem := *maxBytes - (total - hdr.Size)
				if rem < 0 {
					rem = 0
				}
				r = io.LimitReader(tr, rem+1)
			}
			n, copyErr := io.Copy(out, r)
			closeErr := out.Close()
			if copyErr != nil {
				return 0, copyErr
			}
			if closeErr != nil {
				return 0, closeErr
			}
			if maxBytes != nil && (total-hdr.Size)+n > *maxBytes {
				return 0, &TemplateError{Msg: fmt.Sprintf("template expands to more than %d bytes; refusing to extract", *maxBytes)}
			}
			_ = os.Chmod(target, mode)
		}
	}
	return total, nil
}

func withinRoot(root, candidate string) bool {
	if candidate == root {
		return true
	}
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(candidate, prefix)
}

func flockFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func unlockFile(f *os.File) {
	if f != nil {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}
}

// LocalCache stores materialized immutable template trees on worker disk.
type LocalCache struct {
	Root            string
	StagingRoot     string
	LocksRoot       string
	MaxTotalBytes   *int64
	MaxExtractBytes *int64
}

func NewLocalCache(root string, maxTotalBytes, maxExtractBytes *int64) *LocalCache {
	return &LocalCache{
		Root:            root,
		StagingRoot:     filepath.Join(root, ".staging"),
		LocksRoot:       filepath.Join(root, ".locks"),
		MaxTotalBytes:   maxTotalBytes,
		MaxExtractBytes: maxExtractBytes,
	}
}

func (c *LocalCache) PathFor(name, digest string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	if err := ValidateDigest(digest); err != nil {
		return "", err
	}
	return filepath.Join(c.Root, name, strings.ReplaceAll(digest, ":", "-")), nil
}

func (c *LocalCache) Has(name, digest string) bool {
	p, err := c.PathFor(name, digest)
	if err != nil {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func (c *LocalCache) Materialize(name, digest string, fetch func(archivePath string) error) (string, error) {
	target, err := c.PathFor(name, digest)
	if err != nil {
		return "", err
	}
	touch := func(p string) {
		now := time.Now()
		_ = os.Chtimes(p, now, now)
	}
	if st, err := os.Stat(target); err == nil && st.IsDir() {
		touch(target)
		return target, nil
	}
	lockPath := filepath.Join(c.LocksRoot, fmt.Sprintf("%s-%s.lock", name, strings.ReplaceAll(digest, ":", "-")))
	lf, err := flockFile(lockPath)
	if err != nil {
		return "", err
	}
	defer unlockFile(lf)

	if st, err := os.Stat(target); err == nil && st.IsDir() {
		touch(target)
		return target, nil
	}
	if err := os.MkdirAll(c.StagingRoot, 0o755); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(c.StagingRoot, name+"-")
	if err != nil {
		return "", err
	}
	archivePath := staging + ".tar.gz"
	defer os.Remove(archivePath)

	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = os.RemoveAll(staging)
		}
	}()

	if err := fetch(archivePath); err != nil {
		return "", err
	}
	if _, err := os.Stat(archivePath); err != nil {
		return "", &TemplateError{Msg: fmt.Sprintf("template %s fetch produced no archive", name)}
	}
	actual, err := DigestOfFile(archivePath)
	if err != nil {
		return "", err
	}
	if actual != digest {
		return "", &TemplateError{Msg: fmt.Sprintf("template %s digest mismatch: expected %s, got %s", name, digest, actual)}
	}
	if _, err := ExtractArchive(archivePath, staging, c.MaxExtractBytes); err != nil {
		return "", err
	}
	grantWorldTraversal(staging)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(staging, target); err != nil {
		return "", err
	}
	cleanupStaging = false
	touch(target)
	return target, nil
}

func grantWorldTraversal(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if st, err := os.Stat(p); err == nil {
			_ = os.Chmod(p, (st.Mode()&0o777)|0o111|0o044)
		}
		return nil
	})
}

type Revision struct {
	Name      string
	Digest    string
	SizeBytes int64
	LastUsed  time.Time
}

func (c *LocalCache) ListRevisions() []Revision {
	entries, err := os.ReadDir(c.Root)
	if err != nil {
		return nil
	}
	var out []Revision
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		nameDir := filepath.Join(c.Root, e.Name())
		revs, err := os.ReadDir(nameDir)
		if err != nil {
			continue
		}
		for _, r := range revs {
			if !r.IsDir() {
				continue
			}
			revPath := filepath.Join(nameDir, r.Name())
			st, err := os.Stat(revPath)
			if err != nil {
				continue
			}
			out = append(out, Revision{
				Name:      e.Name(),
				Digest:    strings.Replace(r.Name(), "sha256-", "sha256:", 1),
				SizeBytes: treeSize(revPath),
				LastUsed:  st.ModTime(),
			})
		}
	}
	return out
}

func treeSize(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if st, err := os.Lstat(p); err == nil {
			total += st.Size()
		}
		return nil
	})
	return total
}

func (c *LocalCache) Remove(name, digest string) bool {
	target, err := c.PathFor(name, digest)
	if err != nil {
		return false
	}
	if st, err := os.Stat(target); err != nil || !st.IsDir() {
		return false
	}
	_ = os.RemoveAll(target)
	_ = os.Remove(filepath.Dir(target))
	return true
}

func (c *LocalCache) Prune(pinned map[[2]string]struct{}) [][2]string {
	if c.MaxTotalBytes == nil {
		return nil
	}
	revs := c.ListRevisions()
	sort.Slice(revs, func(i, j int) bool { return revs[i].LastUsed.Before(revs[j].LastUsed) })
	var total int64
	for _, r := range revs {
		total += r.SizeBytes
	}
	var evicted [][2]string
	for _, r := range revs {
		if total <= *c.MaxTotalBytes {
			break
		}
		key := [2]string{r.Name, r.Digest}
		if _, isPinned := pinned[key]; isPinned {
			continue
		}
		if c.Remove(r.Name, r.Digest) {
			total -= r.SizeBytes
			evicted = append(evicted, key)
		}
	}
	return evicted
}

// Catalog manages template metadata locally and optionally synced via ObjectStore.
type Catalog struct {
	Path        string
	ObjectStore blobstore.ObjectStore
}

func NewCatalog(path string, store blobstore.ObjectStore) *Catalog {
	return &Catalog{Path: path, ObjectStore: store}
}

func (c *Catalog) readLocal() map[string]Record {
	raw, err := os.ReadFile(c.Path)
	if err != nil {
		return map[string]Record{}
	}
	var data map[string]Record
	if err := json.Unmarshal(raw, &data); err != nil || data == nil {
		return map[string]Record{}
	}
	for k, v := range data {
		data[k] = normalizeRecord(v)
	}
	return data
}

func (c *Catalog) writeLocal(data map[string]Record) error {
	if err := os.MkdirAll(filepath.Dir(c.Path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(c.Path), fmt.Sprintf(".%s.tmp-%d", filepath.Base(c.Path), os.Getpid()))
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, c.Path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (c *Catalog) pull(ctx context.Context) (map[string]Record, error) {
	if c.ObjectStore == nil {
		return c.readLocal(), nil
	}
	tmpDir, err := os.MkdirTemp("", "catalog-pull-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	dst := filepath.Join(tmpDir, "catalog.json")
	if err := c.ObjectStore.DownloadTo(ctx, CatalogKey, dst); err != nil {
		if errors.Is(err, blobstore.ErrNotFound) {
			return c.readLocal(), nil
		}
		return nil, err
	}
	raw, err := os.ReadFile(dst)
	if err != nil {
		return nil, err
	}
	var data map[string]Record
	if err := json.Unmarshal(raw, &data); err != nil || data == nil {
		data = map[string]Record{}
	}
	for k, v := range data {
		data[k] = normalizeRecord(v)
	}
	_ = c.writeLocal(data)
	return data, nil
}

func (c *Catalog) push(ctx context.Context, data map[string]Record) error {
	if c.ObjectStore == nil {
		return nil
	}
	tmpDir, err := os.MkdirTemp("", "catalog-push-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	doc := filepath.Join(tmpDir, "catalog.json")
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(doc, raw, 0o644); err != nil {
		return err
	}
	_, err = c.ObjectStore.UploadFile(ctx, CatalogKey, doc)
	return err
}

func (c *Catalog) List(ctx context.Context) ([]Record, error) {
	data, err := c.pull(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(data))
	for _, r := range data {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (c *Catalog) Get(ctx context.Context, name string) (*Record, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	data, err := c.pull(ctx)
	if err != nil {
		return nil, err
	}
	r, ok := data[name]
	if !ok {
		return nil, nil
	}
	return &r, nil
}

func (c *Catalog) Resolve(ctx context.Context, ref Ref) (Record, error) {
	rec, err := c.Get(ctx, ref.Name)
	if err != nil {
		return Record{}, err
	}
	if rec == nil {
		return Record{}, &TemplateError{Msg: fmt.Sprintf("template %q is not in the catalog", ref.Name)}
	}
	res := *rec
	if ref.Digest != "" && ref.Digest != res.Digest {
		res.Digest = ref.Digest
	}
	return res, nil
}

func (c *Catalog) Publish(ctx context.Context, rec Record) (Record, error) {
	rec = normalizeRecord(rec)
	lockPath := strings.TrimSuffix(c.Path, filepath.Ext(c.Path)) + ".lock"
	lf, err := flockFile(lockPath)
	if err != nil {
		return Record{}, err
	}
	defer unlockFile(lf)
	data, err := c.pull(ctx)
	if err != nil {
		return Record{}, err
	}
	data[rec.Name] = rec
	if err := c.writeLocal(data); err != nil {
		return Record{}, err
	}
	if err := c.push(ctx, data); err != nil {
		return Record{}, err
	}
	return rec, nil
}

func (c *Catalog) Remove(ctx context.Context, name string) (bool, error) {
	if err := ValidateName(name); err != nil {
		return false, err
	}
	lockPath := strings.TrimSuffix(c.Path, filepath.Ext(c.Path)) + ".lock"
	lf, err := flockFile(lockPath)
	if err != nil {
		return false, err
	}
	defer unlockFile(lf)
	data, err := c.pull(ctx)
	if err != nil {
		return false, err
	}
	if _, ok := data[name]; !ok {
		return false, nil
	}
	delete(data, name)
	if err := c.writeLocal(data); err != nil {
		return false, err
	}
	if err := c.push(ctx, data); err != nil {
		return false, err
	}
	return true, nil
}

// Manager builds and resolves templates using LocalCache + optional ObjectStore.
type Manager struct {
	Cache           *LocalCache
	ObjectStore     blobstore.ObjectStore
	MaxArchiveBytes *int64
	SnapshotLimits  archive.Limits
}

func (m *Manager) Build(
	ctx context.Context,
	name string,
	dirFD int,
	archiveSourcePath string,
	description string,
	sourceSandboxID *string,
	labels map[string]string,
	mountTarget string,
) (Record, error) {
	if err := ValidateName(name); err != nil {
		return Record{}, err
	}
	if err := os.MkdirAll(m.Cache.StagingRoot, 0o755); err != nil {
		return Record{}, err
	}
	tmpFile, err := os.CreateTemp(m.Cache.StagingRoot, fmt.Sprintf("build-%s-*.tar.gz", name))
	if err != nil {
		return Record{}, err
	}
	archPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer os.Remove(archPath)

	var digest string
	var size int64
	if archiveSourcePath != "" {
		if err := copyFile(archiveSourcePath, archPath); err != nil {
			return Record{}, err
		}
		digest, err = DigestOfFile(archPath)
		if err != nil {
			return Record{}, err
		}
		st, err := os.Stat(archPath)
		if err != nil {
			return Record{}, err
		}
		size = st.Size()
	} else {
		digest, size, err = ArchiveDirectory(dirFD, archPath, m.SnapshotLimits)
		if err != nil {
			return Record{}, err
		}
	}
	if m.MaxArchiveBytes != nil && size > *m.MaxArchiveBytes {
		return Record{}, &TemplateError{Msg: fmt.Sprintf("template %s archive is %d bytes, over the %d byte limit", name, size, *m.MaxArchiveBytes)}
	}
	if mountTarget == "" {
		mountTarget = MountRoot + "/" + name
	}
	if labels == nil {
		labels = map[string]string{}
	}
	rec := Record{
		Name:            name,
		Digest:          digest,
		SizeBytes:       size,
		MountTarget:     mountTarget,
		CreatedAt:       float64(time.Now().UnixNano()) / 1e9,
		Description:     description,
		SourceSandboxID: sourceSandboxID,
		Labels:          labels,
	}
	if !m.Cache.Has(name, digest) {
		if _, err := m.Cache.Materialize(name, digest, func(dst string) error {
			return copyFile(archPath, dst)
		}); err != nil {
			return Record{}, err
		}
	}
	if m.ObjectStore != nil {
		if _, err := m.ObjectStore.UploadFile(ctx, rec.ObjectKey(), archPath); err != nil {
			return Record{}, err
		}
	}
	return rec, nil
}

func (m *Manager) Materialize(ctx context.Context, rec Record) (string, error) {
	return m.Cache.Materialize(rec.Name, rec.Digest, func(dst string) error {
		if m.ObjectStore == nil {
			return &TemplateError{Msg: fmt.Sprintf("template %s is not cached on this worker and no object store is configured to fetch it from", rec.Ref())}
		}
		if err := m.ObjectStore.DownloadTo(ctx, rec.ObjectKey(), dst); err != nil {
			if errors.Is(err, blobstore.ErrNotFound) {
				return &TemplateError{Msg: fmt.Sprintf("template %s archive not found in object store", rec.Ref())}
			}
			return err
		}
		return nil
	})
}

type ResolvedTemplate struct {
	Record    Record
	LocalPath string
}

func (m *Manager) Resolve(ctx context.Context, records []Record) ([]ResolvedTemplate, error) {
	seen := make(map[string]string, len(records))
	out := make([]ResolvedTemplate, 0, len(records))
	for _, rec := range records {
		ref := rec.Ref().String()
		if prev, exists := seen[rec.MountTarget]; exists {
			if prev == ref {
				continue
			}
			return nil, &TemplateError{Msg: fmt.Sprintf("templates %q and %q both mount at %s", prev, ref, rec.MountTarget)}
		}
		seen[rec.MountTarget] = ref
		localPath, err := m.Materialize(ctx, rec)
		if err != nil {
			return nil, err
		}
		out = append(out, ResolvedTemplate{Record: rec, LocalPath: localPath})
	}
	return out, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
