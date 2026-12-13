package supervisor

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	VerdictMemory = "SANDBOX_MEMORY_LIMIT_EXCEEDED"
	VerdictDisk   = "SANDBOX_DISK_QUOTA_EXCEEDED"
)

var (
	pageSize  = int64(os.Getpagesize())
	clockTick = float64(100)
)

// IsLayerfsService returns true only for host-side LayerFS daemon/worker/CLI processes.
// When trustedExecutables is provided, /proc/<pid>/exe must match one of those host-only
// paths (impossible to spoof from inside Bubblewrap even when cgroups are disabled).
func IsLayerfsService(pid int, procRoot string, trustedExecutables map[string]struct{}) bool {
	pidDir := filepath.Join(procRoot, strconv.Itoa(pid))
	cgRaw, err := os.ReadFile(filepath.Join(pidDir, "cgroup"))
	if err != nil {
		return false
	}
	var paths []string
	for _, line := range strings.Split(string(cgRaw), "\n") {
		if line == "" {
			continue
		}
		if idx := strings.LastIndexByte(line, ':'); idx >= 0 {
			p := line[idx+1:]
			if strings.Contains(p, "/sandboxes/") {
				return false
			}
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return false
	}
	if trustedExecutables != nil {
		exe, err := os.Readlink(filepath.Join(pidDir, "exe"))
		if err != nil {
			return false
		}
		_, ok := trustedExecutables[exe]
		return ok
	}
	cmdline, err := os.ReadFile(filepath.Join(pidDir, "cmdline"))
	if err != nil {
		return false
	}
	args := bytes.Split(cmdline, []byte{0})
	service := (len(args) > 0 && bytes.Contains(args[0], []byte("layerfs-daemon"))) ||
		(len(args) >= 3 && bytes.Equal(args[1], []byte("worker")) && bytes.Equal(args[2], []byte("--host")))
	if !service {
		return false
	}
	for _, p := range paths {
		if p != "" && p != "/" {
			return true
		}
	}
	return false
}

// ProcessesByUID scans /proc with minimal allocations (unsorted Readdirnames +
// stack-buffered status reads) and returns PIDs grouped by real UID.
func ProcessesByUID(procRoot string, skipLayerfs bool, trustedExecutables map[string]struct{}) map[int][]int {
	dir, err := os.Open(procRoot)
	if err != nil {
		return map[int][]int{}
	}
	names, err := dir.Readdirnames(-1)
	_ = dir.Close()
	if err != nil {
		return map[int][]int{}
	}
	found := make(map[int][]int)
	var buf [512]byte
	for _, name := range names {
		if len(name) == 0 || name[0] < '0' || name[0] > '9' {
			continue
		}
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		fd, err := unix.Open(procRoot+"/"+name+"/status", unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			continue
		}
		n, _ := unix.Read(fd, buf[:])
		_ = unix.Close(fd)
		if n <= 0 {
			continue
		}
		uid, ok := parseRealUID(buf[:n])
		if !ok {
			continue
		}
		if skipLayerfs && IsLayerfsService(pid, procRoot, trustedExecutables) {
			continue
		}
		found[uid] = append(found[uid], pid)
	}
	return found
}

func parseRealUID(status []byte) (int, bool) {
	idx := bytes.Index(status, []byte("\nUid:\t"))
	if idx < 0 {
		if bytes.HasPrefix(status, []byte("Uid:\t")) {
			idx = 0
		} else {
			return 0, false
		}
	} else {
		idx++ // skip \n
	}
	line := status[idx:]
	if nl := bytes.IndexByte(line, '\n'); nl >= 0 {
		line = line[:nl]
	}
	fields := bytes.Fields(line)
	if len(fields) < 2 {
		return 0, false
	}
	uid, err := strconv.Atoi(string(fields[1]))
	return uid, err == nil
}

func ProcessMemory(pid int) int64 {
	pidStr := strconv.Itoa(pid)
	if raw, err := os.ReadFile("/proc/" + pidStr + "/smaps_rollup"); err == nil {
		if idx := bytes.Index(raw, []byte("Pss:")); idx >= 0 {
			line := raw[idx:]
			if nl := bytes.IndexByte(line, '\n'); nl >= 0 {
				line = line[:nl]
			}
			fields := bytes.Fields(line)
			if len(fields) >= 2 {
				if kb, err := strconv.ParseInt(string(fields[1]), 10, 64); err == nil {
					return kb * 1024
				}
			}
		}
	}
	if raw, err := os.ReadFile("/proc/" + pidStr + "/statm"); err == nil {
		fields := bytes.Fields(raw)
		if len(fields) >= 2 {
			if pages, err := strconv.ParseInt(string(fields[1]), 10, 64); err == nil {
				return pages * pageSize
			}
		}
	}
	return 0
}

func ProcessCPUTicks(pid int) (int64, int64) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0
	}
	idx := bytes.LastIndexByte(raw, ')')
	if idx < 0 || idx+1 >= len(raw) {
		return 0, 0
	}
	fields := bytes.Fields(raw[idx+1:])
	if len(fields) < 15 {
		return 0, 0
	}
	u, _ := strconv.ParseInt(string(fields[11]), 10, 64)
	s, _ := strconv.ParseInt(string(fields[12]), 10, 64)
	cu, _ := strconv.ParseInt(string(fields[13]), 10, 64)
	cs, _ := strconv.ParseInt(string(fields[14]), 10, 64)
	return u + s, cu + cs
}

func ProcessIO(pid int) (int64, int64) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/io")
	if err != nil {
		return 0, 0
	}
	var readB, writeB int64
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if bytes.HasPrefix(line, []byte("read_bytes:")) {
			fields := bytes.Fields(line)
			if len(fields) >= 2 {
				readB, _ = strconv.ParseInt(string(fields[1]), 10, 64)
			}
		} else if bytes.HasPrefix(line, []byte("write_bytes:")) {
			fields := bytes.Fields(line)
			if len(fields) >= 2 {
				writeB, _ = strconv.ParseInt(string(fields[1]), 10, 64)
			}
		}
	}
	return readB, writeB
}

// CanReadForeignIO probes whether this process can read /proc/<pid>/io of another UID.
func CanReadForeignIO(setprivPath string, uid int) bool {
	uidStr := strconv.Itoa(uid)
	cmd := exec.Command(setprivPath, "--reuid", uidStr, "--regid", uidStr, "--clear-groups", "--", "sleep", "5")
	if err := cmd.Start(); err != nil {
		return false
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	time.Sleep(50 * time.Millisecond)
	_, err := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/io")
	return err == nil
}

// DiskUsage sums allocated 512-byte blocks under root without following symlinks.
func DiskUsage(root string) int64 {
	const budget = 2_000_000
	var total int64
	stack := []string{root}
	seen := 0
	for len(stack) > 0 && seen < budget {
		n := len(stack) - 1
		cur := stack[n]
		stack = stack[:n]
		entries, err := os.ReadDir(cur)
		if err != nil {
			continue
		}
		for _, e := range entries {
			seen++
			full := filepath.Join(cur, e.Name())
			var st unix.Stat_t
			if err := unix.Lstat(full, &st); err != nil {
				continue
			}
			total += int64(st.Blocks) * 512
			if st.Mode&unix.S_IFMT == unix.S_IFDIR {
				stack = append(stack, full)
			}
		}
	}
	return total
}

type watchedSandbox struct {
	uid         int
	root        string
	execs       map[string]struct{}
	verdicts    map[string]string
	cpuSeen     map[int][2]int64
	budget      float64
	stopped     map[int]struct{}
	diskUsed    int64
	diskChecked time.Time
	peakMemory  int64
	ioSeen      map[int][2]int64
	ioBudget    [2]float64
}

// Supervisor enforces per-sandbox aggregate quotas when cgroups are absent, and disk quotas always.
type Supervisor struct {
	mu                 sync.Mutex
	MemoryBytes        int64
	CPUCores           float64
	DiskBytes          int64
	IOReadBPS          int64
	IOWriteBPS         int64
	Interval           time.Duration
	DiskInterval       time.Duration
	KillUID            func(int)
	UsageFn            func(string) int64
	SkipLayerfs        bool
	LayerfsExecutables map[string]struct{}

	watched map[string]*watchedSandbox
	stopCh  chan struct{}
	doneCh  chan struct{}
	started bool
}

func New(memoryBytes int64, cpuCores float64, diskBytes int64, interval, diskInterval time.Duration, killUID func(int)) *Supervisor {
	return &Supervisor{
		MemoryBytes:  memoryBytes,
		CPUCores:     cpuCores,
		DiskBytes:    diskBytes,
		Interval:     interval,
		DiskInterval: diskInterval,
		KillUID:      killUID,
		UsageFn:      DiskUsage,
		watched:      make(map[string]*watchedSandbox),
	}
}

func (s *Supervisor) Enabled() bool {
	return s.MemoryBytes > 0 || s.CPUCores > 0 || s.DiskBytes > 0 || s.IOReadBPS > 0 || s.IOWriteBPS > 0
}

func (s *Supervisor) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || !s.Enabled() {
		return
	}
	s.started = true
	s.stopCh = make(chan struct{})
	s.doneCh = make(chan struct{})
	go s.run()
}

func (s *Supervisor) Stop() {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return
	}
	s.started = false
	close(s.stopCh)
	done := s.doneCh
	s.mu.Unlock()
	<-done
}

func (s *Supervisor) Begin(sandboxID string, uid int, root, execKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.watched[sandboxID]
	if !ok {
		w = &watchedSandbox{
			uid:      uid,
			root:     root,
			execs:    make(map[string]struct{}),
			verdicts: make(map[string]string),
			cpuSeen:  make(map[int][2]int64),
			stopped:  make(map[int]struct{}),
			ioSeen:   make(map[int][2]int64),
		}
		if s.CPUCores > 0 {
			w.budget = s.CPUCores
		}
		s.watched[sandboxID] = w
	}
	w.execs[execKey] = struct{}{}
}

func (s *Supervisor) End(sandboxID, execKey string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.watched[sandboxID]
	if !ok {
		return ""
	}
	delete(w.execs, execKey)
	verdict := w.verdicts[execKey]
	delete(w.verdicts, execKey)
	if len(w.execs) == 0 {
		for pid := range w.stopped {
			_ = unix.Kill(pid, unix.SIGCONT)
		}
		clear(w.stopped)
	}
	return verdict
}

func (s *Supervisor) Forget(sandboxID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w, ok := s.watched[sandboxID]; ok {
		for pid := range w.stopped {
			_ = unix.Kill(pid, unix.SIGCONT)
		}
		delete(s.watched, sandboxID)
	}
}

func (s *Supervisor) WouldExceedDisk(root string, extra int64) bool {
	if s.DiskBytes <= 0 {
		return false
	}
	return s.UsageFn(root)+extra > s.DiskBytes
}

func (s *Supervisor) Report() map[string]any {
	return map[string]any{
		"running":               s.started,
		"interval_seconds":      s.Interval.Seconds(),
		"disk_interval_seconds": s.DiskInterval.Seconds(),
	}
}

func (s *Supervisor) run() {
	defer close(s.doneCh)
	ticker := time.NewTicker(s.Interval)
	defer ticker.Stop()
	last := time.Now()
	for {
		select {
		case <-s.stopCh:
			return
		case now := <-ticker.C:
			elapsed := now.Sub(last).Seconds()
			last = now
			s.tick(elapsed, now)
		}
	}
}

func (s *Supervisor) tick(elapsed float64, now time.Time) {
	s.mu.Lock()
	active := make([]*watchedSandbox, 0, len(s.watched))
	for _, w := range s.watched {
		if len(w.execs) > 0 {
			active = append(active, w)
		}
	}
	s.mu.Unlock()
	if len(active) == 0 {
		return
	}
	needProcs := s.MemoryBytes > 0 || s.CPUCores > 0 || s.IOReadBPS > 0 || s.IOWriteBPS > 0
	var byUID map[int][]int
	if needProcs {
		byUID = ProcessesByUID("/proc", s.SkipLayerfs, s.LayerfsExecutables)
	}
	for _, w := range active {
		pids := byUID[w.uid]
		if s.MemoryBytes > 0 && len(pids) > 0 {
			var used int64
			for _, pid := range pids {
				used += ProcessMemory(pid)
			}
			if used > w.peakMemory {
				w.peakMemory = used
			}
			if used > s.MemoryBytes {
				s.killWatched(w, pids, VerdictMemory)
				continue
			}
		}
		throttle := false
		if s.CPUCores > 0 {
			throttle = s.cpuOver(w, pids, elapsed) || throttle
		}
		if s.IOReadBPS > 0 || s.IOWriteBPS > 0 {
			throttle = s.ioOver(w, pids, elapsed) || throttle
		}
		if s.CPUCores > 0 || s.IOReadBPS > 0 || s.IOWriteBPS > 0 {
			s.applyThrottle(w, pids, throttle)
		}
		if s.DiskBytes > 0 && now.Sub(w.diskChecked) >= s.DiskInterval {
			w.diskChecked = now
			used := s.UsageFn(w.root)
			growing := used > w.diskUsed
			w.diskUsed = used
			if used > s.DiskBytes && growing {
				if len(pids) == 0 {
					pids = ProcessesByUID("/proc", s.SkipLayerfs, s.LayerfsExecutables)[w.uid]
				}
				s.killWatched(w, pids, VerdictDisk)
			}
		}
	}
}

func (s *Supervisor) cpuOver(w *watchedSandbox, pids []int, elapsed float64) bool {
	var deltaTicks int64
	next := make(map[int][2]int64, len(pids))
	for _, pid := range pids {
		own, child := ProcessCPUTicks(pid)
		next[pid] = [2]int64{own, child}
		if prev, ok := w.cpuSeen[pid]; ok {
			if own > prev[0] {
				deltaTicks += own - prev[0]
			}
			if child > prev[1] {
				deltaTicks += child - prev[1]
			}
		}
	}
	w.cpuSeen = next
	w.budget += s.CPUCores * elapsed
	if w.budget > s.CPUCores {
		w.budget = s.CPUCores
	}
	w.budget -= float64(deltaTicks) / clockTick
	if w.budget < -s.CPUCores {
		w.budget = -s.CPUCores
	}
	return w.budget < 0
}

func (s *Supervisor) ioOver(w *watchedSandbox, pids []int, elapsed float64) bool {
	var dr, dw int64
	next := make(map[int][2]int64, len(pids))
	for _, pid := range pids {
		r, wr := ProcessIO(pid)
		next[pid] = [2]int64{r, wr}
		if prev, ok := w.ioSeen[pid]; ok {
			if r > prev[0] {
				dr += r - prev[0]
			}
			if wr > prev[1] {
				dw += wr - prev[1]
			}
		}
	}
	w.ioSeen = next
	over := false
	for idx, pair := range [2]struct {
		limit int64
		delta int64
	}{{s.IOReadBPS, dr}, {s.IOWriteBPS, dw}} {
		if pair.limit <= 0 {
			continue
		}
		capB := float64(pair.limit)
		w.ioBudget[idx] += capB * elapsed
		if w.ioBudget[idx] > capB {
			w.ioBudget[idx] = capB
		}
		w.ioBudget[idx] -= float64(pair.delta)
		if w.ioBudget[idx] < -capB {
			w.ioBudget[idx] = -capB
		}
		if w.ioBudget[idx] < 0 {
			over = true
		}
	}
	return over
}

func (s *Supervisor) applyThrottle(w *watchedSandbox, pids []int, stop bool) {
	if stop {
		for _, pid := range pids {
			if _, already := w.stopped[pid]; !already {
				if unix.Kill(pid, unix.SIGSTOP) == nil {
					w.stopped[pid] = struct{}{}
				}
			}
		}
		return
	}
	for pid := range w.stopped {
		_ = unix.Kill(pid, unix.SIGCONT)
	}
	clear(w.stopped)
}

func (s *Supervisor) killWatched(w *watchedSandbox, pids []int, verdict string) {
	s.mu.Lock()
	for execKey := range w.execs {
		w.verdicts[execKey] = verdict
	}
	s.mu.Unlock()
	for _, pid := range pids {
		_ = unix.Kill(pid, unix.SIGKILL)
	}
	if s.KillUID != nil {
		s.KillUID(w.uid)
	}
}
