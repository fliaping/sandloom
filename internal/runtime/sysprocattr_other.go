//go:build !linux

package runtime

import "syscall"

func openCgroupSysProcAttr(_ string) (*syscall.SysProcAttr, func(), bool) {
	return &syscall.SysProcAttr{Setsid: true}, func() {}, false
}
