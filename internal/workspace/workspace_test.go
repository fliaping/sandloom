package workspace

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestWorkspaceFilesAndSymlinks(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("topsecret"), 0o600)

	f := &Files{Workspace: ws, UID: os.Getuid()}

	if err := f.Write("/workspace/dir/a.txt", []byte("hello world")); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	got, err := f.Read("/workspace/dir/a.txt", 1024)
	if err != nil || string(got) != "hello world" {
		t.Fatalf("Read mismatch: %q err=%v", string(got), err)
	}

	if err := f.Mkdir("/workspace/sub/nested", true); err != nil {
		t.Fatalf("Mkdir failed: %v", err)
	}
	if err := f.Move("/workspace/dir/a.txt", "/workspace/sub/nested/b.txt", false); err != nil {
		t.Fatalf("Move failed: %v", err)
	}
	entries, total, hasMore, err := f.List("/workspace/sub/nested", 50, 0)
	if err != nil || total != 1 || hasMore || len(entries) != 1 || entries[0].Name != "b.txt" {
		t.Fatalf("List mismatch: entries=%+v total=%d hasMore=%v err=%v", entries, total, hasMore, err)
	}

	// Symlink escape must be rejected by O_NOFOLLOW.
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(ws, "escape.txt")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if _, err := f.Read("/workspace/escape.txt", 1024); err == nil {
		t.Fatalf("expected symlink read escape to be rejected")
	}
	if err := f.Write("/workspace/escape.txt", []byte("overwrite")); err == nil {
		t.Fatalf("expected symlink write escape to be rejected")
	}

	// Path traversal must be rejected.
	if _, err := f.Read("/workspace/../etc/passwd", 1024); err == nil {
		t.Fatalf("expected path traversal to be rejected")
	}

	// Delete recursive
	if err := f.Delete("/workspace/sub", true); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
}

func TestDispatchHelperRoundTrip(t *testing.T) {
	ws := t.TempDir()
	resp := DispatchHelper(HelperRequest{
		Op:        "write",
		UID:       os.Getuid(),
		Workspace: ws,
		Path:      "/workspace/hi.txt",
		Content:   base64.StdEncoding.EncodeToString([]byte("ping")),
	})
	if !resp.OK {
		t.Fatalf("helper write failed: %+v", resp)
	}
	resp = DispatchHelper(HelperRequest{
		Op:        "read",
		UID:       os.Getuid(),
		Workspace: ws,
		Path:      "/workspace/hi.txt",
		Limit:     1024,
	})
	if !resp.OK {
		t.Fatalf("helper read failed: %+v", resp)
	}
	var b64 string
	if err := json.Unmarshal(resp.Result, &b64); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	raw, _ := base64.StdEncoding.DecodeString(b64)
	if string(raw) != "ping" {
		t.Fatalf("expected ping, got %q", string(raw))
	}
}
