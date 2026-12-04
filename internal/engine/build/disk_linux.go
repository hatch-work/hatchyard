//go:build linux

package build

import (
	"fmt"
	"syscall"
)

// fsUsage is the used share (0 to 1) of the file system holding path.
func fsUsage(path string) (float64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, fmt.Errorf("could not check the disk under %s: %w", path, err)
	}
	total := float64(st.Blocks) * float64(st.Bsize)
	if total <= 0 {
		return 0, fmt.Errorf("the file system under %s reports no size", path)
	}
	return 1 - float64(st.Bavail)*float64(st.Bsize)/total, nil
}
