package workspace

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/fliaping/sandloom/internal/archive"
	"github.com/fliaping/sandloom/internal/supervisor"
)

// HelperRequest is one JSON-lines RPC sent to the per-UID helper child.
type HelperRequest struct {
	Op          string          `json:"op"`
	UID         int             `json:"uid"`
	Workspace   string          `json:"workspace,omitempty"`
	Root        string          `json:"root,omitempty"`
	Path        string          `json:"path,omitempty"`
	Parts       []string        `json:"parts,omitempty"`
	Archive     string          `json:"archive,omitempty"`
	Limits      *archive.Limits `json:"limits,omitempty"`
	Content     string          `json:"content,omitempty"`
	Limit       int             `json:"limit,omitempty"`
	Offset      int             `json:"offset,omitempty"`
	Parents     bool            `json:"parents,omitempty"`
	Recursive   bool            `json:"recursive,omitempty"`
	Source      string          `json:"source,omitempty"`
	Destination string          `json:"destination,omitempty"`
	Overwrite   bool            `json:"overwrite,omitempty"`
}

type HelperResponse struct {
	OK      bool            `json:"ok"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   string          `json:"error,omitempty"`
	Message string          `json:"message,omitempty"`
}

type persistentWorker struct {
	mu       sync.Mutex
	uid      int
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	reader   *bufio.Reader
	lastUsed time.Time
}

// UIDHelperPool maintains warm per-UID self-reexec helper processes so LayerFS File API
// calls execute in ~50us instead of spawning a new subprocess every time.
type UIDHelperPool struct {
	mu          sync.Mutex
	setprivPath string
	selfExe     string
	workers     map[int]*persistentWorker
}

func NewUIDHelperPool(setprivPath string) *UIDHelperPool {
	exe, _ := os.Executable()
	return &UIDHelperPool{
		setprivPath: setprivPath,
		selfExe:     exe,
		workers:     make(map[int]*persistentWorker),
	}
}

func (p *UIDHelperPool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for uid, w := range p.workers {
		w.mu.Lock()
		w.closeLocked()
		w.mu.Unlock()
		delete(p.workers, uid)
	}
}

func (p *UIDHelperPool) Evict(uid int) {
	p.mu.Lock()
	w, ok := p.workers[uid]
	if ok {
		delete(p.workers, uid)
	}
	p.mu.Unlock()
	if ok {
		w.mu.Lock()
		w.closeLocked()
		w.mu.Unlock()
	}
}

func (w *persistentWorker) closeLocked() {
	if w.stdin != nil {
		_ = w.stdin.Close()
		w.stdin = nil
	}
	if w.cmd != nil && w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
		_ = w.cmd.Wait()
		w.cmd = nil
	}
	w.reader = nil
}

func (p *UIDHelperPool) startWorkerLocked(w *persistentWorker) error {
	uidStr := strconv.Itoa(w.uid)
	var cmd *exec.Cmd
	if os.Geteuid() == 0 && w.uid != 0 {
		cmd = exec.Command(
			p.setprivPath,
			"--reuid", uidStr,
			"--regid", uidStr,
			"--clear-groups",
			"--no-new-privs",
			"--",
			p.selfExe, "uid-helper",
		)
	} else if os.Geteuid() == w.uid {
		cmd = exec.Command(p.selfExe, "uid-helper")
	} else {
		return &HelperError{Msg: "cannot drop to the sandbox UID without root"}
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	w.cmd = cmd
	w.stdin = stdin
	w.reader = bufio.NewReaderSize(stdout, 64*1024)
	w.lastUsed = time.Now()
	return nil
}

// Call dispatches one HelperRequest to the persistent helper for uid (retrying once on broken pipe).
func (p *UIDHelperPool) Call(uid int, req HelperRequest) (json.RawMessage, error) {
	req.UID = uid
	// Fast path: if already running as target UID in-process, dispatch directly with zero IPC!
	if os.Geteuid() == uid {
		resp := DispatchHelper(req)
		return decodeHelperResp(resp)
	}

	p.mu.Lock()
	w, ok := p.workers[uid]
	if !ok {
		w = &persistentWorker{uid: uid}
		p.workers[uid] = w
	}
	p.mu.Unlock()

	w.mu.Lock()
	defer w.mu.Unlock()

	line, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	line = append(line, '\n')

	for attempt := 0; attempt < 2; attempt++ {
		if w.cmd == nil {
			if err := p.startWorkerLocked(w); err != nil {
				return nil, &HelperError{Msg: err.Error()}
			}
		}
		if _, err := w.stdin.Write(line); err != nil {
			w.closeLocked()
			continue
		}
		respLine, err := w.reader.ReadBytes('\n')
		if err != nil {
			w.closeLocked()
			if attempt == 0 {
				continue
			}
			return nil, &HelperError{Msg: fmt.Sprintf("workspace helper failed: %v", err)}
		}
		w.lastUsed = time.Now()
		var resp HelperResponse
		if err := json.Unmarshal(respLine, &resp); err != nil {
			w.closeLocked()
			return nil, &HelperError{Msg: fmt.Sprintf("workspace helper invalid JSON: %v", err)}
		}
		return decodeHelperResp(resp)
	}
	return nil, &HelperError{Msg: "workspace helper unavailable"}
}

func decodeHelperResp(resp HelperResponse) (json.RawMessage, error) {
	if resp.OK {
		return resp.Result, nil
	}
	switch resp.Error {
	case "ValueError":
		return nil, &ClientError{Msg: resp.Message}
	case "ArchiveError":
		return nil, &archive.ArchiveError{Msg: resp.Message}
	case "SourceOpenError":
		return nil, &SourceOpenError{Msg: resp.Message}
	case "RuntimeError":
		return nil, errors.New(resp.Message)
	default:
		return nil, &HelperError{Msg: fmt.Sprintf("%s: %s", resp.Error, resp.Message)}
	}
}

// DispatchHelper executes one HelperRequest in the current process.
func DispatchHelper(req HelperRequest) HelperResponse {
	okResp := func(v any) HelperResponse {
		b, _ := json.Marshal(v)
		return HelperResponse{OK: true, Result: b}
	}
	errResp := func(err error) HelperResponse {
		var ce *ClientError
		if errors.As(err, &ce) {
			return HelperResponse{OK: false, Error: "ValueError", Message: ce.Msg}
		}
		var ae *archive.ArchiveError
		if errors.As(err, &ae) {
			return HelperResponse{OK: false, Error: "ArchiveError", Message: ae.Msg}
		}
		var se *SourceOpenError
		if errors.As(err, &se) {
			return HelperResponse{OK: false, Error: "SourceOpenError", Message: se.Msg}
		}
		return HelperResponse{OK: false, Error: "RuntimeError", Message: err.Error()}
	}

	switch req.Op {
	case "disk_usage":
		return okResp(supervisor.DiskUsage(req.Root))
	case "mounted":
		return okResp(IsMountAlive(req.Path))
	case "archive":
		limits := archive.DefaultLimits()
		if req.Limits != nil {
			limits = *req.Limits
		}
		fd, err := OpenDirectory(req.Root, req.Parts, false, nil)
		if err != nil {
			return errResp(&SourceOpenError{Msg: err.Error()})
		}
		digest, size, err := archive.SnapshotFD(fd, req.Archive, limits)
		_ = closeFD(fd)
		if err != nil {
			return errResp(err)
		}
		return okResp(map[string]any{"digest": digest, "size_bytes": size})
	}

	files := &Files{Workspace: req.Workspace, UID: req.UID}
	switch req.Op {
	case "read":
		data, err := files.Read(req.Path, int64(req.Limit))
		if err != nil {
			return errResp(err)
		}
		return okResp(base64.StdEncoding.EncodeToString(data))
	case "write":
		data, err := base64.StdEncoding.DecodeString(req.Content)
		if err != nil {
			return errResp(&ClientError{Msg: "invalid base64 content"})
		}
		if err := files.Write(req.Path, data); err != nil {
			return errResp(err)
		}
		return okResp(nil)
	case "list":
		entries, total, hasMore, err := files.List(req.Path, req.Limit, req.Offset)
		if err != nil {
			return errResp(err)
		}
		return okResp(map[string]any{"entries": entries, "total": total, "has_more": hasMore})
	case "mkdir":
		if err := files.Mkdir(req.Path, req.Parents); err != nil {
			return errResp(err)
		}
		return okResp(nil)
	case "delete":
		if err := files.Delete(req.Path, req.Recursive); err != nil {
			return errResp(err)
		}
		return okResp(nil)
	case "move":
		if err := files.Move(req.Source, req.Destination, req.Overwrite); err != nil {
			return errResp(err)
		}
		return okResp(nil)
	default:
		return errResp(&ClientError{Msg: "unknown helper operation " + req.Op})
	}
}

func closeFD(fd int) error {
	return os.NewFile(uintptr(fd), "").Close()
}

// RunHelperLoop serves newline-delimited JSON requests on stdin/stdout until EOF.
func RunHelperLoop() int {
	reader := bufio.NewReaderSize(os.Stdin, 64*1024)
	writer := bufio.NewWriterSize(os.Stdout, 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			var req HelperRequest
			var resp HelperResponse
			if jerr := json.Unmarshal(line, &req); jerr != nil {
				resp = HelperResponse{OK: false, Error: "ValueError", Message: jerr.Error()}
			} else {
				resp = DispatchHelper(req)
			}
			out, _ := json.Marshal(resp)
			_, _ = writer.Write(out)
			_ = writer.WriteByte('\n')
			_ = writer.Flush()
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0
			}
			return 1
		}
	}
}
