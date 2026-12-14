package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/fliaping/sandloom/internal/blobstore"
	"github.com/fliaping/sandloom/internal/config"
	"github.com/fliaping/sandloom/internal/dormant"
	"github.com/fliaping/sandloom/internal/models"
	"github.com/fliaping/sandloom/internal/preflight"
	"github.com/fliaping/sandloom/internal/registry"
	"github.com/fliaping/sandloom/internal/runtime"
	"github.com/fliaping/sandloom/internal/storage"
	"github.com/fliaping/sandloom/internal/templates"
	"github.com/fliaping/sandloom/internal/workspace"
	"github.com/fliaping/sandloom/pkg/spi"
)

const (
	SystemReaperActor = "system:orphan-reaper"
	auditPruneEvery   = time.Hour
)

var routeGoneCodes = map[string]struct{}{
	"STALE_SANDBOX_GENERATION": {},
	"STALE_SANDBOX_ROUTE":      {},
}

// RouteResponse matches Python schemas.RouteResponse 1:1.
type RouteResponse struct {
	SandboxID      string `json:"sandbox_id"`
	WorkerID       string `json:"worker_id"`
	WorkerEpoch    string `json:"worker_epoch"`
	WorkerEndpoint string `json:"worker_endpoint"`
	Generation     int64  `json:"generation"`
	SandboxUID     int    `json:"sandbox_uid"`
	Status         string `json:"status"`
	StorageMode    string `json:"storage_mode"`
}

// SuspendResponse matches Python schemas.SuspendResponse 1:1.
type SuspendResponse struct {
	SandboxID     string  `json:"sandbox_id"`
	Generation    int64   `json:"generation"`
	Status        string  `json:"status"`
	Snapshot      bool    `json:"snapshot"`
	Suspended     bool    `json:"suspended"`
	RetainedUntil *string `json:"retained_until"`
}

// ResumeResponse matches Python schemas.ResumeResponse 1:1.
type ResumeResponse struct {
	RouteResponse
	Resumed         bool   `json:"resumed"`
	WorkspaceSource string `json:"workspace_source"`
}

// SandboxAuditResponse matches Python schemas.SandboxAuditResponse 1:1.
type SandboxAuditResponse struct {
	SandboxID              string                       `json:"sandbox_id"`
	WorkspaceScopeID       string                       `json:"workspace_scope_id"`
	Generation             int64                        `json:"generation"`
	Status                 string                       `json:"status"`
	FirstCreatedAt         *string                      `json:"first_created_at"`
	GenerationStartedAt    *string                      `json:"generation_started_at"`
	GenerationCreatedBy    *string                      `json:"generation_created_by"`
	ReadyAt                *string                      `json:"ready_at"`
	LastActiveAt           *string                      `json:"last_active_at"`
	ActiveDurationMS       *int64                       `json:"active_duration_ms"`
	LastReleasedGeneration *int64                       `json:"last_released_generation"`
	LastReleasedAt         *string                      `json:"last_released_at"`
	LastReleaseReason      *string                      `json:"last_release_reason"`
	LastReleasedBy         *string                      `json:"last_released_by"`
	LastLifetimeMS         *int64                       `json:"last_lifetime_ms"`
	LifecycleCount         int                          `json:"lifecycle_count"`
	TotalLifetimeMS        int64                        `json:"total_lifetime_ms"`
	HistoryRetentionDays   int                          `json:"history_retention_days"`
	HistoryMaxEntries      int                          `json:"history_max_entries"`
	HistoryMaxBytes        int                          `json:"history_max_bytes"`
	History                []models.LifecycleAuditEntry `json:"history"`
}

// RouteAudit converts a Route into SandboxAuditResponse.
func RouteAudit(r *models.Route) SandboxAuditResponse {
	start := r.ReadyAt
	if start == nil {
		start = r.GenerationStartedAt
	}
	if start == nil {
		start = r.CreatedAt
	}
	var activeMS *int64
	if r.Status != "RELEASED" && start != nil {
		d := time.Now().UTC().Sub(start.UTC()).Milliseconds()
		if d < 0 {
			d = 0
		}
		activeMS = &d
	}
	hist := r.LifecycleHistory
	if hist == nil {
		hist = []models.LifecycleAuditEntry{}
	}
	return SandboxAuditResponse{
		SandboxID:              r.SandboxID,
		WorkspaceScopeID:       r.WorkspaceScopeID,
		Generation:             r.Generation,
		Status:                 r.Status,
		FirstCreatedAt:         models.FormatUTC(r.CreatedAt),
		GenerationStartedAt:    models.FormatUTC(r.GenerationStartedAt),
		GenerationCreatedBy:    r.GenerationCreatedBy,
		ReadyAt:                models.FormatUTC(r.ReadyAt),
		LastActiveAt:           models.FormatUTC(r.LastActiveAt),
		ActiveDurationMS:       activeMS,
		LastReleasedGeneration: r.LastReleasedGeneration,
		LastReleasedAt:         models.FormatUTC(r.LastReleasedAt),
		LastReleaseReason:      r.LastReleaseReason,
		LastReleasedBy:         r.LastReleasedBy,
		LastLifetimeMS:         r.LastLifetimeMS,
		LifecycleCount:         r.LifecycleCount,
		TotalLifetimeMS:        r.TotalLifetimeMS,
		HistoryRetentionDays:   models.AuditHistoryRetentionDays,
		HistoryMaxEntries:      models.AuditHistoryMaxEntries,
		HistoryMaxBytes:        models.AuditHistoryMaxBytes,
		History:                hist,
	}
}

// ExecFromRecord converts a stored ExecRecord into an ExecResult.
func ExecFromRecord(rec *models.ExecRecord) runtime.ExecResult {
	var dur *int64
	if rec.StartedAt != nil && rec.FinishedAt != nil {
		d := rec.FinishedAt.Sub(*rec.StartedAt).Milliseconds()
		if d < 0 {
			d = 0
		}
		dur = &d
	}
	return runtime.ExecResult{
		ExecID:     rec.ExecID,
		Status:     rec.Status,
		ExitCode:   rec.ExitCode,
		Stdout:     rec.StdoutText,
		Stderr:     rec.StderrText,
		DurationMS: dur,
		Truncated:  rec.Truncated,
	}
}

// SandboxService coordinates Control Plane routing, fencing, lifecycle, and local worker execution.
type SandboxService struct {
	Settings         *config.Settings
	Database         storage.MetadataStore
	Registry         registry.Registry
	Runtime          runtime.Runtime
	CredentialBroker spi.CredentialBroker
	TemplateCatalog  *templates.Catalog
	WorkerEpoch      string
	WorkerID         string
	Capabilities     map[string]any

	httpClient *http.Client

	mu               sync.Mutex
	lastHeartbeatAt  time.Time
	lastAuditPruneAt time.Time
	lastTouch        sync.Map // key: sandboxID -> int64 unix nanos
	ReaperStatus     map[string]any
	stopCh           chan struct{}
	wg               sync.WaitGroup
}

func New(settings *config.Settings, db storage.MetadataStore, reg registry.Registry, rt runtime.Runtime, store blobstore.ObjectStore) *SandboxService {
	transport := &http.Transport{
		MaxIdleConns:        512,
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     90 * time.Second,
	}
	return &SandboxService{
		Settings:        settings,
		Database:        db,
		Registry:        reg,
		Runtime:         rt,
		TemplateCatalog: templates.NewCatalog(filepath.Join(settings.TemplateCacheRoot(), "catalog.json"), store),
		WorkerEpoch:     strings.ReplaceAll(uuid.NewString(), "-", ""),
		WorkerID:        fmt.Sprintf("%s-%d", settings.AdvertiseHost, settings.Port),
		Capabilities:    map[string]any{},
		httpClient:      &http.Client{Transport: transport},
		ReaperStatus: map[string]any{
			"last_run_at":        nil,
			"last_released":      0,
			"released_total":     0,
			"failures_total":     0,
			"already_gone_total": 0,
		},
		stopCh: make(chan struct{}),
	}
}

func (s *SandboxService) Start(ctx context.Context) error {
	if err := os.MkdirAll(s.Settings.WorkspaceRoot(), 0o755); err != nil {
		return err
	}
	if _, err := preflight.ValidateRuntimeEnvironment(s.Settings); err != nil {
		return err
	}
	if s.TemplateCatalog.ObjectStore != nil {
		_ = s.TemplateCatalog.ObjectStore.EnsureBucket(ctx)
	}
	caps, err := s.Runtime.Probe(ctx)
	if err != nil {
		return err
	}
	s.Capabilities = caps
	if err := s.Heartbeat(ctx); err != nil {
		return err
	}
	preflight.WriteStartupMarker(
		s.Settings.StartupLogPath,
		"success",
		fmt.Sprintf("ready,worker_id=%s,port=%d", s.WorkerID, s.Settings.Port),
	)
	s.wg.Add(2)
	go s.heartbeatLoop()
	go s.maintenanceLoop()
	return nil
}

func (s *SandboxService) Stop(ctx context.Context) {
	select {
	case <-s.stopCh:
	default:
		close(s.stopCh)
	}
	s.wg.Wait()
	s.Runtime.Shutdown()
	_ = s.Database.UpsertWorker(ctx, s.WorkerID, s.WorkerEpoch, s.Settings.WorkerEndpoint(), "OFFLINE", s.Runtime.RunningSessionsCount())
	_ = s.Registry.Unregister(ctx, s.WorkerID)
}

func (s *SandboxService) Healthy() bool {
	s.mu.Lock()
	last := s.lastHeartbeatAt
	s.mu.Unlock()
	if last.IsZero() {
		return false
	}
	return time.Since(last) < time.Duration(s.Settings.HeartbeatTTLSeconds)*time.Second
}

func (s *SandboxService) Heartbeat(ctx context.Context) error {
	disk := s.Runtime.DiskStatus()
	status := "DRAINING"
	if avail, _ := disk["available"].(bool); avail {
		status = "ACTIVE"
	}
	running := s.Runtime.RunningSessionsCount()
	payload := registry.WorkerInfo{
		ObservedAt:                 time.Now().UnixMilli(),
		MaxParallelExecsPerSandbox: s.Settings.MaxParallelExecsPerSandbox,
		WorkerID:                   s.WorkerID,
		WorkerEpoch:                s.WorkerEpoch,
		Endpoint:                   s.Settings.WorkerEndpoint(),
		Status:                     status,
		Capacity:                   s.Settings.WorkerCapacity,
		RunningSessions:            running,
		RunningExecs:               s.Runtime.RunningExecsCount(),
		ProfileID:                  s.Settings.ProfileID,
		ProfileHash:                s.Settings.ProfileHash,
		Capabilities:               s.Capabilities,
		Disk:                       disk,
	}
	if err := s.Registry.Heartbeat(ctx, payload); err != nil {
		return err
	}
	if err := s.Database.UpsertWorker(ctx, s.WorkerID, s.WorkerEpoch, s.Settings.WorkerEndpoint(), status, running); err != nil {
		return err
	}
	s.mu.Lock()
	s.lastHeartbeatAt = time.Now()
	s.mu.Unlock()
	return nil
}

func (s *SandboxService) heartbeatLoop() {
	defer s.wg.Done()
	interval := time.Duration(s.Settings.HeartbeatIntervalSeconds * float64(time.Second))
	if interval < 100*time.Millisecond {
		interval = 100 * time.Millisecond
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = s.Heartbeat(ctx)
			cancel()
		}
	}
}

func (s *SandboxService) maintenanceLoop() {
	defer s.wg.Done()
	interval := time.Duration(s.Settings.MaintenanceIntervalSeconds * float64(time.Second))
	if interval < time.Second {
		interval = time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-t.C:
			s.runMaintenance(context.Background())
		}
	}
}

func (s *SandboxService) runMaintenance(ctx context.Context) {
	s.Runtime.CleanupTrash()
	_ = s.Runtime.PruneTemplateCache()

	routes, err := s.Database.ListReapableRoutes(
		ctx,
		s.Settings.IdleTTLSeconds,
		s.Settings.OrphanReleaseGraceSeconds,
		s.Settings.OrphanRunningGraceSeconds,
		s.Settings.OrphanReaperBatchSize,
	)
	released, gone := 0, 0
	if err == nil {
		for _, r := range routes {
			var rerr error
			if r.Status == "RUNNING" {
				wid := ""
				if r.WorkerID != nil {
					wid = *r.WorkerID
				}
				w, _ := s.Registry.Get(ctx, wid)
				if w != nil && r.WorkerEpoch != nil && w.WorkerID == wid && w.WorkerEpoch == *r.WorkerEpoch {
					continue
				}
				ok, berr := s.Database.BeginWorkerLostRelease(ctx, r)
				if berr != nil || !ok {
					continue
				}
				rerr = s.finishRelease(ctx, r, "WORKER_LOST", SystemReaperActor)
			} else {
				reason := "IDLE_TIMEOUT"
				if r.Status == "RELEASING" {
					reason = "RELEASE_RETRY"
				}
				rerr = s.Release(ctx, r, reason, SystemReaperActor)
			}
			if rerr == nil {
				released++
			} else if _, isGone := routeGoneCodes[rerr.Error()]; isGone {
				gone++
			} else {
				s.incReaper("failures_total", 1)
			}
		}
	}

	dr, dg := s.reclaimDormant(ctx)
	released += dr
	gone += dg
	s.reclaimOrphanWorkspaces(ctx)

	s.mu.Lock()
	s.ReaperStatus["last_run_at"] = time.Now().UTC().Format(time.RFC3339Nano)
	s.ReaperStatus["last_released"] = released
	s.ReaperStatus["released_total"] = asInt(s.ReaperStatus["released_total"]) + released
	s.ReaperStatus["last_already_gone"] = gone
	s.ReaperStatus["already_gone_total"] = asInt(s.ReaperStatus["already_gone_total"]) + gone
	needPrune := s.lastAuditPruneAt.IsZero() || time.Since(s.lastAuditPruneAt) >= auditPruneEvery
	if needPrune {
		s.lastAuditPruneAt = time.Now()
	}
	s.mu.Unlock()

	if needPrune {
		if n, err := s.Database.PruneLifecycleHistory(ctx); err == nil {
			s.mu.Lock()
			s.ReaperStatus["audit_history_pruned_rows"] = n
			s.mu.Unlock()
		}
		totalExecs := 0
		for {
			n, err := s.Database.PruneExecHistory(ctx, models.AuditHistoryRetentionDays)
			if err != nil || n == 0 {
				break
			}
			totalExecs += n
		}
		s.mu.Lock()
		s.ReaperStatus["exec_history_pruned_rows"] = totalExecs
		s.mu.Unlock()
	}
}

func (s *SandboxService) incReaper(key string, delta int) {
	s.mu.Lock()
	s.ReaperStatus[key] = asInt(s.ReaperStatus[key]) + delta
	s.mu.Unlock()
}

func asInt(v any) int {
	if i, ok := v.(int); ok {
		return i
	}
	return 0
}

func (s *SandboxService) reclaimDormant(ctx context.Context) (int, int) {
	// Adopt forgotten dormant dirs on this worker and evict under disk pressure.
	for _, sid := range s.Runtime.LocalWorkspaceIDs() {
		r, err := s.Database.FindRoute(ctx, sid)
		if err != nil || r == nil || r.Status != "SUSPENDED" {
			continue
		}
		if r.WorkerID == nil || *r.WorkerID != s.WorkerID {
			continue
		}
		hasSnap := s.dormantSnapshotExists(ctx, sid)
		suspAt := float64(time.Now().Unix())
		if r.LastActiveAt != nil {
			suspAt = float64(r.LastActiveAt.Unix())
		}
		s.Runtime.AdoptDormant(sid, r.Generation, r.SandboxUID, suspAt, hasSnap)
	}
	if evicted := s.Runtime.ReclaimDormantDisk(); len(evicted) > 0 {
		s.incReaper("dormant_evicted_total", len(evicted))
	}

	routes, err := s.Database.ListDormantRoutesToReclaim(
		ctx,
		s.Settings.SuspendedRetentionSeconds,
		s.Settings.OrphanReleaseGraceSeconds,
		s.Settings.OrphanReaperBatchSize,
	)
	if err != nil {
		return 0, 0
	}
	released, gone := 0, 0
	for _, r := range routes {
		if r.Status == "SUSPENDING" {
			_, _ = s.finishSuspend(ctx, r)
			continue
		}
		if err := s.Release(ctx, r, "SUSPEND_EXPIRED", SystemReaperActor); err != nil {
			if _, isGone := routeGoneCodes[err.Error()]; isGone {
				gone++
			} else {
				s.incReaper("failures_total", 1)
			}
			continue
		}
		released++
	}
	return released, gone
}

func (s *SandboxService) reclaimOrphanWorkspaces(ctx context.Context) {
	if s.Settings.OrphanDormantDirTTLSeconds <= 0 || s.Settings.SharedRoot != "" {
		return
	}
	ids := s.Runtime.LocalWorkspaceIDs()
	if len(ids) == 0 {
		return
	}
	var orphaned []string
	for _, sid := range ids {
		r, err := s.Database.FindRoute(ctx, sid)
		if err != nil {
			continue
		}
		if r == nil || r.Status == "RELEASED" || r.WorkerID == nil || *r.WorkerID != s.WorkerID {
			orphaned = append(orphaned, sid)
		}
	}
	s.Runtime.ReclaimOrphanWorkspaces(orphaned, s.Settings.OrphanDormantDirTTLSeconds)
}

// ── Route Validation & Proxy ──

func (s *SandboxService) ValidateLocalRoute(ctx context.Context, sandboxID string, generation int64, allowReleasing, allowDormant bool) (*models.Route, error) {
	r, err := s.Database.FindRoute(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if r == nil ||
		r.WorkerID == nil || *r.WorkerID != s.WorkerID ||
		r.WorkerEpoch == nil || *r.WorkerEpoch != s.WorkerEpoch ||
		r.Generation != generation ||
		r.Status == "RELEASED" ||
		(!allowReleasing && r.Status == "RELEASING") {
		return nil, errors.New("STALE_SANDBOX_ROUTE")
	}
	if !allowDormant && (r.Status == "SUSPENDING" || r.Status == "SUSPENDED") {
		return nil, errors.New("SANDBOX_SUSPENDED")
	}
	return r, nil
}

type ProxyResult struct {
	StatusCode  int
	ContentType string
	Body        []byte
}

// TouchRouteDebounced coalesces route last_active_at DB writes to at most once
// per second per sandbox while keeping idle-TTL tracking accurate.
func (s *SandboxService) TouchRouteDebounced(ctx context.Context, sandboxID string, generation int64) {
	now := time.Now().UnixNano()
	if prev, ok := s.lastTouch.Load(sandboxID); ok {
		if now-prev.(int64) < int64(time.Second) {
			return
		}
	}
	s.lastTouch.Store(sandboxID, now)
	_ = s.Database.TouchRoute(ctx, sandboxID, generation)
}

// ResolveLocalOwner checks route ownership and reports whether this worker owns
// the sandbox locally (allowing direct in-process dispatch without loopback TCP).
func (s *SandboxService) ResolveLocalOwner(ctx context.Context, sandboxID string, generation int64) (*models.Route, bool, error) {
	r, err := s.Database.FindRoute(ctx, sandboxID)
	if err != nil {
		return nil, false, err
	}
	if r == nil || r.Generation != generation || r.Status == "RELEASED" || r.Status == "RELEASING" {
		return nil, false, errors.New("STALE_SANDBOX_ROUTE")
	}
	if r.Status == "SUSPENDING" || r.Status == "SUSPENDED" {
		return nil, false, errors.New("SANDBOX_SUSPENDED")
	}
	if r.WorkerID == nil || r.WorkerEpoch == nil {
		return nil, false, errors.New("STALE_SANDBOX_ROUTE")
	}
	if *r.WorkerID == s.WorkerID && *r.WorkerEpoch == s.WorkerEpoch {
		return r, true, nil
	}
	return r, false, nil
}

func (s *SandboxService) ProxyToWorker(
	ctx context.Context,
	sandboxID string,
	generation int64,
	method, internalPath string,
	jsonBody any,
	params url.Values,
	timeout time.Duration,
) (*ProxyResult, error) {
	r, err := s.Database.FindRoute(ctx, sandboxID)
	if err != nil {
		return nil, err
	}
	if r == nil || r.Generation != generation || r.Status == "RELEASED" || r.Status == "RELEASING" {
		return nil, errors.New("STALE_SANDBOX_ROUTE")
	}
	if r.Status == "SUSPENDING" || r.Status == "SUSPENDED" {
		return nil, errors.New("SANDBOX_SUSPENDED")
	}
	if r.WorkerID == nil || r.WorkerEpoch == nil {
		return nil, errors.New("STALE_SANDBOX_ROUTE")
	}
	w, err := s.Registry.Get(ctx, *r.WorkerID)
	if err != nil || w == nil || w.WorkerID != *r.WorkerID || w.WorkerEpoch != *r.WorkerEpoch {
		return nil, errors.New("STALE_SANDBOX_ROUTE")
	}
	res, err := s.doWorkerHTTP(ctx, w, method, internalPath, r.Generation, jsonBody, params, timeout)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		s.TouchRouteDebounced(ctx, sandboxID, generation)
	}
	return res, nil
}

func (s *SandboxService) doWorkerHTTP(
	ctx context.Context,
	w *registry.WorkerInfo,
	method, internalPath string,
	generation int64,
	jsonBody any,
	params url.Values,
	timeout time.Duration,
) (*ProxyResult, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var bodyReader io.Reader
	if jsonBody != nil {
		raw, err := json.Marshal(jsonBody)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	fullURL := strings.TrimRight(w.Endpoint, "/") + internalPath
	if len(params) > 0 {
		fullURL += "?" + params.Encode()
	}
	req, err := http.NewRequestWithContext(reqCtx, method, fullURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.Settings.InternalToken)
	req.Header.Set("X-Sandbox-Worker-ID", w.WorkerID)
	req.Header.Set("X-Sandbox-Generation", fmt.Sprintf("%d", generation))
	if jsonBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, errors.New("SANDBOX_WORKER_UNREACHABLE")
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.New("SANDBOX_WORKER_UNREACHABLE")
	}
	return &ProxyResult{
		StatusCode:  resp.StatusCode,
		ContentType: resp.Header.Get("Content-Type"),
		Body:        data,
	}, nil
}

// ── Resolve / Execute / Release / Suspend / Resume ──

func MakeRouteResponse(r *models.Route, w *registry.WorkerInfo) RouteResponse {
	return RouteResponse{
		SandboxID:      r.SandboxID,
		WorkerID:       w.WorkerID,
		WorkerEpoch:    w.WorkerEpoch,
		WorkerEndpoint: w.Endpoint,
		Generation:     r.Generation,
		SandboxUID:     r.SandboxUID,
		Status:         r.Status,
		StorageMode:    r.StorageMode,
	}
}

func (s *SandboxService) Resolve(ctx context.Context, sandboxID, workspaceScopeID, profile string) (RouteResponse, error) {
	if profile == "" {
		profile = "coding-default"
	}
	if profile != s.Settings.ProfileID {
		return RouteResponse{}, errors.New("SANDBOX_PROFILE_UNAVAILABLE")
	}
	r, err := s.Database.FindRoute(ctx, sandboxID)
	if err != nil {
		return RouteResponse{}, err
	}
	if r == nil {
		w, err := s.Registry.Select(ctx, s.Settings.ProfileHash, nil, "")
		if err != nil {
			return RouteResponse{}, err
		}
		r, err = s.Database.CreateRoute(ctx, sandboxID, workspaceScopeID, w)
		if err != nil {
			return RouteResponse{}, err
		}
	}
	if r.WorkspaceScopeID != workspaceScopeID {
		return RouteResponse{}, errors.New("SANDBOX_SCOPE_MISMATCH")
	}
	if r.ProfileID != profile {
		return RouteResponse{}, errors.New("SANDBOX_PROFILE_MISMATCH")
	}
	if r.Status == "SUSPENDING" || r.Status == "SUSPENDED" {
		resumed, err := s.Resume(ctx, sandboxID, "workspace:"+workspaceScopeID)
		if err != nil {
			return RouteResponse{}, err
		}
		return resumed.RouteResponse, nil
	}
	if r.ProfileHash != s.Settings.ProfileHash {
		cand, err := s.Registry.Select(ctx, s.Settings.ProfileHash, nil, "")
		if err != nil {
			return RouteResponse{}, err
		}
		r, err = s.Database.ReassignRoute(ctx, r, cand, s.Settings.ProfileHash, "PROFILE_UPGRADE", "workspace:"+workspaceScopeID)
		if err != nil {
			return RouteResponse{}, err
		}
	}
	wid := ""
	if r.WorkerID != nil {
		wid = *r.WorkerID
	}
	online, _ := s.Registry.Get(ctx, wid)
	if r.Status == "RELEASED" {
		cand := online
		if cand == nil {
			cand, err = s.Registry.Select(ctx, r.ProfileHash, nil, "")
			if err != nil {
				return RouteResponse{}, err
			}
		}
		r, err = s.Database.ReassignRoute(ctx, r, cand, "", "CLIENT_RELEASE", "workspace:"+workspaceScopeID)
		if err != nil {
			return RouteResponse{}, err
		}
		if r.WorkerID != nil {
			online, _ = s.Registry.Get(ctx, *r.WorkerID)
		}
	}
	if online == nil || r.WorkerEpoch == nil || online.WorkerEpoch != *r.WorkerEpoch {
		cand := online
		if cand == nil {
			cand, err = s.Registry.Select(ctx, r.ProfileHash, nil, "")
			if err != nil {
				return RouteResponse{}, err
			}
		}
		r, err = s.Database.ReassignRoute(ctx, r, cand, "", "WORKER_REASSIGNED", "workspace:"+workspaceScopeID)
		if err != nil {
			return RouteResponse{}, err
		}
		if r.WorkerID != nil {
			online, _ = s.Registry.Get(ctx, *r.WorkerID)
		}
		if online == nil || r.WorkerEpoch == nil || online.WorkerEpoch != *r.WorkerEpoch {
			return RouteResponse{}, errors.New("NO_SANDBOX_WORKER_AVAILABLE")
		}
	}
	return MakeRouteResponse(r, online), nil
}

func (s *SandboxService) Execute(
	ctx context.Context,
	sandboxID string,
	req runtime.ExecRequest,
	commandJSON string,
	sensitiveEnv map[string]string,
	background bool,
) (runtime.ExecResult, error) {
	if len(sensitiveEnv) > 0 {
		if s.CredentialBroker == nil {
			return runtime.ExecResult{}, &workspace.ClientError{Msg: "sensitive environment variables not supported without a credential broker"}
		}
		resolved, err := s.CredentialBroker.ResolveEnv(ctx, sandboxID, req.Generation, sensitiveEnv)
		if err != nil {
			return runtime.ExecResult{}, err
		}
		merged := make(map[string]string, len(req.Env)+len(resolved))
		for k, v := range req.Env {
			merged[k] = v
		}
		for k, v := range resolved {
			merged[k] = v
		}
		req.Env = merged
	}
	sb, err := s.Runtime.Get(sandboxID, req.Generation)
	if err != nil {
		return runtime.ExecResult{}, err
	}
	existing, err := s.Database.BeginExec(ctx, sandboxID, req.ExecID, req.Generation, s.WorkerID, commandJSON, req.ExecScope)
	if err != nil {
		return runtime.ExecResult{}, err
	}
	if existing != nil {
		return ExecFromRecord(existing), nil
	}
	if background {
		go func() {
			_, _ = s.runAndPersist(context.Background(), sandboxID, req, sb)
		}()
		return runtime.ExecResult{ExecID: req.ExecID, Status: "RUNNING"}, nil
	}
	return s.runAndPersist(ctx, sandboxID, req, sb)
}

func (s *SandboxService) runAndPersist(ctx context.Context, sandboxID string, req runtime.ExecRequest, sb *runtime.LocalSandbox) (runtime.ExecResult, error) {
	res, err := s.Runtime.Execute(ctx, sb, req)
	if err != nil {
		res = runtime.ExecResult{
			ExecID: req.ExecID,
			Status: "FAILED",
			Stderr: err.Error(),
		}
	}
	_ = s.Database.FinishExec(ctx, sandboxID, req.ExecID, res.Status, res.ExitCode, res.Stdout, res.Stderr, res.Truncated)
	return res, nil
}

func (s *SandboxService) Release(ctx context.Context, route *models.Route, reason, releasedBy string) error {
	if releasedBy == "" {
		releasedBy = "workspace:" + route.WorkspaceScopeID
	}
	ok, err := s.Database.BeginRelease(ctx, route.SandboxID, route.Generation)
	if err != nil || !ok {
		return err
	}
	return s.finishRelease(ctx, route, reason, releasedBy)
}

func (s *SandboxService) finishRelease(ctx context.Context, route *models.Route, reason, releasedBy string) error {
	var w *registry.WorkerInfo
	if route.WorkerID != nil {
		w, _ = s.Registry.Get(ctx, *route.WorkerID)
	}
	matches := w != nil && route.WorkerID != nil && route.WorkerEpoch != nil &&
		w.WorkerID == *route.WorkerID && w.WorkerEpoch == *route.WorkerEpoch

	if matches {
		params := url.Values{"generation": {fmt.Sprintf("%d", route.Generation)}}
		res, err := s.doWorkerHTTP(ctx, w, http.MethodDelete, "/internal/v1/sandboxes/"+route.SandboxID, route.Generation, nil, params, 15*time.Second)
		if err != nil {
			return err
		}
		if res.StatusCode >= 300 && res.StatusCode != 404 && res.StatusCode != 409 {
			return fmt.Errorf("worker destroy failed with status %d", res.StatusCode)
		}
	} else if route.StorageMode == "shared" || (route.WorkerID != nil && *route.WorkerID == s.WorkerID) {
		_, statErr := os.Stat(filepath.Join(s.Settings.WorkspaceRoot(), route.SandboxID))
		hadRoot := statErr == nil
		_ = s.Runtime.Destroy(route.SandboxID, true)
		if !hadRoot && s.Settings.WorkspaceBackend == "layerfs" && s.Settings.LayerfsPostgresURL != "" {
			s.Runtime.DeleteSharedLayerfsProject(route.SandboxID, route.SandboxUID)
		}
	} else if s.Settings.WorkspaceBackend == "layerfs" && s.Settings.LayerfsPostgresURL != "" {
		s.Runtime.DeleteSharedLayerfsProject(route.SandboxID, route.SandboxUID)
	}

	if err := s.Database.ReleaseRoute(ctx, route.SandboxID, route.Generation, reason, releasedBy); err != nil {
		return err
	}
	if route.Status == "SUSPENDING" || route.Status == "SUSPENDED" || route.Status == "RELEASING" {
		s.DeleteDormantSnapshot(ctx, route.SandboxID)
	}
	return nil
}

func (s *SandboxService) SnapshotOnSuspend(r *models.Route) (bool, error) {
	if r.StorageMode == "shared" || s.Settings.SuspendSnapshot == "never" {
		return false, nil
	}
	hasStore := s.TemplateCatalog.ObjectStore != nil
	if s.Settings.SuspendSnapshot == "always" && !hasStore {
		return false, errors.New("SANDBOX_SNAPSHOT_UNAVAILABLE")
	}
	return hasStore, nil
}

func (s *SandboxService) retainedUntil(r *models.Route) *string {
	if s.Settings.SuspendedRetentionSeconds <= 0 {
		return nil
	}
	start := time.Now().UTC()
	if r.LastActiveAt != nil {
		start = r.LastActiveAt.UTC()
	}
	t := start.Add(time.Duration(s.Settings.SuspendedRetentionSeconds) * time.Second)
	return models.FormatUTC(&t)
}

func (s *SandboxService) Suspend(ctx context.Context, sandboxID string, generation int64) (SuspendResponse, error) {
	r, err := s.Database.FindRoute(ctx, sandboxID)
	if err != nil {
		return SuspendResponse{}, err
	}
	if r == nil {
		return SuspendResponse{}, errors.New("SANDBOX_NOT_FOUND")
	}
	if r.Generation != generation {
		return SuspendResponse{}, errors.New("STALE_SANDBOX_GENERATION")
	}
	claimed, err := s.Database.BeginSuspend(ctx, sandboxID, generation)
	if err != nil {
		return SuspendResponse{}, err
	}
	if !claimed {
		return SuspendResponse{
			SandboxID: r.SandboxID, Generation: r.Generation, Status: r.Status,
			Snapshot: false, Suspended: false, RetainedUntil: s.retainedUntil(r),
		}, nil
	}
	snap, err := s.finishSuspend(ctx, r)
	if err != nil {
		return SuspendResponse{}, err
	}
	cur, _ := s.Database.FindRoute(ctx, sandboxID)
	if cur == nil {
		cur = r
	}
	return SuspendResponse{
		SandboxID: cur.SandboxID, Generation: cur.Generation, Status: cur.Status,
		Snapshot: snap, Suspended: true, RetainedUntil: s.retainedUntil(cur),
	}, nil
}

func (s *SandboxService) finishSuspend(ctx context.Context, r *models.Route) (bool, error) {
	var w *registry.WorkerInfo
	if r.WorkerID != nil {
		w, _ = s.Registry.Get(ctx, *r.WorkerID)
	}
	snapshot := false
	if w != nil && r.WorkerEpoch != nil && w.WorkerEpoch == *r.WorkerEpoch {
		timeout := time.Duration(s.Settings.TemplateSnapshotTimeoutSec)*time.Second + 60*time.Second
		res, err := s.doWorkerHTTP(ctx, w, http.MethodPost, "/internal/v1/sandboxes/"+r.SandboxID+"/suspend", r.Generation, map[string]any{"generation": r.Generation}, nil, timeout)
		if err != nil {
			return false, err
		}
		if res.StatusCode >= 300 {
			_ = s.Database.AbortSuspend(ctx, r.SandboxID, r.Generation)
			return false, errors.New(strings.TrimSpace(string(res.Body)))
		}
		var payload map[string]any
		if json.Unmarshal(res.Body, &payload) == nil {
			snapshot, _ = payload["snapshot"].(bool)
		}
	}
	if err := s.Database.FinishSuspend(ctx, r.SandboxID, r.Generation); err != nil {
		return false, err
	}
	return snapshot, nil
}

func (s *SandboxService) Resume(ctx context.Context, sandboxID, createdBy string) (ResumeResponse, error) {
	for range 3 {
		r, err := s.Database.FindRoute(ctx, sandboxID)
		if err != nil {
			return ResumeResponse{}, err
		}
		if r == nil {
			return ResumeResponse{}, errors.New("SANDBOX_NOT_FOUND")
		}
		if r.Status == "RELEASED" || r.Status == "RELEASING" {
			return ResumeResponse{}, errors.New("STALE_SANDBOX_ROUTE")
		}
		if r.Status == "SUSPENDING" {
			return ResumeResponse{}, errors.New("SANDBOX_SUSPEND_IN_PROGRESS")
		}
		if r.Status != "SUSPENDED" {
			return s.awakeResponse(ctx, r)
		}
		actor := createdBy
		if actor == "" {
			actor = "workspace:" + r.WorkspaceScopeID
		}
		w, bump, restore, err := s.resumePlan(ctx, r)
		if err != nil {
			return ResumeResponse{}, err
		}
		claimed, err := s.Database.BeginResume(ctx, r, w, bump, s.Settings.ProfileHash, actor)
		if err != nil {
			return ResumeResponse{}, err
		}
		if claimed == nil {
			continue
		}
		timeout := time.Duration(s.Settings.TemplateSnapshotTimeoutSec)*time.Second + 60*time.Second
		res, err := s.doWorkerHTTP(ctx, w, http.MethodPost, "/internal/v1/sandboxes/"+sandboxID+"/resume", claimed.Generation, map[string]any{
			"generation":   claimed.Generation,
			"sandbox_uid":  claimed.SandboxUID,
			"profile":      claimed.ProfileID,
			"worker_epoch": *claimed.WorkerEpoch,
			"restore":      restore,
		}, nil, timeout)
		if err != nil || res.StatusCode >= 300 {
			_ = s.Database.AbortResume(ctx, sandboxID, claimed.Generation)
			if err != nil {
				return ResumeResponse{}, err
			}
			return ResumeResponse{}, errors.New(strings.TrimSpace(string(res.Body)))
		}
		source := "reused"
		var payload map[string]any
		if json.Unmarshal(res.Body, &payload) == nil {
			if src, ok := payload["workspace_source"].(string); ok && src != "" {
				source = src
			}
		}
		cur, _ := s.Database.FindRoute(ctx, sandboxID)
		if cur == nil {
			cur = claimed
		}
		return ResumeResponse{
			RouteResponse:   MakeRouteResponse(cur, w),
			Resumed:         true,
			WorkspaceSource: source,
		}, nil
	}
	return ResumeResponse{}, errors.New("SANDBOX_BUSY_OR_STALE")
}

func (s *SandboxService) awakeResponse(ctx context.Context, r *models.Route) (ResumeResponse, error) {
	var w *registry.WorkerInfo
	if r.WorkerID != nil {
		w, _ = s.Registry.Get(ctx, *r.WorkerID)
	}
	if w == nil || r.WorkerEpoch == nil || w.WorkerEpoch != *r.WorkerEpoch {
		rr, err := s.Resolve(ctx, r.SandboxID, r.WorkspaceScopeID, r.ProfileID)
		if err != nil {
			return ResumeResponse{}, err
		}
		return ResumeResponse{RouteResponse: rr, Resumed: false, WorkspaceSource: "active"}, nil
	}
	return ResumeResponse{RouteResponse: MakeRouteResponse(r, w), Resumed: false, WorkspaceSource: "active"}, nil
}

func (s *SandboxService) resumePlan(ctx context.Context, r *models.Route) (*registry.WorkerInfo, bool, string, error) {
	ph := s.Settings.ProfileHash
	var orig *registry.WorkerInfo
	if r.WorkerID != nil {
		orig, _ = s.Registry.Get(ctx, *r.WorkerID)
	}
	if orig != nil && r.WorkerID != nil && orig.WorkerID == *r.WorkerID &&
		orig.Status == "ACTIVE" && orig.ProfileHash == ph && orig.RunningSessions < orig.Capacity {
		bump := r.WorkerEpoch == nil || orig.WorkerEpoch != *r.WorkerEpoch || r.ProfileHash != ph
		return orig, bump, "reuse", nil
	}
	if r.StorageMode == "shared" {
		w, err := s.Registry.Select(ctx, ph, nil, "")
		return w, true, "reuse", err
	}
	var excl map[string]struct{}
	if r.WorkerID != nil && *r.WorkerID != "" {
		excl = map[string]struct{}{*r.WorkerID: {}}
	}
	if s.Settings.WorkspaceBackend == "layerfs" && s.Settings.LayerfsPostgresURL != "" {
		cand, err := s.Registry.Select(ctx, ph, excl, "")
		if err != nil {
			return nil, false, "", err
		}
		restore := "layerfs"
		if s.dormantSnapshotExists(ctx, r.SandboxID) {
			restore = "snapshot"
		}
		return cand, true, restore, nil
	}
	if s.dormantSnapshotExists(ctx, r.SandboxID) {
		cand, err := s.Registry.Select(ctx, ph, excl, "")
		return cand, true, "snapshot", err
	}
	if orig != nil {
		return nil, false, "", errors.New("NO_SANDBOX_WORKER_AVAILABLE")
	}
	return nil, false, "", errors.New("SANDBOX_DORMANT_WORKSPACE_UNAVAILABLE")
}

func (s *SandboxService) dormantSnapshotExists(ctx context.Context, sandboxID string) bool {
	if s.TemplateCatalog.ObjectStore == nil {
		return false
	}
	m, err := dormant.ReadManifest(ctx, s.TemplateCatalog.ObjectStore, sandboxID)
	return err == nil && m != nil
}

func (s *SandboxService) DeleteDormantSnapshot(ctx context.Context, sandboxID string) {
	if s.TemplateCatalog.ObjectStore == nil {
		return
	}
	_, _ = dormant.DeleteSnapshot(ctx, s.TemplateCatalog.ObjectStore, sandboxID)
}

// ── Templates ──

func (s *SandboxService) TemplatesAreShared() bool {
	return s.TemplateCatalog.ObjectStore != nil
}

func (s *SandboxService) ListTemplates(ctx context.Context) ([]templates.Record, error) {
	return s.TemplateCatalog.List(ctx)
}

func (s *SandboxService) RemoveTemplate(ctx context.Context, name string) (bool, error) {
	return s.TemplateCatalog.Remove(ctx, name)
}

func (s *SandboxService) BuildTemplate(ctx context.Context, sandboxID string, generation int64, name, sourcePath, description string, labels map[string]string) (templates.Record, error) {
	sb, err := s.Runtime.Get(sandboxID, generation)
	if err != nil {
		return templates.Record{}, err
	}
	rec, err := s.Runtime.BuildTemplate(ctx, sb, name, sourcePath, description, labels)
	if err != nil {
		return templates.Record{}, err
	}
	return s.TemplateCatalog.Publish(ctx, rec)
}

func (s *SandboxService) AttachTemplates(ctx context.Context, sandboxID string, generation int64, refs []string) ([]map[string]any, error) {
	if _, err := s.Runtime.Get(sandboxID, generation); err != nil {
		return nil, err
	}
	records := make([]templates.Record, 0, len(refs))
	for _, raw := range refs {
		parsed, err := templates.ParseRef(raw)
		if err != nil {
			return nil, err
		}
		rec, err := s.TemplateCatalog.Resolve(ctx, parsed)
		if err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	return s.Runtime.AttachTemplates(ctx, sandboxID, records)
}
