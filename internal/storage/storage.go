package storage

import (
	"context"

	"github.com/fliaping/sandloom/internal/models"
	"github.com/fliaping/sandloom/internal/registry"
)

// MetadataStore defines the authoritative route, worker, exec, dormant, and fleet queries.
type MetadataStore interface {
	Connect(ctx context.Context) error
	Close() error
	Describe() map[string]string

	UpsertWorker(ctx context.Context, workerID, epoch, endpoint, status string, running int) error
	FindRoute(ctx context.Context, sandboxID string) (*models.Route, error)
	CreateRoute(ctx context.Context, sandboxID, workspaceScopeID string, worker *registry.WorkerInfo) (*models.Route, error)
	ReassignRoute(ctx context.Context, route *models.Route, worker *registry.WorkerInfo, profileHash, reason, createdBy string) (*models.Route, error)
	MarkRouteReady(ctx context.Context, sandboxID string, generation int64, workerID, workerEpoch string) error
	TouchRoute(ctx context.Context, sandboxID string, generation int64) error

	BeginRelease(ctx context.Context, sandboxID string, generation int64) (bool, error)
	ReleaseRoute(ctx context.Context, sandboxID string, generation int64, reason, releasedBy string) error
	BeginWorkerLostRelease(ctx context.Context, route *models.Route) (bool, error)

	BeginExec(ctx context.Context, sandboxID, execID string, generation int64, workerID, commandJSON string, execScope *string) (*models.ExecRecord, error)
	FinishExec(ctx context.Context, sandboxID, execID, status string, exitCode *int, stdout, stderr string, truncated bool) error
	GetExec(ctx context.Context, sandboxID, execID string) (*models.ExecRecord, error)

	// Dormant lifecycle transitions
	BeginSuspend(ctx context.Context, sandboxID string, generation int64) (bool, error)
	FinishSuspend(ctx context.Context, sandboxID string, generation int64) error
	AbortSuspend(ctx context.Context, sandboxID string, generation int64) error
	BeginResume(ctx context.Context, route *models.Route, worker *registry.WorkerInfo, bumpGeneration bool, profileHash, createdBy string) (*models.Route, error)
	AbortResume(ctx context.Context, sandboxID string, generation int64) error
	ListDormantRoutesToReclaim(ctx context.Context, retentionSeconds, suspendingGraceSeconds, limit int) ([]*models.Route, error)

	// Reaper & pruning
	ListReapableRoutes(ctx context.Context, idleTTL, releasingGrace, runningGrace, limit int) ([]*models.Route, error)
	PruneLifecycleHistory(ctx context.Context) (int, error)
	PruneExecHistory(ctx context.Context, olderThanDays int) (int, error)

	// Fleet queries
	ListRoutes(ctx context.Context, status, workspaceScopeID, workerID, search string, limit, offset int) ([]*models.Route, int, error)
	CountRoutesByStatus(ctx context.Context) (map[string]int, error)
	ListExecs(ctx context.Context, sandboxID, status string, limit, offset int) ([]*models.ExecRecord, int, error)
	ListWorkers(ctx context.Context) ([]*models.WorkerRow, error)
}
