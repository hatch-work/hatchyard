//go:build linux

package datadisk

import "syscall"

// usage is the size of the file system that holds name and how much of it
// is used, as df counts them: the size is what is used plus what is free
// for an ordinary user, so the blocks kept for root count as full.
func usage(name string) (size, used uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(name, &st); err != nil {
		return 0, 0, err
	}
	bs := uint64(st.Bsize)
	used = (st.Blocks - st.Bfree) * bs
	size = used + st.Bavail*bs
	return size, used, nil
}
