//go:build linux

package landlock

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Linux Landlock ABI constants (same syscall numbers 444/445/446 on amd64 & arm64).
const (
	sysLandlockCreateRuleset = 444
	sysLandlockAddRule       = 445
	sysLandlockRestrictSelf  = 446

	landlockCreateRulesetVersion = 1 << 0
	landlockRulePathBeneath      = 1

	// Filesystem access rights (ABI v1..v3).
	accessFSExecute    uint64 = 1 << 0
	accessFSWriteFile  uint64 = 1 << 1
	accessFSReadFile   uint64 = 1 << 2
	accessFSReadDir    uint64 = 1 << 3
	accessFSRemoveDir  uint64 = 1 << 4
	accessFSRemoveFile uint64 = 1 << 5
	accessFSMakeChar   uint64 = 1 << 6
	accessFSMakeDir    uint64 = 1 << 7
	accessFSMakeReg    uint64 = 1 << 8
	accessFSMakeSock   uint64 = 1 << 9
	accessFSMakeFifo   uint64 = 1 << 10
	accessFSMakeBlock  uint64 = 1 << 11
	accessFSMakeSym    uint64 = 1 << 12
	accessFSRefer      uint64 = 1 << 13 // ABI >= 2
	accessFSTruncate   uint64 = 1 << 14 // ABI >= 3

	// Network access rights (ABI >= 4).
	accessNetBindTCP    uint64 = 1 << 0
	accessNetConnectTCP uint64 = 1 << 1
)

type rulesetAttr struct {
	HandledAccessFS  uint64
	HandledAccessNet uint64
}

// pathBeneathAttr matches struct landlock_path_beneath_attr (packed: u64 + s32).
type pathBeneathAttr struct {
	AllowedAccess uint64
	ParentFD      int32
}

// Spec describes one Landlock-sandboxed command execution.
type Spec struct {
	ROPaths         []string          `json:"ro_paths"`
	RWPaths         []string          `json:"rw_paths"`
	Cwd             string            `json:"cwd"`
	Env             map[string]string `json:"env"`
	NetworkIsolated bool              `json:"network_isolated"`
	Argv            []string          `json:"argv"`
}

// ABIVersion returns the kernel's Landlock ABI version (>=1), or 0 if unsupported/blocked.
func ABIVersion() int {
	r1, _, errno := syscall.Syscall(
		sysLandlockCreateRuleset,
		0,
		0,
		landlockCreateRulesetVersion,
	)
	if errno != 0 || int(r1) < 1 {
		return 0
	}
	return int(r1)
}

func handledFSForABI(abi int) uint64 {
	mask := accessFSExecute | accessFSWriteFile | accessFSReadFile | accessFSReadDir |
		accessFSRemoveDir | accessFSRemoveFile | accessFSMakeChar | accessFSMakeDir |
		accessFSMakeReg | accessFSMakeSock | accessFSMakeFifo | accessFSMakeBlock |
		accessFSMakeSym
	if abi >= 2 {
		mask |= accessFSRefer
	}
	if abi >= 3 {
		mask |= accessFSTruncate
	}
	return mask
}

func roMaskForABI(abi int) uint64 {
	return accessFSExecute | accessFSReadFile | accessFSReadDir
}

func rwMaskForABI(abi int) uint64 {
	// Allow full read/write/exec/dir/symlink/truncate inside sandbox dirs,
	// while still forbidding device node creation (MakeChar/MakeBlock).
	mask := accessFSExecute | accessFSWriteFile | accessFSReadFile | accessFSReadDir |
		accessFSRemoveDir | accessFSRemoveFile | accessFSMakeDir | accessFSMakeReg |
		accessFSMakeSock | accessFSMakeFifo | accessFSMakeSym
	if abi >= 2 {
		mask |= accessFSRefer
	}
	if abi >= 3 {
		mask |= accessFSTruncate
	}
	return mask
}

func addPathRule(rulesetFD int, path string, allowed uint64) error {
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			return nil
		}
		return err
	}
	defer unix.Close(fd)

	// Regular files only accept file-scoped access flags (kernel returns EINVAL
	// if directory flags like ReadDir/MakeReg are requested on a non-directory).
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err == nil && (st.Mode&unix.S_IFMT) != unix.S_IFDIR {
		fileOnly := accessFSExecute | accessFSWriteFile | accessFSReadFile | accessFSTruncate
		allowed &= fileOnly
		if allowed == 0 {
			return nil
		}
	}

	// Struct must be packed (12 bytes on Linux ABI, not 16-byte Go-padded struct).
	var raw [12]byte
	*(*uint64)(unsafe.Pointer(&raw[0])) = allowed
	*(*int32)(unsafe.Pointer(&raw[8])) = int32(fd)

	_, _, errno := syscall.Syscall6(
		sysLandlockAddRule,
		uintptr(rulesetFD),
		landlockRulePathBeneath,
		uintptr(unsafe.Pointer(&raw[0])),
		0,
		0,
		0,
	)
	if errno != 0 {
		return fmt.Errorf("landlock_add_rule(%s): %w", path, errno)
	}
	return nil
}

// EnforceAndExec applies PR_SET_NO_NEW_PRIVS + Landlock filesystem (and optional
// ABI v4+ TCP) ruleset to the current process and execve's spec.Argv.
func EnforceAndExec(spec Spec) error {
	if len(spec.Argv) == 0 {
		return errors.New("empty argv")
	}
	abi := ABIVersion()
	if abi < 1 {
		return errors.New("landlock is not supported by this kernel")
	}

	attr := rulesetAttr{
		HandledAccessFS: handledFSForABI(abi),
	}
	attrSize := unsafe.Sizeof(uint64(0)) // ABI v1..v3: 8 bytes
	if abi >= 4 && spec.NetworkIsolated {
		attr.HandledAccessNet = accessNetBindTCP | accessNetConnectTCP
		attrSize = unsafe.Sizeof(attr) // ABI >= 4: 16 bytes
	}

	r1, _, errno := syscall.Syscall(
		sysLandlockCreateRuleset,
		uintptr(unsafe.Pointer(&attr)),
		attrSize,
		0,
	)
	if errno != 0 {
		return fmt.Errorf("landlock_create_ruleset: %w", errno)
	}
	rulesetFD := int(r1)
	defer unix.Close(rulesetFD)

	roMask := roMaskForABI(abi)
	for _, p := range spec.ROPaths {
		if p == "" {
			continue
		}
		if err := addPathRule(rulesetFD, p, roMask); err != nil {
			return err
		}
	}
	rwMask := rwMaskForABI(abi)
	for _, p := range spec.RWPaths {
		if p == "" {
			continue
		}
		if err := addPathRule(rulesetFD, p, rwMask); err != nil {
			return err
		}
	}

	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("prctl(PR_SET_NO_NEW_PRIVS): %w", err)
	}
	_, _, errno = syscall.Syscall(sysLandlockRestrictSelf, uintptr(rulesetFD), 0, 0)
	if errno != 0 {
		return fmt.Errorf("landlock_restrict_self: %w", errno)
	}

	if spec.Cwd != "" {
		if err := unix.Chdir(spec.Cwd); err != nil {
			return fmt.Errorf("chdir(%s): %w", spec.Cwd, err)
		}
	}

	// Build clean environment and resolve argv[0] using sandbox PATH.
	envList := make([]string, 0, len(spec.Env))
	pathVal := ""
	for k, v := range spec.Env {
		envList = append(envList, k+"="+v)
		if k == "PATH" {
			pathVal = v
		}
	}
	exe := spec.Argv[0]
	if !strings.Contains(exe, "/") {
		if pathVal != "" {
			_ = os.Setenv("PATH", pathVal)
		}
		if found, err := exec.LookPath(exe); err == nil {
			exe = found
		}
	} else {
		exe = filepath.Clean(exe)
	}
	return unix.Exec(exe, spec.Argv, envList)
}

// RunCLI executes the `sandloom landlock-exec <json-spec>` entrypoint.
func RunCLI(args []string) int {
	if len(args) < 1 {
		_, _ = fmt.Fprintln(os.Stderr, "landlock-exec: missing spec")
		return 126
	}
	var spec Spec
	if err := json.Unmarshal([]byte(args[0]), &spec); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "landlock-exec: invalid spec: %v\n", err)
		return 126
	}
	if err := EnforceAndExec(spec); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "landlock-exec: %v\n", err)
		return 126
	}
	return 0
}
