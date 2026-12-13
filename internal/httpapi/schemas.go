package httpapi

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/fliaping/sandloom/internal/config"
)

var (
	idPattern           = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)
	templateNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
)

// Allowed field names for redacted 422 responses (matches Python _REQUEST_FIELDS).
var allowedValidationFields = map[string]struct{}{
	"argv": {}, "background": {}, "content_base64": {}, "cwd": {}, "env": {},
	"exec_id": {}, "exec_scope": {}, "generation": {}, "path": {}, "profile": {},
	"sandbox_id": {}, "sandbox_uid": {}, "sensitive_env": {}, "timeout_seconds": {},
	"worker_epoch": {}, "workspace_scope_id": {},
}

type ResolveRequest struct {
	SandboxID        string `json:"sandbox_id"`
	WorkspaceScopeID string `json:"workspace_scope_id"`
	Profile          string `json:"profile"`
}

func (r *ResolveRequest) Validate() []string {
	var bad []string
	if len(r.SandboxID) < 3 || len(r.SandboxID) > 128 || !idPattern.MatchString(r.SandboxID) {
		bad = append(bad, "sandbox_id")
	}
	if len(r.WorkspaceScopeID) < 1 || len(r.WorkspaceScopeID) > 191 {
		bad = append(bad, "workspace_scope_id")
	}
	if r.Profile == "" {
		r.Profile = "coding-default"
	} else if len(r.Profile) > 64 {
		bad = append(bad, "profile")
	}
	return bad
}

type ConnectSandboxRequest struct {
	Generation int64 `json:"generation"`
}

func (r *ConnectSandboxRequest) Validate() []string {
	if r.Generation < 1 {
		return []string{"generation"}
	}
	return nil
}

type CreateSandboxRequest struct {
	Generation  int64  `json:"generation"`
	SandboxUID  int    `json:"sandbox_uid"`
	Profile     string `json:"profile"`
	WorkerEpoch string `json:"worker_epoch"`
}

func (r *CreateSandboxRequest) Validate() []string {
	var bad []string
	if r.Generation < 1 {
		bad = append(bad, "generation")
	}
	if r.SandboxUID < 1 {
		bad = append(bad, "sandbox_uid")
	}
	if len(r.Profile) < 1 || len(r.Profile) > 64 {
		bad = append(bad, "profile")
	}
	if len(r.WorkerEpoch) < 1 || len(r.WorkerEpoch) > 64 {
		bad = append(bad, "worker_epoch")
	}
	return bad
}

type SuspendSandboxRequest struct {
	Generation int64 `json:"generation"`
}

func (r *SuspendSandboxRequest) Validate() []string {
	if r.Generation < 1 {
		return []string{"generation"}
	}
	return nil
}

type ResumeLocalRequest struct {
	CreateSandboxRequest
	Restore string `json:"restore"`
}

func (r *ResumeLocalRequest) Validate() []string {
	bad := r.CreateSandboxRequest.Validate()
	if r.Restore == "" {
		r.Restore = "reuse"
	}
	if r.Restore != "reuse" && r.Restore != "snapshot" && r.Restore != "layerfs" {
		bad = append(bad, "request")
	}
	return bad
}

type ExecAPIRequest struct {
	ExecID         string            `json:"exec_id"`
	Generation     int64             `json:"generation"`
	Argv           []string          `json:"argv"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	SensitiveEnv   map[string]string `json:"sensitive_env"`
	TimeoutSeconds *int              `json:"timeout_seconds"`
	Background     bool              `json:"background"`
	ExecScope      *string           `json:"exec_scope"`
}

func (r *ExecAPIRequest) Validate() []string {
	var bad []string
	if len(r.ExecID) < 3 || len(r.ExecID) > 128 || !idPattern.MatchString(r.ExecID) {
		bad = append(bad, "exec_id")
	}
	if r.Generation < 1 {
		bad = append(bad, "generation")
	}
	if len(r.Argv) < 1 || len(r.Argv) > 256 {
		bad = append(bad, "argv")
	} else {
		for _, a := range r.Argv {
			if strings.ContainsRune(a, 0) || len(a) > 65536 {
				bad = append(bad, "argv")
				break
			}
		}
	}
	if r.Cwd == "" {
		r.Cwd = "/workspace"
	}
	if len(r.Cwd) > 4096 || (r.Cwd != "/workspace" && !strings.HasPrefix(r.Cwd, "/workspace/")) {
		bad = append(bad, "cwd")
	} else {
		for _, seg := range strings.Split(r.Cwd, "/") {
			if seg == ".." {
				bad = append(bad, "cwd")
				break
			}
		}
	}
	if len(r.Env) > 128 {
		bad = append(bad, "env")
	} else {
		for k, v := range r.Env {
			if len(k) > 256 || len(v) > 65536 {
				bad = append(bad, "env")
				break
			}
		}
	}
	if len(r.SensitiveEnv) > 8 {
		bad = append(bad, "sensitive_env")
	}
	if r.TimeoutSeconds != nil && (*r.TimeoutSeconds < 1 || *r.TimeoutSeconds > 86400) {
		bad = append(bad, "timeout_seconds")
	}
	if r.ExecScope != nil && *r.ExecScope != "" {
		s := *r.ExecScope
		if len(s) < 3 || len(s) > 128 || !idPattern.MatchString(s) {
			bad = append(bad, "exec_scope")
		}
	}
	return bad
}

type FileWriteRequest struct {
	Generation    int64  `json:"generation"`
	Path          string `json:"path"`
	ContentBase64 string `json:"content_base64"`
}

func (r *FileWriteRequest) Validate() []string {
	var bad []string
	if r.Generation < 1 {
		bad = append(bad, "generation")
	}
	if len(r.Path) < 1 || len(r.Path) > 4096 {
		bad = append(bad, "path")
	}
	if len(r.ContentBase64) > 45*1024*1024 {
		bad = append(bad, "content_base64")
	}
	return bad
}

type MakeDirectoryRequest struct {
	Generation int64  `json:"generation"`
	Path       string `json:"path"`
	Parents    bool   `json:"parents"`
}

func (r *MakeDirectoryRequest) Validate() []string {
	var bad []string
	if r.Generation < 1 {
		bad = append(bad, "generation")
	}
	if len(r.Path) < 1 || len(r.Path) > 4096 {
		bad = append(bad, "path")
	}
	return bad
}

type DeletePathRequest struct {
	Generation int64  `json:"generation"`
	Path       string `json:"path"`
	Recursive  bool   `json:"recursive"`
}

func (r *DeletePathRequest) Validate() []string {
	var bad []string
	if r.Generation < 1 {
		bad = append(bad, "generation")
	}
	if len(r.Path) < 1 || len(r.Path) > 4096 {
		bad = append(bad, "path")
	}
	return bad
}

type MovePathRequest struct {
	Generation  int64  `json:"generation"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Overwrite   bool   `json:"overwrite"`
}

func (r *MovePathRequest) Validate() []string {
	var bad []string
	if r.Generation < 1 {
		bad = append(bad, "generation")
	}
	if len(r.Source) < 1 || len(r.Source) > 4096 {
		bad = append(bad, "request")
	}
	if len(r.Destination) < 1 || len(r.Destination) > 4096 {
		bad = append(bad, "request")
	}
	return bad
}

type TemplateBuildRequest struct {
	Generation  int64             `json:"generation"`
	Name        string            `json:"name"`
	SourcePath  string            `json:"source_path"`
	Description string            `json:"description"`
	Labels      map[string]string `json:"labels"`
}

func (r *TemplateBuildRequest) Validate() []string {
	var bad []string
	if r.Generation < 1 {
		bad = append(bad, "generation")
	}
	if len(r.Name) < 1 || len(r.Name) > 64 || !templateNamePattern.MatchString(r.Name) {
		bad = append(bad, "request")
	}
	if r.SourcePath == "" {
		r.SourcePath = "/envs"
	} else if len(r.SourcePath) > 4096 {
		bad = append(bad, "request")
	}
	if len(r.Description) > 1024 {
		bad = append(bad, "request")
	}
	if len(r.Labels) > 32 {
		bad = append(bad, "request")
	} else {
		for k, v := range r.Labels {
			if len(k) < 1 || len(k) > 64 || len(v) > 256 {
				bad = append(bad, "request")
				break
			}
		}
	}
	return bad
}

type TemplateAttachRequest struct {
	Generation int64    `json:"generation"`
	Templates  []string `json:"templates"`
}

func (r *TemplateAttachRequest) Validate() []string {
	var bad []string
	if r.Generation < 1 {
		bad = append(bad, "generation")
	}
	if len(r.Templates) < 1 || len(r.Templates) > 16 {
		bad = append(bad, "request")
	}
	return bad
}

func writeValidationError(w http.ResponseWriter, fields []string) {
	if len(fields) == 0 {
		fields = []string{"request"}
	}
	if len(fields) > 20 {
		fields = fields[:20]
	}
	errs := make([]map[string]any, 0, len(fields))
	for _, f := range fields {
		locField := "request"
		if _, ok := allowedValidationFields[f]; ok {
			locField = f
		}
		errs = append(errs, map[string]any{
			"loc":  []string{"body", locField},
			"type": "invalid_request",
			"msg":  "request field does not satisfy the sandbox contract",
		})
	}
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
		"detail": map[string]any{
			"code":    "SANDBOX_INVALID_REQUEST",
			"message": "request validation failed",
			"errors":  errs,
		},
	})
}

func decodeAndValidate(r *http.Request, dst any, validate func() []string) []string {
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return []string{"request"}
	}
	if validate != nil {
		return validate()
	}
	return nil
}

func reclamationPeriods(s *config.Settings) map[string]float64 {
	return map[string]float64{
		"maintenance_interval_seconds":   s.MaintenanceIntervalSeconds,
		"heartbeat_interval_seconds":     s.HeartbeatIntervalSeconds,
		"heartbeat_ttl_seconds":          float64(s.HeartbeatTTLSeconds),
		"idle_ttl_seconds":               float64(s.IdleTTLSeconds),
		"orphan_running_grace_seconds":   float64(s.OrphanRunningGraceSeconds),
		"orphan_release_grace_seconds":   float64(s.OrphanReleaseGraceSeconds),
		"suspended_retention_seconds":    float64(s.SuspendedRetentionSeconds),
		"orphan_dormant_dir_ttl_seconds": float64(s.OrphanDormantDirTTLSeconds),
	}
}
