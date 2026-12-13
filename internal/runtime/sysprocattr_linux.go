//go:build linux

package runtime

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openExecSysProcAttr prepares SysProcAttr with:
//  1. clone3 CLONE_INTO_CGROUP (eliminates /bin/sh cgroup placement wrapper)
//  2. kernel-level Credential UID/GID/groups drop (eliminates /usr/bin/setpriv exec hop;
//     unprivileged bwrap unconditionally enforces PR_SET_NO_NEW_PRIVS itself).
func openExecSysProcAttr(leaf string, uid int, allowDirectUID bool) (attr *syscall.SysProcAttr, cleanup func(), directCgroup bool, directUID bool) {
	attr = &syscall.SysProcAttr{Setsid: true}
	cleanup = func() {}

	if allowDirectUID && os.Geteuid() == 0 && uid > 0 {
		attr.Credential = &syscall.Credential{
			Uid:         uint32(uid),
			Gid:         uint32(uid),
			Groups:      []uint32{},
			NoSetGroups: false,
		}
		directUID = true
	}

	if leaf != "" {
		if fd, err := unix.Open(leaf, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0); err == nil {
			attr.UseCgroupFD = true
			attr.CgroupFD = fd
			cleanup = func() { _ = unix.Close(fd) }
			directCgroup = true
		}
	}
	return attr, cleanup, directCgroup, directUID
}
