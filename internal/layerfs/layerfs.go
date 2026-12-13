package layerfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fliaping/sandloom/internal/workspace"
)

const (
	Branch      = "work"
	Workspace   = "host:" + Branch
	CallTimeout = 120 * time.Second

	CapSetGID   = 6
	CapSetUID   = 7
	CapSysAdmin = 21
)

var passwdMu sync.Mutex

// Error represents a LayerFS operational error carrying a Sandloom error code.
type Error struct {
	Code string
}

func (e *Error) Error() string { return e.Code }

// ProjectName hashes sandboxID into a valid <=63-char lowercase LayerFS project name.
func ProjectName(sandboxID string) string {
	sum := sha256.Sum256([]byte(sandboxID))
	return "sb-" + hex.EncodeToString(sum[:])[:40]
}

// HasEffectiveCapability checks CapEff in statusPath (default /proc/self/status).
func HasEffectiveCapability(capBit int, statusPath string) bool {
	if statusPath == "" {
		statusPath = "/proc/self/status"
	}
	raw, err := os.ReadFile(statusPath)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "CapEff:") {
			hexStr := strings.TrimSpace(strings.TrimPrefix(line, "CapEff:"))
			mask, err := strconv.ParseUint(hexStr, 16, 64)
			if err != nil {
				return false
			}
			return mask&(uint64(1)<<uint(capBit)) != 0
		}
	}
	return false
}

// IdentityIDMap builds a 1:1 child-to-parent uid_map/gid_map from an outer map.
func IdentityIDMap(raw string) string {
	var lines []string
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s %s %s", fields[0], fields[0], fields[2]))
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// IDMapCovers checks whether raw covers UID 0 and every UID in [uidStart, uidEnd].
func IDMapCovers(raw string, uidStart, uidEnd int) bool {
	type span struct{ lo, hi int64 }
	var spans []span
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		start, err1 := strconv.ParseInt(fields[0], 10, 64)
		length, err2 := strconv.ParseInt(fields[2], 10, 64)
		if err1 != nil || err2 != nil || length <= 0 {
			continue
		}
		spans = append(spans, span{lo: start, hi: start + length - 1})
	}
	if len(spans) == 0 {
		return false
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].lo < spans[j].lo })
	merged := []span{spans[0]}
	for _, sp := range spans[1:] {
		last := &merged[len(merged)-1]
		if sp.lo <= last.hi+1 {
			if sp.hi > last.hi {
				last.hi = sp.hi
			}
		} else {
			merged = append(merged, sp)
		}
	}
	covers := func(lo, hi int64) bool {
		for _, m := range merged {
			if m.lo <= lo && hi <= m.hi {
				return true
			}
		}
		return false
	}
	if !covers(0, 0) {
		return false
	}
	if uidEnd >= uidStart && !covers(int64(uidStart), int64(uidEnd)) {
		return false
	}
	return true
}

func appendLineSafe(path, line string) error {
	needsNL := false
	if f, err := os.Open(path); err == nil {
		if st, err := f.Stat(); err == nil && st.Size() > 0 {
			buf := make([]byte, 1)
			if _, err := f.ReadAt(buf, st.Size()-1); err == nil && buf[0] != '\n' {
				needsNL = true
			}
		}
		_ = f.Close()
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if needsNL {
		if _, err := f.WriteString("\n"); err != nil {
			return err
		}
	}
	_, err = f.WriteString(line)
	return err
}

// EnsurePasswdEntry guarantees fusermount3 sees /etc/passwd and /etc/group entries for uid.
func EnsurePasswdEntry(uid int) error {
	passwdMu.Lock()
	defer passwdMu.Unlock()
	uidStr := strconv.Itoa(uid)
	_, errPwd := user.LookupId(uidStr)
	_, errGrp := user.LookupGroupId(uidStr)
	if errPwd == nil && errGrp == nil {
		return nil
	}
	name := fmt.Sprintf("sbx%d", uid)
	if errPwd != nil {
		if err := appendLineSafe("/etc/passwd", fmt.Sprintf("%s:x:%d:%d:Sandloom sandbox:/nonexistent:/usr/sbin/nologin\n", name, uid, uid)); err != nil {
			return &Error{Code: "SANDBOX_LAYERFS_PASSWD_UNWRITABLE"}
		}
	}
	if errGrp != nil {
		if err := appendLineSafe("/etc/group", fmt.Sprintf("%s:x:%d:\n", name, uid)); err != nil {
			return &Error{Code: "SANDBOX_LAYERFS_PASSWD_UNWRITABLE"}
		}
	}
	return nil
}

func unescapeMount(v string) string {
	v = strings.ReplaceAll(v, `\040`, " ")
	v = strings.ReplaceAll(v, `\011`, "\t")
	v = strings.ReplaceAll(v, `\012`, "\n")
	v = strings.ReplaceAll(v, `\134`, `\`)
	return v
}

// IsMounted checks /proc/self/mountinfo without stat'ing the mountpoint itself.
func IsMounted(target string) bool {
	return isMountedIn(target, "/proc/self/mountinfo")
}

func isMountedIn(target, mountinfoPath string) bool {
	parent := filepath.Dir(target)
	if resolved, err := filepath.EvalSymlinks(parent); err == nil {
		parent = resolved
	}
	full := filepath.Join(parent, filepath.Base(target))
	raw, err := os.ReadFile(mountinfoPath)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 4 && unescapeMount(fields[4]) == full {
			return true
		}
	}
	return false
}

// Backend drives LayerFS host-mode FUSE mounts per sandbox UID.
type Backend struct {
	Binary           string
	HomeRoot         string
	Store            string
	PostgresURL      string
	PostgresUser     string
	PostgresPassword string
	SetprivPath      string
	UIDStart         int
	UIDEnd           int
	MountMode        string
	HelperPool       *workspace.UIDHelperPool

	mu        sync.Mutex
	readyUIDs map[int]struct{}
	uidLocks  map[int]*sync.Mutex
}

func NewBackend(
	binary, homeRoot, store, pgURL, pgUser, pgPass, setprivPath string,
	uidStart, uidEnd int,
	helperPool *workspace.UIDHelperPool,
) *Backend {
	mode := "cap_sys_admin"
	if EnteredFuseUserNS() {
		mode = "userns"
	}
	return &Backend{
		Binary:           binary,
		HomeRoot:         homeRoot,
		Store:            store,
		PostgresURL:      pgURL,
		PostgresUser:     pgUser,
		PostgresPassword: pgPass,
		SetprivPath:      setprivPath,
		UIDStart:         uidStart,
		UIDEnd:           uidEnd,
		MountMode:        mode,
		HelperPool:       helperPool,
		readyUIDs:        make(map[int]struct{}),
		uidLocks:         make(map[int]*sync.Mutex),
	}
}

func (b *Backend) Shared() bool { return b.PostgresURL != "" }

func (b *Backend) TrustedExecutables() map[string]struct{} {
	resolved, err := filepath.EvalSymlinks(b.Binary)
	if err != nil {
		resolved = b.Binary
	}
	arch := linuxArch()
	binDir := filepath.Dir(resolved)
	return map[string]struct{}{
		resolved: {},
		filepath.Join(filepath.Dir(binDir), "bundle", "linux-"+arch, "layerfs-daemon"): {},
		filepath.Join(binDir, "layerfs-daemon"):                                        {},
	}
}

func linuxArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return runtime.GOARCH
	}
}

func (b *Backend) uidLock(uid int) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, ok := b.uidLocks[uid]
	if !ok {
		l = &sync.Mutex{}
		b.uidLocks[uid] = l
	}
	return l
}

func (b *Backend) HomeFor(uid int) string {
	return filepath.Join(b.HomeRoot, fmt.Sprintf("uid-%d", uid))
}

func (b *Backend) project(sandboxID string) string {
	return b.Store + "/" + ProjectName(sandboxID)
}

func (b *Backend) Check() error {
	if st, err := os.Stat(b.Binary); err != nil || st.IsDir() {
		return &Error{Code: fmt.Sprintf("SANDBOX_LAYERFS_BINARY_MISSING: %s", b.Binary)}
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		return &Error{Code: "SANDBOX_LAYERFS_NO_FUSE_DEVICE: /dev/fuse is not available"}
	}
	if _, err := exec.LookPath("fusermount3"); err != nil {
		return &Error{Code: "SANDBOX_LAYERFS_NO_FUSERMOUNT: install fuse3"}
	}
	mode, err := CheckFuseMountMode(b.UIDStart, b.UIDEnd)
	if err != nil {
		return err
	}
	b.MountMode = mode
	return os.MkdirAll(b.HomeRoot, 0o755)
}

func (b *Backend) run(uid int, stdin []byte, args ...string) (int, string, string, error) {
	home := b.HomeFor(uid)
	var cmdArgs []string
	if os.Geteuid() == uid {
		cmdArgs = append([]string{b.Binary}, args...)
	} else if os.Geteuid() == 0 {
		uidStr := strconv.Itoa(uid)
		cmdArgs = append([]string{b.SetprivPath, "--reuid", uidStr, "--regid", uidStr, "--clear-groups", "--", b.Binary}, args...)
	} else {
		return 1, "", "", &Error{Code: "SANDBOX_LAYERFS_REQUIRES_ROOT"}
	}
	cmdArgs = append(cmdArgs, "--json")

	ctx, cancel := context.WithTimeout(context.Background(), CallTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, cmdArgs[0], cmdArgs[1:]...)
	pathEnv := os.Getenv("PATH")
	if pathEnv == "" {
		pathEnv = "/usr/bin:/bin"
	}
	cmd.Env = []string{
		"PATH=" + pathEnv,
		"LAYERFS_ROOT=" + home,
		fmt.Sprintf("LAYERFS_CALLER=sandloom_%d", uid),
		"HOME=" + home,
	}
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	rc := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !asExitError(err, &exitErr) {
			return 1, "", "", &Error{Code: "SANDBOX_LAYERFS_UNAVAILABLE"}
		}
		rc = exitErr.ExitCode()
	}
	return rc, strings.TrimSpace(outBuf.String()), strings.TrimSpace(errBuf.String()), nil
}

func asExitError(err error, target **exec.ExitError) bool {
	if ee, ok := err.(*exec.ExitError); ok {
		*target = ee
		return true
	}
	return false
}

func errorCode(out, errText string) string {
	for _, txt := range []string{out, errText} {
		if idx := strings.IndexByte(txt, '{'); idx >= 0 {
			var m map[string]any
			if json.Unmarshal([]byte(txt[idx:]), &m) == nil {
				if s, ok := m["error"].(string); ok {
					return s
				}
			}
		}
	}
	for _, code := range []string{"NotFound", "Exists", "Busy", "InUse", "Conflict"} {
		if strings.Contains(errText, code) || strings.Contains(out, code) {
			return code
		}
	}
	return ""
}

func (b *Backend) prepareUIDLocked(uid int) error {
	b.mu.Lock()
	_, ready := b.readyUIDs[uid]
	b.mu.Unlock()
	if ready {
		return nil
	}
	if err := EnsurePasswdEntry(uid); err != nil {
		return err
	}
	home := b.HomeFor(uid)
	if _, err := os.Stat(filepath.Join(home, "home", "layerfs.json")); err != nil {
		if err := os.MkdirAll(home, 0o700); err != nil {
			return &Error{Code: "SANDBOX_LAYERFS_HOME_FAILED"}
		}
		if os.Geteuid() == 0 {
			_ = os.Chown(home, uid, uid)
		}
		_ = os.Chmod(home, 0o700)
		rc, out, errText, err := b.run(uid, nil, "home", "init")
		if err != nil || (rc != 0 && errorCode(out, errText) != "Exists") {
			return &Error{Code: "SANDBOX_LAYERFS_HOME_FAILED"}
		}
	}
	if b.PostgresURL != "" {
		rc, out, errText, err := b.run(
			uid,
			[]byte(b.PostgresPassword+"\n"),
			"store", "connect", b.Store, b.PostgresURL,
			"--user", b.PostgresUser, "--password-stdin",
		)
		if err != nil || (rc != 0 && errorCode(out, errText) != "Exists") {
			return &Error{Code: "SANDBOX_LAYERFS_STORE_UNAVAILABLE"}
		}
		rc, _, _, err = b.run(uid, nil, "store", "attach", b.Store, "--machine", "linux-host")
		if err != nil || rc != 0 {
			return &Error{Code: "SANDBOX_LAYERFS_STORE_UNAVAILABLE"}
		}
	} else {
		rc, out, errText, err := b.run(uid, nil, "store", "create", b.Store)
		if err != nil || (rc != 0 && errorCode(out, errText) != "Exists") {
			return &Error{Code: "SANDBOX_LAYERFS_STORE_UNAVAILABLE"}
		}
	}
	b.mu.Lock()
	b.readyUIDs[uid] = struct{}{}
	b.mu.Unlock()
	return nil
}

func (b *Backend) refreshProjectsLocked(uid int) {
	if b.PostgresURL != "" {
		_, _, _, _ = b.run(uid, nil, "store", "upgrade", b.Store)
	}
}

func (b *Backend) ensureProjectLocked(sandboxID string, uid int) error {
	if err := b.prepareUIDLocked(uid); err != nil {
		return err
	}
	proj := b.project(sandboxID)
	rc, out, errText, err := b.run(uid, nil, "project", "get", proj)
	if err != nil {
		return err
	}
	if rc != 0 && errorCode(out, errText) == "NotFound" {
		b.refreshProjectsLocked(uid)
		rc, out, errText, err = b.run(uid, nil, "project", "get", proj)
		if err != nil {
			return err
		}
	}
	if rc == 0 {
		rc2, _, _, err := b.run(uid, nil, "branch", "get", proj, Branch)
		if err != nil {
			return err
		}
		if rc2 != 0 {
			rc3, o3, e3, err := b.run(uid, nil, "branch", "fork", proj, Branch, "main")
			if err != nil || (rc3 != 0 && errorCode(o3, e3) != "Exists") {
				return &Error{Code: "SANDBOX_LAYERFS_PROJECT_FAILED"}
			}
		}
		return nil
	}
	empty := filepath.Join(b.HomeFor(uid), "empty-import")
	if _, err := os.Stat(empty); err != nil {
		_ = os.MkdirAll(empty, 0o700)
		if os.Geteuid() == 0 {
			_ = os.Chown(empty, uid, uid)
		}
	}
	rc, out, errText, err = b.run(uid, nil, "project", "init", proj, empty)
	if err != nil {
		return err
	}
	if rc != 0 && errorCode(out, errText) != "Exists" {
		b.refreshProjectsLocked(uid)
		rc2, _, _, _ := b.run(uid, nil, "project", "get", proj)
		if rc2 != 0 {
			return &Error{Code: "SANDBOX_LAYERFS_PROJECT_FAILED"}
		}
	}
	rc, out, errText, err = b.run(uid, nil, "branch", "fork", proj, Branch, "main")
	if err != nil || (rc != 0 && errorCode(out, errText) != "Exists") {
		return &Error{Code: "SANDBOX_LAYERFS_PROJECT_FAILED"}
	}
	return nil
}

func (b *Backend) Mount(sandboxID string, uid int, target string) error {
	l := b.uidLock(uid)
	l.Lock()
	defer l.Unlock()

	if IsMounted(target) {
		if b.mountAlive(uid, target) {
			return nil
		}
		b.unmountTargetLocked(uid, target, true)
	}
	if err := b.ensureProjectLocked(sandboxID, uid); err != nil {
		return err
	}
	proj := b.project(sandboxID)
	args := []string{"workspace", "mount", proj, Branch, "--host", "--path", target}
	rc, _, _, err := b.run(uid, nil, args...)
	if err != nil {
		return err
	}
	if rc != 0 {
		b.unmountTargetLocked(uid, target, true)
		_, _, _, _ = b.run(uid, nil, "workspace", "unmount", Workspace, "--discard", "--force")
		rc, _, _, err = b.run(uid, nil, args...)
		if err != nil {
			return err
		}
	}
	if rc != 0 || !IsMounted(target) {
		return &Error{Code: "SANDBOX_LAYERFS_MOUNT_FAILED"}
	}
	return nil
}

func (b *Backend) mountAlive(uid int, target string) bool {
	if b.HelperPool == nil {
		return false
	}
	raw, err := b.HelperPool.Call(uid, workspace.HelperRequest{Op: "mounted", Path: target})
	if err != nil {
		return false
	}
	var alive bool
	return json.Unmarshal(raw, &alive) == nil && alive
}

func (b *Backend) Commit(uid int, message string) error {
	if message == "" {
		message = "sandloom"
	}
	l := b.uidLock(uid)
	l.Lock()
	defer l.Unlock()
	rc, _, _, err := b.run(uid, nil, "workspace", "commit", Workspace, "-m", message)
	if err != nil || rc != 0 {
		return &Error{Code: "SANDBOX_LAYERFS_COMMIT_FAILED"}
	}
	return nil
}

func (b *Backend) Unmount(uid int) {
	l := b.uidLock(uid)
	l.Lock()
	defer l.Unlock()
	_, _, _, _ = b.run(uid, nil, "workspace", "unmount", Workspace)
}

func (b *Backend) UnmountTarget(uid int, target string, lazyFallback bool) {
	l := b.uidLock(uid)
	l.Lock()
	defer l.Unlock()
	b.unmountTargetLocked(uid, target, lazyFallback)
}

func (b *Backend) unmountTargetLocked(uid int, target string, lazyFallback bool) {
	if !IsMounted(target) {
		return
	}
	runUmount := func(lazy bool) error {
		args := []string{"fusermount3", "-u"}
		if lazy {
			args = append(args, "-z")
		}
		args = append(args, target)
		if os.Geteuid() == 0 {
			uidStr := strconv.Itoa(uid)
			args = append([]string{b.SetprivPath, "--reuid", uidStr, "--regid", uidStr, "--clear-groups", "--"}, args...)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, args[0], args[1:]...).Run()
	}
	if err := runUmount(false); err != nil && lazyFallback && IsMounted(target) {
		_ = runUmount(true)
	}
}

func (b *Backend) DeleteProject(sandboxID string, uid int) error {
	l := b.uidLock(uid)
	l.Lock()
	defer l.Unlock()
	if err := b.prepareUIDLocked(uid); err != nil {
		return err
	}
	proj := b.project(sandboxID)
	_, _, _, _ = b.run(uid, nil, "workspace", "unmount", Workspace, "--discard", "--force")
	rc, out, errText, err := b.run(uid, nil, "project", "delete", proj)
	if err != nil {
		return err
	}
	if rc != 0 && errorCode(out, errText) == "NotFound" {
		b.refreshProjectsLocked(uid)
		_, _, _, _ = b.run(uid, nil, "project", "delete", proj)
	}
	return nil
}

func (b *Backend) Describe() map[string]any {
	storeKind := "sqlite"
	if b.PostgresURL != "" {
		storeKind = "postgresql"
	}
	return map[string]any{
		"backend":               "layerfs",
		"store":                 storeKind,
		"shared_across_workers": b.Shared(),
		"mount_mode":            b.MountMode,
	}
}
