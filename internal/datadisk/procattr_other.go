//go:build !linux

package datadisk

import "syscall"

// procAttr needs Linux; a data disk is only set up there.
func procAttr(string) *syscall.SysProcAttr { return nil }
