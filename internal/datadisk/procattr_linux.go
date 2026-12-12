//go:build linux

package datadisk

import "syscall"

// procAttr is how a program runs. rsync gets SIGTERM when hatchyard ends
// in any way, a kill included, so a copy never runs on without the move
// that watches it (and a later run never copies beside it). A lost
// session does not end hatchyard: move-data ignores SIGHUP.
func procAttr(name string) *syscall.SysProcAttr {
	if name == "rsync" {
		return &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	}
	return nil
}
