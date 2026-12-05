//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package cli

import (
	"errors"
	"fmt"
	"os"
)

// lockPath, on systems without flock (Windows, used for development), makes
// the lock file with O_EXCL: the file itself is the lock, and unlock removes
// it. A command that is killed leaves the file behind, and the busy message
// says to delete it.
func lockPath(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil, &lockBusyError{path: path, holder: lockHolder(path)}
	}
	if err != nil {
		return nil, fmt.Errorf("could not create %s: %v", path, err)
	}
	werr := writeLockOwner(f)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		os.Remove(path)
		return nil, fmt.Errorf("could not write %s", path)
	}
	return func() { os.Remove(path) }, nil
}
