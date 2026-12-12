package cli

import (
	"fmt"
	"os"
	"syscall"
)

// dropTo makes the process run as uid with gid and groups, after giving
// each of own to uid:gid (the folder itself, not what is in it). It does
// nothing when the process is not root. The process cannot become root
// again: every capability goes with the change of user, and compose sets
// no-new-privileges.
func dropTo(uid, gid int, groups []int, own ...string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	for _, p := range own {
		if err := os.MkdirAll(p, 0o750); err != nil {
			return err
		}
		if err := os.Lchown(p, uid, gid); err != nil {
			return fmt.Errorf("could not give %s to the user %d: %w", p, uid, err)
		}
	}
	if err := syscall.Setgroups(groups); err != nil {
		return fmt.Errorf("could not set the groups: %w", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("could not set the group: %w", err)
	}
	if err := syscall.Setuid(uid); err != nil {
		return fmt.Errorf("could not set the user: %w", err)
	}
	if os.Geteuid() == 0 || os.Getegid() == 0 {
		return fmt.Errorf("the process is still root after dropping to %d", uid)
	}
	return nil
}

// fileGID is the group id that owns path.
func fileGID(path string) (int, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return -1, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return -1, fmt.Errorf("could not read the owner of %s", path)
	}
	return int(st.Gid), nil
}
