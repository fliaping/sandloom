package registry

import (
	"context"
	"testing"
)

func TestMemoryRegistryLeastLoadedAndSnapshot(t *testing.T) {
	ctx := context.Background()
	reg := NewMemory(30)

	_ = reg.Heartbeat(ctx, WorkerInfo{
		WorkerID:                   "w1",
		WorkerEpoch:                "e1",
		Endpoint:                   "http://w1:8080",
		Status:                     "ACTIVE",
		Capacity:                   10,
		RunningSessions:            5,
		RunningExecs:               2,
		MaxParallelExecsPerSandbox: 4,
		ProfileID:                  "p1",
		ProfileHash:                "h1",
		Environment:                "local",
	})
	_ = reg.Heartbeat(ctx, WorkerInfo{
		WorkerID:                   "w2",
		WorkerEpoch:                "e2",
		Endpoint:                   "http://w2:8080",
		Status:                     "ACTIVE",
		Capacity:                   10,
		RunningSessions:            2,
		RunningExecs:               1,
		MaxParallelExecsPerSandbox: 4,
		ProfileID:                  "p1",
		ProfileHash:                "h1",
		Environment:                "local",
	})

	best, err := reg.Select(ctx, "h1", nil, "local")
	if err != nil {
		t.Fatalf("Select failed: %v", err)
	}
	if best == nil || best.WorkerID != "w2" {
		t.Fatalf("expected least-loaded w2, got %+v", best)
	}

	excluded, err := reg.Select(ctx, "h1", map[string]struct{}{"w2": {}}, "local")
	if err != nil || excluded == nil || excluded.WorkerID != "w1" {
		t.Fatalf("expected w1 when w2 excluded, got %+v, err=%v", excluded, err)
	}

	snap, err := reg.RuntimeSnapshot(ctx)
	if err != nil {
		t.Fatalf("RuntimeSnapshot failed: %v", err)
	}
	if !snap.Available || len(snap.Workers) != 2 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if snap.Totals.SessionCapacity != 20 || snap.Totals.RunningSessions != 7 || snap.Totals.RemainingSessions != 13 {
		t.Fatalf("unexpected totals: %+v", snap.Totals)
	}
}
