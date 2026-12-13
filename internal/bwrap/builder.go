package bwrap

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	LoginProfile       = ".profile"
	LoginProfileMarker = "# managed by agent-sandbox: restores PATH after /etc/profile"
)

var (
	baseReservedEnvNames = map[string]struct{}{
		"BASH_ENV": {}, "ENV": {}, "HOME": {}, "HTTP_PROXY": {}, "HTTPS_PROXY": {},
		"LANG": {}, "LC_ALL": {}, "NO_PROXY": {}, "PATH": {}, "TEMP": {}, "TMP": {},
		"TMPDIR": {}, "XDG_CACHE_HOME": {},
	}
	basePath     = []string{"/home/sandbox/.local/bin", "/usr/local/bin", "/usr/bin", "/bin"}
	envKeyRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	bwrapVerRe   = regexp.MustCompile(`\d+(?:\.\d+)+`)
)

// Mount represents one bind/ro-bind/ro-bind-try mount into Bubblewrap.
type Mount struct {
	Source string
	Target string
	Mode   string // "bind", "ro-bind", "ro-bind-try"
}

type Symlink struct {
	Source string
	Target string
}

type SandboxCommand struct {
	Argv           []string
	Cwd            string
	Env            map[string]string
	Mounts         []Mount
	Directories    []string
	Symlinks       []Symlink
	OuterUID       *int
	SkipSetpriv    bool
	UnshareNetwork bool
}

// Builder constructs exact Bubblewrap command lines from a Profile.
type Builder struct {
	Profile         Profile
	staticMountArgs []string
}

func NewBuilder(profile Profile) (*Builder, error) {
	if err := profile.Validate(); err != nil {
		return nil, err
	}
	var mountArgs []string
	for _, parent := range mountParentDirs(profile.ReadonlyMounts) {
		mountArgs = append(mountArgs, "--dir", parent)
	}
	for _, sysMount := range profile.ReadonlyMounts {
		flag := "--ro-bind-try"
		if _, err := os.Stat(sysMount); err == nil {
			flag = "--ro-bind"
		}
		mountArgs = append(mountArgs, flag, sysMount, sysMount)
	}
	mountArgs = append(mountArgs,
		"--dev", "/dev",
		"--perms", "0700",
		"--size", strconv.FormatInt(profile.TmpfsBytes, 10),
		"--tmpfs", "/tmp",
	)
	if profile.HasFeature("private_procfs") {
		mountArgs = append(mountArgs, "--proc", "/proc")
	}
	return &Builder{Profile: profile, staticMountArgs: mountArgs}, nil
}

func validateEnv(env map[string]string) error {
	for k, v := range env {
		if !envKeyRe.MatchString(k) {
			return fmt.Errorf("invalid environment variable name: %q", k)
		}
		if strings.ContainsRune(v, 0) {
			return fmt.Errorf("invalid environment variable value: %q", k)
		}
	}
	return nil
}

func validateUserEnv(env map[string]string, reservedNames map[string]struct{}, reservedPrefixes []string) error {
	for k := range env {
		up := strings.ToUpper(k)
		if _, ok := baseReservedEnvNames[up]; ok {
			return fmt.Errorf("this environment variable is sandbox-managed and cannot be overridden: %s", k)
		}
		if _, ok := reservedNames[up]; ok {
			return fmt.Errorf("this environment variable is sandbox-managed and cannot be overridden: %s", k)
		}
		if strings.HasPrefix(up, "LD_") {
			return fmt.Errorf("this environment variable is sandbox-managed and cannot be overridden: %s", k)
		}
		for _, pfx := range reservedPrefixes {
			if strings.HasPrefix(up, pfx) {
				return fmt.Errorf("this environment variable is sandbox-managed and cannot be overridden: %s", k)
			}
		}
	}
	return validateEnv(env)
}

func (b *Builder) Build(cmd SandboxCommand) ([]string, error) {
	if len(cmd.Argv) == 0 {
		return nil, fmt.Errorf("Sandbox command argv cannot be empty")
	}
	if err := validateEnv(cmd.Env); err != nil {
		return nil, err
	}
	p := &b.Profile
	args := []string{p.PrlimitPath}
	if p.CPUSeconds != nil {
		args = append(args, fmt.Sprintf("--cpu=%d:%d", *p.CPUSeconds, *p.CPUSeconds))
	}
	if p.MaxProcesses != nil {
		args = append(args, fmt.Sprintf("--nproc=%d:%d", *p.MaxProcesses, *p.MaxProcesses))
	}
	if p.MaxAddressSpaceBytes != nil {
		args = append(args, fmt.Sprintf("--as=%d:%d", *p.MaxAddressSpaceBytes, *p.MaxAddressSpaceBytes))
	}
	args = append(args,
		fmt.Sprintf("--nofile=%d:%d", p.MaxOpenFiles, p.MaxOpenFiles),
		fmt.Sprintf("--fsize=%d:%d", p.MaxFileSizeBytes, p.MaxFileSizeBytes),
		"--core=0:0",
		"--",
	)
	if cmd.OuterUID != nil && !cmd.SkipSetpriv {
		uidStr := strconv.Itoa(*cmd.OuterUID)
		args = append(args, p.SetprivPath, "--reuid", uidStr, "--regid", uidStr, "--clear-groups", "--no-new-privs", "--")
	}
	args = append(args, p.BubblewrapPath, "--unshare-user")
	if p.DisableNestedUserns {
		args = append(args, "--disable-userns")
	}
	args = append(args, "--uid", "0", "--gid", "0", "--unshare-ipc", "--unshare-uts")
	if p.HasFeature("pid_namespace") {
		args = append(args, "--unshare-pid")
	}
	if p.HasFeature("cgroup_namespace") {
		args = append(args, "--unshare-cgroup")
	}
	if cmd.UnshareNetwork || p.NetworkIsolated {
		args = append(args, "--unshare-net")
	}
	args = append(args, "--die-with-parent", "--new-session", "--clearenv")
	args = append(args, b.staticMountArgs...)
	for _, dir := range cmd.Directories {
		args = append(args, "--dir", dir)
	}
	for _, m := range cmd.Mounts {
		mode := m.Mode
		if mode == "" {
			mode = "bind"
		}
		src := m.Source
		if resolved, err := filepath.EvalSymlinks(src); err == nil {
			src = resolved
		} else if abs, err := filepath.Abs(src); err == nil {
			src = abs
		}
		args = append(args, "--"+mode, src, m.Target)
	}
	for _, s := range cmd.Symlinks {
		args = append(args, "--symlink", s.Source, s.Target)
	}
	args = append(args, "--chdir", cmd.Cwd)
	envKeys := make([]string, 0, len(cmd.Env))
	for k := range cmd.Env {
		envKeys = append(envKeys, k)
	}
	sort.Strings(envKeys)
	for _, k := range envKeys {
		args = append(args, "--setenv", k, cmd.Env[k])
	}
	args = append(args, "--")
	args = append(args, cmd.Argv...)
	return args, nil
}

// Probe validates bwrap/prlimit/setpriv executables and parses bwrap version.
func (b *Builder) Probe() (map[string]any, error) {
	p := &b.Profile
	for _, item := range []struct{ label, path string }{
		{"Bubblewrap", p.BubblewrapPath},
		{"prlimit", p.PrlimitPath},
		{"setpriv", p.SetprivPath},
	} {
		st, err := os.Stat(item.path)
		if err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
			return nil, fmt.Errorf("%s is not executable: %s", item.label, item.path)
		}
	}
	if st, err := os.Stat(p.BubblewrapPath); err == nil && st.Mode()&os.ModeSetuid != 0 {
		return nil, fmt.Errorf("setuid Bubblewrap is forbidden")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, p.BubblewrapPath, "--version").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("bwrap --version failed: %s", strings.TrimSpace(string(out)))
	}
	ver := bwrapVerRe.FindString(string(out))
	if ver == "" {
		return nil, fmt.Errorf("cannot parse Bubblewrap version: %q", string(out))
	}
	if compareVersion(ver, p.MinimumVersion) < 0 {
		return nil, fmt.Errorf("Bubblewrap %s is below required %s", ver, p.MinimumVersion)
	}
	return map[string]any{
		"profile_id":         p.ProfileID,
		"profile_hash":       p.EffectiveProfileHash(),
		"bubblewrap_version": ver,
		"user_namespace":     true,
		"mount_namespace":    true,
		"ipc_namespace":      true,
		"uts_namespace":      true,
		"private_tmp":        true,
	}, nil
}

func compareVersion(a, b string) int {
	pa := strings.Split(a, ".")
	pb := strings.Split(b, ".")
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		var va, vb int
		if i < len(pa) {
			va, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			vb, _ = strconv.Atoi(pb[i])
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return 0
}

func mountParentDirs(mounts []string) []string {
	set := make(map[string]struct{})
	for _, m := range mounts {
		cur := filepath.Dir(filepath.Clean(m))
		for cur != "/" && cur != "." && cur != "" {
			set[cur] = struct{}{}
			next := filepath.Dir(cur)
			if next == cur {
				break
			}
			cur = next
		}
	}
	out := make([]string, 0, len(set))
	for d := range set {
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		ci := strings.Count(out[i], "/")
		cj := strings.Count(out[j], "/")
		if ci != cj {
			return ci < cj
		}
		return out[i] < out[j]
	})
	return out
}

// InteractiveEnv configures managed environment, proxies, and toolchains.
type InteractiveEnv struct {
	PythonIndexURL         string
	NPMRegistry            string
	NoProxy                string
	HTTPProxies            []string
	ManagedEnvironment     map[string]string
	PlatformPythonRuntime  string
	PlatformRuntimePackage string
	ExtraMounts            []Mount
	ExtraDirectories       []string
	Toolchains             []Toolchain
}

// InteractiveBuilder builds commands for interactive persistent sandboxes.
type InteractiveBuilder struct {
	Profile     Profile
	Environment InteractiveEnv
	builder     *Builder
	proxyIdx    atomic.Uint64
	profileMu   sync.Mutex
	profileDone map[string]struct{} // cache ensures login .profile isn't rewritten on every exec
}

func NewInteractiveBuilder(profile Profile, env InteractiveEnv) (*InteractiveBuilder, error) {
	b, err := NewBuilder(profile)
	if err != nil {
		return nil, err
	}
	return &InteractiveBuilder{
		Profile:     profile,
		Environment: env,
		builder:     b,
		profileDone: make(map[string]struct{}),
	}, nil
}

func (ib *InteractiveBuilder) Probe() (map[string]any, error) {
	return ib.builder.Probe()
}

func (ib *InteractiveBuilder) ManagedPath() (string, error) {
	_, paths, err := ComposeEnvironment(ib.Environment.Toolchains, basePath)
	if err != nil {
		return "", err
	}
	return strings.Join(paths, ":"), nil
}

func (ib *InteractiveBuilder) EnsureLoginPath(sandboxRoot string, sandboxUID int) error {
	profilePath := filepath.Join(sandboxRoot, "home", LoginProfile)
	ib.profileMu.Lock()
	if _, ok := ib.profileDone[profilePath]; ok {
		ib.profileMu.Unlock()
		if _, err := os.Stat(profilePath); err == nil {
			return nil
		}
	} else {
		ib.profileMu.Unlock()
	}

	home := filepath.Join(sandboxRoot, "home")
	if st, err := os.Stat(home); err != nil || !st.IsDir() {
		return nil
	}
	managedPath, err := ib.ManagedPath()
	if err != nil {
		return err
	}
	quoted := "'" + strings.ReplaceAll(managedPath, "'", `'\''`) + "'"
	body := LoginProfileMarker + "\n" +
		"# /etc/profile assigns PATH outright, which drops the language\n" +
		"# toolchains the sandbox was given. This restores them.\n" +
		"PATH=" + quoted + "\n" +
		"export PATH\n"

	if raw, err := os.ReadFile(profilePath); err == nil {
		head := string(raw)
		if len(head) > 400 {
			head = head[:400]
		}
		if !strings.Contains(head, LoginProfileMarker) {
			ib.profileMu.Lock()
			ib.profileDone[profilePath] = struct{}{}
			ib.profileMu.Unlock()
			return nil
		}
	}
	tmp := filepath.Join(home, "."+LoginProfile+".agent-sandbox")
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
		return err
	}
	if os.Geteuid() == 0 && sandboxUID != 0 {
		if err := os.Chown(tmp, sandboxUID, sandboxUID); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := os.Chmod(tmp, 0o644); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, profilePath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	ib.profileMu.Lock()
	ib.profileDone[profilePath] = struct{}{}
	ib.profileMu.Unlock()
	return nil
}

func (ib *InteractiveBuilder) Build(
	sandboxRoot string,
	sandboxUID int,
	argv []string,
	cwd string,
	userEnv map[string]string,
	extraMounts []Mount,
) ([]string, error) {
	if err := ib.EnsureLoginPath(sandboxRoot, sandboxUID); err != nil {
		return nil, err
	}
	reservedNames, reservedPrefixes := ReservedEnvironment(ib.Environment.Toolchains)
	for k := range ib.Environment.ManagedEnvironment {
		reservedNames[strings.ToUpper(k)] = struct{}{}
	}
	if err := validateUserEnv(userEnv, reservedNames, reservedPrefixes); err != nil {
		return nil, err
	}
	tcEnv, pathEntries, err := ComposeEnvironment(ib.Environment.Toolchains, basePath)
	if err != nil {
		return nil, err
	}
	env := map[string]string{
		"HOME":           "/home/sandbox",
		"TMPDIR":         "/tmp",
		"TMP":            "/tmp",
		"TEMP":           "/tmp",
		"XDG_CACHE_HOME": "/cache",
	}
	for k, v := range tcEnv {
		env[k] = v
	}
	env["PATH"] = strings.Join(pathEntries, ":")
	env["LANG"] = "C.UTF-8"
	for k, v := range ib.Environment.ManagedEnvironment {
		env[k] = v
	}
	if len(ib.Environment.HTTPProxies) > 0 {
		idx := ib.proxyIdx.Add(1) - 1
		proxy := ib.Environment.HTTPProxies[idx%uint64(len(ib.Environment.HTTPProxies))]
		if !strings.Contains(proxy, "://") {
			proxy = "http://" + proxy
		}
		env["HTTP_PROXY"] = proxy
		env["HTTPS_PROXY"] = proxy
		env["http_proxy"] = proxy
		env["https_proxy"] = proxy
		env["NO_PROXY"] = ib.Environment.NoProxy
		env["no_proxy"] = ib.Environment.NoProxy
	}
	for k, v := range userEnv {
		env[k] = v
	}

	mounts := []Mount{
		{Source: filepath.Join(sandboxRoot, "workspace"), Target: "/workspace", Mode: "bind"},
		{Source: filepath.Join(sandboxRoot, "home"), Target: "/home/sandbox", Mode: "bind"},
		{Source: filepath.Join(sandboxRoot, "cache"), Target: "/cache", Mode: "bind"},
		{Source: filepath.Join(sandboxRoot, "envs"), Target: "/envs", Mode: "bind"},
	}
	if ib.Environment.PlatformPythonRuntime != "" {
		mounts = append(mounts, Mount{Source: ib.Environment.PlatformPythonRuntime, Target: PlatformPythonRuntime, Mode: "ro-bind"})
	}
	if ib.Environment.PlatformRuntimePackage != "" {
		mounts = append(mounts, Mount{Source: ib.Environment.PlatformRuntimePackage, Target: PlatformRuntimePackage, Mode: "ro-bind"})
	}
	mounts = append(mounts, ib.Environment.ExtraMounts...)
	mounts = append(mounts, extraMounts...)

	dirs := []string{
		"/workspace", "/home", "/home/sandbox", "/cache", "/envs",
		"/opt/agent-sandbox", PlatformPythonRuntime, PlatformRuntimePackage,
	}
	dirs = append(dirs, ib.Environment.ExtraDirectories...)
	for _, m := range extraMounts {
		dirs = append(dirs, m.Target)
	}
	uid := sandboxUID
	return ib.builder.Build(SandboxCommand{
		Argv:        argv,
		Cwd:         cwd,
		Env:         env,
		Mounts:      mounts,
		Directories: dirs,
		OuterUID:    &uid,
	})
}

// BuildDirect constructs the Bubblewrap command omitting the /usr/bin/setpriv
// wrapper when the caller drops UID/GID/groups directly via SysProcAttr.Credential.
func (ib *InteractiveBuilder) BuildDirect(
	sandboxRoot string,
	sandboxUID int,
	argv []string,
	cwd string,
	userEnv map[string]string,
	extraMounts []Mount,
) ([]string, error) {
	args, err := ib.Build(sandboxRoot, sandboxUID, argv, cwd, userEnv, extraMounts)
	if err != nil {
		return nil, err
	}
	// Strip the "-- setpriv --reuid ... --no-new-privs --" segment in-place.
	for i := 0; i < len(args); i++ {
		if args[i] == ib.Profile.SetprivPath {
			end := i + 1
			for end < len(args) && args[end] != "--" {
				end++
			}
			if end < len(args) {
				out := make([]string, 0, len(args)-(end-i+1))
				out = append(out, args[:i]...)
				out = append(out, args[end+1:]...)
				return out, nil
			}
		}
	}
	return args, nil
}
