//go:build unix

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// reexecProgram replaces the running process with the program at path:
// the same process id, so systemd keeps it as the same service.
func reexecProgram(path string, args, env []string) error {
	return syscall.Exec(path, args, env)
}

// rootOnlyFolder refuses dir when it, or a folder above it, belongs to a
// user other than root or may be changed by its group or other users.
func rootOnlyFolder(dir string) error {
	for d := dir; ; d = filepath.Dir(d) {
		fi, err := os.Stat(d)
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("could not see who owns %s", d)
		}
		if st.Uid != 0 {
			return fmt.Errorf("%s belongs to user %d, not root", d, st.Uid)
		}
		if fi.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s may be changed by users other than root (mode %o)", d, fi.Mode().Perm())
		}
		if filepath.Dir(d) == d {
			return nil
		}
	}
}
