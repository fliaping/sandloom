package cgroups

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const cpuPeriodUS = 100_000

var safeNameRe = regexp.MustCompile(`[^A-Za-z0-9_.-]`)

// Limits holds per-sandbox cgroup v2 resource ceilings.
type Limits struct {
	CPUCores                 float64
	MemoryBytes              int64
	PIDs                     int
	WorkerMemoryReserveBytes int64
	IODevice                 string
	IOReadBPS                int64
	IOWriteBPS               int64
	IOReadIOPS               int64
	IOWriteIOPS              int64
}

func (l Limits) IOLine() string {
	if l.IODevice == "" {
		return ""
	}
	var parts []string
	if l.IOReadBPS > 0 {
		parts = append(parts, fmt.Sprintf("rbps=%d", l.IOReadBPS))
	}
	if l.IOWriteBPS > 0 {
		parts = append(parts, fmt.Sprintf("wbps=%d", l.IOWriteBPS))
	}
	if l.IOReadIOPS > 0 {
		parts = append(parts, fmt.Sprintf("riops=%d", l.IOReadIOPS))
	}
	if l.IOWriteIOPS > 0 {
		parts = append(parts, fmt.Sprintf("wiops=%d", l.IOWriteIOPS))
	}
	if len(parts) == 0 {
		return ""
	}
	return l.IODevice + " " + strings.Join(parts, " ")
}

// Manager owns <base>/sandboxes/<sandbox>/<exec>.
type Manager struct {
	mu               sync.Mutex
	Limits           Limits
	Mount            string
	Base             string
	Active           bool
	Detail           string
	IOActive         bool
	IODetail         string
	HelperMountPoint string
	controllers      string
	helper           *exec.Cmd
}

func NewManager(limits Limits) *Manager {
	return &Manager{
		Limits:           limits,
		Mount:            "/sys/fs/cgroup",
		Detail:           "not initialized",
		IODetail:         "not configured",
		HelperMountPoint: "/run/sandloom-cgroup",
		controllers:      "+cpu +memory +pids",
	}
}

func safeName(v string) string {
	s := safeNameRe.ReplaceAllString(v, "_")
	if len(s) > 200 {
		s = s[:200]
	}
	if s == "" {
		return "_"
	}
	return s
}

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func writeStr(path, val string) error {
	return os.WriteFile(path, []byte(val), 0o644)
}

func isReadOnlyMount(path string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return true
	}
	return st.Flags&unix.ST_RDONLY != 0
}

func ownCgroup(mount string) (string, error) {
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		parts := strings.SplitN(line, ":", 3)
		if len(parts) == 3 && parts[0] == "0" && parts[1] == "" {
			rel := strings.TrimPrefix(parts[2], "/")
			p := filepath.Join(mount, rel)
			if st, err := os.Stat(p); err == nil && st.IsDir() {
				return p, nil
			}
			return "", fmt.Errorf("own cgroup %q is not visible under %s", parts[2], mount)
		}
	}
	return "", errors.New("no cgroup v2 entry in /proc/self/cgroup")
}

// Setup configures delegated cgroup v2 controllers (using a userns helper if /sys/fs/cgroup is read-only).
func (m *Manager) Setup() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.setupLocked(); err != nil {
		m.Active = false
		m.Detail = fmt.Sprintf("cgroup v2 delegation unavailable: %v", err)
		return err
	}
	m.Active = true
	m.Detail = fmt.Sprintf("cgroup v2 at %s", m.Base)
	return nil
}

func (m *Manager) setupLocked() error {
	if _, err := os.Stat(filepath.Join(m.Mount, "cgroup.controllers")); err != nil {
		return fmt.Errorf("%s is not a cgroup2 mount", m.Mount)
	}
	base, err := ownCgroup(m.Mount)
	if err != nil || isReadOnlyMount(m.Mount) || unix.Access(filepath.Join(base, "cgroup.subtree_control"), unix.W_OK) != nil {
		base, err = m.mountThroughHelperLocked()
		if err != nil {
			return err
		}
	}
	return m.configureLocked(base)
}

func (m *Manager) mountThroughHelperLocked() (string, error) {
	unsharePath, err := exec.LookPath("unshare")
	if err != nil {
		return "", errors.New("cgroup is read-only and unshare(1) is not installed")
	}
	if err := os.MkdirAll(m.HelperMountPoint, 0o755); err != nil {
		return "", err
	}
	cmd := exec.Command(
		unsharePath,
		"--user", "--map-root-user", "--mount", "--cgroup", "--propagation", "private",
		"/bin/sh", "-c", `mount -t cgroup2 none "$0" && echo ready && exec sleep infinity`,
		m.HelperMountPoint,
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		return "", err
	}
	sc := bufio.NewScanner(stdout)
	ready := sc.Scan() && strings.TrimSpace(sc.Text()) == "ready"
	if !ready {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		detail := strings.TrimSpace(stderrBuf.String())
		if len(detail) > 300 {
			detail = detail[:300]
		}
		return "", fmt.Errorf("cgroup is read-only and a user-namespace cgroup2 mount failed: %s", detail)
	}
	m.helper = cmd
	rel := strings.TrimPrefix(m.HelperMountPoint, "/")
	base := filepath.Join(fmt.Sprintf("/proc/%d/root", cmd.Process.Pid), rel)
	if unix.Access(filepath.Join(base, "cgroup.subtree_control"), unix.W_OK) != nil {
		return "", fmt.Errorf("helper cgroup mount %s is not writable", base)
	}
	return base, nil
}

func (m *Manager) configureLocked(base string) error {
	avail := make(map[string]struct{})
	for _, c := range strings.Fields(readTrim(filepath.Join(base, "cgroup.controllers"))) {
		avail[c] = struct{}{}
	}
	var missing []string
	for _, req := range []string{"cpu", "memory", "pids"} {
		if _, ok := avail[req]; !ok {
			missing = append(missing, req)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("controllers %v not delegated to %s", missing, base)
	}
	workerDir := filepath.Join(base, "worker")
	if err := os.MkdirAll(workerDir, 0o755); err != nil {
		return err
	}
	for range 10 {
		pids := strings.Fields(readTrim(filepath.Join(base, "cgroup.procs")))
		if len(pids) == 0 {
			break
		}
		for _, pid := range pids {
			_ = writeStr(filepath.Join(workerDir, "cgroup.procs"), pid)
		}
	}
	ctrls := []string{"cpu", "memory", "pids"}
	if _, hasIO := avail["io"]; hasIO && m.Limits.IOLine() != "" {
		ctrls = append(ctrls, "io")
	}
	var enableParts []string
	for _, c := range ctrls {
		enableParts = append(enableParts, "+"+c)
	}
	enable := strings.Join(enableParts, " ")
	if err := writeStr(filepath.Join(base, "cgroup.subtree_control"), enable); err != nil {
		return err
	}
	sandboxesDir := filepath.Join(base, "sandboxes")
	if err := os.MkdirAll(sandboxesDir, 0o755); err != nil {
		return err
	}
	if err := writeStr(filepath.Join(sandboxesDir, "cgroup.subtree_control"), enable); err != nil {
		return err
	}
	m.controllers = enable

	switch {
	case m.Limits.IOReadBPS == 0 && m.Limits.IOWriteBPS == 0 && m.Limits.IOReadIOPS == 0 && m.Limits.IOWriteIOPS == 0:
		m.IODetail = "no io limit configured"
	case m.Limits.IODevice == "":
		m.IODetail = "workspace device unresolved (overlay, tmpfs or network filesystem); set SANDBOX_IO_DEVICE"
	default:
		if _, hasIO := avail["io"]; !hasIO {
			m.IODetail = "io controller not delegated"
		}
	}

	if m.Limits.WorkerMemoryReserveBytes > 0 {
		_ = writeStr(filepath.Join(workerDir, "memory.min"), strconv.FormatInt(m.Limits.WorkerMemoryReserveBytes, 10))
		if total, ok := effectiveMemoryMax(base); ok {
			capBytes := total - m.Limits.WorkerMemoryReserveBytes
			if capBytes < 64*1024*1024 {
				capBytes = 64 * 1024 * 1024
			}
			_ = writeStr(filepath.Join(sandboxesDir, "memory.max"), strconv.FormatInt(capBytes, 10))
		}
	}
	_ = writeStr(filepath.Join(sandboxesDir, "memory.oom.group"), "0")
	m.Base = base

	if entries, err := os.ReadDir(sandboxesDir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				killTree(filepath.Join(sandboxesDir, e.Name()))
			}
		}
	}
	return nil
}

func (m *Manager) sandboxDir(sandboxID string) string {
	return filepath.Join(m.Base, "sandboxes", safeName(sandboxID))
}

func (m *Manager) EnsureSandbox(sandboxID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.sandboxDir(sandboxID)
	if st, err := os.Stat(p); err == nil && st.IsDir() {
		return p, nil
	}
	if err := os.MkdirAll(p, 0o755); err != nil {
		return "", err
	}
	if m.Limits.CPUCores > 0 {
		quota := int(m.Limits.CPUCores * cpuPeriodUS)
		if quota < 1000 {
			quota = 1000
		}
		if err := writeStr(filepath.Join(p, "cpu.max"), fmt.Sprintf("%d %d", quota, cpuPeriodUS)); err != nil {
			return "", err
		}
	}
	if m.Limits.MemoryBytes > 0 {
		if err := writeStr(filepath.Join(p, "memory.max"), strconv.FormatInt(m.Limits.MemoryBytes, 10)); err != nil {
			return "", err
		}
		_ = writeStr(filepath.Join(p, "memory.swap.max"), "0")
	}
	if m.Limits.PIDs > 0 {
		if err := writeStr(filepath.Join(p, "pids.max"), strconv.Itoa(m.Limits.PIDs)); err != nil {
			return "", err
		}
	}
	if ioLine := m.Limits.IOLine(); ioLine != "" && strings.Contains(m.controllers, "+io") {
		if err := writeStr(filepath.Join(p, "io.max"), ioLine); err == nil {
			m.IOActive = true
			m.IODetail = "io.max " + ioLine
		} else {
			m.IOActive = false
			m.IODetail = fmt.Sprintf("io.max rejected for %s: %v", m.Limits.IODevice, err)
		}
	}
	if err := writeStr(filepath.Join(p, "cgroup.subtree_control"), m.controllers); err != nil {
		return "", err
	}
	return p, nil
}

func (m *Manager) CreateExecution(sandboxID, execID string) (string, error) {
	parent, err := m.EnsureSandbox(sandboxID)
	if err != nil {
		return "", err
	}
	leaf := filepath.Join(parent, fmt.Sprintf("exec-%s-%d", safeName(execID), time.Now().UnixNano()))
	if err := os.Mkdir(leaf, 0o755); err != nil {
		return "", err
	}
	_ = writeStr(filepath.Join(leaf, "memory.oom.group"), "1")
	return leaf, nil
}

func (m *Manager) ExecutionStats(leaf string) map[string]int64 {
	stats := make(map[string]int64)
	for _, pair := range []struct{ file, prefix string }{
		{"memory.events", "memory."},
		{"pids.events", "pids."},
	} {
		for _, line := range strings.Split(readTrim(filepath.Join(leaf, pair.file)), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if v, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
					stats[pair.prefix+fields[0]] = v
				}
			}
		}
	}
	for _, line := range strings.Split(readTrim(filepath.Join(filepath.Dir(leaf), "memory.events.local")), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "oom_kill" {
			if v, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				stats["sandbox.oom_kill"] = v
			}
		}
	}
	return stats
}

func (m *Manager) RemoveExecution(leaf string) {
	if leaf == "" {
		return
	}
	_ = writeStr(filepath.Join(leaf, "cgroup.kill"), "1")
	rmdirWithBackoff(leaf)
}

func (m *Manager) RemoveSandbox(sandboxID string) {
	if !m.Active {
		return
	}
	killTree(m.sandboxDir(sandboxID))
}

func rmdirWithBackoff(path string) {
	wait := 200 * time.Microsecond
	for range 120 {
		err := unix.Rmdir(path)
		if err == nil || errors.Is(err, unix.ENOENT) {
			return
		}
		if !errors.Is(err, unix.EBUSY) {
			return
		}
		time.Sleep(wait)
		if wait < 10*time.Millisecond {
			wait *= 2
			if wait > 10*time.Millisecond {
				wait = 10 * time.Millisecond
			}
		}
	}
}

func (m *Manager) SandboxProcesses(sandboxID string) int {
	if !m.Active {
		return 0
	}
	dir := m.sandboxDir(sandboxID)
	// cgroup.events `populated 0` is synchronously updated when the last live
	// process leaves the subtree, whereas `pids.current` lags until RCU task
	// teardown finishes (which fast back-to-back exec->suspend calls observe).
	if ev := readTrim(filepath.Join(dir, "cgroup.events")); ev != "" {
		for _, line := range strings.Split(ev, "\n") {
			if strings.TrimSpace(line) == "populated 0" {
				return 0
			}
		}
	}
	raw := readTrim(filepath.Join(dir, "pids.current"))
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0
	}
	return v
}

func killTree(path string) {
	st, err := os.Stat(path)
	if err != nil || !st.IsDir() {
		return
	}
	if entries, err := os.ReadDir(path); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				killTree(filepath.Join(path, e.Name()))
			}
		}
	}
	_ = writeStr(filepath.Join(path, "cgroup.kill"), "1")
	rmdirWithBackoff(path)
}

func (m *Manager) Close() {
	m.mu.Lock()
	h := m.helper
	m.helper = nil
	m.mu.Unlock()
	if h != nil && h.Process != nil {
		_ = h.Process.Kill()
		_ = h.Wait()
	}
}

func (m *Manager) Report() map[string]any {
	var base any
	if m.Base != "" {
		base = m.Base
	}
	return map[string]any{
		"active": m.Active,
		"detail": m.Detail,
		"path":   base,
	}
}

// PlacementPrefix prepends a tiny shell wrapper placing the command in leaf/cgroup.procs.
func PlacementPrefix(leaf string) []string {
	return []string{"/bin/sh", "-c", `echo $$ > "$0" && exec "$@"`, filepath.Join(leaf, "cgroup.procs")}
}

func effectiveMemoryMax(path string) (int64, bool) {
	var best int64
	found := false
	cur := path
	for {
		raw := readTrim(filepath.Join(cur, "memory.max"))
		if raw == "" {
			break
		}
		if raw != "max" {
			if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v > 0 {
				if !found || v < best {
					best = v
					found = true
				}
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if found {
		return best, true
	}
	// Fallback to host RAM from /proc/meminfo
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "MemTotal:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
						return kb * 1024, true
					}
				}
			}
		}
	}
	return 0, false
}

// BlockDeviceOf returns "major:minor" of the underlying block device for path, or "".
func BlockDeviceOf(path string) string {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return ""
	}
	major := unix.Major(uint64(st.Dev))
	minor := unix.Minor(uint64(st.Dev))
	if major == 0 {
		src := mountSource(path)
		if !strings.HasPrefix(src, "/dev/") {
			return ""
		}
		var devSt unix.Stat_t
		if err := unix.Stat(src, &devSt); err != nil {
			return ""
		}
		major = unix.Major(uint64(devSt.Rdev))
		minor = unix.Minor(uint64(devSt.Rdev))
	}
	sysfs := fmt.Sprintf("/sys/dev/block/%d:%d", major, minor)
	if _, err := os.Stat(filepath.Join(sysfs, "partition")); err == nil {
		if resolved, err := filepath.EvalSymlinks(sysfs); err == nil {
			if parentDev := readTrim(filepath.Join(filepath.Dir(resolved), "dev")); parentDev != "" {
				return parentDev
			}
		}
	}
	return fmt.Sprintf("%d:%d", major, minor)
}

func mountSource(path string) string {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		target = filepath.Clean(path)
	}
	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return ""
	}
	bestLen := -1
	bestSrc := ""
	for _, line := range strings.Split(string(raw), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		lfields := strings.Fields(left)
		rfields := strings.Fields(right)
		if len(lfields) <= 4 || len(rfields) <= 1 {
			continue
		}
		mp := lfields[4]
		if target == mp || strings.HasPrefix(target, strings.TrimRight(mp, "/")+"/") {
			if len(mp) > bestLen {
				bestLen = len(mp)
				bestSrc = rfields[1]
			}
		}
	}
	return bestSrc
}
