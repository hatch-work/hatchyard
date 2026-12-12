//go:build !linux

package cli

import "errors"

// fsUsage needs Linux: servers run Linux.
func fsUsage(string) (size, used uint64, err error) {
	return 0, 0, errors.New("measuring a disk needs Linux")
}
