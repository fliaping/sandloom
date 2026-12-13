package bwrap

import (
	"slices"
	"strings"
	"testing"
)

func TestIsolationNegotiationAndProfileHash(t *testing.T) {
	sel, err := NegotiateIsolation("auto", func(lvl IsolationLevel) (bool, string) {
		if lvl == IsolationStrict {
			return false, "no cgroups"
		}
		return true, "ok"
	})
	if err != nil {
		t.Fatalf("NegotiateIsolation failed: %v", err)
	}
	if sel.Selected != IsolationStandard {
		t.Fatalf("expected standard, got %s", sel.Selected.Label())
	}
	if !slices.Contains(sel.Supported, IsolationBasic) || !slices.Contains(sel.Supported, IsolationStandard) {
		t.Fatalf("unexpected supported levels: %v", sel.Supported)
	}

	p1 := Profile{
		ProfileHash:         "bubblewrap-0.11.2-generic-v12",
		IsolationLevel:      IsolationStandard,
		DisableNestedUserns: true,
	}
	if got := p1.EffectiveProfileHash(); got != "bubblewrap-0.11.2-generic-v12-standard-net-host" {
		t.Fatalf("unexpected effective hash: %s", got)
	}

	p2 := Profile{
		ProfileHash:         "bubblewrap-0.11.2-generic-v12",
		IsolationLevel:      IsolationBasic,
		AdditionalFeatures:  []string{"pid_namespace", "cgroup_namespace"},
		NetworkIsolated:     true,
		DisableNestedUserns: true,
	}
	if got := p2.EffectiveProfileHash(); got != "bubblewrap-0.11.2-generic-v12-basic-net-none-with-cgroup_namespace-pid_namespace" {
		t.Fatalf("unexpected effective hash with additions: %s", got)
	}
}

func TestNegotiateFeatures(t *testing.T) {
	sel, err := NegotiateFeatures(
		IsolationBasic.Features(),
		[]string{"pid_namespace"},
		[]string{"cgroup_namespace"},
		func(features []string) (bool, string) {
			if slices.Contains(features, "cgroup_namespace") {
				return false, "blocked by seccomp"
			}
			return true, "ok"
		},
	)
	if err != nil {
		t.Fatalf("NegotiateFeatures failed: %v", err)
	}
	if !slices.Contains(sel.Enabled, "pid_namespace") {
		t.Fatalf("unexpected enabled: %v", sel.Enabled)
	}
	if _, skipped := sel.Skipped["cgroup_namespace"]; !skipped {
		t.Fatalf("expected cgroup_namespace to be skipped")
	}
}

func TestCommandBuilderArgs(t *testing.T) {
	prof := Profile{
		ProfileID:           "coding-default",
		ProfileHash:         "h1",
		BubblewrapPath:      "/usr/bin/bwrap",
		SetprivPath:         "/usr/bin/setpriv",
		PrlimitPath:         "/usr/bin/prlimit",
		IsolationLevel:      IsolationStrict,
		DisableNestedUserns: true,
		RootDropUID:         65534,
		TmpfsBytes:          64 * 1024 * 1024,
		MaxOpenFiles:        256,
		MaxFileSizeBytes:    1024 * 1024,
		NetworkIsolated:     true,
	}
	b, err := NewBuilder(prof)
	if err != nil {
		t.Fatalf("NewBuilder failed: %v", err)
	}
	uid := 20001
	args, err := b.Build(SandboxCommand{
		Argv:           []string{"echo", "hello"},
		Cwd:            "/workspace",
		Env:            map[string]string{"FOO": "bar"},
		Mounts:         []Mount{{Source: "/tmp/sbx/workspace", Target: "/workspace", Mode: "bind"}},
		OuterUID:       &uid,
		UnshareNetwork: true,
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	joined := strings.Join(args, " ")
	for _, must := range []string{
		"/usr/bin/prlimit",
		"/usr/bin/setpriv",
		"/usr/bin/bwrap",
		"--unshare-user",
		"--unshare-pid",
		"--unshare-net",
		"--disable-userns",
		"--die-with-parent",
		"--new-session",
		"--chdir /workspace",
	} {
		if !strings.Contains(joined, must) {
			t.Errorf("expected %q in args: %s", must, joined)
		}
	}
}
