//go:build linux

package runtime

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openCgroupSysProcAttr prepares SysProcAttr with clone3 CLONE_INTO_CGROUP so the
// child process starts directly inside the leaf cgroup without spawning a /bin/sh wrapper.
func openCgroupSysProcAttr(leaf string) (*syscall.SysProcAttr, func(), bool) {
	if leaf == "" {
		return &syscall.SysProcAttr{Setsid: true}, func() {}, false
	}
	fd, err := unix.Open(leaf, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return &syscall.SysProcAttr{Setsid: true}, func() {}, false
	}
	return &syscall.SysProcAttr{
		Setsid:      true,
		UseCgroupFD: true,
		CgroupFD:    fd,
	}, func() { _ = unix.Close(fd) }, true
}

var _ = os.O_RDONLY
