//go:build !linux

package datadisk

import "errors"

// usage needs Linux; a data disk is only set up there.
func usage(string) (size, used uint64, err error) {
	return 0, 0, errors.New("a data disk needs Linux")
}
