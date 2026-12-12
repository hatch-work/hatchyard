//go:build !linux

package cli

import "errors"

// dropTo changes user on Linux only, where the Docker edition's containers
// run; elsewhere it refuses.
func dropTo(uid, gid int, groups []int, own ...string) error {
	return errors.New("the Docker edition's containers run on Linux only")
}

func fileGID(string) (int, error) {
	return -1, errors.New("the Docker edition's containers run on Linux only")
}
