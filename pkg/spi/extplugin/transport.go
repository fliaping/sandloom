// Package extplugin implements Sandloom's cross-language external plugin bridge.
//
// Any language (Python, Rust, Java, Node.js, C++, Go) can implement any of the
// 6 Sandloom SPIs using either transport:
//
//  1. Unix Domain Socket / HTTP:
//     unix:///run/sandloom/plugin.sock   or   http://127.0.0.1:9100
//     POST /spi/v1/call
//     Request:  {"api_version":1,"method":"<Method>","params":{...}}
//     Response: {"ok":true,"result":...}  or  {"ok":false,"error":"CODE","message":"..."}
//
//  2. Persistent stdio child process:
//     exec:/opt/plugins/my-plugin --flag value
//     One newline-delimited JSON request on stdin -> one JSON response line on stdout.
package extplugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/fliaping/sandloom/pkg/spi"
)

func init() {
	spi.SetExternalResolver(spi.ExternalResolver{
		MetadataStore:    NewMetadataStore,
		Registry:         NewRegistry,
		ObjectStore:      NewObjectStore,
		ExecutionBackend: NewExecutionBackend,
		TelemetrySink:    NewTelemetrySink,
		CredentialBroker: NewCredentialBroker,
	})
}

// RPCRequest is the universal wire request envelope for all external plugins.
type RPCRequest struct {
	APIVersion int    `json:"api_version"`
	Method     string `json:"method"`
	Params     any    `json:"params,omitempty"`
}

// RPCResponse is the universal wire response envelope returned by external plugins.
type RPCResponse struct {
	OK      bool            `json:"ok"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   string          `json:"error,omitempty"`
	Message string          `json:"message,omitempty"`
}

// RemoteError represents a structured error returned by a cross-language plugin.
type RemoteError struct {
	Code    string
	Message string
}

func (e *RemoteError) Error() string {
	if e.Code != "" {
		return e.Code
	}
	if e.Message != "" {
		return e.Message
	}
	return "SANDBOX_PLUGIN_ERROR"
}

// Transport invokes one RPC method against a cross-language plugin.
type Transport interface {
	Call(ctx context.Context, method string, params any, out any) error
	Close() error
}

// NewTransport constructs an HTTP/UDS or persistent stdio transport from an endpoint URI.
func NewTransport(endpoint string, cfg spi.Config) (Transport, error) {
	ep := strings.TrimSpace(endpoint)
	lower := strings.ToLower(ep)
	switch {
	case strings.HasPrefix(lower, "unix://"):
		sockPath := ep[len("unix://"):]
		if sockPath == "" {
			return nil, errors.New("extplugin: empty unix:// socket path")
		}
		return newUDSHTTPTransport(sockPath), nil
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		return newTCPHTTPTransport(strings.TrimRight(ep, "/")), nil
	case strings.HasPrefix(lower, "exec:"):
		cmdLine := strings.TrimSpace(ep[len("exec:"):])
		args := splitCommand(cmdLine)
		if len(args) == 0 {
			return nil, errors.New("extplugin: empty exec: command")
		}
		return newStdioTransport(args, cfg), nil
	default:
		return nil, fmt.Errorf("extplugin: unsupported plugin URI scheme: %q", endpoint)
	}
}

// ── HTTP / UDS Transport ──

type httpTransport struct {
	endpoint string
	client   *http.Client
}

func newUDSHTTPTransport(sockPath string) *httpTransport {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", sockPath)
		},
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
	}
	return &httpTransport{
		endpoint: "http://sandloom-plugin/spi/v1/call",
		client:   &http.Client{Transport: tr},
	}
}

func newTCPHTTPTransport(baseURL string) *httpTransport {
	tr := &http.Transport{
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 64,
		IdleConnTimeout:     90 * time.Second,
	}
	return &httpTransport{
		endpoint: baseURL + "/spi/v1/call",
		client:   &http.Client{Transport: tr},
	}
}

func (t *httpTransport) Call(ctx context.Context, method string, params any, out any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	payload, err := json.Marshal(RPCRequest{
		APIVersion: spi.APIVersion,
		Method:     method,
		Params:     params,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("extplugin(%s): %w", method, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024*1024))
	if err != nil {
		return fmt.Errorf("extplugin(%s): read response: %w", method, err)
	}
	if resp.StatusCode >= 400 {
		var rpcErr RPCResponse
		if json.Unmarshal(body, &rpcErr) == nil && (rpcErr.Error != "" || rpcErr.Message != "") {
			return &RemoteError{Code: rpcErr.Error, Message: rpcErr.Message}
		}
		return fmt.Errorf("extplugin(%s): HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return decodeRPCResponse(body, out)
}

func (t *httpTransport) Close() error {
	t.client.CloseIdleConnections()
	return nil
}

// ── Persistent Stdio JSON-Lines Transport ──

type stdioTransport struct {
	mu      sync.Mutex
	args    []string
	cfgJSON string
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	reader  *bufio.Reader
	closed  bool
}

func newStdioTransport(args []string, cfg spi.Config) *stdioTransport {
	raw, _ := json.Marshal(cfg.Raw)
	return &stdioTransport{
		args:    args,
		cfgJSON: string(raw),
	}
}

func (t *stdioTransport) ensureStartedLocked() error {
	if t.closed {
		return errors.New("extplugin: transport closed")
	}
	if t.cmd != nil && t.stdin != nil && t.reader != nil {
		return nil
	}
	cmd := exec.Command(t.args[0], t.args[1:]...)
	cmd.Env = append(os.Environ(), "SANDBOX_PLUGIN_CONFIG="+t.cfgJSON)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	t.cmd = cmd
	t.stdin = stdin
	t.reader = bufio.NewReaderSize(stdout, 64*1024)
	return nil
}

func (t *stdioTransport) resetLocked() {
	if t.stdin != nil {
		_ = t.stdin.Close()
		t.stdin = nil
	}
	if t.cmd != nil {
		if t.cmd.Process != nil {
			_ = t.cmd.Process.Kill()
		}
		_ = t.cmd.Wait()
		t.cmd = nil
	}
	t.reader = nil
}

func (t *stdioTransport) Call(ctx context.Context, method string, params any, out any) error {
	payload, err := json.Marshal(RPCRequest{
		APIVersion: spi.APIVersion,
		Method:     method,
		Params:     params,
	})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	t.mu.Lock()
	defer t.mu.Unlock()

	for attempt := range 2 {
		if err := t.ensureStartedLocked(); err != nil {
			return err
		}
		if _, err := t.stdin.Write(payload); err != nil {
			t.resetLocked()
			if attempt == 0 {
				continue
			}
			return fmt.Errorf("extplugin(%s): write: %w", method, err)
		}
		type readResult struct {
			line []byte
			err  error
		}
		ch := make(chan readResult, 1)
		go func(r *bufio.Reader) {
			line, rerr := r.ReadBytes('\n')
			ch <- readResult{line, rerr}
		}(t.reader)

		var res readResult
		if ctx != nil {
			select {
			case res = <-ch:
			case <-ctx.Done():
				t.resetLocked()
				return ctx.Err()
			}
		} else {
			res = <-ch
		}
		if res.err != nil {
			t.resetLocked()
			if attempt == 0 {
				continue
			}
			return fmt.Errorf("extplugin(%s): read: %w", method, res.err)
		}
		return decodeRPCResponse(res.line, out)
	}
	return fmt.Errorf("extplugin(%s): unreachable", method)
}

func (t *stdioTransport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	t.resetLocked()
	return nil
}

func decodeRPCResponse(raw []byte, out any) error {
	var resp RPCResponse
	if err := json.Unmarshal(bytes.TrimSpace(raw), &resp); err != nil {
		return fmt.Errorf("extplugin: invalid JSON response: %w", err)
	}
	if !resp.OK {
		if resp.Error == "NotFound" || resp.Error == "ENOENT" {
			return os.ErrNotExist
		}
		return &RemoteError{Code: resp.Error, Message: resp.Message}
	}
	if out != nil && len(resp.Result) > 0 && string(resp.Result) != "null" {
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return fmt.Errorf("extplugin: decode result: %w", err)
		}
	}
	return nil
}

// splitCommand performs simple shell-like whitespace + quote splitting for exec: URIs.
func splitCommand(s string) []string {
	var args []string
	var cur strings.Builder
	var quote rune
	inToken := false
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote = r
			inToken = true
		case r == ' ' || r == '\t':
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		default:
			cur.WriteRune(r)
			inToken = true
		}
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args
}
