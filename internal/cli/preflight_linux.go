//go:build linux

package cli

import "syscall"

// freeDiskBytes is the space free on the file system that holds path, as
// an ordinary user sees it (root may write a little more).
func freeDiskBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
