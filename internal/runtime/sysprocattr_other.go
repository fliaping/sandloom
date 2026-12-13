//go:build !linux

package runtime

import "syscall"

func openExecSysProcAttr(_ string, _ int, _ bool) (*syscall.SysProcAttr, func(), bool, bool) {
	return &syscall.SysProcAttr{Setsid: true}, func() {}, false, false
}
