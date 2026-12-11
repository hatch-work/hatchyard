//go:build unix

package cli

import "syscall"

// reexecProgram replaces the running process with the program at path:
// the same process id, so systemd keeps it as the same service.
func reexecProgram(path string, args, env []string) error {
	return syscall.Exec(path, args, env)
}
