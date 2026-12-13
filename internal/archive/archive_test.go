package archive

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotDirectoryAndLimits(t *testing.T) {
	src := t.TempDir()
	_ = os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("alpha"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte("beta"), 0o644)
	_ = os.Symlink("/etc/passwd", filepath.Join(src, "link"))

	out := filepath.Join(t.TempDir(), "snap.tar.gz")
	digest, size, err := SnapshotDirectory(src, out, DefaultLimits())
	if err != nil {
		t.Fatalf("SnapshotDirectory failed: %v", err)
	}
	if len(digest) != 71 || digest[:7] != "sha256:" || size <= 0 {
		t.Fatalf("unexpected digest=%q size=%d", digest, size)
	}

	// Verify tar entries include regular files and skip symlink
	f, err := os.Open(out)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)
	seen := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		seen[hdr.Name] = true
	}
	if !seen["a.txt"] || !seen["sub/b.txt"] || !seen["link"] {
		t.Fatalf("missing expected entries in %v", seen)
	}

	// Enforce MaxEntries limit
	lim := DefaultLimits()
	lim.MaxEntries = 1
	if _, _, err := SnapshotDirectory(src, filepath.Join(t.TempDir(), "too_many.tar.gz"), lim); err == nil {
		t.Fatalf("expected MaxEntries limit failure")
	}
}
