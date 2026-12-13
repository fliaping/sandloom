package templates

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

func buildMaliciousTar(t *testing.T, hdr *tar.Header, body []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "bad.tar.gz")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if len(body) > 0 {
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	_ = tw.Close()
	_ = gw.Close()
	_ = f.Close()
	return p
}

func TestExtractArchiveRejectsUnsafeEntries(t *testing.T) {
	maxExt := int64(10 * 1024 * 1024)

	cases := []struct {
		name string
		hdr  *tar.Header
		body []byte
	}{
		{
			"traversal",
			&tar.Header{Name: "../escape.txt", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg},
			[]byte("hi"),
		},
		{
			"absolute_path",
			&tar.Header{Name: "/etc/evil", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg},
			[]byte("hi"),
		},
		{
			"relative_symlink_escape",
			&tar.Header{Name: "link", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"},
			nil,
		},
		{
			"device_node",
			&tar.Header{Name: "null", Mode: 0o666, Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3},
			nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tarPath := buildMaliciousTar(t, tc.hdr, tc.body)
			dst := filepath.Join(t.TempDir(), "extract")
			if _, err := ExtractArchive(tarPath, dst, &maxExt); err == nil {
				t.Fatalf("expected ExtractArchive to reject %s", tc.name)
			}
		})
	}

	// Verify setuid bit is stripped on regular files
	suidTar := buildMaliciousTar(t, &tar.Header{Name: "tool", Mode: 0o4755, Size: 2, Typeflag: tar.TypeReg}, []byte("ok"))
	dst := filepath.Join(t.TempDir(), "clean")
	if _, err := ExtractArchive(suidTar, dst, &maxExt); err != nil {
		t.Fatalf("ExtractArchive valid file failed: %v", err)
	}
	st, err := os.Stat(filepath.Join(dst, "tool"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode()&os.ModeSetuid != 0 {
		t.Fatalf("expected setuid bit to be stripped, got mode %v", st.Mode())
	}
}
