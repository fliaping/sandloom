// Package spi defines Sandloom's public Service Provider Interfaces (SPI) for
// both Go compile-time plugins (init() registration) and cross-language external
// plugins (Unix Domain Socket HTTP/JSON or persistent stdio JSON-RPC).
package spi

import (
	"context"
	"time"
)

const (
	// APIVersion is the stable SPI contract version exposed to Go and external plugins.
	APIVersion = 1

	// Plugin group names matching Sandloom's public contract.
	GroupMetadataStores    = "agent_sandbox.metadata_stores"
	GroupRegistries        = "agent_sandbox.registries"
	GroupObjectStores      = "agent_sandbox.object_stores"
	GroupExecutionBackends = "agent_sandbox.execution_backends"
	GroupTelemetrySinks    = "agent_sandbox.telemetry_sinks"
	GroupCredentialBrokers = "agent_sandbox.credential_brokers"
)

// Config carries the read-only configuration view supplied to SPI factories.
type Config struct {
	// Raw carries the full serialized settings map (e.g. database URL, endpoints, limits).
	Raw map[string]any `json:"raw,omitempty"`
	// Endpoint is populated for external plugin schemes (unix://, http://, https://, exec:).
	Endpoint string `json:"endpoint,omitempty"`
	// PluginName is the configured backend selector string.
	PluginName string `json:"plugin_name"`
}

// ── Shared Domain Models ──

// LifecycleAuditEntry records one completed generation of a sandbox.
type LifecycleAuditEntry struct {
	Generation    int64   `json:"generation"`
	StartedAt     *string `json:"started_at"`
	CreatedBy     *string `json:"created_by"`
	ReadyAt       *string `json:"ready_at"`
	ReleasedAt    string  `json:"released_at"`
	ReleaseReason string  `json:"release_reason"`
	ReleasedBy    string  `json:"released_by"`
	LifetimeMS    int64   `json:"lifetime_ms"`
}

// Route represents one authoritative sandbox routing row.
type Route struct {
	SandboxID              string                `json:"sandbox_id"`
	WorkspaceScopeID       string                `json:"workspace_scope_id"`
	WorkerID               *string               `json:"worker_id"`
	WorkerEpoch            *string               `json:"worker_epoch"`
	Generation             int64                 `json:"generation"`
	SandboxUID             int                   `json:"sandbox_uid"`
	ProfileID              string                `json:"profile_id"`
	ProfileHash            string                `json:"profile_hash"`
	Status                 string                `json:"status"`
	StorageMode            string                `json:"storage_mode"`
	LastActiveAt           *time.Time            `json:"last_active_at"`
	CreatedAt              *time.Time            `json:"created_at"`
	UpdatedAt              *time.Time            `json:"updated_at"`
	GenerationStartedAt    *time.Time            `json:"generation_started_at"`
	GenerationCreatedBy    *string               `json:"generation_created_by"`
	ReadyAt                *time.Time            `json:"ready_at"`
	LastReleasedGeneration *int64                `json:"last_released_generation"`
	LastReleasedAt         *time.Time            `json:"last_released_at"`
	LastReleaseReason      *string               `json:"last_release_reason"`
	LastReleasedBy         *string               `json:"last_released_by"`
	LastLifetimeMS         *int64                `json:"last_lifetime_ms"`
	LifecycleCount         int                   `json:"lifecycle_count"`
	TotalLifetimeMS        int64                 `json:"total_lifetime_ms"`
	LifecycleHistory       []LifecycleAuditEntry `json:"lifecycle_history"`
}

// ExecRecord represents a stored execution record.
type ExecRecord struct {
	SandboxID   string         `json:"sandbox_id"`
	ExecID      string         `json:"exec_id"`
	Generation  int64          `json:"generation"`
	WorkerID    string         `json:"worker_id"`
	Status      string         `json:"status"`
	CommandJSON string         `json:"command_json,omitempty"`
	Command     map[string]any `json:"command"`
	ExecScope   *string        `json:"exec_scope"`
	ExitCode    *int           `json:"exit_code"`
	StdoutText  string         `json:"stdout_text"`
	StderrText  string         `json:"stderr_text"`
	Truncated   bool           `json:"truncated"`
	StartedAt   *time.Time     `json:"started_at"`
	FinishedAt  *time.Time     `json:"finished_at"`
	CreatedAt   *time.Time     `json:"created_at"`
}

// WorkerRow represents a stored worker metadata row.
type WorkerRow struct {
	WorkerID        string     `json:"worker_id"`
	WorkerEpoch     string     `json:"worker_epoch"`
	Endpoint        string     `json:"endpoint"`
	Status          string     `json:"status"`
	Capacity        int        `json:"capacity"`
	RunningSessions int        `json:"running_sessions"`
	ProfileHash     string     `json:"profile_hash"`
	HeartbeatAt     *time.Time `json:"heartbeat_at"`
	StartedAt       *time.Time `json:"started_at"`
	UpdatedAt       *time.Time `json:"updated_at"`
}

// WorkerInfo is the live heartbeat payload stored in the worker Registry.
type WorkerInfo struct {
	ObservedAt                 int64          `json:"observed_at"`
	MaxParallelExecsPerSandbox int            `json:"max_parallel_execs_per_sandbox"`
	WorkerID                   string         `json:"worker_id"`
	WorkerEpoch                string         `json:"worker_epoch"`
	Endpoint                   string         `json:"endpoint"`
	Status                     string         `json:"status"`
	Capacity                   int            `json:"capacity"`
	RunningSessions            int            `json:"running_sessions"`
	RunningExecs               int            `json:"running_execs"`
	ProfileID                  string         `json:"profile_id"`
	ProfileHash                string         `json:"profile_hash"`
	Environment                string         `json:"environment,omitempty"`
	Capabilities               map[string]any `json:"capabilities,omitempty"`
	Disk                       map[string]any `json:"disk,omitempty"`
}

// SnapshotWorker is the projected view returned in RuntimeSnapshot.
type SnapshotWorker struct {
	WorkerID                   string `json:"worker_id"`
	Status                     string `json:"status"`
	Capacity                   int    `json:"capacity"`
	RunningSessions            int    `json:"running_sessions"`
	RunningExecs               int    `json:"running_execs"`
	MaxParallelExecsPerSandbox int    `json:"max_parallel_execs_per_sandbox"`
	ObservedAt                 int64  `json:"observed_at"`
	ProfileID                  string `json:"profile_id"`
}

// SnapshotTotals summarizes fleet-wide session and execution capacity.
type SnapshotTotals struct {
	SessionCapacity          int `json:"session_capacity"`
	RunningSessions          int `json:"running_sessions"`
	RemainingSessions        int `json:"remaining_sessions"`
	RunningExecs             int `json:"running_execs"`
	ExistingSessionExecCap   int `json:"existing_session_exec_capacity"`
	ExistingSessionFreeExecs int `json:"existing_session_free_execs"`
}

// RuntimeSnapshot is returned by Registry.RuntimeSnapshot.
type RuntimeSnapshot struct {
	Available       bool             `json:"available"`
	Scope           string           `json:"scope"`
	Workers         []SnapshotWorker `json:"workers"`
	ExcludedWorkers int              `json:"excluded_workers"`
	Truncated       bool             `json:"truncated"`
	Totals          *SnapshotTotals  `json:"totals"`
	QueueLength     *int             `json:"queue_length"`
	Note            string           `json:"note"`
}

// FileEntry describes one directory entry returned by File API List.
type FileEntry struct {
	Name       string  `json:"name"`
	Path       string  `json:"path"`
	Type       string  `json:"type"`
	SizeBytes  int64   `json:"size_bytes"`
	ModifiedAt float64 `json:"modified_at"`
	Mode       int     `json:"mode"`
}

// LocalSandbox represents one live sandbox owned by an execution backend.
type LocalSandbox struct {
	SandboxID  string `json:"sandbox_id"`
	Generation int64  `json:"generation"`
	UID        int    `json:"uid"`
	Root       string `json:"root"`
}

// Workspace returns the sandbox workspace directory path.
func (s *LocalSandbox) Workspace() string {
	if s.Root == "" {
		return ""
	}
	return s.Root + "/workspace"
}

// ExecRequest carries one command execution request into an ExecutionBackend.
type ExecRequest struct {
	ExecID         string            `json:"exec_id"`
	Generation     int64             `json:"generation"`
	Argv           []string          `json:"argv"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env,omitempty"`
	TimeoutSeconds *int              `json:"timeout_seconds,omitempty"`
	ExecScope      *string           `json:"exec_scope,omitempty"`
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

// ── 6 Core SPI Interfaces ──

// 1. MetadataStore manages authoritative sandbox routes, exec records, and fleet queries.
type MetadataStore interface {
	Connect(ctx context.Context) error
	Close() error
	Describe() map[string]string

	UpsertWorker(ctx context.Context, workerID, epoch, endpoint, status string, running int) error
	FindRoute(ctx context.Context, sandboxID string) (*Route, error)
	CreateRoute(ctx context.Context, sandboxID, workspaceScopeID string, worker *WorkerInfo) (*Route, error)
	ReassignRoute(ctx context.Context, route *Route, worker *WorkerInfo, profileHash, reason, createdBy string) (*Route, error)
	MarkRouteReady(ctx context.Context, sandboxID string, generation int64, workerID, workerEpoch string) error
	TouchRoute(ctx context.Context, sandboxID string, generation int64) error

	BeginRelease(ctx context.Context, sandboxID string, generation int64) (bool, error)
	ReleaseRoute(ctx context.Context, sandboxID string, generation int64, reason, releasedBy string) error
	BeginWorkerLostRelease(ctx context.Context, route *Route) (bool, error)

	BeginExec(ctx context.Context, sandboxID, execID string, generation int64, workerID, commandJSON string, execScope *string) (*ExecRecord, error)
	FinishExec(ctx context.Context, sandboxID, execID, status string, exitCode *int, stdout, stderr string, truncated bool) error
	GetExec(ctx context.Context, sandboxID, execID string) (*ExecRecord, error)

	BeginSuspend(ctx context.Context, sandboxID string, generation int64) (bool, error)
	FinishSuspend(ctx context.Context, sandboxID string, generation int64) error
	AbortSuspend(ctx context.Context, sandboxID string, generation int64) error
	BeginResume(ctx context.Context, route *Route, worker *WorkerInfo, bumpGeneration bool, profileHash, createdBy string) (*Route, error)
	AbortResume(ctx context.Context, sandboxID string, generation int64) error
	ListDormantRoutesToReclaim(ctx context.Context, retentionSeconds, suspendingGraceSeconds, limit int) ([]*Route, error)

	ListReapableRoutes(ctx context.Context, idleTTL, releasingGrace, runningGrace, limit int) ([]*Route, error)
	PruneLifecycleHistory(ctx context.Context) (int, error)
	PruneExecHistory(ctx context.Context, olderThanDays int) (int, error)

	ListRoutes(ctx context.Context, status, workspaceScopeID, workerID, search string, limit, offset int) ([]*Route, int, error)
	CountRoutesByStatus(ctx context.Context) (map[string]int, error)
	ListExecs(ctx context.Context, sandboxID, status string, limit, offset int) ([]*ExecRecord, int, error)
	ListWorkers(ctx context.Context) ([]*WorkerRow, error)
}

// 2. Registry tracks live workers and picks least-loaded placement candidates.
type Registry interface {
	Heartbeat(ctx context.Context, payload WorkerInfo) error
	Unregister(ctx context.Context, workerID string) error
	Get(ctx context.Context, workerID string) (*WorkerInfo, error)
	Select(ctx context.Context, profileHash string, exclude map[string]struct{}, environment string) (*WorkerInfo, error)
	RuntimeSnapshot(ctx context.Context) (*RuntimeSnapshot, error)
	Close() error
}

// 3. ObjectStore stores template archives and dormant workspace snapshots.
type ObjectStore interface {
	EnsureBucket(ctx context.Context) error
	UploadFile(ctx context.Context, key, path string) (string, error)
	DownloadTo(ctx context.Context, keyOrURI, destination string) error
	Delete(ctx context.Context, keyOrURI string) error
}

// 4. ExecutionBackend isolates sandbox lifecycle, command execution, and file I/O.
type ExecutionBackend interface {
	Probe(ctx context.Context) (map[string]any, error)
	Create(sandboxID string, generation int64, uid int) (*LocalSandbox, error)
	Get(sandboxID string, generation int64) (*LocalSandbox, error)
	Execute(ctx context.Context, sb *LocalSandbox, req ExecRequest) (ExecResult, error)
	Cancel(sandboxID, execID string) bool
	Destroy(sandboxID string, deleteFiles bool) error
	Suspend(ctx context.Context, sandboxID string, generation int64, snapshot bool) (map[string]any, error)
	Resume(ctx context.Context, sandboxID string, generation int64, uid int, restore string) (*LocalSandbox, string, error)

	ReadFile(sb *LocalSandbox, rawPath string) (string, error)
	WriteFile(sb *LocalSandbox, rawPath, contentB64 string) error
	ListDirectory(sb *LocalSandbox, rawPath string, limit, offset int) ([]FileEntry, int, bool, error)
	MakeDirectory(sb *LocalSandbox, rawPath string, parents bool) error
	DeletePath(sb *LocalSandbox, rawPath string, recursive bool) error
	MovePath(sb *LocalSandbox, sourcePath, destPath string, overwrite bool) error

	DiskStatus() map[string]any
	RunningSessionsCount() int
	RunningExecsCount() int
	Shutdown()
}

// 5. TelemetrySink receives structured JSON event lines asynchronously.
type TelemetrySink interface {
	Emit(ctx context.Context, record []byte) error
	Close() error
}

// 6. CredentialBroker resolves short-lived or vaulted secrets for sensitive_env.
type CredentialBroker interface {
	ResolveEnv(ctx context.Context, sandboxID string, generation int64, sensitiveEnv map[string]string) (map[string]string, error)
	Close() error
}
