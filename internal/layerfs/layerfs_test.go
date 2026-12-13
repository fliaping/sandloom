package layerfs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIDMapCovers(t *testing.T) {
	umap := "         0          0 4294967295\n"
	if !IDMapCovers(umap, 20000, 20999) {
		t.Fatalf("expected full map to cover 20000-20999")
	}
	small := "0 0 1000\n"
	if IDMapCovers(small, 20000, 20999) {
		t.Fatalf("expected small map NOT to cover 20000-20999")
	}
	split := "0 0 20500\n20500 20500 500\n"
	if !IDMapCovers(split, 20000, 20999) {
		t.Fatalf("expected adjacent ranges to cover 20000-20999")
	}
}

func TestHasEffectiveCapability(t *testing.T) {
	p := filepath.Join(t.TempDir(), "status")
	// Bit 21 = CAP_SYS_ADMIN (0x200000)
	_ = os.WriteFile(p, []byte("Name:\ttest\nCapEff:\t0000000000200000\n"), 0o644)
	if !HasEffectiveCapability(CapSysAdmin, p) {
		t.Fatalf("expected CapSysAdmin present")
	}
	if HasEffectiveCapability(CapSetUID, p) {
		t.Fatalf("expected CapSetUID absent")
	}
}

func TestParseMountinfo(t *testing.T) {
	mi := "123 45 0:50 / /var/lib/sbx/workspace rw,nosuid,nodev - fuse.layerfs layerfs rw\n"
	p := filepath.Join(t.TempDir(), "mountinfo")
	_ = os.WriteFile(p, []byte(mi), 0o644)
	if !isMountedIn("/var/lib/sbx/workspace", p) {
		t.Fatalf("expected mount target to be detected")
	}
	if isMountedIn("/var/lib/sbx/other", p) {
		t.Fatalf("unexpected false positive")
	}
}
