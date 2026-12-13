package models

import (
	"encoding/json"
	"time"
)

const (
	AuditHistoryRetentionDays = 15
	AuditHistoryMaxEntries    = 256
	AuditHistoryMaxBytes      = 64 * 1024
)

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

// ExecRecord represents a row from agent_sandbox_exec.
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

// WorkerRow represents a row from agent_sandbox_worker.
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

// UtcNow returns current time in UTC truncated to microseconds (matching Python naive UTC precision).
func UtcNow() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

// FormatUTC returns RFC3339Nano/ISO8601 string ending in "Z", or nil.
func FormatUTC(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format("2006-01-02T15:04:05.999999Z")
	return &s
}

// ParseTimestamp parses ISO8601/RFC3339 timestamps (with Z or +00:00 or SQLite space format).
func ParseTimestamp(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999",
		"2006-01-02 15:04:05.999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// BoundedLifecycleHistory filters expired entries, appends optional event, and enforces count and byte caps.
func BoundedLifecycleHistory(raw []byte, event *LifecycleAuditEntry, now time.Time) []LifecycleAuditEntry {
	if now.IsZero() {
		now = UtcNow()
	}
	cutoff := now.UTC().Add(-AuditHistoryRetentionDays * 24 * time.Hour)
	var parsed []LifecycleAuditEntry
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	history := make([]LifecycleAuditEntry, 0, len(parsed)+1)
	for _, item := range parsed {
		ts, ok := ParseTimestamp(item.ReleasedAt)
		if !ok || ts.Before(cutoff) {
			continue
		}
		history = append(history, item)
	}
	if event != nil {
		history = append(history, *event)
	}
	if len(history) > AuditHistoryMaxEntries {
		history = history[len(history)-AuditHistoryMaxEntries:]
	}
	for len(history) > 0 {
		b, err := json.Marshal(history)
		if err == nil && len(b) <= AuditHistoryMaxBytes {
			break
		}
		history = history[1:]
	}
	return history
}

// CompletedLifecycle builds the LifecycleAuditEntry for a route being released/reassigned.
func CompletedLifecycle(r *Route, releasedAt time.Time, reason, releasedBy string) LifecycleAuditEntry {
	var start *time.Time
	switch {
	case r.ReadyAt != nil:
		start = r.ReadyAt
	case r.GenerationStartedAt != nil:
		start = r.GenerationStartedAt
	default:
		start = r.CreatedAt
	}
	var lifetimeMS int64
	if start != nil {
		diff := releasedAt.UTC().Sub(start.UTC()).Milliseconds()
		if diff > 0 {
			lifetimeMS = diff
		}
	}
	startedAt := r.GenerationStartedAt
	if startedAt == nil {
		startedAt = r.CreatedAt
	}
	rel := releasedAt.UTC().Format("2006-01-02T15:04:05.999999Z")
	return LifecycleAuditEntry{
		Generation:    r.Generation,
		StartedAt:     FormatUTC(startedAt),
		CreatedBy:     r.GenerationCreatedBy,
		ReadyAt:       FormatUTC(r.ReadyAt),
		ReleasedAt:    rel,
		ReleaseReason: reason,
		ReleasedBy:    releasedBy,
		LifetimeMS:    lifetimeMS,
	}
}
