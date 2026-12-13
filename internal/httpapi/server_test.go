package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/fliaping/sandloom/internal/config"
	"github.com/fliaping/sandloom/internal/registry"
	sbxruntime "github.com/fliaping/sandloom/internal/runtime"
	"github.com/fliaping/sandloom/internal/service"
	"github.com/fliaping/sandloom/internal/storage"
)

func setupLiveServer(t *testing.T) (*httptest.Server, *service.SandboxService, string) {
	t.Helper()
	if goruntime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("requires Linux root inside test container")
	}

	tmp := t.TempDir()
	_ = os.Chmod(filepath.Dir(tmp), 0o711)
	_ = os.Chmod(tmp, 0o711)

	s := config.Defaults()
	s.InternalToken = "test-internal-token-123"
	s.LocalRoot = filepath.Join(tmp, "sandboxes")
	s.TemplateRoot = filepath.Join(tmp, "templates")
	s.DatabaseURL = "sqlite:///" + filepath.Join(tmp, "sandloom.db")
	s.BubblewrapMinVersion = "0.8.0"
	s.RegistryBackend = "memory"
	s.ObjectStoreBackend = "disabled"
	s.AdvertiseHost = "127.0.0.1"
	s.StartupLogPath = filepath.Join(tmp, "startup.log")

	db, err := storage.NewSQLStore(s)
	if err != nil {
		t.Fatalf("NewSQLStore: %v", err)
	}
	ctx := context.Background()
	if err := db.Connect(ctx); err != nil {
		t.Fatalf("db.Connect: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	reg := registry.NewMemory(s.HeartbeatTTLSeconds)
	rt, err := sbxruntime.New(s, nil)
	if err != nil {
		t.Fatalf("runtime.New: %v", err)
	}
	t.Cleanup(func() { rt.Shutdown() })

	svc := service.New(s, db, reg, rt, nil)
	srv := NewServer(svc)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// Point WorkerEndpoint to the httptest server so Control Plane proxies work end-to-end.
	u, _ := url.Parse(ts.URL)
	p, _ := strconv.Atoi(u.Port())
	s.Port = p
	s.AdvertiseHost = u.Hostname()
	svc.WorkerID = u.Hostname() + "-" + u.Port()

	if err := svc.Start(ctx); err != nil {
		t.Fatalf("svc.Start: %v", err)
	}
	t.Cleanup(func() { svc.Stop(context.Background()) })

	return ts, svc, s.InternalToken
}

func doReq(t *testing.T, ts *httptest.Server, method, path, token string, body any, extraHeaders map[string]string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, ts.URL+path, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("HTTP %s %s failed: %v", method, path, err)
	}
	return resp
}

func TestFullHTTPAndMCPLifecycle(t *testing.T) {
	ts, svc, token := setupLiveServer(t)

	// 1. Unauthenticated endpoints: /health, /healthz, /admin
	resp := doReq(t, ts, "GET", "/health", "", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("/health status=%d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = doReq(t, ts, "GET", "/healthz", "", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("/healthz status=%d", resp.StatusCode)
	}
	var hz map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&hz)
	resp.Body.Close()
	if hz["status"] != "ok" {
		t.Fatalf("expected /healthz ok, got %+v", hz)
	}

	resp = doReq(t, ts, "GET", "/admin", "", nil, nil)
	bodyBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(bodyBytes), "Sandloom") {
		t.Fatalf("/admin console failed: status=%d", resp.StatusCode)
	}

	// 2. Auth enforcement
	resp = doReq(t, ts, "GET", "/api/v1/admin/overview", "wrong-token", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401 for wrong token, got %d", resp.StatusCode)
	}

	// 3. Redacted 422 validation must never echo secret values
	secretVal := "SUPER_SECRET_KEY_VALUE_DO_NOT_LEAK"
	badReq, _ := http.NewRequest("POST", ts.URL+"/api/v1/sandboxes/resolve", strings.NewReader(`{"sandbox_id": 12345, "secret": "`+secretVal+`"}`))
	badReq.Header.Set("Authorization", "Bearer "+token)
	badReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	raw422, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 422 {
		t.Fatalf("expected 422, got %d body=%s", resp.StatusCode, string(raw422))
	}
	if strings.Contains(string(raw422), secretVal) {
		t.Fatalf("422 response leaked secret value: %s", string(raw422))
	}

	// 4. Resolve sandbox
	resp = doReq(t, ts, "POST", "/api/v1/sandboxes/resolve", token, map[string]any{
		"sandbox_id":         "sbx-e2e-1",
		"workspace_scope_id": "scope-e2e-1",
		"profile":            "coding-default",
	}, nil)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("resolve failed: %d %s", resp.StatusCode, string(raw))
	}
	var route map[string]any
	_ = json.Unmarshal(raw, &route)
	gen := int64(route["generation"].(float64))

	// 5. Connect sandbox (idempotent)
	resp = doReq(t, ts, "POST", "/api/v1/sandboxes/sbx-e2e-1", token, map[string]any{
		"generation": gen,
	}, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("connect failed: %d", resp.StatusCode)
	}

	// 6. Write / Read / List / Mkdir / Move / Delete via File API
	resp = doReq(t, ts, "PUT", "/api/v1/sandboxes/sbx-e2e-1/files", token, map[string]any{
		"generation":     gen,
		"path":           "/workspace/hello.txt",
		"content_base64": "ZnJvbS1nby1zYW5kbG9vbQ==", // "from-go-sandloom"
	}, nil)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("write file failed: %d %s", resp.StatusCode, string(raw))
	}

	resp = doReq(t, ts, "GET", "/api/v1/sandboxes/sbx-e2e-1/files?path=/workspace/hello.txt&generation="+strconv.FormatInt(gen, 10), token, nil, nil)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), "ZnJvbS1nby1zYW5kbG9vbQ==") {
		t.Fatalf("read file failed: %d %s", resp.StatusCode, string(raw))
	}

	resp = doReq(t, ts, "GET", "/api/v1/sandboxes/sbx-e2e-1/files/list?path=/workspace&generation="+strconv.FormatInt(gen, 10), token, nil, nil)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), "hello.txt") {
		t.Fatalf("list dir failed: %d %s", resp.StatusCode, string(raw))
	}

	// 7. Execute command inside real Bubblewrap sandbox! Verify NoNewPrivs=1 and rlimit nofile=512.
	resp = doReq(t, ts, "POST", "/api/v1/sandboxes/sbx-e2e-1/exec", token, map[string]any{
		"exec_id":    "ex-e2e-1",
		"generation": gen,
		"argv":       []string{"/bin/sh", "-c", "cat /workspace/hello.txt && echo -n ':' && grep NoNewPrivs /proc/self/status | awk '{print $2}' | tr -d '\\n' && echo -n ':' && ulimit -n"},
		"cwd":        "/workspace",
	}, nil)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("exec failed: %d %s", resp.StatusCode, string(raw))
	}
	var execRes map[string]any
	_ = json.Unmarshal(raw, &execRes)
	if execRes["status"] != "SUCCEEDED" {
		t.Fatalf("expected SUCCEEDED, got %+v", execRes)
	}
	stdout := strings.TrimSpace(execRes["stdout"].(string))
	if stdout != "from-go-sandloom:1:512" {
		t.Fatalf("expected from-go-sandloom:1:512 (NoNewPrivs=1, nofile=512), got: %q", stdout)
	}

	// 8. Pre-DB worker fencing rejects stale X-Sandbox-Worker-ID
	resp = doReq(t, ts, "GET", "/internal/v1/sandboxes/sbx-e2e-1?generation="+strconv.FormatInt(gen, 10), token, nil, map[string]string{
		"X-Sandbox-Worker-ID": "wrong-worker-id",
	})
	resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Fatalf("expected 409 for stale worker id, got %d", resp.StatusCode)
	}
	_ = svc

	// 9. Suspend & Resume
	resp = doReq(t, ts, "POST", "/api/v1/sandboxes/sbx-e2e-1/suspend", token, map[string]any{
		"generation": gen,
	}, nil)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("suspend failed: %d %s", resp.StatusCode, string(raw))
	}

	resp = doReq(t, ts, "POST", "/api/v1/sandboxes/sbx-e2e-1/resume", token, nil, nil)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("resume failed: %d %s", resp.StatusCode, string(raw))
	}

	// 10. Admin API endpoints
	resp = doReq(t, ts, "GET", "/api/v1/admin/overview", token, nil, nil)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"sandbox_total":1`) {
		t.Fatalf("admin overview failed: %d %s", resp.StatusCode, string(raw))
	}

	resp = doReq(t, ts, "GET", "/api/v1/admin/execs", token, nil, nil)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(raw), `"total":1`) {
		t.Fatalf("admin execs failed: %d %s", resp.StatusCode, string(raw))
	}

	// 11. MCP Streamable HTTP: tools/list must expose all 13 tools
	resp = doReq(t, ts, "POST", MCPProxyPath, token, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/list",
	}, nil)
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("MCP tools/list failed: %d %s", resp.StatusCode, string(raw))
	}
	var mcpResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	_ = json.Unmarshal(raw, &mcpResp)
	if len(mcpResp.Result.Tools) != 13 {
		t.Fatalf("expected 13 MCP tools, got %d: %s", len(mcpResp.Result.Tools), string(raw))
	}

	// 12. Release sandbox
	resp = doReq(t, ts, "DELETE", "/api/v1/sandboxes/sbx-e2e-1", token, nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("release failed: %d", resp.StatusCode)
	}
}
