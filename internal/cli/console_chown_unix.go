//go:build !windows

package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// chownLikeDB gives path to the owner of the console database when this
// process runs as root, so a file billing-setup makes from a root shell can
// be read by the console's own user. Run as anyone else it does nothing.
func chownLikeDB(path, dbPath string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	uid, gid, err := consoleOwner(dbPath)
	if err != nil {
		return err
	}
	if err := os.Chown(path, uid, gid); err != nil {
		return fmt.Errorf("%s could not be given to the console's user: %v", path, err)
	}
	return nil
}

// consoleOwner is the uid and gid of the console database, or of its folder
// when the database does not exist yet.
func consoleOwner(dbPath string) (uid, gid int, err error) {
	fi, err := os.Stat(dbPath)
	if errors.Is(err, fs.ErrNotExist) {
		fi, err = os.Stat(filepath.Dir(dbPath))
	}
	if err != nil {
		return 0, 0, fmt.Errorf("the owner of the console database could not be found: %v", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, errors.New("the owner of the console database could not be found")
	}
	return int(st.Uid), int(st.Gid), nil
}
