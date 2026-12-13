package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	goruntime "runtime"
	"sort"
	"strings"

	"github.com/fliaping/sandloom/internal/config"
	"github.com/fliaping/sandloom/internal/preflight"
	sbxruntime "github.com/fliaping/sandloom/internal/runtime"
)

// Diagnose runs real probes in disposable directories without external services.
func Diagnose(ctx context.Context, settings *config.Settings) map[string]any {
	reqFeatures := settings.IsolationRequiredFeatures
	if reqFeatures == nil {
		reqFeatures = []string{}
	}
	optFeatures := settings.IsolationOptionalFeatures
	if optFeatures == nil {
		optFeatures = []string{}
	}
	warnings := preflight.CheckUserNamespaceSupport()
	if warnings == nil {
		warnings = []string{}
	}

	report := map[string]any{
		"schema_version": 1,
		"product":        "Sandloom",
		"status":         "blocked",
		"can_start":      false,
		"environment": map[string]any{
			"system":        platformSystem(),
			"kernel":        kernelRelease(),
			"architecture":  goruntime.GOARCH,
			"effective_uid": os.Geteuid(),
		},
		"requested_policy": map[string]any{
			"level":             settings.IsolationLevel,
			"network_mode":      settings.NetworkMode,
			"required_features": reqFeatures,
			"optional_features": optFeatures,
		},
		"warnings": warnings,
		"scope":    "local execution only; no database, Redis, S3 or private plugin checks",
		"errors":   []any{},
	}

	if goruntime.GOOS != "linux" {
		report["errors"] = []string{"Bubblewrap requires Linux. Run doctor inside the worker image."}
		return report
	}
	if settings.ExecutionBackend != "bubblewrap" {
		report["errors"] = []string{
			"The built-in doctor does not execute private or third-party backends. " +
				"Use their own diagnostic command and verify the running /healthz report.",
		}
		return report
	}
	if os.Geteuid() != 0 {
		report["errors"] = []string{
			"The UID-separated service requires root inside its trusted Linux worker. " +
				"This does not require privileged Docker or host root.",
		}
		return report
	}

	dir, err := os.MkdirTemp("", "sandloom-doctor-")
	if err != nil {
		report["errors"] = []string{truncate(err.Error(), 6000)}
		return report
	}
	defer func() { _ = os.RemoveAll(dir) }()
	// Sandbox UIDs must be able to traverse the disposable parent.
	_ = os.Chmod(dir, 0o711)

	diagnostic := *settings
	diagnostic.LocalRoot = filepath.Join(dir, "sandboxes")
	diagnostic.SharedRoot = ""
	diagnostic.TemplateRoot = filepath.Join(dir, "templates")
	diagnostic.ObjectStoreBackend = "disabled"
	diagnostic.TelemetrySink = ""
	diagnostic.CredentialBroker = "disabled"

	rt, err := sbxruntime.New(&diagnostic, nil)
	if err == nil {
		defer rt.Shutdown()
		var caps map[string]any
		caps, err = rt.Probe(ctx)
		if err == nil {
			report["capabilities"] = caps
			report["status"] = "ready"
			report["can_start"] = true
		}
	}
	if err != nil {
		report["errors"] = []string{truncate(err.Error(), 6000)}
		// Keep the failed policy visible while discovering alternatives.
		inventory := diagnostic
		inventory.IsolationLevel = "auto"
		inventory.IsolationRequiredFeatures = nil
		merged := map[string]struct{}{}
		for _, f := range settings.IsolationRequiredFeatures {
			merged[f] = struct{}{}
		}
		for _, f := range settings.IsolationOptionalFeatures {
			merged[f] = struct{}{}
		}
		invOpt := make([]string, 0, len(merged))
		for f := range merged {
			invOpt = append(invOpt, f)
		}
		sort.Strings(invOpt)
		inventory.IsolationOptionalFeatures = invOpt

		invRT, invErr := sbxruntime.New(&inventory, nil)
		if invErr == nil {
			defer invRT.Shutdown()
			var invCaps map[string]any
			invCaps, invErr = invRT.Probe(ctx)
			if invErr == nil {
				report["inventory"] = invCaps
			}
		}
		if invErr != nil {
			report["inventory_error"] = truncate(invErr.Error(), 6000)
		}
	}

	report["operator_guidance"] = []string{
		"Use required features for hard requirements; optional features may be skipped.",
		"Review probe failures against outer seccomp, AppArmor and kernel policies.",
		"Do not automatically grant privileged mode, SYS_ADMIN or mount the Docker socket.",
		"Re-run doctor and verify /healthz after an operator-approved configuration change.",
	}
	return report
}

// Run executes the sandloom-doctor CLI and returns exit code (0 ready, 2 blocked).
func Run(args []string, stdout io.Writer) int {
	fs := flag.NewFlagSet("sandloom-doctor", flag.ContinueOnError)
	jsonFlag := fs.Bool("json", false, "machine-readable report for Agents")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	var report map[string]any
	settings, err := config.Load()
	if err != nil {
		var verr *config.ValidationError
		if errors.As(err, &verr) {
			report = map[string]any{
				"schema_version": 1,
				"status":         "blocked",
				"can_start":      false,
				"errors": []map[string]any{
					{
						"field": []string{verr.Field},
						"type":  verr.Type,
					},
				},
			}
		} else {
			report = map[string]any{
				"schema_version": 1,
				"status":         "blocked",
				"can_start":      false,
				"errors": []map[string]any{
					{
						"field": []string{"settings"},
						"type":  "value_error",
					},
				},
			}
		}
	} else {
		report = Diagnose(context.Background(), settings)
	}

	raw, _ := json.MarshalIndent(report, "", "  ")
	if *jsonFlag {
		_, _ = fmt.Fprintln(stdout, string(raw))
	} else {
		_, _ = fmt.Fprintf(stdout, "Sandloom doctor: %v\n", report["status"])
		_, _ = fmt.Fprintln(stdout, string(raw))
	}
	if canStart, ok := report["can_start"].(bool); ok && canStart {
		return 0
	}
	return 2
}

func platformSystem() string {
	switch goruntime.GOOS {
	case "linux":
		return "Linux"
	case "darwin":
		return "Darwin"
	case "windows":
		return "Windows"
	default:
		return goruntime.GOOS
	}
}

func kernelRelease() string {
	if raw, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		return strings.TrimSpace(string(raw))
	}
	return ""
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
