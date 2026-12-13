package preflight

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/fliaping/sandloom/internal/config"
)

const capSetfcap = 31

// ValidateRuntimeEnvironment checks static config and returns non-blocking warnings.
func ValidateRuntimeEnvironment(s *config.Settings) ([]string, error) {
	var errs []string
	var warnings []string

	env, err := config.GetEnvironment()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(s.InternalToken) == "" {
		if env == "prod" {
			errs = append(errs, "SANDBOX_INTERNAL_TOKEN is not configured")
		} else {
			buf := make([]byte, 32)
			_, _ = rand.Read(buf)
			s.InternalToken = base64.RawURLEncoding.EncodeToString(buf)
			warnings = append(warnings, fmt.Sprintf("SANDBOX_INTERNAL_TOKEN is unset; generated a one-off token for the %s environment", env))
		}
	}
	if s.Port < 1 || s.Port > 65535 {
		errs = append(errs, fmt.Sprintf("HTTP port out of range: %d", s.Port))
	}
	if s.UIDStart < 1 || s.UIDEnd < s.UIDStart {
		errs = append(errs, fmt.Sprintf("invalid sandbox UID range: %d-%d", s.UIDStart, s.UIDEnd))
	}
	if float64(s.HeartbeatTTLSeconds) <= s.HeartbeatIntervalSeconds*2 {
		errs = append(errs, "heartbeat TTL must exceed twice the heartbeat interval")
	}
	if s.WorkerCapacity < 1 {
		errs = append(errs, "SANDBOX_WORKER_CAPACITY must be greater than 0")
	}
	if s.IdleTTLSeconds < 1 || s.MaintenanceIntervalSeconds < 1 {
		errs = append(errs, "sandbox idle TTL and maintenance interval must be greater than 0")
	}
	if s.DiskHighWatermarkPercent < 1 || s.DiskHighWatermarkPercent > 99 {
		errs = append(errs, "SANDBOX_DISK_HIGH_WATERMARK_PERCENT must be between 1 and 99")
	}
	if s.MinFreeBytes < 0 {
		errs = append(errs, "SANDBOX_MIN_FREE_BYTES must not be negative")
	}
	for _, item := range []struct {
		label string
		val   int64
	}{
		{"SANDBOX_TMPFS_BYTES", s.TmpfsBytes},
		{"SANDBOX_MAX_OUTPUT_BYTES", s.MaxOutputBytes},
		{"SANDBOX_MAX_FILE_API_BYTES", s.MaxFileAPIBytes},
		{"SANDBOX_DEFAULT_TIMEOUT_SECONDS", int64(s.DefaultTimeoutSeconds)},
	} {
		if item.val < 1 {
			errs = append(errs, item.label+" must be greater than 0")
		}
	}
	reqBins := []struct{ label, path string }{
		{"setpriv", s.SetprivPath},
		{"prlimit", s.PrlimitPath},
		{"bash", s.BashPath},
	}
	if s.IsolationLevel != "landlock" && s.IsolationLevel != "0" && s.IsolationLevel != "auto" {
		reqBins = append(reqBins, struct{ label, path string }{"bubblewrap", s.BubblewrapPath})
	}
	for _, item := range reqBins {
		st, err := os.Stat(item.path)
		if err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
			errs = append(errs, fmt.Sprintf("%s is missing or not executable: %s", item.label, item.path))
		}
	}
	wsRoot := s.WorkspaceRoot()
	if st, err := os.Lstat(wsRoot); err == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			errs = append(errs, fmt.Sprintf("the workspace root may not be a symlink: %s", wsRoot))
		}
	}

	warnings = append(warnings, CheckUserNamespaceSupport()...)

	if env != "local" {
		host := strings.TrimSpace(s.AdvertiseHost)
		if host == "" {
			errs = append(errs, "a non-local environment must set SANDBOX_ADVERTISE_HOST to an address agents can reach")
		} else if isLoopbackHost(host) {
			errs = append(errs, fmt.Sprintf("a non-local worker endpoint may not be a loopback address: %s", host))
		}
		if s.ObjectStoreBackend == "s3" && s.BlobStoreEndpoint != "" && s.BlobStoreBucket != "" {
			if os.Getenv("BLOBSTORE_ACCESS_KEY") == "" || os.Getenv("BLOBSTORE_SECRET_KEY") == "" {
				warnings = append(warnings, "BlobStore has an endpoint and bucket but no explicit credentials; falling back to the standard credential chain")
			}
		}
	}
	if len(errs) > 0 {
		return warnings, fmt.Errorf("runtime preflight failed: %s", strings.Join(errs, "; "))
	}
	return warnings, nil
}

// CheckUserNamespaceSupport detects AppArmor userns restriction and missing CAP_SETFCAP.
func CheckUserNamespaceSupport() []string {
	if runtime.GOOS != "linux" {
		return nil
	}
	var warnings []string
	if raw, err := os.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns"); err == nil {
		if strings.TrimSpace(string(raw)) == "1" {
			warnings = append(warnings, "kernel.apparmor_restrict_unprivileged_userns=1 strips capabilities from new user namespaces; Bubblewrap probes may fail with 'Operation not permitted'")
		}
	}
	if os.Geteuid() == 0 && !hasBoundingCap(capSetfcap) {
		warnings = append(warnings, "running as root without CAP_SETFCAP in the bounding set; Bubblewrap cannot map uid 0 in a new user namespace and every sandboxed command will fail")
	}
	return warnings
}

func hasBoundingCap(capBit int) bool {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return true
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "CapBnd:") {
			mask, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "CapBnd:")), 16, 64)
			if err != nil {
				return true
			}
			return mask&(uint64(1)<<uint(capBit)) != 0
		}
	}
	return true
}

func WriteStartupMarker(path, status, detail string) {
	if path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "agent-sandbox,status=%s,%s\n", status, detail)
}

func isLoopbackHost(host string) bool {
	norm := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if norm == "localhost" || norm == "localhost.localdomain" {
		return true
	}
	if a, err := netip.ParseAddr(norm); err == nil {
		return a.IsLoopback()
	}
	return false
}
