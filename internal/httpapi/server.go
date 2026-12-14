package httpapi

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fliaping/sandloom/internal/config"
	"github.com/fliaping/sandloom/internal/observability"
	"github.com/fliaping/sandloom/internal/runtime"
	"github.com/fliaping/sandloom/internal/service"
	"github.com/fliaping/sandloom/internal/templates"
	"github.com/fliaping/sandloom/internal/workspace"
)

// Exact _STATUS_BY_CODE mapping from Python app.py.
var statusByCode = map[string]int{
	"SANDBOX_TEMPLATE_SOURCE_NOT_A_DIRECTORY": http.StatusBadRequest,
	"SANDBOX_TEMPLATES_UNSUPPORTED":           http.StatusNotImplemented,
	"SANDBOX_PARALLEL_EXEC_LIMIT":             http.StatusTooManyRequests,
	"SANDBOX_BUSY_OR_STALE":                   http.StatusConflict,
	"STALE_SANDBOX_GENERATION":                http.StatusConflict,
	"SANDBOX_SCOPE_MISMATCH":                  http.StatusConflict,
	"SANDBOX_PROFILE_MISMATCH":                http.StatusConflict,
	"SANDBOX_WORKSPACE_LOST":                  http.StatusConflict,
	"STALE_SANDBOX_ROUTE":                     http.StatusConflict,
	"SANDBOX_SHARED_WORKSPACE_LOCKED":         http.StatusConflict,
	"SANDBOX_EXEC_SCOPE_BUSY":                 http.StatusConflict,
	"SANDBOX_EXEC_SCOPE_LOCKED":               http.StatusConflict,
	"SANDBOX_FILE_PATH_LOCKED":                http.StatusConflict,
	"SANDBOX_DISK_QUOTA_EXCEEDED":             http.StatusInsufficientStorage,
	"SANDBOX_NOT_FOUND":                       http.StatusNotFound,
	"SANDBOX_SUSPENDED":                       http.StatusConflict,
	"SANDBOX_SUSPEND_BUSY":                    http.StatusConflict,
	"SANDBOX_SUSPEND_IN_PROGRESS":             http.StatusConflict,
	"SANDBOX_NOT_READY":                       http.StatusConflict,
	"SANDBOX_SNAPSHOT_FAILED":                 http.StatusConflict,
	"SANDBOX_SUSPEND_UNSUPPORTED":             http.StatusNotImplemented,
	"SANDBOX_SNAPSHOT_UNAVAILABLE":            http.StatusNotImplemented,
	"OBJECT_STORE_UNAVAILABLE":                http.StatusServiceUnavailable,
}

func StatusForError(err error) int {
	var ce *workspace.ClientError
	if errors.As(err, &ce) {
		return http.StatusBadRequest
	}
	var te *templates.TemplateError
	if errors.As(err, &te) {
		return http.StatusBadRequest
	}
	if code, ok := statusByCode[err.Error()]; ok {
		return code
	}
	return http.StatusServiceUnavailable
}

// Server exposes the complete Sandloom Control Plane, Worker API, Admin Console, and MCP endpoint.
type Server struct {
	svc *service.SandboxService
	mux *http.ServeMux
}

func NewServer(svc *service.SandboxService) *Server {
	s := &Server{svc: svc, mux: http.NewServeMux()}
	s.registerRoutes()
	return s
}

func (s *Server) Handler() http.Handler {
	return observability.RequestLoggingMiddleware(s.mux)
}

func (s *Server) registerRoutes() {
	// Unauthenticated health & console
	s.mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /admin", handleConsole)

	// MCP streamable HTTP endpoint (own InternalBearerAuth)
	s.mux.HandleFunc(MCPProxyPath, s.handleMCP)

	// Control Plane API (/api/v1/*)
	s.mux.HandleFunc("POST /api/v1/sandboxes/resolve", s.auth(s.handleResolve))
	s.mux.HandleFunc("GET /api/v1/sandboxes/diagnostics/runtime", s.auth(s.handleDiagnosticsRuntime))
	s.mux.HandleFunc("GET /api/v1/sandboxes/{sandbox_id}", s.auth(s.handleGetSandbox))
	s.mux.HandleFunc("GET /api/v1/sandboxes/{sandbox_id}/audit", s.auth(s.handleGetSandboxAudit))
	s.mux.HandleFunc("POST /api/v1/sandboxes/{sandbox_id}", s.auth(s.handleConnectSandbox))
	s.mux.HandleFunc("DELETE /api/v1/sandboxes/{sandbox_id}", s.auth(s.handleDeleteSandbox))
	s.mux.HandleFunc("POST /api/v1/sandboxes/{sandbox_id}/exec", s.auth(s.handleProxyExec))
	s.mux.HandleFunc("GET /api/v1/sandboxes/{sandbox_id}/exec/{exec_id}", s.auth(s.handleProxyExecStatus))
	s.mux.HandleFunc("POST /api/v1/sandboxes/{sandbox_id}/exec/{exec_id}/cancel", s.auth(s.handleProxyExecCancel))
	s.mux.HandleFunc("PUT /api/v1/sandboxes/{sandbox_id}/files", s.auth(s.handleProxyWriteFile))
	s.mux.HandleFunc("GET /api/v1/sandboxes/{sandbox_id}/files", s.auth(s.handleProxyReadFile))
	s.mux.HandleFunc("GET /api/v1/sandboxes/{sandbox_id}/files/list", s.auth(s.handleProxyListFiles))
	s.mux.HandleFunc("POST /api/v1/sandboxes/{sandbox_id}/files/mkdir", s.auth(s.handleProxyMkdir))
	s.mux.HandleFunc("POST /api/v1/sandboxes/{sandbox_id}/files/delete", s.auth(s.handleProxyDeletePath))
	s.mux.HandleFunc("POST /api/v1/sandboxes/{sandbox_id}/files/move", s.auth(s.handleProxyMovePath))
	s.mux.HandleFunc("POST /api/v1/sandboxes/{sandbox_id}/templates", s.auth(s.handleProxyBuildTemplate))
	s.mux.HandleFunc("PUT /api/v1/sandboxes/{sandbox_id}/templates", s.auth(s.handleProxyAttachTemplates))
	s.mux.HandleFunc("GET /api/v1/templates", s.auth(s.handleListTemplates))
	s.mux.HandleFunc("DELETE /api/v1/templates/{name}", s.auth(s.handleDeleteTemplate))
	s.mux.HandleFunc("POST /api/v1/sandboxes/{sandbox_id}/suspend", s.auth(s.handleSuspend))
	s.mux.HandleFunc("POST /api/v1/sandboxes/{sandbox_id}/resume", s.auth(s.handleResume))

	// Admin API
	s.mux.HandleFunc("GET /api/v1/admin/overview", s.auth(s.handleAdminOverview))
	s.mux.HandleFunc("GET /api/v1/admin/sandboxes", s.auth(s.handleAdminSandboxes))
	s.mux.HandleFunc("GET /api/v1/admin/execs", s.auth(s.handleAdminExecs))
	s.mux.HandleFunc("GET /api/v1/admin/execs/{sandbox_id}/{exec_id}", s.auth(s.handleAdminExecDetail))

	// Internal Worker API (/internal/v1/*)
	s.mux.HandleFunc("GET /internal/v1/health", s.auth(s.handleInternalHealth))
	s.mux.HandleFunc("POST /internal/v1/sandboxes/{sandbox_id}", s.auth(s.handleInternalCreate))
	s.mux.HandleFunc("GET /internal/v1/sandboxes/{sandbox_id}", s.auth(s.handleInternalGet))
	s.mux.HandleFunc("DELETE /internal/v1/sandboxes/{sandbox_id}", s.auth(s.handleInternalDestroy))
	s.mux.HandleFunc("POST /internal/v1/sandboxes/{sandbox_id}/exec", s.auth(s.handleInternalExec))
	s.mux.HandleFunc("GET /internal/v1/sandboxes/{sandbox_id}/exec/{exec_id}", s.auth(s.handleInternalExecStatus))
	s.mux.HandleFunc("POST /internal/v1/sandboxes/{sandbox_id}/exec/{exec_id}/cancel", s.auth(s.handleInternalExecCancel))
	s.mux.HandleFunc("PUT /internal/v1/sandboxes/{sandbox_id}/files", s.auth(s.handleInternalWriteFile))
	s.mux.HandleFunc("GET /internal/v1/sandboxes/{sandbox_id}/files", s.auth(s.handleInternalReadFile))
	s.mux.HandleFunc("GET /internal/v1/sandboxes/{sandbox_id}/files/list", s.auth(s.handleInternalListFiles))
	s.mux.HandleFunc("POST /internal/v1/sandboxes/{sandbox_id}/files/mkdir", s.auth(s.handleInternalMkdir))
	s.mux.HandleFunc("POST /internal/v1/sandboxes/{sandbox_id}/files/delete", s.auth(s.handleInternalDeletePath))
	s.mux.HandleFunc("POST /internal/v1/sandboxes/{sandbox_id}/files/move", s.auth(s.handleInternalMovePath))
	s.mux.HandleFunc("POST /internal/v1/sandboxes/{sandbox_id}/templates", s.auth(s.handleInternalBuildTemplate))
	s.mux.HandleFunc("PUT /internal/v1/sandboxes/{sandbox_id}/templates", s.auth(s.handleInternalAttachTemplates))
	s.mux.HandleFunc("POST /internal/v1/sandboxes/{sandbox_id}/suspend", s.auth(s.handleInternalSuspend))
	s.mux.HandleFunc("POST /internal/v1/sandboxes/{sandbox_id}/resume", s.auth(s.handleInternalResume))
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := s.svc.Settings.InternalToken
		if token == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"detail": "SANDBOX_INTERNAL_TOKEN is not configured"})
			return
		}
		expected := "Bearer " + token
		got := r.Header.Get("Authorization")
		if len(got) != len(expected) || subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"detail": "internal service authentication failed"})
			return
		}
		next(w, r)
	}
}

func (s *Server) fenceWorker(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-Sandbox-Worker-ID") != s.svc.WorkerID {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "STALE_SANDBOX_ROUTE"})
		return false
	}
	return true
}

func (s *Server) fenceGenerationHeader(w http.ResponseWriter, r *http.Request) (int64, bool) {
	raw := r.Header.Get("X-Sandbox-Generation")
	gen, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || gen < 1 {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "STALE_SANDBOX_ROUTE"})
		return 0, false
	}
	return gen, true
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	code := StatusForError(err)
	observability.Event("sandbox_request_rejected", "WARNING", map[string]any{
		"error_code": err.Error(),
		"sandbox_id": r.PathValue("sandbox_id"),
		"exec_id":    r.PathValue("exec_id"),
	})
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(err.Error()))
}

func relayWorker(w http.ResponseWriter, res *service.ProxyResult) {
	if res.StatusCode == http.StatusUnprocessableEntity {
		var parsed map[string]any
		var fields []string
		if json.Unmarshal(res.Body, &parsed) == nil {
			var errList []any
			if detail, ok := parsed["detail"].(map[string]any); ok {
				errList, _ = detail["errors"].([]any)
			} else if list, ok := parsed["detail"].([]any); ok {
				errList = list
			}
			for _, item := range errList {
				if em, ok := item.(map[string]any); ok {
					if loc, ok := em["loc"].([]any); ok && len(loc) > 1 {
						if f, ok := loc[1].(string); ok {
							fields = append(fields, f)
						}
					}
				}
			}
		}
		writeValidationError(w, fields)
		return
	}
	if res.ContentType != "" {
		w.Header().Set("Content-Type", res.ContentType)
	}
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(res.Body)
}

// ── Healthz ──

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	disk := s.svc.Runtime.DiskStatus()
	avail, _ := disk["available"].(bool)
	status := "degraded"
	if s.svc.Healthy() && avail {
		status = "ok"
	}
	wsBackend := "directory"
	if s.svc.Settings.WorkspaceBackend == "layerfs" {
		wsBackend = "layerfs"
	}
	workerObj := map[string]any{
		"id":                s.svc.WorkerID,
		"epoch":             s.svc.WorkerEpoch,
		"endpoint":          s.svc.Settings.WorkerEndpoint(),
		"storage_mode":      s.svc.Settings.StorageMode(),
		"workspace_backend": wsBackend,
		"running_sessions":  s.svc.Runtime.RunningSessionsCount(),
		"running_execs":     s.svc.Runtime.RunningExecsCount(),
		"capabilities":      s.svc.Capabilities,
		"profile_id":        s.svc.Settings.ProfileID,
		"profile_hash":      s.svc.Settings.ProfileHash,
		"orphan_reaper":     s.svc.ReaperStatus,
		"reclamation":       reclamationPeriods(s.svc.Settings),
	}
	if s.svc.Settings.WorkspaceBackend == "layerfs" {
		if lfsInfo := s.svc.Runtime.LayerfsInfo(); lfsInfo != nil {
			workerObj["layerfs"] = lfsInfo
		} else {
			stKind := "sqlite"
			if s.svc.Settings.LayerfsPostgresURL != "" {
				stKind = "postgresql"
			}
			workerObj["layerfs"] = map[string]any{
				"store":                 stKind,
				"shared_across_workers": s.svc.Settings.LayerfsPostgresURL != "",
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           status,
		"mode":             "agent-sandbox",
		"logging":          observability.Status(),
		"api_capabilities": []string{"redacted_validation_v1"},
		"db":               s.svc.Database.Describe(),
		"env_type":         config.GetEnvironmentType(),
		"worker":           workerObj,
		"disk":             disk,
	})
}

// ── Control Plane Handlers ──

func (s *Server) handleResolve(w http.ResponseWriter, r *http.Request) {
	var req ResolveRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	resp, err := s.svc.Resolve(r.Context(), req.SandboxID, req.WorkspaceScopeID, req.Profile)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDiagnosticsRuntime(w http.ResponseWriter, r *http.Request) {
	snap, err := s.svc.Registry.RuntimeSnapshot(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleGetSandbox(w http.ResponseWriter, r *http.Request) {
	route, err := s.svc.Database.FindRoute(r.Context(), r.PathValue("sandbox_id"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if route == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "SANDBOX_NOT_FOUND"})
		return
	}
	writeJSON(w, http.StatusOK, route)
}

func (s *Server) handleGetSandboxAudit(w http.ResponseWriter, r *http.Request) {
	route, err := s.svc.Database.FindRoute(r.Context(), r.PathValue("sandbox_id"))
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if route == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "SANDBOX_NOT_FOUND"})
		return
	}
	writeJSON(w, http.StatusOK, service.RouteAudit(route))
}

func (s *Server) handleConnectSandbox(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	var req ConnectSandboxRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	route, err := s.svc.Database.FindRoute(r.Context(), sid)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if route == nil || route.Generation != req.Generation || route.WorkerEpoch == nil {
		s.writeError(w, r, errors.New("STALE_SANDBOX_ROUTE"))
		return
	}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, req.Generation, http.MethodPost, "/internal/v1/sandboxes/"+sid, map[string]any{
		"generation":   req.Generation,
		"sandbox_uid":  route.SandboxUID,
		"profile":      route.ProfileID,
		"worker_epoch": *route.WorkerEpoch,
	}, nil, 30*time.Second)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleDeleteSandbox(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	route, err := s.svc.Database.FindRoute(r.Context(), sid)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if route != nil {
		if err := s.svc.Release(r.Context(), route, "CLIENT_RELEASE", ""); err != nil {
			s.writeError(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "RELEASED"})
}

func (s *Server) handleProxyExec(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	var req ExecAPIRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, isLocal, err := s.svc.ResolveLocalOwner(r.Context(), sid, req.Generation); err == nil && isLocal {
		cmdJSON, _ := json.Marshal(req)
		res, err := s.svc.Execute(r.Context(), sid, runtime.ExecRequest{
			ExecID:         req.ExecID,
			Generation:     req.Generation,
			Argv:           req.Argv,
			Cwd:            req.Cwd,
			Env:            req.Env,
			TimeoutSeconds: req.TimeoutSeconds,
			ExecScope:      req.ExecScope,
		}, string(cmdJSON), req.SensitiveEnv, req.Background)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		s.svc.TouchRouteDebounced(r.Context(), sid, req.Generation)
		writeJSON(w, http.StatusOK, res)
		return
	} else if err != nil {
		s.writeError(w, r, err)
		return
	}
	timeout := 30 * time.Second
	if !req.Background {
		tSec := s.svc.Settings.DefaultTimeoutSeconds
		if req.TimeoutSeconds != nil {
			tSec = *req.TimeoutSeconds
		}
		timeout = time.Duration(tSec)*time.Second + time.Duration(s.svc.Settings.TerminateGraceSeconds*float64(time.Second)) + 15*time.Second
	}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, req.Generation, http.MethodPost, "/internal/v1/sandboxes/"+sid+"/exec", req, nil, timeout)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleProxyExecStatus(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	eid := r.PathValue("exec_id")
	gen, err := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
	if err != nil || gen < 1 {
		writeValidationError(w, []string{"generation"})
		return
	}
	if _, isLocal, err := s.svc.ResolveLocalOwner(r.Context(), sid, gen); err == nil && isLocal {
		rec, err := s.svc.Database.GetExec(r.Context(), sid, eid)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if rec == nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"detail": "EXEC_NOT_FOUND"})
			return
		}
		writeJSON(w, http.StatusOK, service.ExecFromRecord(rec))
		return
	} else if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, gen, http.MethodGet, "/internal/v1/sandboxes/"+sid+"/exec/"+eid, nil, nil, 30*time.Second)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleProxyExecCancel(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	eid := r.PathValue("exec_id")
	gen, err := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
	if err != nil || gen < 1 {
		writeValidationError(w, []string{"generation"})
		return
	}
	if _, isLocal, err := s.svc.ResolveLocalOwner(r.Context(), sid, gen); err == nil && isLocal {
		cancelled := s.svc.Runtime.Cancel(sid, eid)
		writeJSON(w, http.StatusOK, map[string]any{"cancelled": cancelled})
		return
	} else if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, gen, http.MethodPost, "/internal/v1/sandboxes/"+sid+"/exec/"+eid+"/cancel", nil, nil, 30*time.Second)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleProxyWriteFile(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	var req FileWriteRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, isLocal, err := s.svc.ResolveLocalOwner(r.Context(), sid, req.Generation); err == nil && isLocal {
		sb, err := s.svc.Runtime.Get(sid, req.Generation)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if err := s.svc.Runtime.WriteFile(sb, req.Path, req.ContentBase64); err != nil {
			s.writeError(w, r, err)
			return
		}
		s.svc.TouchRouteDebounced(r.Context(), sid, req.Generation)
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "path": req.Path})
		return
	} else if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, req.Generation, http.MethodPut, "/internal/v1/sandboxes/"+sid+"/files", req, nil, 60*time.Second)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleProxyReadFile(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	p := r.URL.Query().Get("path")
	gen, err := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
	if p == "" || err != nil || gen < 1 {
		writeValidationError(w, []string{"path", "generation"})
		return
	}
	if _, isLocal, err := s.svc.ResolveLocalOwner(r.Context(), sid, gen); err == nil && isLocal {
		sb, err := s.svc.Runtime.Get(sid, gen)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		content, err := s.svc.Runtime.ReadFile(sb, p)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		s.svc.TouchRouteDebounced(r.Context(), sid, gen)
		writeJSON(w, http.StatusOK, map[string]any{"path": p, "content_base64": content})
		return
	} else if err != nil {
		s.writeError(w, r, err)
		return
	}
	params := url.Values{"path": {p}, "generation": {fmt.Sprintf("%d", gen)}}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, gen, http.MethodGet, "/internal/v1/sandboxes/"+sid+"/files", nil, params, 60*time.Second)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleProxyListFiles(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	q := r.URL.Query()
	p := q.Get("path")
	gen, err := strconv.ParseInt(q.Get("generation"), 10, 64)
	if p == "" || err != nil || gen < 1 {
		writeValidationError(w, []string{"path", "generation"})
		return
	}
	if _, isLocal, err := s.svc.ResolveLocalOwner(r.Context(), sid, gen); err == nil && isLocal {
		limit := 200
		if raw := q.Get("limit"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 1 || v > 10000 {
				writeValidationError(w, []string{"limit"})
				return
			}
			limit = v
		}
		offset := 0
		if raw := q.Get("offset"); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 0 {
				writeValidationError(w, []string{"offset"})
				return
			}
			offset = v
		}
		sb, err := s.svc.Runtime.Get(sid, gen)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		entries, total, hasMore, err := s.svc.Runtime.ListDirectory(sb, p, limit, offset)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		s.svc.TouchRouteDebounced(r.Context(), sid, gen)
		writeJSON(w, http.StatusOK, map[string]any{"path": p, "entries": entries, "total": total, "has_more": hasMore})
		return
	} else if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, gen, http.MethodGet, "/internal/v1/sandboxes/"+sid+"/files/list", nil, q, 60*time.Second)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleProxyMkdir(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	var req MakeDirectoryRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, isLocal, err := s.svc.ResolveLocalOwner(r.Context(), sid, req.Generation); err == nil && isLocal {
		sb, err := s.svc.Runtime.Get(sid, req.Generation)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if err := s.svc.Runtime.MakeDirectory(sb, req.Path, req.Parents); err != nil {
			s.writeError(w, r, err)
			return
		}
		s.svc.TouchRouteDebounced(r.Context(), sid, req.Generation)
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "path": req.Path})
		return
	} else if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, req.Generation, http.MethodPost, "/internal/v1/sandboxes/"+sid+"/files/mkdir", req, nil, 60*time.Second)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleProxyDeletePath(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	var req DeletePathRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, isLocal, err := s.svc.ResolveLocalOwner(r.Context(), sid, req.Generation); err == nil && isLocal {
		sb, err := s.svc.Runtime.Get(sid, req.Generation)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if err := s.svc.Runtime.DeletePath(sb, req.Path, req.Recursive); err != nil {
			s.writeError(w, r, err)
			return
		}
		s.svc.TouchRouteDebounced(r.Context(), sid, req.Generation)
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "path": req.Path})
		return
	} else if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, req.Generation, http.MethodPost, "/internal/v1/sandboxes/"+sid+"/files/delete", req, nil, 60*time.Second)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleProxyMovePath(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	var req MovePathRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, isLocal, err := s.svc.ResolveLocalOwner(r.Context(), sid, req.Generation); err == nil && isLocal {
		sb, err := s.svc.Runtime.Get(sid, req.Generation)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		if err := s.svc.Runtime.MovePath(sb, req.Source, req.Destination, req.Overwrite); err != nil {
			s.writeError(w, r, err)
			return
		}
		s.svc.TouchRouteDebounced(r.Context(), sid, req.Generation)
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "source": req.Source, "destination": req.Destination})
		return
	} else if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, req.Generation, http.MethodPost, "/internal/v1/sandboxes/"+sid+"/files/move", req, nil, 60*time.Second)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleProxyBuildTemplate(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	var req TemplateBuildRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, req.Generation, http.MethodPost, "/internal/v1/sandboxes/"+sid+"/templates", req, nil, 900*time.Second)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleProxyAttachTemplates(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	var req TemplateAttachRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	res, err := s.svc.ProxyToWorker(r.Context(), sid, req.Generation, http.MethodPut, "/internal/v1/sandboxes/"+sid+"/templates", req, nil, 600*time.Second)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	relayWorker(w, res)
}

func (s *Server) handleListTemplates(w http.ResponseWriter, r *http.Request) {
	list, err := s.svc.ListTemplates(r.Context())
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": list})
}

func (s *Server) handleDeleteTemplate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	removed, err := s.svc.RemoveTemplate(r.Context(), name)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	st := "NOT_FOUND"
	if removed {
		st = "REMOVED"
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": st, "name": name})
}

func (s *Server) handleSuspend(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	var req SuspendSandboxRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	resp, err := s.svc.Suspend(r.Context(), sid, req.Generation)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	sid := r.PathValue("sandbox_id")
	resp, err := s.svc.Resume(r.Context(), sid, "")
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// ── Internal Worker Handlers ──

func (s *Server) handleInternalHealth(w http.ResponseWriter, _ *http.Request) {
	disk := s.svc.Runtime.DiskStatus()
	st := "DRAINING"
	if avail, _ := disk["available"].(bool); avail {
		st = "UP"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           st,
		"worker_id":        s.svc.WorkerID,
		"worker_epoch":     s.svc.WorkerEpoch,
		"capacity":         s.svc.Settings.WorkerCapacity,
		"running_sessions": s.svc.Runtime.RunningSessionsCount(),
		"running_execs":    s.svc.Runtime.RunningExecsCount(),
		"disk":             disk,
	})
}

func (s *Server) handleInternalCreate(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	var req CreateSandboxRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if req.WorkerEpoch != s.svc.WorkerEpoch {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "STALE_SANDBOX_ROUTE"})
		return
	}
	if req.Profile != s.svc.Settings.ProfileID {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "SANDBOX_PROFILE_UNAVAILABLE"})
		return
	}
	route, err := s.svc.ValidateLocalRoute(r.Context(), sid, req.Generation, false, false)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if route.SandboxUID != req.SandboxUID || route.ProfileID != req.Profile {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "STALE_SANDBOX_ROUTE"})
		return
	}
	sb, err := s.svc.Runtime.Create(sid, req.Generation, req.SandboxUID)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.svc.Database.MarkRouteReady(r.Context(), sid, req.Generation, s.svc.WorkerID, s.svc.WorkerEpoch); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sandbox_id": sb.SandboxID,
		"generation": sb.Generation,
		"uid":        sb.UID,
		"status":     "READY",
	})
}

func (s *Server) handleInternalGet(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	gen, err := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
	if err != nil || gen < 1 {
		writeValidationError(w, []string{"generation"})
		return
	}
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, gen, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	sb, err := s.svc.Runtime.Get(sid, gen)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sandbox_id": sb.SandboxID, "generation": sb.Generation, "status": "READY"})
}

func (s *Server) handleInternalDestroy(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	gen, err := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
	if err != nil || gen < 1 {
		writeValidationError(w, []string{"generation"})
		return
	}
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, gen, true, true); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.svc.Runtime.Destroy(sid, true); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "DESTROYED"})
}

func (s *Server) handleInternalExec(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	var req ExecAPIRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, req.Generation, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	cmdJSON, _ := json.Marshal(req)
	res, err := s.svc.Execute(r.Context(), sid, runtime.ExecRequest{
		ExecID:         req.ExecID,
		Generation:     req.Generation,
		Argv:           req.Argv,
		Cwd:            req.Cwd,
		Env:            req.Env,
		TimeoutSeconds: req.TimeoutSeconds,
		ExecScope:      req.ExecScope,
	}, string(cmdJSON), req.SensitiveEnv, req.Background)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleInternalExecStatus(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	gen, ok := s.fenceGenerationHeader(w, r)
	if !ok {
		return
	}
	sid := r.PathValue("sandbox_id")
	eid := r.PathValue("exec_id")
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, gen, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	rec, err := s.svc.Database.GetExec(r.Context(), sid, eid)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if rec == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "EXEC_NOT_FOUND"})
		return
	}
	writeJSON(w, http.StatusOK, service.ExecFromRecord(rec))
}

func (s *Server) handleInternalExecCancel(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	gen, ok := s.fenceGenerationHeader(w, r)
	if !ok {
		return
	}
	sid := r.PathValue("sandbox_id")
	eid := r.PathValue("exec_id")
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, gen, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	cancelled := s.svc.Runtime.Cancel(sid, eid)
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": cancelled})
}

func (s *Server) handleInternalWriteFile(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	var req FileWriteRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, req.Generation, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	sb, err := s.svc.Runtime.Get(sid, req.Generation)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.svc.Runtime.WriteFile(sb, req.Path, req.ContentBase64); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "path": req.Path})
}

func (s *Server) handleInternalReadFile(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	p := r.URL.Query().Get("path")
	gen, err := strconv.ParseInt(r.URL.Query().Get("generation"), 10, 64)
	if p == "" || err != nil || gen < 1 {
		writeValidationError(w, []string{"path", "generation"})
		return
	}
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, gen, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	sb, err := s.svc.Runtime.Get(sid, gen)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	content, err := s.svc.Runtime.ReadFile(sb, p)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": p, "content_base64": content})
}

func (s *Server) handleInternalListFiles(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	q := r.URL.Query()
	p := q.Get("path")
	gen, err := strconv.ParseInt(q.Get("generation"), 10, 64)
	if p == "" || err != nil || gen < 1 {
		writeValidationError(w, []string{"path", "generation"})
		return
	}
	limit := 200
	if raw := q.Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > 10000 {
			writeValidationError(w, []string{"request"})
			return
		}
		limit = v
	}
	if limit > s.svc.Settings.MaxListEntries {
		limit = s.svc.Settings.MaxListEntries
	}
	offset := 0
	if raw := q.Get("offset"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			writeValidationError(w, []string{"request"})
			return
		}
		offset = v
	}
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, gen, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	sb, err := s.svc.Runtime.Get(sid, gen)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	entries, total, hasMore, err := s.svc.Runtime.ListDirectory(sb, p, limit, offset)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":     p,
		"entries":  entries,
		"total":    total,
		"has_more": hasMore,
	})
}

func (s *Server) handleInternalMkdir(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	var req MakeDirectoryRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, req.Generation, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	sb, err := s.svc.Runtime.Get(sid, req.Generation)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.svc.Runtime.MakeDirectory(sb, req.Path, req.Parents); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "path": req.Path})
}

func (s *Server) handleInternalDeletePath(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	var req DeletePathRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, req.Generation, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	sb, err := s.svc.Runtime.Get(sid, req.Generation)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.svc.Runtime.DeletePath(sb, req.Path, req.Recursive); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "path": req.Path})
}

func (s *Server) handleInternalMovePath(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	var req MovePathRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, req.Generation, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	sb, err := s.svc.Runtime.Get(sid, req.Generation)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := s.svc.Runtime.MovePath(sb, req.Source, req.Destination, req.Overwrite); err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "source": req.Source, "destination": req.Destination})
}

func (s *Server) handleInternalBuildTemplate(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	var req TemplateBuildRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, req.Generation, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	rec, err := s.svc.BuildTemplate(r.Context(), sid, req.Generation, req.Name, req.SourcePath, req.Description, req.Labels)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

func (s *Server) handleInternalAttachTemplates(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	var req TemplateAttachRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if _, err := s.svc.ValidateLocalRoute(r.Context(), sid, req.Generation, false, false); err != nil {
		s.writeError(w, r, err)
		return
	}
	attached, err := s.svc.AttachTemplates(r.Context(), sid, req.Generation, req.Templates)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ATTACHED", "templates": attached})
}

func (s *Server) handleInternalSuspend(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	var req SuspendSandboxRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	route, err := s.svc.ValidateLocalRoute(r.Context(), sid, req.Generation, false, true)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if route.Status != "SUSPENDING" && route.Status != "SUSPENDED" {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "STALE_SANDBOX_ROUTE"})
		return
	}
	snap, err := s.svc.SnapshotOnSuspend(route)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	res, err := s.svc.Runtime.Suspend(r.Context(), sid, req.Generation, snap)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	_ = s.svc.Heartbeat(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"sandbox_id": sid,
		"generation": req.Generation,
		"status":     res["status"],
		"snapshot":   res["snapshot"],
	})
}

func (s *Server) handleInternalResume(w http.ResponseWriter, r *http.Request) {
	if !s.fenceWorker(w, r) {
		return
	}
	sid := r.PathValue("sandbox_id")
	var req ResumeLocalRequest
	if bad := decodeAndValidate(r, &req, req.Validate); len(bad) > 0 {
		writeValidationError(w, bad)
		return
	}
	if req.WorkerEpoch != s.svc.WorkerEpoch {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "STALE_SANDBOX_ROUTE"})
		return
	}
	route, err := s.svc.ValidateLocalRoute(r.Context(), sid, req.Generation, false, false)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	if route.SandboxUID != req.SandboxUID || route.ProfileID != req.Profile {
		writeJSON(w, http.StatusConflict, map[string]any{"detail": "STALE_SANDBOX_ROUTE"})
		return
	}
	if _, already := s.svc.Runtime.Get(sid, req.Generation); already != nil &&
		s.svc.Runtime.RunningSessionsCount() >= s.svc.Settings.WorkerCapacity {
		s.writeError(w, r, errors.New("NO_SANDBOX_WORKER_AVAILABLE"))
		return
	}
	sb, source, err := s.svc.Runtime.Resume(r.Context(), sid, req.Generation, req.SandboxUID, req.Restore)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	s.svc.DeleteDormantSnapshot(r.Context(), sid)
	if err := s.svc.Database.MarkRouteReady(r.Context(), sid, req.Generation, s.svc.WorkerID, s.svc.WorkerEpoch); err != nil {
		s.writeError(w, r, err)
		return
	}
	_ = s.svc.Heartbeat(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"sandbox_id":       sb.SandboxID,
		"generation":       sb.Generation,
		"uid":              sb.UID,
		"status":           "READY",
		"workspace_source": source,
	})
}

var _ = strings.TrimSpace
