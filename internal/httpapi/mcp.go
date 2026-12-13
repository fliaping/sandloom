package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fliaping/sandloom/internal/service"
)

const (
	MCPProxyPath       = "/api/v1/sandboxes/mcp/streamable-http"
	mcpProtocolVersion = "2026-07-28"
	mcpInstructions    = "Operate Sandboxes through the unified Control Plane. Always keep the generation returned by sandbox_resolve and call sandbox_release in a finally step. While waiting on something slow, call sandbox_suspend to give the slot back and sandbox_resume (or sandbox_resolve) to continue with the same workspace."
)

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type jsonRPCResponse struct {
	JSONRPC string `json:"jsonrpc"`
	ID      any    `json:"id,omitempty"`
	Result  any    `json:"result,omitempty"`
	Error   any    `json:"error,omitempty"`
}

func (s *Server) checkMCPHost(r *http.Request) bool {
	host := strings.ToLower(strings.TrimSpace(r.Host))
	if host == "" {
		return true
	}
	allowed := append([]string{}, s.svc.Settings.MCPAllowedHosts...)
	adv := strings.ToLower(s.svc.Settings.AdvertiseHost)
	if adv != "" {
		allowed = append(allowed, adv, fmt.Sprintf("%s:%d", adv, s.svc.Settings.Port))
	}
	for _, pat := range allowed {
		p := strings.ToLower(strings.TrimSpace(pat))
		if p == "*" || p == host {
			return true
		}
		if strings.HasSuffix(p, ":*") {
			prefix := strings.TrimSuffix(p, ":*")
			if host == prefix || strings.HasPrefix(host, prefix+":") {
				return true
			}
		}
	}
	return false
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	token := s.svc.Settings.InternalToken
	auth := r.Header.Get("Authorization")
	expected := "Bearer " + token
	if token == "" || len(auth) != len(expected) || subtle.ConstantTimeCompare([]byte(auth), []byte(expected)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "internal service authentication failed"})
		return
	}
	if !s.checkMCPHost(r) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "invalid Host header"})
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	maxBody := s.svc.Settings.MaxFileAPIBytes + 1024*1024
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || int64(len(body)) > maxBody {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "request too large"})
		return
	}
	var req jsonRPCRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, jsonRPCResponse{
			JSONRPC: "2.0",
			Error:   map[string]any{"code": -32700, "message": "Parse error"},
		})
		return
	}

	protoVer := r.Header.Get("MCP-Protocol-Version")
	if protoVer == "" {
		protoVer = mcpProtocolVersion
	}
	w.Header().Set("MCP-Protocol-Version", protoVer)

	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &p)
		ver := mcpProtocolVersion
		if p.ProtocolVersion != "" {
			ver = p.ProtocolVersion
		}
		writeJSON(w, http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ver,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "agent-sandbox", "version": "0.2.0"},
				"instructions":    mcpInstructions,
			},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "ping":
		writeJSON(w, http.StatusOK, jsonRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}})
	case "tools/list":
		writeJSON(w, http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": mcpToolDefinitions()},
		})
	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			writeJSON(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   map[string]any{"code": -32602, "message": "Invalid params"},
			})
			return
		}
		structured, err := s.callMCPTool(r.Context(), params.Name, params.Arguments)
		if err != nil {
			writeJSON(w, http.StatusOK, jsonRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: map[string]any{
					"isError": true,
					"content": []map[string]any{{"type": "text", "text": err.Error()}},
				},
			})
			return
		}
		textBytes, _ := json.Marshal(structured)
		writeJSON(w, http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"isError":           false,
				"structuredContent": structured,
				"content":           []map[string]any{{"type": "text", "text": string(textBytes)}},
			},
		})
	default:
		writeJSON(w, http.StatusOK, jsonRPCResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   map[string]any{"code": -32601, "message": "Method not found: " + req.Method},
		})
	}
}

func (s *Server) callMCPTool(ctx context.Context, name string, args map[string]any) (any, error) {
	if args == nil {
		args = map[string]any{}
	}
	getStr := func(k string) string {
		v, _ := args[k].(string)
		return v
	}
	getInt64 := func(k string) int64 {
		switch v := args[k].(type) {
		case float64:
			return int64(v)
		case int64:
			return v
		case int:
			return int64(v)
		}
		return 0
	}
	getBool := func(k string) bool {
		v, _ := args[k].(bool)
		return v
	}

	switch name {
	case "sandbox_profile":
		return map[string]any{
			"profile_id":       s.svc.Settings.ProfileID,
			"profile_hash":     s.svc.Settings.ProfileHash,
			"mcp_sdk_version":  "sandloom-go/0.2.0 (protocol 2026-07-28)",
			"transport":        "streamable-http",
			"stateless":        true,
			"worker_id":        s.svc.WorkerID,
			"healthy":          s.svc.Healthy(),
			"running_sessions": s.svc.Runtime.RunningSessionsCount(),
			"running_execs":    s.svc.Runtime.RunningExecsCount(),
			"capabilities":     s.svc.Capabilities,
			"orphan_reaper":    s.svc.ReaperStatus,
		}, nil

	case "sandbox_resolve":
		prof := getStr("profile")
		if prof == "" {
			prof = "coding-default"
		}
		rr, err := s.svc.Resolve(ctx, getStr("sandbox_id"), getStr("workspace_scope_id"), prof)
		if err != nil {
			return nil, err
		}
		r, _ := s.svc.Database.FindRoute(ctx, rr.SandboxID)
		ph := s.svc.Settings.ProfileHash
		pid := prof
		if r != nil {
			ph = r.ProfileHash
			pid = r.ProfileID
		}
		return map[string]any{
			"sandbox_id":   rr.SandboxID,
			"generation":   rr.Generation,
			"status":       rr.Status,
			"storage_mode": rr.StorageMode,
			"profile_id":   pid,
			"profile_hash": ph,
			"worker_id":    rr.WorkerID,
		}, nil

	case "sandbox_create":
		sid := getStr("sandbox_id")
		gen := getInt64("generation")
		route, err := s.svc.Database.FindRoute(ctx, sid)
		if err != nil {
			return nil, err
		}
		if route == nil || route.Generation != gen || route.WorkerEpoch == nil {
			return nil, errors.New("STALE_SANDBOX_ROUTE")
		}
		res, err := s.svc.ProxyToWorker(ctx, sid, gen, http.MethodPost, "/internal/v1/sandboxes/"+sid, map[string]any{
			"generation":   gen,
			"sandbox_uid":  route.SandboxUID,
			"profile":      route.ProfileID,
			"worker_epoch": *route.WorkerEpoch,
		}, nil, 30*time.Second)
		if err != nil {
			return nil, err
		}
		if res.StatusCode >= 300 {
			return nil, errors.New(strings.TrimSpace(string(res.Body)))
		}
		status := "READY"
		var body map[string]any
		if json.Unmarshal(res.Body, &body) == nil {
			if st, ok := body["status"].(string); ok && st != "" {
				status = st
			}
		}
		return map[string]any{"sandbox_id": sid, "generation": gen, "status": status}, nil

	case "sandbox_status":
		r, err := s.svc.Database.FindRoute(ctx, getStr("sandbox_id"))
		if err != nil {
			return nil, err
		}
		if r == nil {
			return nil, errors.New("SANDBOX_NOT_FOUND")
		}
		return map[string]any{
			"sandbox_id":   r.SandboxID,
			"generation":   r.Generation,
			"status":       r.Status,
			"storage_mode": r.StorageMode,
			"profile_id":   r.ProfileID,
			"profile_hash": r.ProfileHash,
			"worker_id":    r.WorkerID,
		}, nil

	case "sandbox_audit_get":
		r, err := s.svc.Database.FindRoute(ctx, getStr("sandbox_id"))
		if err != nil {
			return nil, err
		}
		if r == nil {
			return nil, errors.New("SANDBOX_NOT_FOUND")
		}
		return service.RouteAudit(r), nil

	case "sandbox_exec":
		sid := getStr("sandbox_id")
		gen := getInt64("generation")
		bg := getBool("background")
		cwd := getStr("cwd")
		if cwd == "" {
			cwd = "/workspace"
		}
		payload := map[string]any{
			"exec_id":    getStr("exec_id"),
			"generation": gen,
			"argv":       args["argv"],
			"cwd":        cwd,
			"background": bg,
		}
		if env, ok := args["env"]; ok && env != nil {
			payload["env"] = env
		}
		timeout := 30 * time.Second
		if t := getInt64("timeout_seconds"); t > 0 {
			payload["timeout_seconds"] = t
			if !bg {
				timeout = time.Duration(t)*time.Second + time.Duration(s.svc.Settings.TerminateGraceSeconds*float64(time.Second)) + 15*time.Second
			}
		} else if !bg {
			timeout = time.Duration(s.svc.Settings.DefaultTimeoutSeconds)*time.Second + time.Duration(s.svc.Settings.TerminateGraceSeconds*float64(time.Second)) + 15*time.Second
		}
		if sc := getStr("exec_scope"); sc != "" {
			payload["exec_scope"] = sc
		}
		res, err := s.svc.ProxyToWorker(ctx, sid, gen, http.MethodPost, "/internal/v1/sandboxes/"+sid+"/exec", payload, nil, timeout)
		if err != nil {
			return nil, err
		}
		if res.StatusCode >= 300 {
			return nil, errors.New(strings.TrimSpace(string(res.Body)))
		}
		var out map[string]any
		_ = json.Unmarshal(res.Body, &out)
		return out, nil

	case "sandbox_exec_status":
		sid := getStr("sandbox_id")
		gen := getInt64("generation")
		eid := getStr("exec_id")
		res, err := s.svc.ProxyToWorker(ctx, sid, gen, http.MethodGet, "/internal/v1/sandboxes/"+sid+"/exec/"+eid, nil, nil, 30*time.Second)
		if err != nil {
			return nil, err
		}
		if res.StatusCode >= 300 {
			return nil, errors.New(strings.TrimSpace(string(res.Body)))
		}
		var out map[string]any
		_ = json.Unmarshal(res.Body, &out)
		return out, nil

	case "sandbox_cancel":
		sid := getStr("sandbox_id")
		gen := getInt64("generation")
		eid := getStr("exec_id")
		res, err := s.svc.ProxyToWorker(ctx, sid, gen, http.MethodPost, "/internal/v1/sandboxes/"+sid+"/exec/"+eid+"/cancel", nil, nil, 30*time.Second)
		if err != nil {
			return nil, err
		}
		if res.StatusCode >= 300 {
			return nil, errors.New(strings.TrimSpace(string(res.Body)))
		}
		var out map[string]any
		_ = json.Unmarshal(res.Body, &out)
		return out, nil

	case "sandbox_write_file":
		sid := getStr("sandbox_id")
		gen := getInt64("generation")
		res, err := s.svc.ProxyToWorker(ctx, sid, gen, http.MethodPut, "/internal/v1/sandboxes/"+sid+"/files", map[string]any{
			"generation":     gen,
			"path":           getStr("path"),
			"content_base64": getStr("content_base64"),
		}, nil, 60*time.Second)
		if err != nil {
			return nil, err
		}
		if res.StatusCode >= 300 {
			return nil, errors.New(strings.TrimSpace(string(res.Body)))
		}
		return map[string]any{"sandbox_id": sid, "generation": gen, "status": "WRITTEN"}, nil

	case "sandbox_read_file":
		sid := getStr("sandbox_id")
		gen := getInt64("generation")
		params := url.Values{"path": {getStr("path")}, "generation": {fmt.Sprintf("%d", gen)}}
		res, err := s.svc.ProxyToWorker(ctx, sid, gen, http.MethodGet, "/internal/v1/sandboxes/"+sid+"/files", nil, params, 60*time.Second)
		if err != nil {
			return nil, err
		}
		if res.StatusCode >= 300 {
			return nil, errors.New(strings.TrimSpace(string(res.Body)))
		}
		var out map[string]any
		_ = json.Unmarshal(res.Body, &out)
		return out, nil

	case "sandbox_suspend":
		return s.svc.Suspend(ctx, getStr("sandbox_id"), getInt64("generation"))

	case "sandbox_resume":
		return s.svc.Resume(ctx, getStr("sandbox_id"), "")

	case "sandbox_release":
		sid := getStr("sandbox_id")
		r, err := s.svc.Database.FindRoute(ctx, sid)
		if err != nil {
			return nil, err
		}
		if r != nil {
			if err := s.svc.Release(ctx, r, "CLIENT_RELEASE", ""); err != nil {
				return nil, err
			}
		}
		return map[string]any{"sandbox_id": sid, "status": "RELEASED"}, nil

	default:
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
}

func mcpToolDefinitions() []map[string]any {
	ro := map[string]any{"readOnlyHint": true, "idempotentHint": true, "openWorldHint": false}
	idemp := map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}
	destr := map[string]any{"readOnlyHint": false, "destructiveHint": true, "idempotentHint": true, "openWorldHint": false}
	schema := func(props map[string]any, req []string) map[string]any {
		return map[string]any{"type": "object", "properties": props, "required": req}
	}
	strProp := map[string]any{"type": "string"}
	intProp := map[string]any{"type": "integer"}
	boolProp := map[string]any{"type": "boolean"}

	return []map[string]any{
		{"name": "sandbox_profile", "title": "Sandbox runtime profile", "description": "Inspect the active sandbox profile, capabilities, and worker status.", "annotations": ro, "inputSchema": schema(map[string]any{}, []string{})},
		{"name": "sandbox_resolve", "description": "Resolve or assign a sandbox route and fencing generation.", "annotations": idemp, "inputSchema": schema(map[string]any{"sandbox_id": strProp, "workspace_scope_id": strProp, "profile": strProp}, []string{"sandbox_id", "workspace_scope_id"})},
		{"name": "sandbox_create", "description": "Ensure the resolved sandbox exists on its assigned worker.", "annotations": idemp, "inputSchema": schema(map[string]any{"sandbox_id": strProp, "generation": intProp}, []string{"sandbox_id", "generation"})},
		{"name": "sandbox_status", "description": "Inspect the current routing status of a sandbox.", "annotations": ro, "inputSchema": schema(map[string]any{"sandbox_id": strProp}, []string{"sandbox_id"})},
		{"name": "sandbox_audit_get", "description": "Fetch the lifecycle audit history of a sandbox.", "annotations": ro, "inputSchema": schema(map[string]any{"sandbox_id": strProp}, []string{"sandbox_id"})},
		{"name": "sandbox_exec", "description": "Execute a command inside a sandbox.", "annotations": destr, "inputSchema": schema(map[string]any{"sandbox_id": strProp, "generation": intProp, "exec_id": strProp, "argv": map[string]any{"type": "array", "items": strProp}, "cwd": strProp, "env": map[string]any{"type": "object"}, "timeout_seconds": intProp, "background": boolProp, "exec_scope": strProp}, []string{"sandbox_id", "generation", "exec_id", "argv"})},
		{"name": "sandbox_exec_status", "description": "Poll the status and output of a sandbox command.", "annotations": ro, "inputSchema": schema(map[string]any{"sandbox_id": strProp, "generation": intProp, "exec_id": strProp}, []string{"sandbox_id", "generation", "exec_id"})},
		{"name": "sandbox_cancel", "description": "Cancel a running sandbox command.", "annotations": idemp, "inputSchema": schema(map[string]any{"sandbox_id": strProp, "generation": intProp, "exec_id": strProp}, []string{"sandbox_id", "generation", "exec_id"})},
		{"name": "sandbox_write_file", "description": "Write a base64-encoded file into /workspace.", "annotations": idemp, "inputSchema": schema(map[string]any{"sandbox_id": strProp, "generation": intProp, "path": strProp, "content_base64": strProp}, []string{"sandbox_id", "generation", "path", "content_base64"})},
		{"name": "sandbox_read_file", "description": "Read a base64-encoded file from /workspace.", "annotations": ro, "inputSchema": schema(map[string]any{"sandbox_id": strProp, "generation": intProp, "path": strProp}, []string{"sandbox_id", "generation", "path"})},
		{"name": "sandbox_suspend", "description": "Suspend an idle sandbox to release its capacity slot while keeping its workspace.", "annotations": idemp, "inputSchema": schema(map[string]any{"sandbox_id": strProp, "generation": intProp}, []string{"sandbox_id", "generation"})},
		{"name": "sandbox_resume", "description": "Wake a suspended sandbox.", "annotations": idemp, "inputSchema": schema(map[string]any{"sandbox_id": strProp}, []string{"sandbox_id"})},
		{"name": "sandbox_release", "description": "Release a sandbox and delete its workspace.", "annotations": destr, "inputSchema": schema(map[string]any{"sandbox_id": strProp}, []string{"sandbox_id"})},
	}
}
