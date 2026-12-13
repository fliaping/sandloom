package runtime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sys/unix"

	"github.com/fliaping/sandloom/internal/archive"
	"github.com/fliaping/sandloom/internal/blobstore"
	"github.com/fliaping/sandloom/internal/bwrap"
	"github.com/fliaping/sandloom/internal/cgroups"
	"github.com/fliaping/sandloom/internal/config"
	"github.com/fliaping/sandloom/internal/dormant"
	"github.com/fliaping/sandloom/internal/layerfs"
	"github.com/fliaping/sandloom/internal/supervisor"
	"github.com/fliaping/sandloom/internal/templates"
	"github.com/fliaping/sandloom/internal/workspace"
)

var reservedRootNames = map[string]struct{}{
	".trash": {}, ".staging": {}, ".locks": {}, ".lifecycle-locks": {}, ".orphan-workspaces": {},
}

// LocalSandbox represents one live sandbox registered on this worker.
type LocalSandbox struct {
	SandboxID  string
	Generation int64
	UID        int
	Root       string
}

func (s *LocalSandbox) Workspace() string { return filepath.Join(s.Root, "workspace") }

// DormantSandbox represents a suspended sandbox whose directory remains on worker disk.
type DormantSandbox struct {
	SandboxID   string
	Generation  int64
	UID         int
	SuspendedAt float64
	Snapshot    bool
	Templates   []templates.Record
	Evicted     bool
}

// ExecRequest carries one command execution request into the runtime.
type ExecRequest struct {
	ExecID         string
	Generation     int64
	Argv           []string
	Cwd            string
	Env            map[string]string
	TimeoutSeconds *int
	ExecScope      *string
}

// ExecResult is the outcome of one command execution.
type ExecResult struct {
	ExecID     string  `json:"exec_id"`
	Status     string  `json:"status"`
	ExitCode   *int    `json:"exit_code"`
	Stdout     string  `json:"stdout"`
	Stderr     string  `json:"stderr"`
	DurationMS *int64  `json:"duration_ms"`
	Truncated  bool    `json:"truncated"`
	ErrorCode  *string `json:"error_code"`
}

// SandboxRuntime implements isolated UID + cgroup v2/supervisor + Bubblewrap + optional LayerFS execution.
type SandboxRuntime struct {
	Settings   *config.Settings
	Builder    *bwrap.InteractiveBuilder
	Templates  *templates.Manager
	Cgroups    *cgroups.Manager
	Supervisor *supervisor.Supervisor
	Layerfs    *layerfs.Backend
	HelperPool *workspace.UIDHelperPool

	mu                sync.RWMutex
	Sandboxes         map[string]*LocalSandbox
	Dormant           map[string]*DormantSandbox
	Processes         map[[2]string]*exec.Cmd
	execCgroups       map[[2]string]string
	lastActiveAt      map[string]time.Time
	attachedTemplates map[string][]templates.Record
	destroying        map[string]struct{}
	destroyWait       map[string]chan struct{}
	localLocks        *localSandboxLocks
	diskUsageCache    sync.Map // root -> *diskUsageEntry
	ioAccounting      bool
	landlockMode      bool
	landlockABI       int
}

type diskUsageEntry struct {
	mu    sync.Mutex
	bytes int64
	at    int64
}

// New creates and configures a SandboxRuntime from Settings.
func New(settings *config.Settings, store blobstore.ObjectStore) (*SandboxRuntime, error) {
	if len(settings.EgressDeniedAddresses) > 0 || len(settings.EgressAllowedLiterals) > 0 {
		return nil, errors.New("SANDBOX_EGRESS_POLICY_UNSUPPORTED: the built-in execution backend cannot enforce address policies; use an enforcing execution plugin")
	}
	if settings.WorkspaceBackend != "" && settings.WorkspaceBackend != "layerfs" {
		return nil, fmt.Errorf("SANDBOX_WORKSPACE_BACKEND must be empty or 'layerfs', not %q", settings.WorkspaceBackend)
	}

	builder, err := buildInteractiveBuilder(settings, bwrap.IsolationBasic, nil, true, true)
	if err != nil {
		return nil, err
	}

	maxExtract := settings.TemplateMaxExtractBytes
	maxArchive := settings.TemplateMaxArchiveBytes
	cache := templates.NewLocalCache(settings.TemplateCacheRoot(), settings.TemplateCacheMaxBytes, &maxExtract)
	tplMgr := &templates.Manager{
		Cache:           cache,
		ObjectStore:     store,
		MaxArchiveBytes: &maxArchive,
		SnapshotLimits: archive.Limits{
			MaxSourceBytes:  settings.TemplateMaxExtractBytes,
			MaxArchiveBytes: &maxArchive,
			MaxEntries:      settings.TemplateSnapshotMaxEntries,
			MaxDepth:        settings.TemplateSnapshotMaxDepth,
			TimeoutSeconds:  settings.TemplateSnapshotTimeoutSec,
		},
	}

	ioDev := settings.IODevice
	if ioDev == "" {
		ioDev = cgroups.BlockDeviceOf(settings.WorkspaceRoot())
	}
	cg := cgroups.NewManager(cgroups.Limits{
		CPUCores:                 settings.CPUQuota,
		MemoryBytes:              settings.MemoryLimitBytes,
		PIDs:                     settings.PIDsLimit,
		WorkerMemoryReserveBytes: settings.WorkerMemoryReserveBytes,
		IODevice:                 ioDev,
		IOReadBPS:                settings.IOReadBPS,
		IOWriteBPS:               settings.IOWriteBPS,
		IOReadIOPS:               settings.IOReadIOPS,
		IOWriteIOPS:              settings.IOWriteIOPS,
	})
	cg.Detail = "disabled by SANDBOX_CGROUP_MODE=off"

	rt := &SandboxRuntime{
		Settings:          settings,
		Builder:           builder,
		Templates:         tplMgr,
		Cgroups:           cg,
		HelperPool:        workspace.NewUIDHelperPool(settings.SetprivPath),
		Sandboxes:         make(map[string]*LocalSandbox),
		Dormant:           make(map[string]*DormantSandbox),
		Processes:         make(map[[2]string]*exec.Cmd),
		execCgroups:       make(map[[2]string]string),
		lastActiveAt:      make(map[string]time.Time),
		attachedTemplates: make(map[string][]templates.Record),
		destroying:        make(map[string]struct{}),
		destroyWait:       make(map[string]chan struct{}),
		localLocks:        newLocalSandboxLocks(),
	}
	rt.Supervisor = supervisor.New(
		0, 0, settings.DiskLimitBytes,
		time.Duration(settings.SupervisorIntervalSeconds*float64(time.Second)),
		time.Duration(settings.DiskCheckIntervalSeconds*float64(time.Second)),
		rt.killUID,
	)

	if settings.WorkspaceBackend == "layerfs" {
		lfs := layerfs.NewBackend(
			settings.LayerfsBinary,
			settings.LayerfsHomeRoot,
			settings.LayerfsStore,
			settings.LayerfsPostgresURL,
			settings.LayerfsPostgresUser,
			settings.LayerfsPostgresPassword,
			settings.SetprivPath,
			settings.UIDStart,
			settings.UIDEnd,
			rt.HelperPool,
		)
		if err := lfs.Check(); err != nil {
			return nil, err
		}
		rt.Layerfs = lfs
		rt.Supervisor.UsageFn = rt.diskUsage
		rt.Supervisor.SkipLayerfs = true
		rt.Supervisor.LayerfsExecutables = lfs.TrustedExecutables()
	}
	return rt, nil
}

func configuredToolchains(settings *config.Settings) ([]bwrap.Toolchain, error) {
	var jvmRAM int64
	if settings.JVMMaxRAMFromLimit && settings.MemoryLimitBytes > 0 {
		jvmRAM = settings.MemoryLimitBytes
	}
	opts := bwrap.ToolchainOptions{
		IndexURL:           settings.PythonIndexURL,
		Registry:           settings.NPMRegistry,
		Proxy:              settings.GoProxy,
		SumDB:              settings.GoSumDB,
		RegistryURL:        settings.CargoRegistryURL,
		MavenRepositoryURL: settings.MavenRepositoryURL,
		JavaHome:           settings.JavaHome,
		JVMMaxRAMBytes:     jvmRAM,
		LauncherDir:        settings.RustLauncherDir,
	}
	out := make([]bwrap.Toolchain, 0, len(settings.Toolchains))
	for _, name := range settings.Toolchains {
		tc, err := bwrap.BuildToolchain(name, opts)
		if err != nil {
			return nil, err
		}
		out = append(out, tc)
	}
	return out, nil
}

func buildInteractiveBuilder(
	settings *config.Settings,
	level bwrap.IsolationLevel,
	additionalFeatures []string,
	disableNestedUserns bool,
	rlimitMemory bool,
) (*bwrap.InteractiveBuilder, error) {
	tcs, err := configuredToolchains(settings)
	if err != nil {
		return nil, err
	}
	cpuSec := settings.CPUSeconds
	maxProcs := settings.MaxProcesses
	var maxAS *int64
	if rlimitMemory && settings.AddressSpaceLimitBytes > 0 {
		v := settings.AddressSpaceLimitBytes
		maxAS = &v
	}
	prof := bwrap.Profile{
		ProfileID:            settings.ProfileID,
		ProfileHash:          settings.ProfileHash,
		BubblewrapPath:       settings.BubblewrapPath,
		SetprivPath:          settings.SetprivPath,
		PrlimitPath:          settings.PrlimitPath,
		MinimumVersion:       settings.BubblewrapMinVersion,
		IsolationLevel:       level,
		AdditionalFeatures:   additionalFeatures,
		NetworkIsolated:      settings.NetworkMode == "isolated",
		DisableNestedUserns:  disableNestedUserns,
		RootDropUID:          65534,
		TmpfsBytes:           settings.TmpfsBytes,
		CPUSeconds:           &cpuSec,
		MaxProcesses:         &maxProcs,
		MaxOpenFiles:         settings.MaxOpenFiles,
		MaxFileSizeBytes:     settings.MaxFileSizeBytes,
		MaxAddressSpaceBytes: maxAS,
		ReadonlyMounts:       settings.ReadonlyMounts,
	}
	return bwrap.NewInteractiveBuilder(prof, bwrap.InteractiveEnv{
		PythonIndexURL: settings.PythonIndexURL,
		NPMRegistry:    settings.NPMRegistry,
		NoProxy:        settings.NoProxy,
		HTTPProxies:    settings.HTTPProxies,
		Toolchains:     tcs,
	})
}

func (r *SandboxRuntime) RunningSessionsCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.Sandboxes)
}

func (r *SandboxRuntime) RunningExecsCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.Processes)
}

// Probe negotiates cgroups, Bubblewrap isolation level, additive features, and toolchain launches.
func (r *SandboxRuntime) Probe(ctx context.Context) (map[string]any, error) {
	if r.Settings.CgroupMode != "off" {
		if err := r.Cgroups.Setup(); err != nil {
			if r.Settings.CgroupMode == "required" {
				return nil, fmt.Errorf("SANDBOX_CGROUP_UNAVAILABLE: %w", err)
			}
		}
	}
	rlimitMemory := !r.Cgroups.Active
	if !r.Cgroups.Active {
		r.Supervisor.MemoryBytes = r.Settings.MemoryLimitBytes
		r.Supervisor.CPUCores = r.Settings.CPUQuota
		if r.Settings.IOReadBPS > 0 || r.Settings.IOWriteBPS > 0 {
			r.ioAccounting = supervisor.CanReadForeignIO(r.Settings.SetprivPath, r.Settings.UIDStart)
			if r.ioAccounting {
				r.Supervisor.IOReadBPS = r.Settings.IOReadBPS
				r.Supervisor.IOWriteBPS = r.Settings.IOWriteBPS
			}
		}
	}
	r.Supervisor.Start()

	wantLandlock := r.Settings.IsolationLevel == "landlock" || r.Settings.IsolationLevel == "0"

	var runtimeReport map[string]any
	var bwrapProbeErr error
	if !wantLandlock {
		runtimeReport, bwrapProbeErr = r.Builder.Probe()
		if bwrapProbeErr != nil && r.Settings.IsolationLevel != "auto" {
			return nil, bwrapProbeErr
		}
	}

	if err := os.MkdirAll(r.Settings.WorkspaceRoot(), 0o755); err != nil {
		return nil, err
	}
	probeID := ".probe-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	probeRoot := filepath.Join(r.Settings.WorkspaceRoot(), probeID)
	for _, name := range []string{"workspace", "home", "cache", "envs"} {
		if err := os.MkdirAll(filepath.Join(probeRoot, name), 0o700); err != nil {
			return nil, err
		}
	}
	defer func() {
		r.mu.Lock()
		delete(r.Sandboxes, probeID)
		delete(r.lastActiveAt, probeID)
		r.mu.Unlock()
		r.Cgroups.RemoveSandbox(probeID)
		_ = os.RemoveAll(probeRoot)
	}()
	if err := initializeTopLevel(probeRoot, r.Settings.UIDStart, []string{"workspace", "home", "cache", "envs"}); err != nil {
		return nil, err
	}

	probeReq := ExecRequest{
		ExecID:     "probe",
		Generation: 1,
		Argv:       []string{"/bin/sh", "-c", "true"},
		Cwd:        "/workspace",
	}
	probeSandbox := &LocalSandbox{SandboxID: "probe", Generation: 1, UID: r.Settings.UIDStart, Root: probeRoot}

	if wantLandlock {
		abi, llErr := r.probeLandlock(ctx, probeSandbox)
		if llErr != nil {
			return nil, llErr
		}
		return r.finishLandlockProbe(ctx, probeID, probeRoot, abi, nil)
	}

	if bwrapProbeErr != nil {
		// In `auto` mode, if bwrap is unavailable/outdated and no namespace features were required,
		// automatically negotiate kernel Landlock LSM isolation.
		if len(r.Settings.IsolationRequiredFeatures) == 0 {
			if abi, llErr := r.probeLandlock(ctx, probeSandbox); llErr == nil {
				return r.finishLandlockProbe(ctx, probeID, probeRoot, abi, map[string]string{
					"bubblewrap": bwrapProbeErr.Error(),
				})
			}
		}
		return nil, bwrapProbeErr
	}

	candidates := make(map[bwrap.IsolationLevel]*bwrap.InteractiveBuilder)
	levelProbe := func(lvl bwrap.IsolationLevel) (bool, string) {
		var failures []string
		for _, disableNested := range []bool{true, false} {
			cand, err := buildInteractiveBuilder(r.Settings, lvl, nil, disableNested, rlimitMemory)
			if err != nil {
				failures = append(failures, err.Error())
				continue
			}
			ok, detail := r.probeCandidate(ctx, cand, probeSandbox, probeReq)
			if ok {
				if lvl == bwrap.IsolationStrict && !r.Cgroups.Active {
					return false, "resource limits: " + r.Cgroups.Detail
				}
				candidates[lvl] = cand
				return true, "ok"
			}
			failures = append(failures, fmt.Sprintf("disable_nested_userns=%v: %s", disableNested, detail))
		}
		return false, strings.Join(failures, " | ")
	}

	selection, err := bwrap.NegotiateIsolation(r.Settings.IsolationLevel, levelProbe)
	if err != nil {
		// In `auto` mode inside a default unprivileged container (seccomp blocks CLONE_NEWUSER),
		// fall back seamlessly to kernel-enforced Landlock LSM + UID + PR_SET_NO_NEW_PRIVS + rlimits.
		if r.Settings.IsolationLevel == "auto" && len(r.Settings.IsolationRequiredFeatures) == 0 {
			if abi, llErr := r.probeLandlock(ctx, probeSandbox); llErr == nil {
				return r.finishLandlockProbe(ctx, probeID, probeRoot, abi, map[string]string{
					"bubblewrap": err.Error(),
				})
			}
		}
		return nil, err
	}
	r.Builder = candidates[selection.Selected]

	featCandidates := map[string]*bwrap.InteractiveBuilder{"": r.Builder}
	featSel, err := bwrap.NegotiateFeatures(
		selection.Selected.Features(),
		r.Settings.IsolationRequiredFeatures,
		r.Settings.IsolationOptionalFeatures,
		func(features []string) (bool, string) {
			var failures []string
			for _, disableNested := range []bool{true, false} {
				cand, err := buildInteractiveBuilder(r.Settings, selection.Selected, features, disableNested, rlimitMemory)
				if err != nil {
					failures = append(failures, err.Error())
					continue
				}
				ok, detail := r.probeCandidate(ctx, cand, probeSandbox, probeReq)
				if ok {
					featCandidates[strings.Join(features, ",")] = cand
					return true, "ok"
				}
				failures = append(failures, fmt.Sprintf("disable_nested_userns=%v: %s", disableNested, detail))
			}
			return false, strings.Join(failures, " | ")
		},
	)
	if err != nil {
		return nil, err
	}
	r.Builder = featCandidates[strings.Join(featSel.Enabled, ",")]
	actualFeatures := r.Builder.Profile.Features()
	effectiveHash := r.Builder.Profile.EffectiveProfileHash()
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
	hints := bwrap.ToolchainsUnavailableAt(actualFeatures, r.Builder.Environment.Toolchains)
	unavailable := make([]string, 0)
	for _, h := range hints {
		if st := checks[h]["status"]; st == "failed" || st == "timed_out" {
			unavailable = append(unavailable, h)
		}
	}

	out := make(map[string]any)
	for k, v := range runtimeReport {
		out[k] = v
	}
	for k, v := range selection.AsMap() {
		out[k] = v
	}
	profileMode := "level"
	if len(featSel.Enabled) > 0 {
		profileMode = "custom"
	}
	out["features"] = actualFeatures
	out["profile_mode"] = profileMode
	out["feature_policy"] = map[string]any{
		"required":          r.Settings.IsolationRequiredFeatures,
		"optional":          r.Settings.IsolationOptionalFeatures,
		"enabled_additions": featSel.Enabled,
		"skipped_optional":  featSel.Skipped,
	}
	out["toolchains"] = map[string]any{
		"configured":                tcNames,
		"needs_procfs":              bwrap.ToolchainsNeedingProcfs(r.Builder.Environment.Toolchains),
		"unavailable_at_this_level": unavailable,
		"isolation_hints":           hints,
		"checks":                    checks,
		"available":                 available,
	}
	out["profile_hash"] = effectiveHash
	out["private_tmp"] = true
	out["disable_nested_userns"] = r.Builder.Profile.DisableNestedUserns
	out["overlay"] = false
	out["pid_namespace"] = r.Builder.Profile.HasFeature("pid_namespace")
	out["cgroup_namespace"] = r.Builder.Profile.HasFeature("cgroup_namespace")
	out["network_namespace"] = r.Settings.NetworkMode == "isolated"
	out["egress_address_filter"] = false
	out["resource_control"] = r.resourceReport(selection.Selected.Label())
	out["landlock"] = false
	out["extension"] = map[string]any{}
	return out, nil
}

func (r *SandboxRuntime) probeCandidate(ctx context.Context, builder *bwrap.InteractiveBuilder, sb *LocalSandbox, req ExecRequest) (bool, string) {
	argv, err := builder.Build(sb.Root, sb.UID, req.Argv, req.Cwd, req.Env, nil)
	if err != nil {
		return false, err.Error()
	}
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(pctx, argv[0], argv[1:]...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 2000 {
			msg = msg[len(msg)-2000:]
		}
		if msg == "" {
			msg = err.Error()
		}
		return false, msg
	}
	return true, "ok"
}

func (r *SandboxRuntime) resourceReport(level string) map[string]any {
	cg := r.Cgroups.Active
	s := r.Settings
	sup := r.Supervisor
	scheme := "rlimit+supervisor"
	if cg {
		scheme = "cgroup_v2"
	}
	intervalMS := int(s.SupervisorIntervalSeconds * 1000)
	supervisedDesc := fmt.Sprintf("supervised: /proc sampled every %d ms; may overshoot for up to one interval and does not charge processes shorter than it", intervalMS)

	how := func(kernel, supOn bool) any {
		if kernel {
			return "kernel (cgroup v2)"
		}
		if supOn {
			return supervisedDesc
		}
		return nil
	}
	mem := how(cg && s.MemoryLimitBytes > 0, sup.MemoryBytes > 0)
	cpu := how(cg && s.CPUQuota > 0, sup.CPUCores > 0)
	var pids any
	if cg && s.PIDsLimit > 0 {
		pids = "kernel (cgroup v2 pids.max)"
	} else if s.MaxProcesses > 0 {
		pids = "kernel (RLIMIT_NPROC on the sandbox's own UID)"
	}
	var disk any
	if sup.DiskBytes > 0 {
		disk = fmt.Sprintf("supervised: allocated blocks summed every %g s; growth over the quota kills the running executions, File API writes are refused", s.DiskCheckIntervalSeconds)
	}
	var ioDesc any
	switch {
	case cg && r.Cgroups.IOActive:
		ioDesc = fmt.Sprintf("kernel (%s)", r.Cgroups.IODetail)
	case !cg && (sup.IOReadBPS > 0 || sup.IOWriteBPS > 0):
		ioDesc = "supervised: storage read/write bytes (/proc/<pid>/io) duty-cycled to the bps limits; page-cache writes are charged when written back"
	case !cg:
		ioDesc = "none: per-process I/O counters of sandbox UIDs are unreadable (the worker needs CAP_SYS_PTRACE); lowest I/O priority (ionice) only"
	default:
		ioDesc = "none: " + r.Cgroups.IODetail
	}
	var supReport any
	if !cg || sup.DiskBytes > 0 {
		supReport = sup.Report()
	}
	cgReport := r.Cgroups.Report()
	cgReport["mode"] = s.CgroupMode

	return map[string]any{
		"process_limits": map[string]any{
			"cpu_seconds_per_process": s.CPUSeconds,
			"processes_per_real_uid":  s.MaxProcesses,
			"open_files_per_process":  s.MaxOpenFiles,
			"bytes_per_file":          s.MaxFileSizeBytes,
		},
		"scheme":                       scheme,
		"isolation_level":              level,
		"cgroup":                       cgReport,
		"supervisor":                   supReport,
		"sandbox_cpu_quota":            cpu != nil,
		"sandbox_memory_quota":         mem != nil,
		"sandbox_pid_quota":            pids != nil,
		"sandbox_disk_quota":           disk != nil,
		"sandbox_io_limit":             (cg && r.Cgroups.IOActive) || (!cg && (sup.IOReadBPS > 0 || sup.IOWriteBPS > 0)),
		"execution_cgroup_supervision": cg,
		"enforcement": map[string]any{
			"cpu": cpu, "memory": mem, "pids": pids, "disk": disk, "io": ioDesc,
		},
		"limits": map[string]any{
			"cpu_cores_per_sandbox":              nullIfZeroFloat(s.CPUQuota),
			"memory_bytes_per_sandbox":           nullIfZeroInt64(s.MemoryLimitBytes),
			"swap_bytes_per_sandbox":             condZero(cg && s.MemoryLimitBytes > 0),
			"pids_per_sandbox":                   pickPIDs(cg, s.PIDsLimit, s.MaxProcesses),
			"disk_bytes_per_sandbox":             nullIfZeroInt64(s.DiskLimitBytes),
			"io_max":                             condString(cg, r.Cgroups.Limits.IOLine()),
			"address_space_bytes_per_process":    condInt64(!cg && s.AddressSpaceLimitBytes > 0, s.AddressSpaceLimitBytes),
			"wall_clock_seconds_per_exec_default": s.DefaultTimeoutSeconds,
			"worker_memory_reserve_bytes":        condInt64(cg && s.WorkerMemoryReserveBytes > 0, s.WorkerMemoryReserveBytes),
		},
	}
}

func nullIfZeroFloat(v float64) any {
	if v == 0 {
		return nil
	}
	return v
}
func nullIfZeroInt64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
func condZero(b bool) any {
	if b {
		return 0
	}
	return nil
}
func pickPIDs(cg bool, p1, p2 int) int {
	if cg {
		return p1
	}
	return p2
}
func condString(b bool, s string) any {
	if !b || s == "" {
		return nil
	}
	return s
}
func condInt64(b bool, v int64) any {
	if !b {
		return nil
	}
	return v
}

// ── Sandbox Lifecycle ──

func sandboxRoot(workspaceRoot, sandboxID string) (string, error) {
	if sandboxID == "" || sandboxID == "." || sandboxID == ".." || strings.ContainsAny(sandboxID, "/\\\x00") {
		return "", errors.New("invalid sandbox_id")
	}
	if _, reserved := reservedRootNames[sandboxID]; reserved || strings.HasPrefix(sandboxID, ".") {
		return "", errors.New("reserved sandbox_id")
	}
	return filepath.Join(workspaceRoot, sandboxID), nil
}

func (r *SandboxRuntime) checkNotDestroying(sandboxID string) error {
	r.mu.RLock()
	_, busy := r.destroying[sandboxID]
	r.mu.RUnlock()
	if busy {
		return errors.New("SANDBOX_RELEASING")
	}
	return nil
}

func (r *SandboxRuntime) checkNotDormant(sb *LocalSandbox) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, ok := r.Dormant[sb.SandboxID]; ok {
		return errors.New("SANDBOX_SUSPENDED")
	}
	if cur, ok := r.Sandboxes[sb.SandboxID]; ok && cur.Generation != sb.Generation {
		return errors.New("STALE_SANDBOX_GENERATION")
	}
	return nil
}

func (r *SandboxRuntime) Touch(sandboxID string) {
	now := time.Now()
	r.mu.RLock()
	prev, ok := r.lastActiveAt[sandboxID]
	r.mu.RUnlock()
	if ok && now.Sub(prev) < 250*time.Millisecond {
		return
	}
	r.mu.Lock()
	r.lastActiveAt[sandboxID] = now
	r.mu.Unlock()
}

func (r *SandboxRuntime) Get(sandboxID string, generation int64) (*LocalSandbox, error) {
	r.mu.RLock()
	sb := r.Sandboxes[sandboxID]
	r.mu.RUnlock()
	if sb == nil || sb.Generation != generation {
		return nil, errors.New("STALE_SANDBOX_GENERATION")
	}
	return sb, nil
}

func (r *SandboxRuntime) acquireLifecycleLock(sandboxID string, wait bool) (*os.File, error) {
	lockRoot := filepath.Join(r.Settings.TemplateCacheRoot(), ".lifecycle-locks")
	if err := os.MkdirAll(lockRoot, 0o700); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(sandboxID))
	f, err := os.OpenFile(filepath.Join(lockRoot, hex.EncodeToString(sum[:])+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := unix.LOCK_EX
	if !wait {
		how |= unix.LOCK_NB
	}
	if err := unix.Flock(int(f.Fd()), how); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, errors.New("SANDBOX_TEMPLATE_OPERATION_LOCKED")
		}
		return nil, err
	}
	return f, nil
}

func releaseLock(f *os.File) {
	if f != nil {
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
	}
}

func (r *SandboxRuntime) acquireExecLock(sb *LocalSandbox, execScope *string) (func(), error) {
	if err := r.checkNotDestroying(sb.SandboxID); err != nil {
		return nil, err
	}
	// Local-storage fast-path: single worker owns this directory, so in-memory
	// non-blocking locks give exact same mutual exclusion in ~30ns instead of
	// 10 filesystem flock syscalls.
	if r.Settings.SharedRoot == "" {
		entry := r.localLocks.get(sb.SandboxID)
		scoped := execScope != nil && *execScope != ""
		if scoped {
			if !entry.global.TryRLock() {
				return nil, errors.New("SANDBOX_EXEC_SCOPE_LOCKED")
			}
			sm := entry.scopeMutex(*execScope)
			if !sm.TryLock() {
				entry.global.RUnlock()
				return nil, errors.New("SANDBOX_EXEC_SCOPE_LOCKED")
			}
			return func() {
				sm.Unlock()
				entry.global.RUnlock()
			}, nil
		}
		if !entry.global.TryLock() {
			return nil, errors.New("SANDBOX_SHARED_WORKSPACE_LOCKED")
		}
		return func() { entry.global.Unlock() }, nil
	}

	lockRoot := filepath.Join(sb.Root, ".exec-locks")
	if err := os.MkdirAll(lockRoot, 0o700); err != nil {
		return nil, err
	}
	gf, err := os.OpenFile(filepath.Join(lockRoot, "global.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	mode := unix.LOCK_EX
	if execScope != nil && *execScope != "" {
		mode = unix.LOCK_SH
	}
	if err := unix.Flock(int(gf.Fd()), mode|unix.LOCK_NB); err != nil {
		_ = gf.Close()
		if execScope != nil && *execScope != "" {
			return nil, errors.New("SANDBOX_EXEC_SCOPE_LOCKED")
		}
		return nil, errors.New("SANDBOX_SHARED_WORKSPACE_LOCKED")
	}
	var sf *os.File
	if execScope != nil && *execScope != "" {
		sf, err = os.OpenFile(filepath.Join(lockRoot, "scope-"+*execScope+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			releaseLock(gf)
			return nil, err
		}
		if err := unix.Flock(int(sf.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			_ = sf.Close()
			releaseLock(gf)
			return nil, errors.New("SANDBOX_EXEC_SCOPE_LOCKED")
		}
	}
	return func() {
		releaseLock(sf)
		releaseLock(gf)
	}, nil
}

func (r *SandboxRuntime) acquirePathLock(sb *LocalSandbox, rawPath string, shared bool) (func(), error) {
	if err := r.checkNotDestroying(sb.SandboxID); err != nil {
		return nil, err
	}
	parts, err := workspace.Parts(rawPath)
	if err != nil {
		return nil, err
	}
	canonical := "/workspace/" + strings.Join(parts, "/")
	if r.Settings.SharedRoot == "" {
		entry := r.localLocks.get(sb.SandboxID)
		if !entry.global.TryRLock() {
			return nil, errors.New("SANDBOX_FILE_PATH_LOCKED")
		}
		pm := entry.pathRWMutex(canonical)
		if shared {
			if !pm.TryRLock() {
				entry.global.RUnlock()
				return nil, errors.New("SANDBOX_FILE_PATH_LOCKED")
			}
			if err := r.checkNotDormant(sb); err != nil {
				pm.RUnlock()
				entry.global.RUnlock()
				return nil, err
			}
			return func() {
				pm.RUnlock()
				entry.global.RUnlock()
			}, nil
		}
		if !pm.TryLock() {
			entry.global.RUnlock()
			return nil, errors.New("SANDBOX_FILE_PATH_LOCKED")
		}
		if err := r.checkNotDormant(sb); err != nil {
			pm.Unlock()
			entry.global.RUnlock()
			return nil, err
		}
		return func() {
			pm.Unlock()
			entry.global.RUnlock()
		}, nil
	}

	execLockRoot := filepath.Join(sb.Root, ".exec-locks")
	fileLockRoot := filepath.Join(sb.Root, ".file-locks")
	_ = os.MkdirAll(execLockRoot, 0o700)
	_ = os.MkdirAll(fileLockRoot, 0o700)
	gf, err := os.OpenFile(filepath.Join(execLockRoot, "global.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(gf.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		_ = gf.Close()
		return nil, errors.New("SANDBOX_FILE_PATH_LOCKED")
	}
	sum := sha256.Sum256([]byte(canonical))
	pf, err := os.OpenFile(filepath.Join(fileLockRoot, "path-"+hex.EncodeToString(sum[:])+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		releaseLock(gf)
		return nil, err
	}
	how := unix.LOCK_EX
	if shared {
		how = unix.LOCK_SH
	}
	if err := unix.Flock(int(pf.Fd()), how|unix.LOCK_NB); err != nil {
		_ = pf.Close()
		releaseLock(gf)
		return nil, errors.New("SANDBOX_FILE_PATH_LOCKED")
	}
	if err := r.checkNotDormant(sb); err != nil {
		releaseLock(pf)
		releaseLock(gf)
		return nil, err
	}
	return func() {
		releaseLock(pf)
		releaseLock(gf)
	}, nil
}

func (r *SandboxRuntime) Create(sandboxID string, generation int64, uid int) (*LocalSandbox, error) {
	if err := r.checkNotDestroying(sandboxID); err != nil {
		return nil, err
	}
	lf, err := r.acquireLifecycleLock(sandboxID, false)
	if err != nil {
		return nil, err
	}
	defer releaseLock(lf)
	return r.createLocked(sandboxID, generation, uid)
}

func (r *SandboxRuntime) createLocked(sandboxID string, generation int64, uid int) (*LocalSandbox, error) {
	if err := r.checkNotDestroying(sandboxID); err != nil {
		return nil, err
	}
	r.mu.Lock()
	existing := r.Sandboxes[sandboxID]
	r.mu.Unlock()
	if existing != nil && existing.Generation == generation && existing.UID == uid {
		r.Touch(sandboxID)
		return existing, nil
	}
	root, err := sandboxRoot(r.Settings.WorkspaceRoot(), sandboxID)
	if err != nil {
		return nil, err
	}
	_, statErr := os.Lstat(root)
	rootExisted := statErr == nil
	if !rootExisted && !r.DiskAvailable() {
		return nil, errors.New("SANDBOX_WORKER_DISK_PRESSURE")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	if st, err := os.Lstat(root); err == nil && st.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("the sandbox root may not be a symlink")
	}
	names := []string{"workspace", "home", "cache", "envs", "logs"}
	if rootExisted {
		skipWS := r.Layerfs != nil && layerfs.IsMounted(filepath.Join(root, "workspace"))
		if err := validateTopLevel(root, uid, names, skipWS); err != nil {
			return nil, err
		}
	} else {
		for _, n := range names {
			if err := os.MkdirAll(filepath.Join(root, n), 0o700); err != nil {
				return nil, err
			}
		}
		if err := initializeTopLevel(root, uid, names); err != nil {
			return nil, err
		}
	}
	sb := &LocalSandbox{SandboxID: sandboxID, Generation: generation, UID: uid, Root: root}
	if r.Layerfs != nil {
		if err := r.Layerfs.Mount(sandboxID, uid, sb.Workspace()); err != nil {
			return nil, err
		}
	}
	r.mu.Lock()
	r.Sandboxes[sandboxID] = sb
	r.lastActiveAt[sandboxID] = time.Now()
	r.mu.Unlock()
	return sb, nil
}

func initializeTopLevel(root string, uid int, names []string) error {
	paths := append([]string{root}, make([]string, len(names))...)
	for i, n := range names {
		paths[i+1] = filepath.Join(root, n)
	}
	for _, p := range paths {
		st, err := os.Lstat(p)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return fmt.Errorf("illegal sandbox top-level directory: %s", p)
		}
		if os.Geteuid() == 0 {
			if err := os.Lchown(p, uid, uid); err != nil {
				return err
			}
		}
		if err := os.Chmod(p, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func validateTopLevel(root string, uid int, names []string, skipWorkspace bool) error {
	paths := append([]string{root}, make([]string, len(names))...)
	for i, n := range names {
		paths[i+1] = filepath.Join(root, n)
	}
	for _, p := range paths {
		if skipWorkspace && p == filepath.Join(root, "workspace") {
			continue
		}
		st, err := os.Lstat(p)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return fmt.Errorf("sandbox top-level directory is illegal or missing: %s", p)
		}
		if sysSt, ok := st.Sys().(*syscall.Stat_t); ok && int(sysSt.Uid) != uid {
			return fmt.Errorf("sandbox top-level directory has a mismatched UID: %s", p)
		}
		_ = os.Chmod(p, 0o700)
	}
	return nil
}

// ── Execution ──

func (r *SandboxRuntime) Execute(ctx context.Context, sb *LocalSandbox, req ExecRequest) (ExecResult, error) {
	if _, err := r.Get(sb.SandboxID, sb.Generation); err != nil {
		return ExecResult{}, err
	}
	unlock, err := r.acquireExecLock(sb, req.ExecScope)
	if err != nil {
		return ExecResult{}, err
	}
	defer unlock()

	res, err := r.executeLocked(ctx, sb, req)
	if err != nil {
		return ExecResult{}, err
	}
	if r.Layerfs != nil && !r.hasProcesses(sb.SandboxID) {
		if err := r.layerfsCommit(sb); err != nil {
			return ExecResult{}, err
		}
	}
	return res, nil
}

func (r *SandboxRuntime) executeLocked(ctx context.Context, sb *LocalSandbox, req ExecRequest) (ExecResult, error) {
	r.Touch(sb.SandboxID)
	tplMounts, err := r.resolveTemplates(ctx, sb)
	if err != nil {
		return ExecResult{}, err
	}
	if err := r.checkNotDestroying(sb.SandboxID); err != nil {
		return ExecResult{}, err
	}
	if _, err := r.Get(sb.SandboxID, sb.Generation); err != nil {
		return ExecResult{}, err
	}

	cwd := req.Cwd
	if cwd == "" {
		cwd = "/workspace"
	}

	var leaf string
	var sysAttr *syscall.SysProcAttr
	closeCgFD := func() {}
	directUID := false
	if r.Cgroups.Active {
		leaf, err = r.Cgroups.CreateExecution(sb.SandboxID, req.ExecID)
		if err != nil {
			return ExecResult{}, err
		}
		var directCg bool
		sysAttr, closeCgFD, directCg, directUID = openExecSysProcAttr(leaf, sb.UID, true)
		if !directCg {
			// Fall back to /bin/sh placement wrapper (must run as root before setpriv).
			directUID = false
			sysAttr = &syscall.SysProcAttr{Setsid: true}
		}
	} else {
		sysAttr, closeCgFD, _, directUID = openExecSysProcAttr("", sb.UID, true)
	}

	var command []string
	if r.landlockMode {
		command, err = r.buildLandlockCommand(sb, req.Argv, cwd, req.Env, tplMounts)
	} else if directUID {
		command, err = r.Builder.BuildDirect(sb.Root, sb.UID, req.Argv, cwd, req.Env, tplMounts)
	} else {
		command, err = r.Builder.Build(sb.Root, sb.UID, req.Argv, cwd, req.Env, tplMounts)
	}
	if err != nil {
		closeCgFD()
		if leaf != "" {
			r.Cgroups.RemoveExecution(leaf)
		}
		return ExecResult{}, err
	}
	if leaf != "" && !sysAttr.UseCgroupFD {
		command = append(cgroups.PlacementPrefix(leaf), command...)
	} else if !r.Cgroups.Active {
		if ionice, err := exec.LookPath("ionice"); err == nil {
			command = append([]string{ionice, "-c", "2", "-n", "7", "--"}, command...)
		}
	}

	r.Supervisor.Begin(sb.SandboxID, sb.UID, sb.Root, req.ExecID)
	started := time.Now()

	cmd := exec.Command(command[0], command[1:]...)
	cmd.SysProcAttr = sysAttr
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		closeCgFD()
		r.Supervisor.End(sb.SandboxID, req.ExecID)
		if leaf != "" {
			r.Cgroups.RemoveExecution(leaf)
		}
		return ExecResult{}, err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		closeCgFD()
		r.Supervisor.End(sb.SandboxID, req.ExecID)
		if leaf != "" {
			r.Cgroups.RemoveExecution(leaf)
		}
		return ExecResult{}, err
	}
	err = cmd.Start()
	closeCgFD()
	if err != nil {
		r.Supervisor.End(sb.SandboxID, req.ExecID)
		if leaf != "" {
			r.Cgroups.RemoveExecution(leaf)
		}
		return ExecResult{}, err
	}

	key := [2]string{sb.SandboxID, req.ExecID}
	r.mu.Lock()
	r.Processes[key] = cmd
	if leaf != "" {
		r.execCgroups[key] = leaf
	}
	r.mu.Unlock()

	timeoutSec := r.Settings.DefaultTimeoutSeconds
	if req.TimeoutSeconds != nil && *req.TimeoutSeconds > 0 {
		timeoutSec = *req.TimeoutSeconds
	}

	type streamOut struct {
		data      []byte
		truncated bool
	}
	outCh := make(chan streamOut, 1)
	errCh := make(chan streamOut, 1)
	go func() {
		d, t := readLimited(stdoutPipe, r.Settings.MaxOutputBytes)
		outCh <- streamOut{d, t}
	}()
	go func() {
		d, t := readLimited(stderrPipe, r.Settings.MaxOutputBytes)
		errCh <- streamOut{d, t}
	}()

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	status := "SUCCEEDED"
	var waitErr error
	timer := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer timer.Stop()

	select {
	case waitErr = <-waitCh:
	case <-timer.C:
		status = "TIMED_OUT"
		r.terminate(cmd)
		select {
		case waitErr = <-waitCh:
		case <-time.After(time.Duration(r.Settings.TerminateGraceSeconds * float64(time.Second))):
		}
	case <-ctx.Done():
		status = "CANCELLED"
		r.terminate(cmd)
		select {
		case waitErr = <-waitCh:
		case <-time.After(time.Second):
		}
	}

	var outRes, errRes streamOut
	select {
	case outRes = <-outCh:
	case <-time.After(200 * time.Millisecond):
	}
	select {
	case errRes = <-errCh:
	case <-time.After(200 * time.Millisecond):
	}

	r.mu.Lock()
	delete(r.Processes, key)
	delete(r.execCgroups, key)
	r.mu.Unlock()

	verdict := r.Supervisor.End(sb.SandboxID, req.ExecID)
	var stats map[string]int64
	if leaf != "" {
		stats = r.Cgroups.ExecutionStats(leaf)
		r.Cgroups.RemoveExecution(leaf)
	} else if !r.hasProcesses(sb.SandboxID) {
		r.killUID(sb.UID)
	}

	var exitCode *int
	if cmd.ProcessState != nil {
		code := cmd.ProcessState.ExitCode()
		exitCode = &code
	} else if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) {
			code := ee.ExitCode()
			exitCode = &code
		}
	}

	var errorCode *string
	setErrCode := func(c string) { errorCode = &c }
	switch {
	case verdict == supervisor.VerdictDisk:
		status = "FAILED"
		setErrCode(supervisor.VerdictDisk)
	case verdict != "" || stats["memory.oom_kill"] > 0 || stats["memory.oom_group_kill"] > 0:
		status = "OOM_KILLED"
		setErrCode("SANDBOX_MEMORY_LIMIT_EXCEEDED")
	case stats["pids.max"] > 0:
		setErrCode("SANDBOX_PIDS_LIMIT_REACHED")
	}
	if status == "SUCCEEDED" && exitCode != nil && *exitCode != 0 {
		status = "FAILED"
	}
	r.Touch(sb.SandboxID)
	dur := time.Since(started).Milliseconds()
	return ExecResult{
		ExecID:     req.ExecID,
		Status:     status,
		ExitCode:   exitCode,
		Stdout:     string(outRes.data),
		Stderr:     string(errRes.data),
		DurationMS: &dur,
		Truncated:  outRes.truncated || errRes.truncated,
		ErrorCode:  errorCode,
	}, nil
}

func readLimited(r io.Reader, limit int64) ([]byte, bool) {
	data, _ := io.ReadAll(io.LimitReader(r, limit+1))
	truncated := int64(len(data)) > limit
	if truncated {
		data = data[:limit]
		_, _ = io.Copy(io.Discard, r)
	}
	return data, truncated
}

func (r *SandboxRuntime) terminate(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	_ = unix.Kill(-pid, unix.SIGTERM)
	grace := time.Duration(r.Settings.TerminateGraceSeconds * float64(time.Second))
	if grace < 100*time.Millisecond {
		grace = 100 * time.Millisecond
	}
	time.Sleep(grace)
	_ = unix.Kill(-pid, unix.SIGKILL)
}

func (r *SandboxRuntime) Cancel(sandboxID, execID string) bool {
	key := [2]string{sandboxID, execID}
	r.mu.Lock()
	cmd := r.Processes[key]
	leaf := r.execCgroups[key]
	r.mu.Unlock()
	if cmd == nil {
		return false
	}
	r.terminate(cmd)
	if leaf != "" {
		r.Cgroups.RemoveExecution(leaf)
	}
	return true
}

func (r *SandboxRuntime) hasProcesses(sandboxID string) bool {
	r.mu.Lock()
	for k := range r.Processes {
		if k[0] == sandboxID {
			r.mu.Unlock()
			return true
		}
	}
	r.mu.Unlock()
	return r.Cgroups.SandboxProcesses(sandboxID) > 0
}

func (r *SandboxRuntime) killUID(uid int) {
	if os.Geteuid() != 0 || uid == 0 {
		return
	}
	if r.Layerfs != nil {
		for range 3 {
			targets := supervisor.ProcessesByUID("/proc", true, r.Supervisor.LayerfsExecutables)[uid]
			if len(targets) == 0 {
				return
			}
			for _, pid := range targets {
				_ = unix.Kill(pid, unix.SIGSTOP)
			}
			for _, pid := range targets {
				_ = unix.Kill(pid, unix.SIGKILL)
			}
		}
		return
	}
	uidStr := strconv.Itoa(uid)
	for range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = exec.CommandContext(ctx, r.Settings.SetprivPath, "--reuid", uidStr, "--regid", uidStr, "--clear-groups", "--", "/bin/kill", "-KILL", "-1").Run()
		cancel()
	}
}

// ── Destroy / Release ──

func (r *SandboxRuntime) Destroy(sandboxID string, deleteFiles bool) error {
	r.mu.Lock()
	if ch, exists := r.destroyWait[sandboxID]; exists {
		r.mu.Unlock()
		<-ch
		return nil
	}
	ch := make(chan struct{})
	r.destroying[sandboxID] = struct{}{}
	r.destroyWait[sandboxID] = ch
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		delete(r.destroying, sandboxID)
		delete(r.destroyWait, sandboxID)
		r.mu.Unlock()
		close(ch)
	}()

	r.mu.Lock()
	var cmds []*exec.Cmd
	for k, c := range r.Processes {
		if k[0] == sandboxID {
			cmds = append(cmds, c)
		}
	}
	sb := r.Sandboxes[sandboxID]
	r.mu.Unlock()
	for _, c := range cmds {
		r.terminate(c)
	}
	r.Cgroups.RemoveSandbox(sandboxID)
	r.Supervisor.Forget(sandboxID)
	if sb != nil && !r.Cgroups.Active {
		r.killUID(sb.UID)
	}

	lf, err := r.acquireLifecycleLock(sandboxID, true)
	if err != nil {
		return err
	}
	defer releaseLock(lf)

	if r.Settings.SharedRoot == "" {
		entry := r.localLocks.get(sandboxID)
		entry.global.Lock()
		defer func() {
			entry.global.Unlock()
			r.localLocks.delete(sandboxID)
		}()
	} else {
		root, err := sandboxRoot(r.Settings.WorkspaceRoot(), sandboxID)
		if err == nil {
			if _, stErr := os.Stat(root); stErr == nil {
				lockRoot := filepath.Join(root, ".exec-locks")
				_ = os.MkdirAll(lockRoot, 0o700)
				if gf, gerr := os.OpenFile(filepath.Join(lockRoot, "global.lock"), os.O_CREATE|os.O_RDWR, 0o600); gerr == nil {
					_ = unix.Flock(int(gf.Fd()), unix.LOCK_EX)
					defer releaseLock(gf)
				}
			}
		}
	}
	r.removeSandboxLocked(sandboxID, deleteFiles)
	return nil
}

func (r *SandboxRuntime) removeSandboxLocked(sandboxID string, deleteFiles bool) {
	r.mu.Lock()
	sb := r.Sandboxes[sandboxID]
	delete(r.Sandboxes, sandboxID)
	delete(r.lastActiveAt, sandboxID)
	dorm := r.Dormant[sandboxID]
	delete(r.Dormant, sandboxID)
	delete(r.attachedTemplates, sandboxID)
	r.mu.Unlock()

	if !deleteFiles {
		return
	}
	root := ""
	if sb != nil {
		root = sb.Root
	} else {
		root, _ = sandboxRoot(r.Settings.WorkspaceRoot(), sandboxID)
	}
	if r.Layerfs != nil {
		r.layerfsRelease(sandboxID, root, sb, dorm)
	}
	if sb != nil {
		r.HelperPool.Evict(sb.UID)
	} else if dorm != nil {
		r.HelperPool.Evict(dorm.UID)
	}
	if root != "" {
		if _, err := os.Stat(root); err == nil {
			r.moveToTrash(sandboxID, root)
		}
	}
}

func (r *SandboxRuntime) layerfsDetachLocal(root string) {
	if r.Layerfs == nil {
		return
	}
	ws := filepath.Join(root, "workspace")
	if !layerfs.IsMounted(ws) {
		return
	}
	st, err := os.Stat(root)
	if err != nil {
		return
	}
	if sysSt, ok := st.Sys().(*syscall.Stat_t); ok && sysSt.Uid > 0 {
		r.Layerfs.UnmountTarget(int(sysSt.Uid), ws, true)
	}
}

func (r *SandboxRuntime) layerfsRelease(sandboxID, root string, sb *LocalSandbox, dorm *DormantSandbox) {
	uid := 0
	if sb != nil {
		uid = sb.UID
	} else if dorm != nil {
		uid = dorm.UID
	} else if root != "" {
		if st, err := os.Stat(root); err == nil {
			if sysSt, ok := st.Sys().(*syscall.Stat_t); ok {
				uid = int(sysSt.Uid)
			}
		}
	}
	if uid == 0 {
		return
	}
	if root != "" {
		ws := filepath.Join(root, "workspace")
		if _, err := os.Stat(root); err == nil && layerfs.IsMounted(ws) {
			r.Layerfs.Unmount(uid)
			r.Layerfs.UnmountTarget(uid, ws, true)
		}
	}
	_ = r.Layerfs.DeleteProject(sandboxID, uid)
}

func (r *SandboxRuntime) DeleteSharedLayerfsProject(sandboxID string, uid int) {
	if r.Layerfs == nil || !r.Layerfs.Shared() || uid == 0 {
		return
	}
	_ = r.Layerfs.DeleteProject(sandboxID, uid)
}

// ── Suspend & Resume ──

func (r *SandboxRuntime) Suspend(ctx context.Context, sandboxID string, generation int64, snapshot bool) (map[string]any, error) {
	if err := r.checkNotDestroying(sandboxID); err != nil {
		return nil, err
	}
	lf, err := r.acquireLifecycleLock(sandboxID, false)
	if err != nil {
		return nil, err
	}
	defer releaseLock(lf)
	if err := r.checkNotDestroying(sandboxID); err != nil {
		return nil, err
	}

	r.mu.Lock()
	sb := r.Sandboxes[sandboxID]
	dorm := r.Dormant[sandboxID]
	r.mu.Unlock()
	if sb == nil {
		if dorm != nil && dorm.Generation == generation {
			return map[string]any{"status": "SUSPENDED", "snapshot": dorm.Snapshot}, nil
		}
		return nil, errors.New("STALE_SANDBOX_GENERATION")
	}
	if sb.Generation != generation {
		return nil, errors.New("STALE_SANDBOX_GENERATION")
	}
	if r.hasProcesses(sandboxID) {
		return nil, errors.New("SANDBOX_SUSPEND_BUSY")
	}

	unlock, err := r.acquireExecLock(sb, nil)
	if err != nil {
		if err.Error() == "SANDBOX_SHARED_WORKSPACE_LOCKED" || err.Error() == "SANDBOX_EXEC_SCOPE_LOCKED" {
			return nil, errors.New("SANDBOX_SUSPEND_BUSY")
		}
		return nil, err
	}
	defer unlock()

	if r.hasProcesses(sandboxID) {
		return nil, errors.New("SANDBOX_SUSPEND_BUSY")
	}
	if snapshot && r.Templates.ObjectStore == nil {
		return nil, errors.New("SANDBOX_SNAPSHOT_UNAVAILABLE")
	}
	if r.Layerfs != nil {
		if err := r.Layerfs.Commit(sb.UID, "sandloom suspend"); err != nil {
			return nil, err
		}
	}
	if snapshot {
		parts := dormant.SnapshotParts
		if r.Layerfs != nil {
			parts = []string{"home", "envs"}
		}
		if _, err := dormant.WriteSnapshot(
			ctx, r.Templates.ObjectStore, sandboxID, generation, sb.Root,
			r.stagingRoot(), r.Templates.SnapshotLimits, parts,
		); err != nil {
			return nil, err
		}
	}
	if r.Layerfs != nil {
		r.Layerfs.Unmount(sb.UID)
		r.Layerfs.UnmountTarget(sb.UID, sb.Workspace(), true)
	}
	r.HelperPool.Evict(sb.UID)

	r.mu.Lock()
	delete(r.Sandboxes, sandboxID)
	delete(r.lastActiveAt, sandboxID)
	attached := r.attachedTemplates[sandboxID]
	delete(r.attachedTemplates, sandboxID)
	r.Dormant[sandboxID] = &DormantSandbox{
		SandboxID:   sandboxID,
		Generation:  generation,
		UID:         sb.UID,
		SuspendedAt: float64(time.Now().UnixNano()) / 1e9,
		Snapshot:    snapshot,
		Templates:   attached,
	}
	r.mu.Unlock()
	r.Cgroups.RemoveSandbox(sandboxID)
	r.Supervisor.Forget(sandboxID)
	return map[string]any{"status": "SUSPENDED", "snapshot": snapshot}, nil
}

func (r *SandboxRuntime) Resume(ctx context.Context, sandboxID string, generation int64, uid int, restore string) (*LocalSandbox, string, error) {
	if restore != "reuse" && restore != "snapshot" && restore != "layerfs" {
		return nil, "", &workspace.ClientError{Msg: "restore must be 'reuse', 'snapshot' or 'layerfs'"}
	}
	if err := r.checkNotDestroying(sandboxID); err != nil {
		return nil, "", err
	}
	lf, err := r.acquireLifecycleLock(sandboxID, false)
	if err != nil {
		return nil, "", err
	}
	defer releaseLock(lf)
	if err := r.checkNotDestroying(sandboxID); err != nil {
		return nil, "", err
	}

	r.mu.Lock()
	existing := r.Sandboxes[sandboxID]
	r.mu.Unlock()
	if existing != nil && existing.Generation == generation && existing.UID == uid {
		r.Touch(sandboxID)
		return existing, "active", nil
	}
	root, err := sandboxRoot(r.Settings.WorkspaceRoot(), sandboxID)
	if err != nil {
		return nil, "", err
	}
	_, statErr := os.Stat(root)
	rootExists := statErr == nil
	source := "reused"
	if r.Layerfs != nil && (restore == "snapshot" || restore == "layerfs" || !rootExists) {
		if err := r.restoreLayerfsLocked(ctx, sandboxID, uid, root, restore); err != nil {
			return nil, "", err
		}
		source = "restored"
	} else if restore == "snapshot" || !rootExists {
		if err := r.restoreLocked(ctx, sandboxID, uid, root); err != nil {
			return nil, "", err
		}
		source = "restored"
	}
	r.mu.Lock()
	dorm := r.Dormant[sandboxID]
	delete(r.Dormant, sandboxID)
	delete(r.Sandboxes, sandboxID)
	r.mu.Unlock()

	sb, err := r.createLocked(sandboxID, generation, uid)
	if err != nil {
		return nil, "", err
	}
	if dorm != nil && len(dorm.Templates) > 0 {
		r.mu.Lock()
		r.attachedTemplates[sandboxID] = dorm.Templates
		r.mu.Unlock()
	}
	return sb, source, nil
}

func (r *SandboxRuntime) restoreLocked(ctx context.Context, sandboxID string, uid int, root string) error {
	if r.Templates.ObjectStore == nil {
		return errors.New("SANDBOX_WORKSPACE_LOST")
	}
	if !r.DiskAvailable() {
		return errors.New("SANDBOX_WORKER_DISK_PRESSURE")
	}
	staging := filepath.Join(r.stagingRoot(), "restore-"+strings.ReplaceAll(uuid.NewString(), "-", ""))
	defer os.RemoveAll(staging)
	maxExt := r.Settings.TemplateMaxExtractBytes
	manifest, err := dormant.RestoreSnapshot(ctx, r.Templates.ObjectStore, sandboxID, staging, uid, &maxExt)
	if err != nil {
		return err
	}
	if manifest == nil {
		return errors.New("SANDBOX_WORKSPACE_LOST")
	}
	if _, err := os.Stat(root); err == nil {
		r.moveToTrash(sandboxID, root)
	}
	return os.Rename(staging, root)
}

func (r *SandboxRuntime) restoreLayerfsLocked(ctx context.Context, sandboxID string, uid int, root, restore string) error {
	if _, err := os.Stat(root); err == nil && r.Layerfs != nil && layerfs.IsMounted(filepath.Join(root, "workspace")) {
		r.Layerfs.UnmountTarget(uid, filepath.Join(root, "workspace"), true)
	}
	if r.Templates.ObjectStore != nil && restore == "snapshot" {
		err := r.restoreLocked(ctx, sandboxID, uid, root)
		if err == nil {
			return nil
		}
		if err.Error() != "SANDBOX_WORKSPACE_LOST" {
			return err
		}
	}
	if !r.DiskAvailable() {
		return errors.New("SANDBOX_WORKER_DISK_PRESSURE")
	}
	if _, err := os.Stat(root); err == nil {
		r.moveToTrash(sandboxID, root)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	names := []string{"workspace", "home", "cache", "envs", "logs"}
	for _, n := range names {
		if err := os.MkdirAll(filepath.Join(root, n), 0o700); err != nil {
			return err
		}
	}
	return initializeTopLevel(root, uid, names)
}

// ── Templates ──

func (r *SandboxRuntime) AttachTemplates(ctx context.Context, sandboxID string, records []templates.Record) ([]map[string]any, error) {
	r.mu.Lock()
	sb := r.Sandboxes[sandboxID]
	r.mu.Unlock()
	if sb == nil {
		return nil, errors.New("STALE_SANDBOX_GENERATION")
	}
	lf, err := r.acquireLifecycleLock(sandboxID, false)
	if err != nil {
		return nil, err
	}
	defer releaseLock(lf)
	unlock, err := r.acquireExecLock(sb, nil)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := r.checkNotDestroying(sandboxID); err != nil {
		return nil, err
	}
	if _, err := r.Get(sandboxID, sb.Generation); err != nil {
		return nil, err
	}
	resolved, err := r.Templates.Resolve(ctx, records)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	r.attachedTemplates[sandboxID] = append([]templates.Record(nil), records...)
	r.mu.Unlock()
	out := make([]map[string]any, len(resolved))
	for i, item := range resolved {
		out[i] = map[string]any{
			"name":              item.Record.Name,
			"digest":            item.Record.Digest,
			"size_bytes":        item.Record.SizeBytes,
			"mount_target":      item.Record.MountTarget,
			"created_at":        item.Record.CreatedAt,
			"description":       item.Record.Description,
			"source_sandbox_id": item.Record.SourceSandboxID,
			"labels":            item.Record.Labels,
			"local_path":        item.LocalPath,
		}
	}
	return out, nil
}

func (r *SandboxRuntime) resolveTemplates(ctx context.Context, sb *LocalSandbox) ([]bwrap.Mount, error) {
	r.mu.Lock()
	recs := r.attachedTemplates[sb.SandboxID]
	r.mu.Unlock()
	if len(recs) == 0 {
		return nil, nil
	}
	resolved, err := r.Templates.Resolve(ctx, recs)
	if err != nil {
		return nil, err
	}
	mounts := make([]bwrap.Mount, len(resolved))
	for i, item := range resolved {
		mounts[i] = bwrap.Mount{Source: item.LocalPath, Target: item.Record.MountTarget, Mode: "ro-bind"}
	}
	return mounts, nil
}

func (r *SandboxRuntime) BuildTemplate(
	ctx context.Context,
	sb *LocalSandbox,
	name, sourcePath, description string,
	labels map[string]string,
) (templates.Record, error) {
	lf, err := r.acquireLifecycleLock(sb.SandboxID, false)
	if err != nil {
		return templates.Record{}, err
	}
	defer releaseLock(lf)
	if err := r.checkNotDestroying(sb.SandboxID); err != nil {
		return templates.Record{}, err
	}
	if _, err := r.Get(sb.SandboxID, sb.Generation); err != nil {
		return templates.Record{}, err
	}
	unlock, err := r.acquireExecLock(sb, nil)
	if err != nil {
		return templates.Record{}, err
	}
	defer unlock()

	parts, err := resolveSandboxParts(sourcePath)
	if err != nil {
		return templates.Record{}, err
	}
	sid := sb.SandboxID
	mountTarget := templates.MountRoot + "/" + name
	if r.Layerfs != nil && len(parts) > 0 && parts[0] == "workspace" && layerfs.IsMounted(sb.Workspace()) {
		if err := os.MkdirAll(r.Templates.Cache.StagingRoot, 0o755); err != nil {
			return templates.Record{}, err
		}
		scratch, err := os.MkdirTemp(r.Templates.Cache.StagingRoot, "uid-"+name+"-")
		if err != nil {
			return templates.Record{}, err
		}
		defer os.RemoveAll(scratch)
		if os.Geteuid() == 0 {
			_ = os.Chown(scratch, sb.UID, sb.UID)
		}
		archPath := filepath.Join(scratch, "template.tar.gz")
		limits := r.Templates.SnapshotLimits
		_, err = r.HelperPool.Call(sb.UID, workspace.HelperRequest{
			Op:      "archive",
			Root:    sb.Root,
			Parts:   parts,
			Archive: archPath,
			Limits:  &limits,
		})
		if err != nil {
			var se *workspace.SourceOpenError
			if errors.As(err, &se) {
				return templates.Record{}, errors.New("SANDBOX_TEMPLATE_SOURCE_NOT_A_DIRECTORY")
			}
			var ae *archive.ArchiveError
			if errors.As(err, &ae) {
				return templates.Record{}, &templates.TemplateError{Msg: ae.Msg}
			}
			return templates.Record{}, err
		}
		st, err := os.Lstat(archPath)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			return templates.Record{}, &templates.TemplateError{Msg: "template helper did not produce a regular archive file"}
		}
		if os.Geteuid() == 0 {
			_ = os.Lchown(archPath, 0, 0)
		}
		_ = os.Chmod(archPath, 0o600)
		return r.Templates.Build(ctx, name, -1, archPath, description, &sid, labels, mountTarget)
	}

	fd, err := workspace.OpenDirectory(sb.Root, parts, false, nil)
	if err != nil {
		return templates.Record{}, errors.New("SANDBOX_TEMPLATE_SOURCE_NOT_A_DIRECTORY")
	}
	defer unix.Close(fd)
	return r.Templates.Build(ctx, name, fd, "", description, &sid, labels, mountTarget)
}

func resolveSandboxParts(sourcePath string) ([]string, error) {
	if strings.ContainsRune(sourcePath, 0) {
		return nil, &workspace.ClientError{Msg: "invalid template source path"}
	}
	cleaned := path.Clean(sourcePath)
	if !strings.HasPrefix(cleaned, "/") {
		return nil, &workspace.ClientError{Msg: "template source_path must be absolute"}
	}
	rel := strings.TrimPrefix(cleaned, "/")
	if rel == "" {
		return nil, &workspace.ClientError{Msg: "cannot snapshot sandbox root"}
	}
	parts := strings.Split(rel, "/")
	allowedTop := map[string]string{
		"workspace": "workspace",
		"envs":      "envs",
		"cache":     "cache",
		"home":      "home",
	}
	if parts[0] == "home" && len(parts) >= 2 && parts[1] == "sandbox" {
		parts = append([]string{"home"}, parts[2:]...)
	}
	if _, ok := allowedTop[parts[0]]; !ok {
		return nil, &workspace.ClientError{Msg: "template source_path must be under /workspace, /envs, /home/sandbox, or /cache"}
	}
	return parts, nil
}

func (r *SandboxRuntime) PruneTemplateCache() [][2]string {
	r.mu.Lock()
	pinned := make(map[[2]string]struct{})
	for _, recs := range r.attachedTemplates {
		for _, rec := range recs {
			pinned[[2]string{rec.Name, rec.Digest}] = struct{}{}
		}
	}
	r.mu.Unlock()
	return r.Templates.Cache.Prune(pinned)
}

// ── File API ──

func (r *SandboxRuntime) diskUsage(root string) int64 {
	if r.Layerfs == nil {
		return supervisor.DiskUsage(root)
	}
	ws := filepath.Join(root, "workspace")
	if !layerfs.IsMounted(ws) {
		return supervisor.DiskUsage(root)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}
	var total int64
	for _, e := range entries {
		if e.Name() != "workspace" {
			total += supervisor.DiskUsage(filepath.Join(root, e.Name()))
		}
	}
	if st, err := os.Stat(root); err == nil {
		if sysSt, ok := st.Sys().(*syscall.Stat_t); ok {
			if raw, err := r.HelperPool.Call(int(sysSt.Uid), workspace.HelperRequest{Op: "disk_usage", Root: ws}); err == nil {
				var wsBytes int64
				if json.Unmarshal(raw, &wsBytes) == nil {
					total += wsBytes
				}
			}
		}
	}
	return total
}

func (r *SandboxRuntime) layerfsCommit(sb *LocalSandbox) error {
	if r.Layerfs != nil && layerfs.IsMounted(sb.Workspace()) {
		return r.Layerfs.Commit(sb.UID, "sandloom")
	}
	return nil
}

// checkDiskQuota enforces DiskLimitBytes without walking the entire sandbox tree
// on every small write: caches usage for 500ms with optimistic addition and always
// performs an exact fresh walk whenever approaching 95% of the quota.
func (r *SandboxRuntime) checkDiskQuota(root string, addBytes int64) error {
	limit := r.Settings.DiskLimitBytes
	if limit <= 0 {
		return nil
	}
	val, _ := r.diskUsageCache.LoadOrStore(root, &diskUsageEntry{})
	entry := val.(*diskUsageEntry)
	now := time.Now().UnixNano()
	entry.mu.Lock()
	fresh := entry.at > 0 && now-entry.at < int64(500*time.Millisecond)
	est := entry.bytes + addBytes
	if fresh && est <= (limit*95)/100 {
		entry.bytes = est
		entry.mu.Unlock()
		return nil
	}
	entry.mu.Unlock()

	actual := r.diskUsage(root)
	entry.mu.Lock()
	entry.bytes = actual + addBytes
	entry.at = time.Now().UnixNano()
	entry.mu.Unlock()
	if actual+addBytes > limit {
		return errors.New("SANDBOX_DISK_QUOTA_EXCEEDED")
	}
	return nil
}

func (r *SandboxRuntime) WriteFile(sb *LocalSandbox, rawPath, contentB64 string) error {
	content, err := base64.StdEncoding.DecodeString(contentB64)
	if err != nil {
		return &workspace.ClientError{Msg: "invalid base64 content"}
	}
	if int64(len(content)) > r.Settings.MaxFileAPIBytes {
		return &workspace.ClientError{Msg: "file exceeds the sandbox File API size limit"}
	}
	if err := r.checkDiskQuota(sb.Root, int64(len(content))); err != nil {
		return err
	}
	unlock, err := r.acquirePathLock(sb, rawPath, false)
	if err != nil {
		return err
	}
	defer unlock()
	if r.Layerfs != nil {
		if _, err := r.HelperPool.Call(sb.UID, workspace.HelperRequest{
			Op: "write", Workspace: sb.Workspace(), Path: rawPath, Content: contentB64,
		}); err != nil {
			return err
		}
		if err := r.layerfsCommit(sb); err != nil {
			return err
		}
	} else {
		f := &workspace.Files{Workspace: sb.Workspace(), UID: sb.UID}
		if err := f.Write(rawPath, content); err != nil {
			return err
		}
	}
	r.Touch(sb.SandboxID)
	return nil
}

func (r *SandboxRuntime) ReadFile(sb *LocalSandbox, rawPath string) (string, error) {
	unlock, err := r.acquirePathLock(sb, rawPath, true)
	if err != nil {
		return "", err
	}
	defer unlock()
	var contentB64 string
	if r.Layerfs != nil {
		raw, err := r.HelperPool.Call(sb.UID, workspace.HelperRequest{
			Op: "read", Workspace: sb.Workspace(), Path: rawPath, Limit: int(r.Settings.MaxFileAPIBytes),
		})
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(raw, &contentB64); err != nil {
			return "", err
		}
	} else {
		f := &workspace.Files{Workspace: sb.Workspace(), UID: sb.UID}
		data, err := f.Read(rawPath, r.Settings.MaxFileAPIBytes)
		if err != nil {
			return "", err
		}
		contentB64 = base64.StdEncoding.EncodeToString(data)
	}
	r.Touch(sb.SandboxID)
	return contentB64, nil
}

func (r *SandboxRuntime) ListDirectory(sb *LocalSandbox, rawPath string, limit, offset int) ([]workspace.Entry, int, bool, error) {
	unlock, err := r.acquirePathLock(sb, rawPath, true)
	if err != nil {
		return nil, 0, false, err
	}
	defer unlock()
	var (
		entries []workspace.Entry
		total   int
		hasMore bool
	)
	if r.Layerfs != nil {
		raw, err := r.HelperPool.Call(sb.UID, workspace.HelperRequest{
			Op: "list", Workspace: sb.Workspace(), Path: rawPath, Limit: limit, Offset: offset,
		})
		if err != nil {
			return nil, 0, false, err
		}
		var out struct {
			Entries []workspace.Entry `json:"entries"`
			Total   int               `json:"total"`
			HasMore bool              `json:"has_more"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, 0, false, err
		}
		entries, total, hasMore = out.Entries, out.Total, out.HasMore
	} else {
		f := &workspace.Files{Workspace: sb.Workspace(), UID: sb.UID}
		entries, total, hasMore, err = f.List(rawPath, limit, offset)
		if err != nil {
			return nil, 0, false, err
		}
	}
	if entries == nil {
		entries = []workspace.Entry{}
	}
	r.Touch(sb.SandboxID)
	return entries, total, hasMore, nil
}

func (r *SandboxRuntime) MakeDirectory(sb *LocalSandbox, rawPath string, parents bool) error {
	unlock, err := r.acquirePathLock(sb, rawPath, false)
	if err != nil {
		return err
	}
	defer unlock()
	if r.Layerfs != nil {
		if _, err := r.HelperPool.Call(sb.UID, workspace.HelperRequest{
			Op: "mkdir", Workspace: sb.Workspace(), Path: rawPath, Parents: parents,
		}); err != nil {
			return err
		}
		if err := r.layerfsCommit(sb); err != nil {
			return err
		}
	} else {
		f := &workspace.Files{Workspace: sb.Workspace(), UID: sb.UID}
		if err := f.Mkdir(rawPath, parents); err != nil {
			return err
		}
	}
	r.Touch(sb.SandboxID)
	return nil
}

func (r *SandboxRuntime) DeletePath(sb *LocalSandbox, rawPath string, recursive bool) error {
	unlock, err := r.acquirePathLock(sb, rawPath, false)
	if err != nil {
		return err
	}
	defer unlock()
	if r.Layerfs != nil {
		if _, err := r.HelperPool.Call(sb.UID, workspace.HelperRequest{
			Op: "delete", Workspace: sb.Workspace(), Path: rawPath, Recursive: recursive,
		}); err != nil {
			return err
		}
		if err := r.layerfsCommit(sb); err != nil {
			return err
		}
	} else {
		f := &workspace.Files{Workspace: sb.Workspace(), UID: sb.UID}
		if err := f.Delete(rawPath, recursive); err != nil {
			return err
		}
	}
	r.Touch(sb.SandboxID)
	return nil
}

func (r *SandboxRuntime) MovePath(sb *LocalSandbox, source, destination string, overwrite bool) error {
	srcParts, err := workspace.Parts(source)
	if err != nil {
		return err
	}
	dstParts, err := workspace.Parts(destination)
	if err != nil {
		return err
	}
	first := "/workspace/" + strings.Join(srcParts, "/")
	second := "/workspace/" + strings.Join(dstParts, "/")
	if first == second {
		if len(srcParts) == 0 {
			return &workspace.ClientError{Msg: "cannot move the workspace root"}
		}
		return nil
	}
	if second < first {
		first, second = second, first
	}
	u1, err := r.acquirePathLock(sb, first, false)
	if err != nil {
		return err
	}
	defer u1()
	u2, err := r.acquirePathLock(sb, second, false)
	if err != nil {
		return err
	}
	defer u2()

	if r.Layerfs != nil {
		if _, err := r.HelperPool.Call(sb.UID, workspace.HelperRequest{
			Op: "move", Workspace: sb.Workspace(), Source: source, Destination: destination, Overwrite: overwrite,
		}); err != nil {
			return err
		}
		if err := r.layerfsCommit(sb); err != nil {
			return err
		}
	} else {
		f := &workspace.Files{Workspace: sb.Workspace(), UID: sb.UID}
		if err := f.Move(source, destination, overwrite); err != nil {
			return err
		}
	}
	r.Touch(sb.SandboxID)
	return nil
}

// ── Disk / Maintenance / Orphans / Shutdown ──

func (r *SandboxRuntime) stagingRoot() string {
	p := filepath.Join(r.Settings.WorkspaceRoot(), ".staging")
	_ = os.MkdirAll(p, 0o700)
	return p
}

func (r *SandboxRuntime) moveToTrash(sandboxID, root string) string {
	trashRoot := filepath.Join(r.Settings.WorkspaceRoot(), ".trash")
	_ = os.MkdirAll(trashRoot, 0o700)
	target := filepath.Join(trashRoot, sandboxID+"-"+strings.ReplaceAll(uuid.NewString(), "-", ""))
	if err := os.Rename(root, target); err != nil {
		_ = os.RemoveAll(root)
		return ""
	}
	return target
}

func (r *SandboxRuntime) DiskStatus() map[string]any {
	probe := r.Settings.WorkspaceRoot()
	if _, err := os.Stat(probe); err != nil {
		probe = filepath.Dir(probe)
	}
	var st unix.Statfs_t
	if err := unix.Statfs(probe, &st); err != nil {
		return map[string]any{
			"available":    true,
			"total_bytes":  int64(0),
			"used_bytes":   int64(0),
			"free_bytes":   int64(0),
			"used_percent": 0,
		}
	}
	bsize := uint64(st.Bsize)
	total := st.Blocks * bsize
	free := st.Bavail * bsize
	used := total - (st.Bfree * bsize)
	denom := total
	if denom < 1 {
		denom = 1
	}
	usedPct := int((used * 100) / denom)
	avail := int64(free) >= r.Settings.MinFreeBytes && usedPct < r.Settings.DiskHighWatermarkPercent
	return map[string]any{
		"available":    avail,
		"total_bytes":  int64(total),
		"used_bytes":   int64(used),
		"free_bytes":   int64(free),
		"used_percent": usedPct,
	}
}

func (r *SandboxRuntime) DiskAvailable() bool {
	avail, _ := r.DiskStatus()["available"].(bool)
	return avail
}

func (r *SandboxRuntime) CleanupTrash() {
	trashRoot := filepath.Join(r.Settings.WorkspaceRoot(), ".trash")
	entries, err := os.ReadDir(trashRoot)
	if err != nil {
		return
	}
	for _, e := range entries {
		_ = os.RemoveAll(filepath.Join(trashRoot, e.Name()))
	}
}

func (r *SandboxRuntime) ownedHere(sandboxID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.Sandboxes[sandboxID]; ok {
		return true
	}
	_, ok := r.destroying[sandboxID]
	return ok
}

func (r *SandboxRuntime) LocalWorkspaceIDs() []string {
	entries, err := os.ReadDir(r.Settings.WorkspaceRoot())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if _, res := reservedRootNames[name]; res || strings.HasPrefix(name, ".") {
			continue
		}
		if !e.IsDir() || r.ownedHere(name) {
			continue
		}
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func (r *SandboxRuntime) ReclaimOrphanWorkspaces(orphaned []string, ttlSeconds int) []string {
	markers := filepath.Join(r.Settings.TemplateCacheRoot(), ".orphan-workspaces")
	_ = os.MkdirAll(markers, 0o700)
	orphSet := make(map[string]struct{}, len(orphaned))
	for _, id := range orphaned {
		orphSet[id] = struct{}{}
	}
	if entries, err := os.ReadDir(markers); err == nil {
		for _, e := range entries {
			if _, ok := orphSet[e.Name()]; !ok {
				_ = os.Remove(filepath.Join(markers, e.Name()))
			}
		}
	}
	now := time.Now()
	var removed []string
	for _, sid := range orphaned {
		root, err := sandboxRoot(r.Settings.WorkspaceRoot(), sid)
		if err != nil {
			continue
		}
		marker := filepath.Join(markers, sid)
		st, err := os.Lstat(root)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() || r.ownedHere(sid) {
			_ = os.Remove(marker)
			continue
		}
		mst, err := os.Stat(marker)
		if err != nil {
			_ = os.WriteFile(marker, nil, 0o600)
			continue
		}
		if now.Sub(mst.ModTime()) < time.Duration(ttlSeconds)*time.Second {
			continue
		}
		lf, err := r.acquireLifecycleLock(sid, false)
		if err != nil {
			continue
		}
		if !r.ownedHere(sid) {
			r.mu.Lock()
			delete(r.Dormant, sid)
			delete(r.attachedTemplates, sid)
			r.mu.Unlock()
			if r.Layerfs != nil {
				r.layerfsDetachLocal(root)
			}
			if trashed := r.moveToTrash(sid, root); trashed != "" {
				_ = os.RemoveAll(trashed)
			}
			_ = os.Remove(marker)
			removed = append(removed, sid)
		}
		releaseLock(lf)
	}
	return removed
}

func (r *SandboxRuntime) AdoptDormant(sandboxID string, generation int64, uid int, suspendedAt float64, snapshot bool) bool {
	root, err := sandboxRoot(r.Settings.WorkspaceRoot(), sandboxID)
	if err != nil {
		return false
	}
	lf, err := r.acquireLifecycleLock(sandboxID, false)
	if err != nil {
		return false
	}
	defer releaseLock(lf)
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.Sandboxes[sandboxID]; ok {
		return false
	}
	if _, ok := r.Dormant[sandboxID]; ok {
		return false
	}
	if _, ok := r.destroying[sandboxID]; ok {
		return false
	}
	st, err := os.Lstat(root)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return false
	}
	r.Dormant[sandboxID] = &DormantSandbox{
		SandboxID:   sandboxID,
		Generation:  generation,
		UID:         uid,
		SuspendedAt: suspendedAt,
		Snapshot:    snapshot,
	}
	return true
}

func (r *SandboxRuntime) ReclaimDormantDisk() []string {
	if r.DiskAvailable() {
		return nil
	}
	r.mu.Lock()
	var cands []*DormantSandbox
	for _, d := range r.Dormant {
		if d.Snapshot && !d.Evicted {
			cands = append(cands, d)
		}
	}
	r.mu.Unlock()
	sort.Slice(cands, func(i, j int) bool { return cands[i].SuspendedAt < cands[j].SuspendedAt })

	var evicted []string
	for _, d := range cands {
		lf, err := r.acquireLifecycleLock(d.SandboxID, false)
		if err != nil {
			continue
		}
		r.mu.Lock()
		cur := r.Dormant[d.SandboxID]
		_, active := r.Sandboxes[d.SandboxID]
		r.mu.Unlock()
		if cur != nil && cur.Snapshot && !active {
			if root, err := sandboxRoot(r.Settings.WorkspaceRoot(), d.SandboxID); err == nil {
				if r.Layerfs != nil {
					r.layerfsDetachLocal(root)
				}
				if trashed := r.moveToTrash(d.SandboxID, root); trashed != "" {
					_ = os.RemoveAll(trashed)
				}
			}
			r.mu.Lock()
			cur.Evicted = true
			r.mu.Unlock()
			evicted = append(evicted, d.SandboxID)
		}
		releaseLock(lf)
		if r.DiskAvailable() {
			break
		}
	}
	return evicted
}

func (r *SandboxRuntime) Shutdown() {
	r.mu.Lock()
	var cmds []*exec.Cmd
	for _, c := range r.Processes {
		cmds = append(cmds, c)
	}
	clear(r.Processes)
	sbs := make([]*LocalSandbox, 0, len(r.Sandboxes))
	for _, sb := range r.Sandboxes {
		sbs = append(sbs, sb)
	}
	r.mu.Unlock()

	for _, c := range cmds {
		r.terminate(c)
	}
	for _, sb := range sbs {
		r.Cgroups.RemoveSandbox(sb.SandboxID)
		if r.Layerfs != nil && layerfs.IsMounted(sb.Workspace()) {
			_ = r.Layerfs.Commit(sb.UID, "sandloom shutdown")
			r.Layerfs.Unmount(sb.UID)
			r.Layerfs.UnmountTarget(sb.UID, sb.Workspace(), true)
		}
	}
	r.HelperPool.Close()
	r.Cgroups.Close()
	r.Supervisor.Stop()
}
