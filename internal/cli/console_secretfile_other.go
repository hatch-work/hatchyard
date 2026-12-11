//go:build !unix

package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// createSecretFile makes path with content, readable by its owner only. On
// systems without uids (Windows) there is no owner to give it to; a
// symbolic link in the folder's place is still refused, and O_EXCL never
// replaces what is there.
func createSecretFile(path, content, dbPath string, inSecretsDir bool) error {
	if inSecretsDir {
		dir := filepath.Dir(path)
		fi, err := os.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := os.Mkdir(dir, 0o700); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return noDataFolder(dir)
				}
				return err
			}
		case err != nil:
			return err
		case fi.Mode()&fs.ModeSymlink != 0:
			return symlinkRefused(dir)
		case !fi.IsDir():
			return fmt.Errorf("%s is not a folder", dir)
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}
