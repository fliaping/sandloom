package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/fliaping/sandloom/internal/config"
)

const (
	snapshotMaxWorkers = 256
	snapshotNote       = "Only workers with a fresh heartbeat are counted. Sessions and commands use different units: command concurrency is capped per sandbox and free slots cannot be borrowed across sandboxes. Requests over the limit are rejected; there is no persistent command queue."
)

// WorkerInfo is the heartbeat payload stored in the registry.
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

// SnapshotWorker is the projected view returned in runtime_snapshot.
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

type SnapshotTotals struct {
	SessionCapacity            int `json:"session_capacity"`
	RunningSessions            int `json:"running_sessions"`
	RemainingSessions          int `json:"remaining_sessions"`
	RunningExecs               int `json:"running_execs"`
	ExistingSessionExecCap     int `json:"existing_session_exec_capacity"`
	ExistingSessionFreeExecs   int `json:"existing_session_free_execs"`
}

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

// Registry tracks live workers and picks least-loaded candidates.
type Registry interface {
	Heartbeat(ctx context.Context, payload WorkerInfo) error
	Unregister(ctx context.Context, workerID string) error
	Get(ctx context.Context, workerID string) (*WorkerInfo, error)
	Select(ctx context.Context, profileHash string, exclude map[string]struct{}, environment string) (*WorkerInfo, error)
	RuntimeSnapshot(ctx context.Context) (*RuntimeSnapshot, error)
	Close() error
}

// New creates a Memory or Redis worker registry according to settings.
func New(settings *config.Settings) (Registry, error) {
	switch settings.RegistryBackend {
	case "memory":
		return NewMemory(settings.HeartbeatTTLSeconds), nil
	case "redis":
		return NewRedis(settings.RedisURL, settings.RegistryNamespace, settings.HeartbeatTTLSeconds)
	default:
		return nil, fmt.Errorf("plugin %q in 'agent_sandbox.registries' is not installed", settings.RegistryBackend)
	}
}

func selectBest(workers []*WorkerInfo, profileHash string, exclude map[string]struct{}, environment string) (*WorkerInfo, error) {
	var best *WorkerInfo
	bestRatio := 2.0
	for _, item := range workers {
		if item == nil {
			continue
		}
		if _, skip := exclude[item.WorkerID]; skip {
			continue
		}
		if item.Status != "ACTIVE" {
			continue
		}
		if item.ProfileHash != profileHash {
			continue
		}
		if item.RunningSessions >= item.Capacity {
			continue
		}
		if environment != "" && item.Environment != environment {
			continue
		}
		capDenom := item.Capacity
		if capDenom < 1 {
			capDenom = 1
		}
		ratio := float64(item.RunningSessions) / float64(capDenom)
		if best == nil || ratio < bestRatio {
			best = item
			bestRatio = ratio
		}
	}
	if best == nil {
		return nil, errors.New("NO_SANDBOX_WORKER_AVAILABLE")
	}
	cp := *best
	return &cp, nil
}

func buildSnapshot(workers []SnapshotWorker, excluded int, truncated bool) *RuntimeSnapshot {
	if workers == nil {
		workers = []SnapshotWorker{}
	}
	var totals *SnapshotTotals
	if len(workers) > 0 {
		t := &SnapshotTotals{}
		for _, w := range workers {
			t.SessionCapacity += w.Capacity
			t.RunningSessions += w.RunningSessions
			if w.Status == "ACTIVE" && w.Capacity > w.RunningSessions {
				t.RemainingSessions += w.Capacity - w.RunningSessions
			}
			t.RunningExecs += w.RunningExecs
			t.ExistingSessionExecCap += w.RunningSessions * w.MaxParallelExecsPerSandbox
		}
		if t.ExistingSessionExecCap > t.RunningExecs {
			t.ExistingSessionFreeExecs = t.ExistingSessionExecCap - t.RunningExecs
		}
		totals = t
	}
	return &RuntimeSnapshot{
		Available:       true,
		Scope:           "observed_workers",
		Workers:         workers,
		ExcludedWorkers: excluded,
		Truncated:       truncated,
		Totals:          totals,
		QueueLength:     nil,
		Note:            snapshotNote,
	}
}

func projectWorker(w *WorkerInfo) SnapshotWorker {
	return SnapshotWorker{
		WorkerID:                   w.WorkerID,
		Status:                     w.Status,
		Capacity:                   w.Capacity,
		RunningSessions:            w.RunningSessions,
		RunningExecs:               w.RunningExecs,
		MaxParallelExecsPerSandbox: w.MaxParallelExecsPerSandbox,
		ObservedAt:                 w.ObservedAt,
		ProfileID:                  w.ProfileID,
	}
}

// ── In-memory registry ──

type memEntry struct {
	expiresAt time.Time
	info      WorkerInfo
}

type MemoryRegistry struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]memEntry
}

func NewMemory(ttlSeconds int) *MemoryRegistry {
	return &MemoryRegistry{
		ttl:     time.Duration(ttlSeconds) * time.Second,
		entries: make(map[string]memEntry),
	}
}

func (m *MemoryRegistry) pruneLocked(now time.Time) int {
	pruned := 0
	for k, v := range m.entries {
		if !v.expiresAt.After(now) {
			delete(m.entries, k)
			pruned++
		}
	}
	return pruned
}

func (m *MemoryRegistry) Heartbeat(_ context.Context, payload WorkerInfo) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[payload.WorkerID] = memEntry{
		expiresAt: time.Now().Add(m.ttl),
		info:      payload,
	}
	return nil
}

func (m *MemoryRegistry) Unregister(_ context.Context, workerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, workerID)
	return nil
}

func (m *MemoryRegistry) Get(_ context.Context, workerID string) (*WorkerInfo, error) {
	if workerID == "" {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(time.Now())
	e, ok := m.entries[workerID]
	if !ok {
		return nil, nil
	}
	cp := e.info
	return &cp, nil
}

func (m *MemoryRegistry) Select(_ context.Context, profileHash string, exclude map[string]struct{}, environment string) (*WorkerInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(time.Now())
	list := make([]*WorkerInfo, 0, len(m.entries))
	for _, e := range m.entries {
		cp := e.info
		list = append(list, &cp)
	}
	return selectBest(list, profileHash, exclude, environment)
}

func (m *MemoryRegistry) RuntimeSnapshot(_ context.Context) (*RuntimeSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	excluded := m.pruneLocked(time.Now())
	keys := make([]string, 0, len(m.entries))
	for k := range m.entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	truncated := len(keys) > snapshotMaxWorkers
	if truncated {
		keys = keys[:snapshotMaxWorkers]
	}
	workers := make([]SnapshotWorker, 0, len(keys))
	for _, k := range keys {
		info := m.entries[k].info
		workers = append(workers, projectWorker(&info))
	}
	return buildSnapshot(workers, excluded, truncated), nil
}

func (m *MemoryRegistry) Close() error { return nil }

// ── Redis registry ──

type RedisRegistry struct {
	client    *redis.Client
	namespace string
	ttl       time.Duration
}

func NewRedis(redisURL, namespace string, ttlSeconds int) (*RedisRegistry, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("invalid redis URL: %w", err)
	}
	return &RedisRegistry{
		client:    redis.NewClient(opts),
		namespace: namespace,
		ttl:       time.Duration(ttlSeconds) * time.Second,
	}, nil
}

func (r *RedisRegistry) setKey() string            { return r.namespace + ":workers" }
func (r *RedisRegistry) workerKey(id string) string { return r.namespace + ":worker:" + id }

func (r *RedisRegistry) Heartbeat(ctx context.Context, payload WorkerInfo) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	pipe := r.client.Pipeline()
	pipe.Set(ctx, r.workerKey(payload.WorkerID), raw, r.ttl)
	pipe.SAdd(ctx, r.setKey(), payload.WorkerID)
	_, err = pipe.Exec(ctx)
	return err
}

func (r *RedisRegistry) Unregister(ctx context.Context, workerID string) error {
	pipe := r.client.Pipeline()
	pipe.Del(ctx, r.workerKey(workerID))
	pipe.SRem(ctx, r.setKey(), workerID)
	_, err := pipe.Exec(ctx)
	return err
}

func (r *RedisRegistry) Get(ctx context.Context, workerID string) (*WorkerInfo, error) {
	if workerID == "" {
		return nil, nil
	}
	raw, err := r.client.Get(ctx, r.workerKey(workerID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var info WorkerInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func (r *RedisRegistry) Select(ctx context.Context, profileHash string, exclude map[string]struct{}, environment string) (*WorkerInfo, error) {
	ids, err := r.client.SMembers(ctx, r.setKey()).Result()
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, errors.New("NO_SANDBOX_WORKER_AVAILABLE")
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = r.workerKey(id)
	}
	vals, err := r.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	var stale []any
	workers := make([]*WorkerInfo, 0, len(ids))
	for i, v := range vals {
		if v == nil {
			stale = append(stale, ids[i])
			continue
		}
		str, ok := v.(string)
		if !ok {
			continue
		}
		var info WorkerInfo
		if json.Unmarshal([]byte(str), &info) == nil {
			workers = append(workers, &info)
		}
	}
	if len(stale) > 0 {
		_ = r.client.SRem(ctx, r.setKey(), stale...).Err()
	}
	return selectBest(workers, profileHash, exclude, environment)
}

func (r *RedisRegistry) RuntimeSnapshot(ctx context.Context) (*RuntimeSnapshot, error) {
	ids, err := r.client.SMembers(ctx, r.setKey()).Result()
	if err != nil {
		return nil, err
	}
	sort.Strings(ids)
	truncated := len(ids) > snapshotMaxWorkers
	if truncated {
		ids = ids[:snapshotMaxWorkers]
	}
	if len(ids) == 0 {
		return buildSnapshot(nil, 0, false), nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = r.workerKey(id)
	}
	vals, err := r.client.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	nowMS := time.Now().UnixMilli()
	ttlMS := r.ttl.Milliseconds()
	workers := make([]SnapshotWorker, 0, len(ids))
	excluded := 0
	for _, v := range vals {
		if v == nil {
			excluded++
			continue
		}
		str, ok := v.(string)
		if !ok {
			excluded++
			continue
		}
		var info WorkerInfo
		if json.Unmarshal([]byte(str), &info) != nil {
			excluded++
			continue
		}
		age := nowMS - info.ObservedAt
		if age < 0 || age >= ttlMS {
			excluded++
			continue
		}
		workers = append(workers, projectWorker(&info))
	}
	return buildSnapshot(workers, excluded, truncated), nil
}

func (r *RedisRegistry) Close() error {
	return r.client.Close()
}
