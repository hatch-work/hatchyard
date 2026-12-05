//go:build linux || darwin || freebsd || netbsd || openbsd || dragonfly

package cli

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// lockPath takes an exclusive kernel lock (flock) on the file at path. The
// kernel lets the lock go when the process ends, however it ends, so a file
// left behind by a dead command does not block. unlock removes the file
// while it still holds the lock, then lets the lock go.
func lockPath(path string) (func(), error) {
	// A command that held the lock may remove the file between our open and
	// our flock; then we would hold a lock on a file nobody else can see, so
	// start again with the file now at path.
	for range 10 {
		f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return nil, fmt.Errorf("could not open %s: %v", path, err)
		}
		if err := flock(f, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, &lockBusyError{path: path, holder: lockHolder(path)}
			}
			return nil, fmt.Errorf("could not lock %s: %v", path, err)
		}
		if !samePath(f, path) {
			f.Close()
			continue
		}
		if err := writeLockOwner(f); err != nil {
			os.Remove(path)
			f.Close()
			return nil, fmt.Errorf("could not write %s", path)
		}
		return func() {
			os.Remove(path)
			flock(f, syscall.LOCK_UN)
			f.Close()
		}, nil
	}
	return nil, &lockBusyError{path: path, holder: lockHolder(path)}
}

// flock is syscall.Flock on f, tried again when a signal interrupts it.
func flock(f *os.File, how int) error {
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if err != syscall.EINTR {
			return err
		}
	}
}

// samePath reports whether the open file f is still the file at path.
func samePath(f *os.File, path string) bool {
	a, err := f.Stat()
	if err != nil {
		return false
	}
	b, err := os.Stat(path)
	if err != nil {
		return false
	}
	return os.SameFile(a, b)
}
