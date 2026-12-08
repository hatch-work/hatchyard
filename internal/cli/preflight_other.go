//go:build !linux

package cli

import "errors"

// freeDiskBytes is only read on Linux, the one system up installs k3s on.
func freeDiskBytes(string) (uint64, error) {
	return 0, errors.New("free disk space is only checked on Linux")
}
