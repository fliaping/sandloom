package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/fliaping/sandloom/internal/bwrap"
	"github.com/fliaping/sandloom/internal/landlock"
)

// mapLandlockCwd translates virtual sandbox paths (/workspace, /home/sandbox,
// /cache, /envs) to real host paths under sb.Root when running in Landlock mode
// (no mount namespace).
func mapLandlockCwd(sbRoot, virtualCwd string) string {
	cleaned := path.Clean(virtualCwd)
	if cleaned == "" || cleaned == "." || cleaned == "/workspace" {
		return filepath.Join(sbRoot, "workspace")
	}
	if strings.HasPrefix(cleaned, "/workspace/") {
		return filepath.Join(sbRoot, "workspace", strings.TrimPrefix(cleaned, "/workspace/"))
	}
	if cleaned == "/home/sandbox" {
		return filepath.Join(sbRoot, "home")
	}
	if strings.HasPrefix(cleaned, "/home/sandbox/") {
		return filepath.Join(sbRoot, "home", strings.TrimPrefix(cleaned, "/home/sandbox/"))
	}
	if cleaned == "/cache" || strings.HasPrefix(cleaned, "/cache/") {
		return filepath.Join(sbRoot, strings.TrimPrefix(cleaned, "/"))
	}
	if cleaned == "/envs" || strings.HasPrefix(cleaned, "/envs/") {
		return filepath.Join(sbRoot, strings.TrimPrefix(cleaned, "/"))
	}
	if cleaned == "/tmp" || strings.HasPrefix(cleaned, "/tmp/") {
		return filepath.Join(sbRoot, "tmp", strings.TrimPrefix(strings.TrimPrefix(cleaned, "/tmp"), "/"))
	}
	return filepath.Join(sbRoot, "workspace")
}

func (r *SandboxRuntime) buildLandlockCommand(
	sb *LocalSandbox,
	argv []string,
	virtualCwd string,
	userEnv map[string]string,
	extraMounts []bwrap.Mount,
) ([]string, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("Sandbox command argv cannot be empty")
	}
	selfExe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("cannot locate sandloom executable for landlock-exec: %w", err)
	}

	// Ensure private per-sandbox tmp directory exists with sandbox ownership.
	tmpDir := filepath.Join(sb.Root, "tmp")
	if err := os.MkdirAll(tmpDir, 0o700); err != nil {
		return nil, err
	}
	if os.Geteuid() == 0 && sb.UID > 0 {
		_ = os.Chown(tmpDir, sb.UID, sb.UID)
	}

	homeDir := filepath.Join(sb.Root, "home")
	cacheDir := filepath.Join(sb.Root, "cache")
	wsDir := filepath.Join(sb.Root, "workspace")
	envsDir := filepath.Join(sb.Root, "envs")

	tcEnv, pathEntries, err := bwrap.ComposeEnvironment(r.Builder.Environment.Toolchains, []string{
		filepath.Join(homeDir, ".local/bin"),
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
	})
	if err != nil {
		return nil, err
	}
	env := map[string]string{
		"HOME":           homeDir,
		"WORKSPACE":      wsDir,
		"TMPDIR":         tmpDir,
		"TMP":            tmpDir,
		"TEMP":           tmpDir,
		"XDG_CACHE_HOME": cacheDir,
		"LANG":           "C.UTF-8",
		"PATH":           strings.Join(pathEntries, ":"),
	}
	for k, v := range tcEnv {
		// Remap virtual /cache or /home/sandbox paths inside toolchain env vars.
		v = strings.ReplaceAll(v, "/home/sandbox", homeDir)
		v = strings.ReplaceAll(v, "/cache", cacheDir)
		env[k] = v
	}
	for k, v := range r.Builder.Environment.ManagedEnvironment {
		env[k] = v
	}
	for k, v := range userEnv {
		env[k] = v
	}

	roPaths := make([]string, 0, len(r.Settings.ReadonlyMounts)+8)
	roPaths = append(roPaths, r.Settings.ReadonlyMounts...)
	roPaths = append(roPaths,
		selfExe,
		"/dev/zero",
		"/dev/urandom",
		"/dev/random",
		"/dev/full",
		"/proc",
	)
	for _, m := range extraMounts {
		if m.Source != "" {
			roPaths = append(roPaths, m.Source)
		}
	}

	rwPaths := []string{
		wsDir,
		homeDir,
		cacheDir,
		envsDir,
		tmpDir,
		"/dev/null",
	}

	spec := landlock.Spec{
		ROPaths:         roPaths,
		RWPaths:         rwPaths,
		Cwd:             mapLandlockCwd(sb.Root, virtualCwd),
		Env:             env,
		NetworkIsolated: r.Settings.NetworkMode == "isolated",
		Argv:            argv,
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}

	// Apply prlimit before invoking `sandloom landlock-exec <spec>`; UID/GID/groups
	// are dropped directly in kernel via SysProcAttr.Credential.
	s := r.Settings
	args := []string{
		s.PrlimitPath,
		fmt.Sprintf("--cpu=%d:%d", s.CPUSeconds, s.CPUSeconds),
		fmt.Sprintf("--nproc=%d:%d", s.MaxProcesses, s.MaxProcesses),
		fmt.Sprintf("--nofile=%d:%d", s.MaxOpenFiles, s.MaxOpenFiles),
		fmt.Sprintf("--fsize=%d:%d", s.MaxFileSizeBytes, s.MaxFileSizeBytes),
		"--core=0:0",
	}
	if !r.Cgroups.Active && s.AddressSpaceLimitBytes > 0 {
		args = append(args, fmt.Sprintf("--as=%d:%d", s.AddressSpaceLimitBytes, s.AddressSpaceLimitBytes))
	}
	args = append(args, "--", selfExe, "landlock-exec", string(specJSON))
	return args, nil
}

// probeLandlock validates that Linux Landlock LSM + PR_SET_NO_NEW_PRIVS + UID drop
// + prlimit actually enforce filesystem isolation in this container.
func (r *SandboxRuntime) probeLandlock(ctx context.Context, probeSandbox *LocalSandbox) (int, error) {
	abi := landlock.ABIVersion()
	if abi < 1 {
		return 0, fmt.Errorf("Linux Landlock LSM is not supported by this kernel (requires Linux >= 5.13)")
	}
	// Run a real enforcement check:
	// 1. Verify command runs inside sandbox workspace & can write to its own workspace
	// 2. Verify NoNewPrivs == 1
	// 3. Verify Landlock kernel-denies creating a file outside allowed RW paths (/tmp/escape-probe)
	script := `set -e
grep -q '^NoNewPrivs:[[:space:]]*1' /proc/self/status
echo ok > ./probe.txt
rm -f ./probe.txt
if touch /tmp/sandloom-landlock-escape-test 2>/dev/null; then
  rm -f /tmp/sandloom-landlock-escape-test
  echo "landlock failed to block /tmp write" >&2
  exit 99
fi
`
	args, err := r.buildLandlockCommand(probeSandbox, []string{"/bin/sh", "-c", script}, "/workspace", nil, nil)
	if err != nil {
		return 0, err
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, args[0], args[1:]...)
	sysAttr, cleanup, _, _ := openExecSysProcAttr("", probeSandbox.UID, true)
	defer cleanup()
	cmd.SysProcAttr = sysAttr
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return 0, fmt.Errorf("landlock probe failed: %s", msg)
	}
	return abi, nil
}

func (r *SandboxRuntime) finishLandlockProbe(
	ctx context.Context,
	probeID, probeRoot string,
	abi int,
	bwrapFailures map[string]string,
) (map[string]any, error) {
	r.landlockMode = true
	r.landlockABI = abi

	features := bwrap.IsolationLandlock.Features()
	netLandlock := r.Settings.NetworkMode == "isolated" && abi >= 4
	if netLandlock {
		features = append(features, "landlock_net_tcp")
	}
	netTag := "net-host"
	if r.Settings.NetworkMode == "isolated" {
		netTag = "net-none"
	}
	effectiveHash := fmt.Sprintf("landlock-abi%d-v1-%s", abi, netTag)
	r.Settings.ProfileHash = effectiveHash

	liveProbe := &LocalSandbox{SandboxID: probeID, Generation: 1, UID: r.Settings.UIDStart, Root: probeRoot}
	r.mu.Lock()
	r.Sandboxes[probeID] = liveProbe
	r.mu.Unlock()

	tcNames := make([]string, len(r.Builder.Environment.Toolchains))
	for i, tc := range r.Builder.Environment.Toolchains {
		tcNames[i] = tc.Name
	}
	checks := bwrap.ProbeToolchains(tcNames, func(execID string, argv []string, timeoutSec int) (bwrap.ProbeResult, error) {
		t := timeoutSec
		res, err := r.Execute(ctx, liveProbe, ExecRequest{
			ExecID:         execID,
			Generation:     1,
			Argv:           argv,
			Cwd:            "/workspace",
			TimeoutSeconds: &t,
		})
		if err != nil {
			return bwrap.ProbeResult{}, err
		}
		return bwrap.ProbeResult{Status: res.Status, ExitCode: res.ExitCode, Stdout: res.Stdout, Stderr: res.Stderr}, nil
	})
	available := make([]string, 0)
	for name, check := range checks {
		if check["status"] == "available" {
			available = append(available, name)
		}
	}
	sort.Strings(available)

	if bwrapFailures == nil {
		bwrapFailures = map[string]string{}
	}
	return map[string]any{
		"profile_id":            r.Settings.ProfileID,
		"profile_hash":          effectiveHash,
		"profile_mode":          "level",
		"requested_level":       r.Settings.IsolationLevel,
		"selected_level":        "landlock",
		"max_supported_level":   "landlock",
		"supported_levels":      []string{"landlock"},
		"features":              features,
		"probe_failures":        bwrapFailures,
		"feature_policy": map[string]any{
			"required":          r.Settings.IsolationRequiredFeatures,
			"optional":          r.Settings.IsolationOptionalFeatures,
			"enabled_additions": []string{},
			"skipped_optional":  map[string]string{},
		},
		"toolchains": map[string]any{
			"configured":                tcNames,
			"needs_procfs":              bwrap.ToolchainsNeedingProcfs(r.Builder.Environment.Toolchains),
			"unavailable_at_this_level": []string{},
			"isolation_hints":           []string{},
			"checks":                    checks,
			"available":                 available,
		},
		"private_tmp":           true,
		"disable_nested_userns": false,
		"overlay":               false,
		"user_namespace":        false,
		"mount_namespace":       false,
		"ipc_namespace":         false,
		"uts_namespace":         false,
		"pid_namespace":         false,
		"cgroup_namespace":      false,
		"network_namespace":     false,
		"landlock":              true,
		"landlock_abi":          abi,
		"landlock_net_tcp":      netLandlock,
		"egress_address_filter": false,
		"resource_control":      r.resourceReport("landlock"),
		"extension":             map[string]any{},
	}, nil
}
