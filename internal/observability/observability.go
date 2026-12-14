package observability

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fliaping/sandloom/pkg/spi"
)

const (
	maxLogBytes    = 20 * 1024 * 1024
	maxBackups     = 3
	normalQueueCap = 2048
	errorQueueCap  = 512
)

// Strict field allowlist matching Python's observability.py safe_payload().
var allowedFields = map[string]struct{}{
	"event": {}, "level": {}, "sandbox_id": {}, "exec_id": {},
	"worker_id": {}, "worker_epoch": {}, "generation": {},
	"route": {}, "method": {}, "status_code": {}, "error_code": {},
	"error_type": {}, "outcome": {}, "duration_ms": {},
	"queue_depth": {}, "dropped": {}, "delivery_failed": {},
	"sdk_accepted": {}, "file_failed": {}, "consumer_alive": {},
	"message": {},
}

type logEntry struct {
	isError bool
	line    []byte
}

type rotatingFile struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
}

func newRotatingFile(path string) *rotatingFile {
	return &rotatingFile{path: path}
}

func (rf *rotatingFile) write(line []byte) error {
	rf.mu.Lock()
	defer rf.mu.Unlock()
	if rf.f == nil {
		if err := os.MkdirAll(filepath.Dir(rf.path), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(rf.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		if st, err := f.Stat(); err == nil {
			rf.size = st.Size()
		}
		rf.f = f
	}
	if rf.size+int64(len(line)) > maxLogBytes {
		_ = rf.f.Close()
		rf.f = nil
		for i := maxBackups - 1; i >= 1; i-- {
			_ = os.Rename(fmt.Sprintf("%s.%d", rf.path, i), fmt.Sprintf("%s.%d", rf.path, i+1))
		}
		_ = os.Rename(rf.path, rf.path+".1")
		f, err := os.OpenFile(rf.path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		rf.f = f
		rf.size = 0
	}
	n, err := rf.f.Write(line)
	rf.size += int64(n)
	return err
}

func (rf *rotatingFile) close() {
	rf.mu.Lock()
	defer rf.mu.Unlock()
	if rf.f != nil {
		_ = rf.f.Close()
		rf.f = nil
	}
}

type Logger struct {
	mu             sync.Mutex
	normal         []logEntry
	errors         []logEntry
	cond           *sync.Cond
	stopping       bool
	done           chan struct{}
	infoFile       *rotatingFile
	errFile        *rotatingFile
	sinkName       string
	sink           spi.TelemetrySink
	dropped        atomic.Int64
	fileFailed     atomic.Int64
	sdkAccepted    atomic.Int64
	deliveryFailed atomic.Int64
	alive          atomic.Bool
}

// AttachSink attaches a Go or cross-language SPI TelemetrySink to the active async logger.
func AttachSink(name string, sink spi.TelemetrySink) {
	globalMu.Lock()
	l := globalLogger
	globalMu.Unlock()
	if l == nil {
		return
	}
	l.mu.Lock()
	l.sinkName = name
	l.sink = sink
	l.mu.Unlock()
}

var (
	globalMu     sync.Mutex
	globalLogger *Logger
)

// Configure initializes the singleton async JSON logger.
func Configure(dir string, sinkName string) *Logger {
	globalMu.Lock()
	if globalLogger != nil {
		if sinkName != "" {
			globalLogger.sinkName = sinkName
		}
		l := globalLogger
		globalMu.Unlock()
		return l
	}
	l := &Logger{
		infoFile: newRotatingFile(filepath.Join(dir, "sandbox.log")),
		errFile:  newRotatingFile(filepath.Join(dir, "sandbox.err")),
		sinkName: sinkName,
		done:     make(chan struct{}),
	}
	l.cond = sync.NewCond(&l.mu)
	l.alive.Store(true)
	go l.loop()
	globalLogger = l
	globalMu.Unlock()
	Event("logging_initialized", "INFO", map[string]any{"outcome": "success"})
	return l
}

// Close flushes and shuts down the global logger.
func Close() {
	globalMu.Lock()
	l := globalLogger
	globalMu.Unlock()
	if l == nil {
		return
	}
	l.mu.Lock()
	l.stopping = true
	l.cond.Broadcast()
	l.mu.Unlock()
	select {
	case <-l.done:
	case <-time.After(2 * time.Second):
	}
	l.infoFile.close()
	l.errFile.close()
	l.mu.Lock()
	s := l.sink
	l.sink = nil
	l.mu.Unlock()
	if s != nil {
		_ = s.Close()
	}
}

func (l *Logger) loop() {
	defer func() {
		l.alive.Store(false)
		close(l.done)
	}()
	var batch []logEntry
	var infoBuf []byte
	var errBuf []byte
	for {
		l.mu.Lock()
		for len(l.errors) == 0 && len(l.normal) == 0 && !l.stopping {
			l.cond.Wait()
		}
		batch = batch[:0]
		for len(batch) < 64 && len(l.errors) > 0 {
			batch = append(batch, l.errors[0])
			l.errors = l.errors[1:]
		}
		for len(batch) < 64 && len(l.normal) > 0 {
			batch = append(batch, l.normal[0])
			l.normal = l.normal[1:]
		}
		stopping := l.stopping
		sink := l.sink
		l.mu.Unlock()

		if len(batch) > 0 {
			infoBuf = infoBuf[:0]
			errBuf = errBuf[:0]
			for _, item := range batch {
				infoBuf = append(infoBuf, item.line...)
				if item.isError {
					errBuf = append(errBuf, item.line...)
				}
				if sink != nil {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					if err := sink.Emit(ctx, item.line); err != nil {
						l.deliveryFailed.Add(1)
					} else {
						l.sdkAccepted.Add(1)
					}
					cancel()
				}
			}
			_, _ = os.Stderr.Write(infoBuf)
			if err := l.infoFile.write(infoBuf); err != nil {
				l.fileFailed.Add(1)
			}
			if len(errBuf) > 0 {
				if err := l.errFile.write(errBuf); err != nil {
					l.fileFailed.Add(1)
				}
			}
			continue
		}
		if stopping {
			return
		}
	}
}

func (l *Logger) enqueue(entry logEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if entry.isError {
		if len(l.errors) >= errorQueueCap {
			l.errors = l.errors[1:]
			l.dropped.Add(1)
		}
		l.errors = append(l.errors, entry)
	} else {
		if len(l.normal) >= normalQueueCap {
			l.normal = l.normal[1:]
			l.dropped.Add(1)
		}
		l.normal = append(l.normal, entry)
	}
	l.cond.Signal()
}

// Event writes one structured JSON log record respecting the strict field allowlist.
func Event(name, level string, fields map[string]any) {
	payload := map[string]any{
		"timestamp": float64(time.Now().UnixNano()) / 1e9,
		"level":     level,
		"logger":    "agent_sandbox.events",
		"event":     name,
	}
	for k, v := range fields {
		if _, ok := allowedFields[k]; ok {
			payload[k] = v
		}
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	line := append(b, '\n')

	globalMu.Lock()
	l := globalLogger
	globalMu.Unlock()
	if l != nil {
		isErr := level == "WARNING" || level == "ERROR" || level == "CRITICAL"
		l.enqueue(logEntry{isError: isErr, line: line})
		return
	}
	_, _ = os.Stderr.Write(line)
}

// Status returns the logging health report embedded in /healthz.
func Status() map[string]any {
	globalMu.Lock()
	l := globalLogger
	globalMu.Unlock()
	if l == nil {
		return map[string]any{"enabled": false}
	}
	l.mu.Lock()
	qDepth := len(l.normal) + len(l.errors)
	l.mu.Unlock()
	return map[string]any{
		"enabled":         true,
		"sink_configured": l.sinkName != "",
		"queue_depth":     qDepth,
		"dropped":         l.dropped.Load(),
		"delivery_failed": l.deliveryFailed.Load(),
		"sdk_accepted":    l.sdkAccepted.Load(),
		"file_failed":     l.fileFailed.Load(),
		"consumer_alive":  l.alive.Load(),
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

// RequestLoggingMiddleware emits sandbox_http_completed skipping /health, /healthz, /metrics.
func RequestLoggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health", "/healthz", "/metrics":
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		level := "INFO"
		if rec.status >= 400 {
			level = "WARNING"
		}
		Event("sandbox_http_completed", level, map[string]any{
			"route":       r.URL.Path,
			"method":      r.Method,
			"status_code": rec.status,
			"error_type":  "",
			"sandbox_id":  r.PathValue("sandbox_id"),
			"exec_id":     r.PathValue("exec_id"),
			"duration_ms": time.Since(start).Milliseconds(),
		})
	})
}
