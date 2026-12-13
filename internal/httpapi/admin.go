package httpapi

import (
	"net/http"
	"strconv"
	"time"

	"github.com/fliaping/sandloom/internal/models"
)

const maxAdminPageSize = 200

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	counts, err := s.svc.Database.CountRoutesByStatus(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	sqlWorkers, err := s.svc.Database.ListWorkers(ctx)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	snap, _ := s.svc.Registry.RuntimeSnapshot(ctx)
	liveIDs := make(map[string]struct{})
	if snap != nil {
		for _, sw := range snap.Workers {
			liveIDs[sw.WorkerID] = struct{}{}
		}
	}
	now := time.Now().UTC()
	ttl := float64(s.svc.Settings.HeartbeatTTLSeconds)
	workers := make([]map[string]any, 0, len(sqlWorkers))
	liveTotal := 0
	capTotal := 0
	runningTotal := 0
	for _, rw := range sqlWorkers {
		var ageSec *float64
		if rw.HeartbeatAt != nil {
			a := now.Sub(rw.HeartbeatAt.UTC()).Seconds()
			if a < 0 {
				a = 0
			}
			ageSec = &a
		}
		_, inSnap := liveIDs[rw.WorkerID]
		live := inSnap || (ageSec != nil && *ageSec < ttl)
		st := rw.Status
		if st == "" {
			st = "UNKNOWN"
		}
		if live {
			liveTotal++
			capTotal += rw.Capacity
			runningTotal += rw.RunningSessions
		}
		workers = append(workers, map[string]any{
			"worker_id":             rw.WorkerID,
			"worker_epoch":          rw.WorkerEpoch,
			"endpoint":              rw.Endpoint,
			"status":                st,
			"capacity":              rw.Capacity,
			"running_sessions":      rw.RunningSessions,
			"profile_hash":          rw.ProfileHash,
			"started_at":            models.FormatUTC(rw.StartedAt),
			"heartbeat_at":          models.FormatUTC(rw.HeartbeatAt),
			"heartbeat_age_seconds": ageSec,
			"live":                  live,
		})
	}
	sandboxTotal := 0
	for _, c := range counts {
		sandboxTotal += c
	}
	tplTotal := 0
	if list, err := s.svc.ListTemplates(ctx); err == nil {
		tplTotal = len(list)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sandboxes_by_status":     counts,
		"sandbox_total":           sandboxTotal,
		"workers":                 workers,
		"worker_total":            len(workers),
		"live_worker_total":       liveTotal,
		"capacity_total":          capTotal,
		"running_sessions_total":  runningTotal,
		"template_total":          tplTotal,
		"templates_shared":        s.svc.TemplatesAreShared(),
		"isolation":               s.svc.Capabilities,
		"disk":                    s.svc.Runtime.DiskStatus(),
		"reclamation":             reclamationPeriods(s.svc.Settings),
		"fleet_queries_available": true,
	})
}

func parsePageParams(r *http.Request) (int, int, bool) {
	limit := 50
	offset := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > maxAdminPageSize {
			return 0, 0, false
		}
		limit = v
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			return 0, 0, false
		}
		offset = v
	}
	return limit, offset, true
}

func (s *Server) handleAdminSandboxes(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := parsePageParams(r)
	if !ok {
		writeValidationError(w, []string{"request"})
		return
	}
	q := r.URL.Query()
	status := q.Get("status")
	scope := q.Get("workspace_scope_id")
	workerID := q.Get("worker_id")
	search := q.Get("search")
	if len(status) > 32 || len(scope) > 191 || len(workerID) > 128 || len(search) > 128 {
		writeValidationError(w, []string{"request"})
		return
	}
	routes, total, err := s.svc.Database.ListRoutes(r.Context(), status, scope, workerID, search, limit, offset)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	now := time.Now().UTC()
	out := make([]map[string]any, 0, len(routes))
	for _, rt := range routes {
		var idleSec *float64
		if rt.Status != "RELEASED" && rt.LastActiveAt != nil {
			d := now.Sub(rt.LastActiveAt.UTC()).Seconds()
			if d < 0 {
				d = 0
			}
			idleSec = &d
		}
		out = append(out, map[string]any{
			"sandbox_id":        rt.SandboxID,
			"workspace_scope_id": rt.WorkspaceScopeID,
			"worker_id":         rt.WorkerID,
			"generation":        rt.Generation,
			"sandbox_uid":       rt.SandboxUID,
			"status":            rt.Status,
			"storage_mode":      rt.StorageMode,
			"profile_id":        rt.ProfileID,
			"created_at":        models.FormatUTC(rt.CreatedAt),
			"last_active_at":    models.FormatUTC(rt.LastActiveAt),
			"ready_at":          models.FormatUTC(rt.ReadyAt),
			"lifecycle_count":   rt.LifecycleCount,
			"total_lifetime_ms": rt.TotalLifetimeMS,
			"idle_seconds":      idleSec,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sandboxes": out,
		"total":     total,
		"limit":     limit,
		"offset":    offset,
	})
}

func execSummaryMap(rec *models.ExecRecord) map[string]any {
	argv := []string{}
	if rawArgv, ok := rec.Command["argv"].([]any); ok {
		argv = make([]string, 0, len(rawArgv))
		for _, item := range rawArgv {
			if s, ok := item.(string); ok {
				argv = append(argv, s)
			}
		}
	}
	var durMS *int64
	if rec.StartedAt != nil && rec.FinishedAt != nil {
		d := rec.FinishedAt.Sub(*rec.StartedAt).Milliseconds()
		if d < 0 {
			d = 0
		}
		durMS = &d
	}
	return map[string]any{
		"sandbox_id":  rec.SandboxID,
		"exec_id":     rec.ExecID,
		"generation":  rec.Generation,
		"worker_id":   rec.WorkerID,
		"status":      rec.Status,
		"exec_scope":  rec.ExecScope,
		"argv":        argv,
		"exit_code":   rec.ExitCode,
		"truncated":   rec.Truncated,
		"started_at":  models.FormatUTC(rec.StartedAt),
		"finished_at": models.FormatUTC(rec.FinishedAt),
		"created_at":  models.FormatUTC(rec.CreatedAt),
		"duration_ms": durMS,
	}
}

func (s *Server) handleAdminExecs(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := parsePageParams(r)
	if !ok {
		writeValidationError(w, []string{"request"})
		return
	}
	q := r.URL.Query()
	sid := q.Get("sandbox_id")
	st := q.Get("status")
	if len(sid) > 128 || len(st) > 32 {
		writeValidationError(w, []string{"request"})
		return
	}
	recs, total, err := s.svc.Database.ListExecs(r.Context(), sid, st, limit, offset)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	out := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		out = append(out, execSummaryMap(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"execs":  out,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

func (s *Server) handleAdminExecDetail(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	eid := r.PathValue("exec_id")
	rec, err := s.svc.Database.GetExec(r.Context(), sid, eid)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if rec == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "EXEC_NOT_FOUND"})
		return
	}
	m := execSummaryMap(rec)
	m["stdout"] = rec.StdoutText
	m["stderr"] = rec.StderrText
	writeJSON(w, http.StatusOK, m)
}
