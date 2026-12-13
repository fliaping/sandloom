package supervisor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsLayerfsServiceSpoofingDefense(t *testing.T) {
	proc := t.TempDir()
	trustedBin := filepath.Join(t.TempDir(), "layerfs-daemon")
	_ = os.WriteFile(trustedBin, []byte("#!/bin/sh\n"), 0o755)
	fakeBin := filepath.Join(t.TempDir(), "evil-daemon")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755)

	trusted := map[string]struct{}{trustedBin: {}}

	// 1. Legitimate layerfs-daemon outside sandbox execution cgroup
	pid1 := filepath.Join(proc, "1001")
	_ = os.MkdirAll(pid1, 0o755)
	_ = os.Symlink(trustedBin, filepath.Join(pid1, "exe"))
	_ = os.WriteFile(filepath.Join(pid1, "comm"), []byte("layerfs-daemon\n"), 0o644)
	_ = os.WriteFile(filepath.Join(pid1, "cgroup"), []byte("0::/\n"), 0o644)
	if !IsLayerfsService(1001, proc, trusted) {
		t.Fatalf("expected trusted layerfs-daemon to be recognized")
	}

	// 2. Spoofed comm ("layerfs-daemon") backed by untrusted executable must NOT be exempted
	pid2 := filepath.Join(proc, "1002")
	_ = os.MkdirAll(pid2, 0o755)
	_ = os.Symlink(fakeBin, filepath.Join(pid2, "exe"))
	_ = os.WriteFile(filepath.Join(pid2, "comm"), []byte("layerfs-daemon\n"), 0o644)
	_ = os.WriteFile(filepath.Join(pid2, "cgroup"), []byte("0::/\n"), 0o644)
	if IsLayerfsService(1002, proc, trusted) {
		t.Fatalf("spoofed binary with fake comm must NOT be exempted")
	}

	// 3. Even trusted executable inside a sandbox execution cgroup must NOT be exempted
	pid3 := filepath.Join(proc, "1003")
	_ = os.MkdirAll(pid3, 0o755)
	_ = os.Symlink(trustedBin, filepath.Join(pid3, "exe"))
	_ = os.WriteFile(filepath.Join(pid3, "comm"), []byte("layerfs-daemon\n"), 0o644)
	_ = os.WriteFile(filepath.Join(pid3, "cgroup"), []byte("0::/sandboxes/sbx-1/exec-1\n"), 0o644)
	if IsLayerfsService(1003, proc, trusted) {
		t.Fatalf("process inside sandbox exec cgroup must NOT be exempted")
	}
}

func TestParseRealUID(t *testing.T) {
	raw := []byte("Name:\tbash\nUmask:\t0022\nUid:\t20005\t20005\t20005\t20005\n")
	uid, ok := parseRealUID(raw)
	if !ok || uid != 20005 {
		t.Fatalf("expected uid=20005, got %d ok=%v", uid, ok)
	}
}
