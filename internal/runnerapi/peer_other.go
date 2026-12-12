//go:build !linux

package runnerapi

import (
	"errors"
	"net"
)

// PeerUID reads a unix socket peer's user id on Linux only; the runner
// runs nowhere else.
func PeerUID(net.Conn) (int, error) {
	return -1, errors.New("a socket peer's user is read on Linux only")
}
