//go:build !linux || !cgo

package layerfs

import (
	"os"
	"runtime"
)

func EnteredFuseUserNS() bool { return false }

func CheckFuseMountMode(uidStart, uidEnd int) (string, error) {
	if runtime.GOOS != "linux" {
		return "cap_sys_admin", nil
	}
	if HasEffectiveCapability(CapSysAdmin, "/proc/self/status") {
		return "cap_sys_admin", nil
	}
	if os.Geteuid() != 0 {
		return "", &Error{Code: "SANDBOX_LAYERFS_REQUIRES_ROOT"}
	}
	return "", &Error{Code: "SANDBOX_LAYERFS_CAP_SYS_ADMIN_REQUIRED: rebuild with CGO_ENABLED=1 for unprivileged userns FUSE or pass --cap-add SYS_ADMIN"}
}
