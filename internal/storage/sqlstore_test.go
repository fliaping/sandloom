package storage

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/fliaping/sandloom/internal/config"
	"github.com/fliaping/sandloom/internal/models"
	"github.com/fliaping/sandloom/internal/registry"
)

func newTestStore(t *testing.T) *SQLStore {
	t.Helper()
	s := config.Defaults()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	s.DatabaseURL = "sqlite:///" + dbPath
	store, err := NewSQLStore(s)
	if err != nil {
		t.Fatalf("NewSQLStore: %v", err)
	}
	if err := store.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestSQLStoreRouteLifecycleFencingAndSuspendResume(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)

	w1 := &registry.WorkerInfo{
		WorkerID:    "w1",
		WorkerEpoch: "ep1",
		Endpoint:    "http://127.0.0.1:8080",
		Status:      "ACTIVE",
		Capacity:    10,
		ProfileID:   "coding-default",
		ProfileHash: "hash1",
	}
	if err := store.UpsertWorker(ctx, w1.WorkerID, w1.WorkerEpoch, w1.Endpoint, w1.Status, 0); err != nil {
		t.Fatalf("UpsertWorker: %v", err)
	}

	route, err := store.CreateRoute(ctx, "sbx-1", "scope-1", w1)
	if err != nil {
		t.Fatalf("CreateRoute: %v", err)
	}
	if route.Generation != 1 || route.Status != "ASSIGNED" || route.SandboxUID < 20000 {
		t.Fatalf("unexpected created route: %+v", route)
	}

	// Duplicate sandbox_id creation is idempotent and returns the existing route.
	dup, err := store.CreateRoute(ctx, "sbx-1", "scope-1", w1)
	if err != nil || dup.SandboxID != route.SandboxID || dup.Generation != route.Generation {
		t.Fatalf("expected idempotent CreateRoute, got %+v err=%v", dup, err)
	}

	if err := store.MarkRouteReady(ctx, "sbx-1", 1, "w1", "ep1"); err != nil {
		t.Fatalf("MarkRouteReady: %v", err)
	}
	got, err := store.FindRoute(ctx, "sbx-1")
	if err != nil || got == nil || got.Status != "READY" {
		t.Fatalf("expected READY route, got %+v err=%v", got, err)
	}

	// Exec create + finish
	if _, err := store.BeginExec(ctx, "sbx-1", "ex-1", 1, "w1", `["echo","hi"]`, nil); err != nil {
		t.Fatalf("BeginExec: %v", err)
	}
	exit0 := 0
	if err := store.FinishExec(ctx, "sbx-1", "ex-1", "SUCCEEDED", &exit0, "hi\n", "", false); err != nil {
		t.Fatalf("FinishExec: %v", err)
	}
	exRec, err := store.GetExec(ctx, "sbx-1", "ex-1")
	if err != nil || exRec == nil || exRec.Status != "SUCCEEDED" || exRec.StdoutText != "hi\n" {
		t.Fatalf("unexpected exec record: %+v err=%v", exRec, err)
	}

	// Suspend -> Suspended -> Resume
	ok, err := store.BeginSuspend(ctx, "sbx-1", 1)
	if err != nil || !ok {
		t.Fatalf("BeginSuspend: ok=%v err=%v", ok, err)
	}
	if err := store.FinishSuspend(ctx, "sbx-1", 1); err != nil {
		t.Fatalf("FinishSuspend: %v", err)
	}
	got, _ = store.FindRoute(ctx, "sbx-1")
	if got.Status != "SUSPENDED" {
		t.Fatalf("expected SUSPENDED, got %+v", got)
	}
	resumed, err := store.BeginResume(ctx, got, w1, false, "hash1", "tester")
	if err != nil {
		t.Fatalf("BeginResume: %v", err)
	}
	if resumed.Status != "ASSIGNED" || resumed.Generation != 1 {
		t.Fatalf("expected ASSIGNED gen 1, got %+v", resumed)
	}
	if err := store.MarkRouteReady(ctx, "sbx-1", 1, "w1", "ep1"); err != nil {
		t.Fatalf("MarkRouteReady after resume: %v", err)
	}

	// Fleet queries
	counts, err := store.CountRoutesByStatus(ctx)
	if err != nil || counts["READY"] != 1 {
		t.Fatalf("unexpected counts: %v err=%v", counts, err)
	}
	routes, total, err := store.ListRoutes(ctx, "", "", "", "", 10, 0)
	if err != nil || total != 1 || len(routes) != 1 {
		t.Fatalf("unexpected ListRoutes: total=%d len=%d err=%v", total, len(routes), err)
	}

	// Release & audit lifecycle history
	okRel, err := store.BeginRelease(ctx, "sbx-1", 1)
	if err != nil || !okRel {
		t.Fatalf("BeginRelease: ok=%v err=%v", okRel, err)
	}
	if err := store.ReleaseRoute(ctx, "sbx-1", 1, "api_release", "tester"); err != nil {
		t.Fatalf("ReleaseRoute: %v", err)
	}
	got, _ = store.FindRoute(ctx, "sbx-1")
	if got.Status != "RELEASED" || got.LifecycleCount != 1 || len(got.LifecycleHistory) != 1 {
		t.Fatalf("expected RELEASED with lifecycle history, got %+v", got)
	}
	_ = models.FormatUTC(got.LastReleasedAt)
}
