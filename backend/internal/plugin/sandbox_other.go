//go:build !linux

package plugin

import "syscall"

// sandboxSysProcAttr returns nil on non-Linux platforms (no isolation available).
func sandboxSysProcAttr() *syscall.SysProcAttr {
	return nil
}
