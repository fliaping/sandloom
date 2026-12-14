package extplugin

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/fliaping/sandloom/pkg/spi"
)

// ── 1. ObjectStore Cross-Language Client ──

type ObjectStoreClient struct {
	tr Transport
}

func NewObjectStore(cfg spi.Config) (spi.ObjectStore, error) {
	tr, err := NewTransport(cfg.Endpoint, cfg)
	if err != nil {
		return nil, err
	}
	return &ObjectStoreClient{tr: tr}, nil
}

func (c *ObjectStoreClient) EnsureBucket(ctx context.Context) error {
	return c.tr.Call(ctx, "EnsureBucket", nil, nil)
}

func (c *ObjectStoreClient) UploadFile(ctx context.Context, key, path string) (string, error) {
	var out struct {
		URI string `json:"uri"`
	}
	if err := c.tr.Call(ctx, "UploadFile", map[string]any{"key": key, "path": path}, &out); err != nil {
		return "", err
	}
	return out.URI, nil
}

func (c *ObjectStoreClient) DownloadTo(ctx context.Context, keyOrURI, destination string) error {
	err := c.tr.Call(ctx, "DownloadTo", map[string]any{"key_or_uri": keyOrURI, "destination": destination}, nil)
	if errors.Is(err, os.ErrNotExist) {
		return os.ErrNotExist
	}
	return err
}

func (c *ObjectStoreClient) Delete(ctx context.Context, keyOrURI string) error {
	return c.tr.Call(ctx, "Delete", map[string]any{"key_or_uri": keyOrURI}, nil)
}

func (c *ObjectStoreClient) Close() error { return c.tr.Close() }

// ── 2. Registry Cross-Language Client ──

type RegistryClient struct {
	tr Transport
}

func NewRegistry(cfg spi.Config) (spi.Registry, error) {
	tr, err := NewTransport(cfg.Endpoint, cfg)
	if err != nil {
		return nil, err
	}
	return &RegistryClient{tr: tr}, nil
}

func (c *RegistryClient) Heartbeat(ctx context.Context, payload spi.WorkerInfo) error {
	return c.tr.Call(ctx, "Heartbeat", payload, nil)
}

func (c *RegistryClient) Unregister(ctx context.Context, workerID string) error {
	return c.tr.Call(ctx, "Unregister", map[string]any{"worker_id": workerID}, nil)
}

func (c *RegistryClient) Get(ctx context.Context, workerID string) (*spi.WorkerInfo, error) {
	var out *spi.WorkerInfo
	if err := c.tr.Call(ctx, "Get", map[string]any{"worker_id": workerID}, &out); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return out, nil
}

func (c *RegistryClient) Select(ctx context.Context, profileHash string, exclude map[string]struct{}, environment string) (*spi.WorkerInfo, error) {
	excl := make([]string, 0, len(exclude))
	for k := range exclude {
		excl = append(excl, k)
	}
	var out *spi.WorkerInfo
	err := c.tr.Call(ctx, "Select", map[string]any{
		"profile_hash": profileHash,
		"exclude":      excl,
		"environment":  environment,
	}, &out)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (c *RegistryClient) RuntimeSnapshot(ctx context.Context) (*spi.RuntimeSnapshot, error) {
	var out spi.RuntimeSnapshot
	if err := c.tr.Call(ctx, "RuntimeSnapshot", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *RegistryClient) Close() error { return c.tr.Close() }

// ── 3. TelemetrySink Cross-Language Client ──

type TelemetrySinkClient struct {
	tr Transport
}

func NewTelemetrySink(cfg spi.Config) (spi.TelemetrySink, error) {
	tr, err := NewTransport(cfg.Endpoint, cfg)
	if err != nil {
		return nil, err
	}
	return &TelemetrySinkClient{tr: tr}, nil
}

func (c *TelemetrySinkClient) Emit(ctx context.Context, record []byte) error {
	return c.tr.Call(ctx, "Emit", map[string]any{"record": json.RawMessage(record)}, nil)
}

func (c *TelemetrySinkClient) Close() error { return c.tr.Close() }

// ── 4. CredentialBroker Cross-Language Client ──

type CredentialBrokerClient struct {
	tr Transport
}

func NewCredentialBroker(cfg spi.Config) (spi.CredentialBroker, error) {
	tr, err := NewTransport(cfg.Endpoint, cfg)
	if err != nil {
		return nil, err
	}
	return &CredentialBrokerClient{tr: tr}, nil
}

func (c *CredentialBrokerClient) ResolveEnv(ctx context.Context, sandboxID string, generation int64, sensitiveEnv map[string]string) (map[string]string, error) {
	var out struct {
		Env map[string]string `json:"env"`
	}
	err := c.tr.Call(ctx, "ResolveEnv", map[string]any{
		"sandbox_id":    sandboxID,
		"generation":    generation,
		"sensitive_env": sensitiveEnv,
	}, &out)
	if err != nil {
		return nil, err
	}
	return out.Env, nil
}

func (c *CredentialBrokerClient) Close() error { return c.tr.Close() }

// ── 5. MetadataStore Cross-Language Client ──

type MetadataStoreClient struct {
	tr       Transport
	endpoint string
}

func NewMetadataStore(cfg spi.Config) (spi.MetadataStore, error) {
	tr, err := NewTransport(cfg.Endpoint, cfg)
	if err != nil {
		return nil, err
	}
	return &MetadataStoreClient{tr: tr, endpoint: cfg.Endpoint}, nil
}

func (c *MetadataStoreClient) Connect(ctx context.Context) error {
	return c.tr.Call(ctx, "Connect", nil, nil)
}

func (c *MetadataStoreClient) Close() error {
	_ = c.tr.Call(context.Background(), "Close", nil, nil)
	return c.tr.Close()
}

func (c *MetadataStoreClient) Describe() map[string]string {
	var out map[string]string
	if err := c.tr.Call(context.Background(), "Describe", nil, &out); err == nil && len(out) > 0 {
		return out
	}
	return map[string]string{"backend": "external", "endpoint": c.endpoint, "source": "plugin"}
}

func (c *MetadataStoreClient) UpsertWorker(ctx context.Context, workerID, epoch, endpoint, status string, running int) error {
	return c.tr.Call(ctx, "UpsertWorker", map[string]any{
		"worker_id": workerID, "worker_epoch": epoch, "endpoint": endpoint,
		"status": status, "running_sessions": running,
	}, nil)
}

func (c *MetadataStoreClient) FindRoute(ctx context.Context, sandboxID string) (*spi.Route, error) {
	var out *spi.Route
	if err := c.tr.Call(ctx, "FindRoute", map[string]any{"sandbox_id": sandboxID}, &out); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return out, nil
}

func (c *MetadataStoreClient) CreateRoute(ctx context.Context, sandboxID, workspaceScopeID string, worker *spi.WorkerInfo) (*spi.Route, error) {
	var out spi.Route
	if err := c.tr.Call(ctx, "CreateRoute", map[string]any{
		"sandbox_id": sandboxID, "workspace_scope_id": workspaceScopeID, "worker": worker,
	}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *MetadataStoreClient) ReassignRoute(ctx context.Context, route *spi.Route, worker *spi.WorkerInfo, profileHash, reason, createdBy string) (*spi.Route, error) {
	var out spi.Route
	if err := c.tr.Call(ctx, "ReassignRoute", map[string]any{
		"route": route, "worker": worker, "profile_hash": profileHash,
		"reason": reason, "created_by": createdBy,
	}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *MetadataStoreClient) MarkRouteReady(ctx context.Context, sandboxID string, generation int64, workerID, workerEpoch string) error {
	return c.tr.Call(ctx, "MarkRouteReady", map[string]any{
		"sandbox_id": sandboxID, "generation": generation, "worker_id": workerID, "worker_epoch": workerEpoch,
	}, nil)
}

func (c *MetadataStoreClient) TouchRoute(ctx context.Context, sandboxID string, generation int64) error {
	return c.tr.Call(ctx, "TouchRoute", map[string]any{"sandbox_id": sandboxID, "generation": generation}, nil)
}

func (c *MetadataStoreClient) BeginRelease(ctx context.Context, sandboxID string, generation int64) (bool, error) {
	var out bool
	err := c.tr.Call(ctx, "BeginRelease", map[string]any{"sandbox_id": sandboxID, "generation": generation}, &out)
	return out, err
}

func (c *MetadataStoreClient) ReleaseRoute(ctx context.Context, sandboxID string, generation int64, reason, releasedBy string) error {
	return c.tr.Call(ctx, "ReleaseRoute", map[string]any{
		"sandbox_id": sandboxID, "generation": generation, "reason": reason, "released_by": releasedBy,
	}, nil)
}

func (c *MetadataStoreClient) BeginWorkerLostRelease(ctx context.Context, route *spi.Route) (bool, error) {
	var out bool
	err := c.tr.Call(ctx, "BeginWorkerLostRelease", map[string]any{"route": route}, &out)
	return out, err
}

func (c *MetadataStoreClient) BeginExec(ctx context.Context, sandboxID, execID string, generation int64, workerID, commandJSON string, execScope *string) (*spi.ExecRecord, error) {
	var out *spi.ExecRecord
	err := c.tr.Call(ctx, "BeginExec", map[string]any{
		"sandbox_id": sandboxID, "exec_id": execID, "generation": generation,
		"worker_id": workerID, "command_json": commandJSON, "exec_scope": execScope,
	}, &out)
	return out, err
}

func (c *MetadataStoreClient) FinishExec(ctx context.Context, sandboxID, execID, status string, exitCode *int, stdout, stderr string, truncated bool) error {
	return c.tr.Call(ctx, "FinishExec", map[string]any{
		"sandbox_id": sandboxID, "exec_id": execID, "status": status,
		"exit_code": exitCode, "stdout": stdout, "stderr": stderr, "truncated": truncated,
	}, nil)
}

func (c *MetadataStoreClient) GetExec(ctx context.Context, sandboxID, execID string) (*spi.ExecRecord, error) {
	var out *spi.ExecRecord
	if err := c.tr.Call(ctx, "GetExec", map[string]any{"sandbox_id": sandboxID, "exec_id": execID}, &out); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return out, nil
}

func (c *MetadataStoreClient) BeginSuspend(ctx context.Context, sandboxID string, generation int64) (bool, error) {
	var out bool
	err := c.tr.Call(ctx, "BeginSuspend", map[string]any{"sandbox_id": sandboxID, "generation": generation}, &out)
	return out, err
}

func (c *MetadataStoreClient) FinishSuspend(ctx context.Context, sandboxID string, generation int64) error {
	return c.tr.Call(ctx, "FinishSuspend", map[string]any{"sandbox_id": sandboxID, "generation": generation}, nil)
}

func (c *MetadataStoreClient) AbortSuspend(ctx context.Context, sandboxID string, generation int64) error {
	return c.tr.Call(ctx, "AbortSuspend", map[string]any{"sandbox_id": sandboxID, "generation": generation}, nil)
}

func (c *MetadataStoreClient) BeginResume(ctx context.Context, route *spi.Route, worker *spi.WorkerInfo, bumpGeneration bool, profileHash, createdBy string) (*spi.Route, error) {
	var out *spi.Route
	err := c.tr.Call(ctx, "BeginResume", map[string]any{
		"route": route, "worker": worker, "bump_generation": bumpGeneration,
		"profile_hash": profileHash, "created_by": createdBy,
	}, &out)
	return out, err
}

func (c *MetadataStoreClient) AbortResume(ctx context.Context, sandboxID string, generation int64) error {
	return c.tr.Call(ctx, "AbortResume", map[string]any{"sandbox_id": sandboxID, "generation": generation}, nil)
}

func (c *MetadataStoreClient) ListDormantRoutesToReclaim(ctx context.Context, retentionSeconds, suspendingGraceSeconds, limit int) ([]*spi.Route, error) {
	var out []*spi.Route
	err := c.tr.Call(ctx, "ListDormantRoutesToReclaim", map[string]any{
		"retention_seconds": retentionSeconds, "suspending_grace_seconds": suspendingGraceSeconds, "limit": limit,
	}, &out)
	return out, err
}

func (c *MetadataStoreClient) ListReapableRoutes(ctx context.Context, idleTTL, releasingGrace, runningGrace, limit int) ([]*spi.Route, error) {
	var out []*spi.Route
	err := c.tr.Call(ctx, "ListReapableRoutes", map[string]any{
		"idle_ttl": idleTTL, "releasing_grace": releasingGrace, "running_grace": runningGrace, "limit": limit,
	}, &out)
	return out, err
}

func (c *MetadataStoreClient) PruneLifecycleHistory(ctx context.Context) (int, error) {
	var out int
	err := c.tr.Call(ctx, "PruneLifecycleHistory", nil, &out)
	return out, err
}

func (c *MetadataStoreClient) PruneExecHistory(ctx context.Context, olderThanDays int) (int, error) {
	var out int
	err := c.tr.Call(ctx, "PruneExecHistory", map[string]any{"older_than_days": olderThanDays}, &out)
	return out, err
}

func (c *MetadataStoreClient) ListRoutes(ctx context.Context, status, workspaceScopeID, workerID, search string, limit, offset int) ([]*spi.Route, int, error) {
	var out struct {
		Routes []*spi.Route `json:"routes"`
		Total  int          `json:"total"`
	}
	err := c.tr.Call(ctx, "ListRoutes", map[string]any{
		"status": status, "workspace_scope_id": workspaceScopeID, "worker_id": workerID,
		"search": search, "limit": limit, "offset": offset,
	}, &out)
	return out.Routes, out.Total, err
}

func (c *MetadataStoreClient) CountRoutesByStatus(ctx context.Context) (map[string]int, error) {
	var out map[string]int
	err := c.tr.Call(ctx, "CountRoutesByStatus", nil, &out)
	return out, err
}

func (c *MetadataStoreClient) ListExecs(ctx context.Context, sandboxID, status string, limit, offset int) ([]*spi.ExecRecord, int, error) {
	var out struct {
		Execs []*spi.ExecRecord `json:"execs"`
		Total int               `json:"total"`
	}
	err := c.tr.Call(ctx, "ListExecs", map[string]any{
		"sandbox_id": sandboxID, "status": status, "limit": limit, "offset": offset,
	}, &out)
	return out.Execs, out.Total, err
}

func (c *MetadataStoreClient) ListWorkers(ctx context.Context) ([]*spi.WorkerRow, error) {
	var out []*spi.WorkerRow
	err := c.tr.Call(ctx, "ListWorkers", nil, &out)
	return out, err
}

// ── 6. ExecutionBackend Cross-Language Client ──

type ExecutionBackendClient struct {
	tr Transport
}

func NewExecutionBackend(cfg spi.Config) (spi.ExecutionBackend, error) {
	tr, err := NewTransport(cfg.Endpoint, cfg)
	if err != nil {
		return nil, err
	}
	return &ExecutionBackendClient{tr: tr}, nil
}

func (c *ExecutionBackendClient) Probe(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	err := c.tr.Call(ctx, "Probe", nil, &out)
	return out, err
}

func (c *ExecutionBackendClient) Create(sandboxID string, generation int64, uid int) (*spi.LocalSandbox, error) {
	var out spi.LocalSandbox
	err := c.tr.Call(context.Background(), "Create", map[string]any{
		"sandbox_id": sandboxID, "generation": generation, "uid": uid,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *ExecutionBackendClient) Get(sandboxID string, generation int64) (*spi.LocalSandbox, error) {
	var out spi.LocalSandbox
	err := c.tr.Call(context.Background(), "Get", map[string]any{
		"sandbox_id": sandboxID, "generation": generation,
	}, &out)
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *ExecutionBackendClient) Execute(ctx context.Context, sb *spi.LocalSandbox, req spi.ExecRequest) (spi.ExecResult, error) {
	var out spi.ExecResult
	err := c.tr.Call(ctx, "Execute", map[string]any{"sandbox": sb, "request": req}, &out)
	return out, err
}

func (c *ExecutionBackendClient) Cancel(sandboxID, execID string) bool {
	var out bool
	_ = c.tr.Call(context.Background(), "Cancel", map[string]any{"sandbox_id": sandboxID, "exec_id": execID}, &out)
	return out
}

func (c *ExecutionBackendClient) Destroy(sandboxID string, deleteFiles bool) error {
	return c.tr.Call(context.Background(), "Destroy", map[string]any{
		"sandbox_id": sandboxID, "delete_files": deleteFiles,
	}, nil)
}

func (c *ExecutionBackendClient) Suspend(ctx context.Context, sandboxID string, generation int64, snapshot bool) (map[string]any, error) {
	var out map[string]any
	err := c.tr.Call(ctx, "Suspend", map[string]any{
		"sandbox_id": sandboxID, "generation": generation, "snapshot": snapshot,
	}, &out)
	return out, err
}

func (c *ExecutionBackendClient) Resume(ctx context.Context, sandboxID string, generation int64, uid int, restore string) (*spi.LocalSandbox, string, error) {
	var out struct {
		Sandbox *spi.LocalSandbox `json:"sandbox"`
		Source  string            `json:"source"`
	}
	err := c.tr.Call(ctx, "Resume", map[string]any{
		"sandbox_id": sandboxID, "generation": generation, "uid": uid, "restore": restore,
	}, &out)
	return out.Sandbox, out.Source, err
}

func (c *ExecutionBackendClient) ReadFile(sb *spi.LocalSandbox, rawPath string) (string, error) {
	var out string
	err := c.tr.Call(context.Background(), "ReadFile", map[string]any{"sandbox": sb, "path": rawPath}, &out)
	return out, err
}

func (c *ExecutionBackendClient) WriteFile(sb *spi.LocalSandbox, rawPath, contentB64 string) error {
	return c.tr.Call(context.Background(), "WriteFile", map[string]any{
		"sandbox": sb, "path": rawPath, "content_base64": contentB64,
	}, nil)
}

func (c *ExecutionBackendClient) ListDirectory(sb *spi.LocalSandbox, rawPath string, limit, offset int) ([]spi.FileEntry, int, bool, error) {
	var out struct {
		Entries []spi.FileEntry `json:"entries"`
		Total   int             `json:"total"`
		HasMore bool            `json:"has_more"`
	}
	err := c.tr.Call(context.Background(), "ListDirectory", map[string]any{
		"sandbox": sb, "path": rawPath, "limit": limit, "offset": offset,
	}, &out)
	return out.Entries, out.Total, out.HasMore, err
}

func (c *ExecutionBackendClient) MakeDirectory(sb *spi.LocalSandbox, rawPath string, parents bool) error {
	return c.tr.Call(context.Background(), "MakeDirectory", map[string]any{
		"sandbox": sb, "path": rawPath, "parents": parents,
	}, nil)
}

func (c *ExecutionBackendClient) DeletePath(sb *spi.LocalSandbox, rawPath string, recursive bool) error {
	return c.tr.Call(context.Background(), "DeletePath", map[string]any{
		"sandbox": sb, "path": rawPath, "recursive": recursive,
	}, nil)
}

func (c *ExecutionBackendClient) MovePath(sb *spi.LocalSandbox, sourcePath, destPath string, overwrite bool) error {
	return c.tr.Call(context.Background(), "MovePath", map[string]any{
		"sandbox": sb, "source": sourcePath, "destination": destPath, "overwrite": overwrite,
	}, nil)
}

func (c *ExecutionBackendClient) DiskStatus() map[string]any {
	var out map[string]any
	if err := c.tr.Call(context.Background(), "DiskStatus", nil, &out); err == nil && len(out) > 0 {
		return out
	}
	return map[string]any{"available": true, "total_bytes": int64(0), "used_bytes": int64(0), "free_bytes": int64(0), "used_percent": 0}
}

func (c *ExecutionBackendClient) RunningSessionsCount() int {
	var out int
	_ = c.tr.Call(context.Background(), "RunningSessionsCount", nil, &out)
	return out
}

func (c *ExecutionBackendClient) RunningExecsCount() int {
	var out int
	_ = c.tr.Call(context.Background(), "RunningExecsCount", nil, &out)
	return out
}

func (c *ExecutionBackendClient) Shutdown() {
	_ = c.tr.Call(context.Background(), "Shutdown", nil, nil)
	_ = c.tr.Close()
}
