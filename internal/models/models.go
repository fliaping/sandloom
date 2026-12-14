package models

import (
	"encoding/json"
	"time"

	"github.com/fliaping/sandloom/pkg/spi"
)

const (
	AuditHistoryRetentionDays = 15
	AuditHistoryMaxEntries    = 256
	AuditHistoryMaxBytes      = 64 * 1024
)

// Aliased to pkg/spi so external Go plugins and internal packages share identical types with zero conversion overhead.
type (
	LifecycleAuditEntry = spi.LifecycleAuditEntry
	Route               = spi.Route
	ExecRecord          = spi.ExecRecord
	WorkerRow           = spi.WorkerRow
)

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
