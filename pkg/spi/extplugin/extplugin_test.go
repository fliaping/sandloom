package extplugin_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/fliaping/sandloom/pkg/spi"
	_ "github.com/fliaping/sandloom/pkg/spi/extplugin"
)

// ── 1. Go Compile-Time SPI Registration & Fail-Closed Test ──

type goStubBroker struct{}

func (g *goStubBroker) ResolveEnv(_ context.Context, sid string, _ int64, in map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = "go-resolved:" + sid + ":" + v
	}
	return out, nil
}
func (g *goStubBroker) Close() error { return nil }

func TestGoCompileTimeSPIAndFailClosed(t *testing.T) {
	spi.RegisterCredentialBroker("go-stub-test", func(_ spi.Config) (spi.CredentialBroker, error) {
		return &goStubBroker{}, nil
	})

	broker, err := spi.CreateCredentialBroker("go-stub-test", spi.Config{})
	if err != nil {
		t.Fatalf("CreateCredentialBroker: %v", err)
	}
	defer broker.Close()

	env, err := broker.ResolveEnv(context.Background(), "sbx-1", 1, map[string]string{"API_KEY": "vault://k1"})
	if err != nil || env["API_KEY"] != "go-resolved:sbx-1:vault://k1" {
		t.Fatalf("unexpected resolved env: %v err=%v", env, err)
	}

	// Unknown backend must fail closed.
	if _, err := spi.CreateCredentialBroker("nonexistent-broker", spi.Config{}); err == nil {
		t.Fatalf("expected fail-closed error for unknown plugin")
	}
}

// ── 2. Cross-Language Python UDS (unix://) HTTP/JSON Plugin Test ──

func TestPythonUDSPlugin(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	tmp := t.TempDir()
	sockPath := filepath.Join(tmp, "plugin.sock")
	storeDir := filepath.Join(tmp, "store")
	_ = os.MkdirAll(storeDir, 0o755)
	scriptPath := filepath.Join(tmp, "uds_plugin.py")

	pyCode := `
import http.server, json, os, shutil, socketserver, sys

SOCK = sys.argv[1]
STORE = sys.argv[2]
EVENTS = []

class UnixHTTPServer(socketserver.UnixStreamServer):
    allow_reuse_address = True

class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass
    def do_POST(self):
        n = int(self.headers.get("Content-Length", "0"))
        req = json.loads(self.rfile.read(n).decode())
        method = req.get("method")
        params = req.get("params") or {}
        if method == "ResolveEnv":
            resolved = {k: f"py-uds:{params['sandbox_id']}:{v}" for k, v in params.get("sensitive_env", {}).items()}
            resp = {"ok": True, "result": {"env": resolved}}
        elif method == "EnsureBucket":
            os.makedirs(STORE, exist_ok=True)
            resp = {"ok": True}
        elif method == "UploadFile":
            dst = os.path.join(STORE, params["key"].replace("/", "_"))
            shutil.copyfile(params["path"], dst)
            resp = {"ok": True, "result": {"uri": "pyuds://" + params["key"]}}
        elif method == "DownloadTo":
            key = params["key_or_uri"].removeprefix("pyuds://")
            src = os.path.join(STORE, key.replace("/", "_"))
            if not os.path.exists(src):
                resp = {"ok": False, "error": "NotFound", "message": "missing key"}
            else:
                shutil.copyfile(src, params["destination"])
                resp = {"ok": True}
        elif method == "Delete":
            key = params["key_or_uri"].removeprefix("pyuds://")
            src = os.path.join(STORE, key.replace("/", "_"))
            if os.path.exists(src):
                os.remove(src)
            resp = {"ok": True}
        elif method == "Emit":
            EVENTS.append(params.get("record"))
            resp = {"ok": True, "result": {"count": len(EVENTS)}}
        else:
            resp = {"ok": False, "error": "UNKNOWN_METHOD", "message": str(method)}
        body = json.dumps(resp).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

if os.path.exists(SOCK):
    os.remove(SOCK)
srv = UnixHTTPServer(SOCK, Handler)
srv.serve_forever()
`
	if err := os.WriteFile(scriptPath, []byte(pyCode), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("python3", scriptPath, sockPath, storeDir)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start python UDS plugin: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	// Wait for socket file to appear
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	uri := "unix://" + sockPath
	ctx := context.Background()

	// Test CredentialBroker over UDS
	broker, err := spi.CreateCredentialBroker(uri, spi.Config{})
	if err != nil {
		t.Fatalf("CreateCredentialBroker(UDS): %v", err)
	}
	defer broker.Close()
	resolved, err := broker.ResolveEnv(ctx, "sbx-uds", 2, map[string]string{"DB_PASS": "ref123"})
	if err != nil || resolved["DB_PASS"] != "py-uds:sbx-uds:ref123" {
		t.Fatalf("UDS ResolveEnv mismatch: %v err=%v", resolved, err)
	}

	// Test ObjectStore over UDS
	store, err := spi.CreateObjectStore(uri, spi.Config{})
	if err != nil {
		t.Fatalf("CreateObjectStore(UDS): %v", err)
	}
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatalf("EnsureBucket: %v", err)
	}
	srcFile := filepath.Join(tmp, "upload.txt")
	_ = os.WriteFile(srcFile, []byte("hello-from-go-to-python-uds"), 0o644)
	objURI, err := store.UploadFile(ctx, "templates/demo/v1.tar.gz", srcFile)
	if err != nil || objURI != "pyuds://templates/demo/v1.tar.gz" {
		t.Fatalf("UploadFile: uri=%q err=%v", objURI, err)
	}
	dstFile := filepath.Join(tmp, "download.txt")
	if err := store.DownloadTo(ctx, objURI, dstFile); err != nil {
		t.Fatalf("DownloadTo: %v", err)
	}
	got, _ := os.ReadFile(dstFile)
	if string(got) != "hello-from-go-to-python-uds" {
		t.Fatalf("downloaded content mismatch: %q", string(got))
	}
	if err := store.Delete(ctx, objURI); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := store.DownloadTo(ctx, objURI, dstFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected os.ErrNotExist after Delete, got: %v", err)
	}

	// Test TelemetrySink over UDS
	sink, err := spi.CreateTelemetrySink(uri, spi.Config{})
	if err != nil {
		t.Fatalf("CreateTelemetrySink(UDS): %v", err)
	}
	defer sink.Close()
	rec, _ := json.Marshal(map[string]any{"event": "test_event", "level": "INFO"})
	if err := sink.Emit(ctx, rec); err != nil {
		t.Fatalf("Emit: %v", err)
	}
}

// ── 3. Cross-Language Python Persistent Stdio (exec:) Plugin Test ──

func TestPythonStdioPlugin(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	tmp := t.TempDir()
	scriptPath := filepath.Join(tmp, "stdio_plugin.py")
	pyCode := `
import json, sys

workers = {}
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    req = json.loads(line)
    m = req.get("method")
    p = req.get("params") or {}
    if m == "Heartbeat":
        workers[p["worker_id"]] = p
        resp = {"ok": True}
    elif m == "Get":
        w = workers.get(p["worker_id"])
        resp = {"ok": True, "result": w}
    elif m == "Select":
        best = next(iter(workers.values()), None)
        resp = {"ok": True, "result": best}
    elif m == "ResolveEnv":
        out = {k: f"py-stdio:{v}" for k, v in p.get("sensitive_env", {}).items()}
        resp = {"ok": True, "result": {"env": out}}
    else:
        resp = {"ok": False, "error": "UNKNOWN_METHOD"}
    sys.stdout.write(json.dumps(resp) + "\n")
    sys.stdout.flush()
`
	if err := os.WriteFile(scriptPath, []byte(pyCode), 0o755); err != nil {
		t.Fatal(err)
	}

	uri := "exec:python3 " + scriptPath
	reg, err := spi.CreateRegistry(uri, spi.Config{})
	if err != nil {
		t.Fatalf("CreateRegistry(stdio): %v", err)
	}
	defer reg.Close()

	ctx := context.Background()
	if err := reg.Heartbeat(ctx, spi.WorkerInfo{
		WorkerID:    "py-w1",
		WorkerEpoch: "ep1",
		Endpoint:    "http://10.0.0.1:8080",
		Status:      "ACTIVE",
		Capacity:    64,
		ProfileHash: "h1",
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}
	w, err := reg.Select(ctx, "h1", nil, "")
	if err != nil || w == nil || w.WorkerID != "py-w1" {
		t.Fatalf("Select mismatch: %+v err=%v", w, err)
	}

	// Verify warm persistent process handles 50 back-to-back calls quickly.
	for range 50 {
		got, err := reg.Get(ctx, "py-w1")
		if err != nil || got == nil || got.WorkerID != "py-w1" {
			t.Fatalf("Get failed: %+v err=%v", got, err)
		}
	}
}
