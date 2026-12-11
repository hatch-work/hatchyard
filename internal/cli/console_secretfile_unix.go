//go:build unix

package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// createSecretFile makes path with content, mode 0600, never following a
// symbolic link. billing-setup often runs as root while the console's own
// user can write to the data folder, so nothing here acts on a path twice:
// the folder is opened once without following links, the file is made
// through that open folder, and modes and owners are set on open files.
func createSecretFile(path, content, dbPath string, inSecretsDir bool) error {
	uid, gid, root, err := secretOwner(dbPath)
	if err != nil {
		return err
	}
	if !inSecretsDir {
		// A file the owner named: made without following a link at its
		// last step.
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			return err
		}
		return fillSecret(f, content, uid, gid, root, func() { os.Remove(path) })
	}
	dir, name := filepath.Dir(path), filepath.Base(path)
	d, err := openSecretsDir(dir, uid, gid, root)
	if err != nil {
		return err
	}
	defer d.Close()
	fd, err := unix.Openat(int(d.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return &fs.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	return fillSecret(f, content, uid, gid, root, func() { _ = unix.Unlinkat(int(d.Fd()), name, 0) })
}

// fillSecret writes content to the open file f, sets its mode to 0600 and,
// as root, its owner, then closes it. On failure it calls remove.
func fillSecret(f *os.File, content string, uid, gid int, root bool, remove func()) error {
	err := f.Chmod(0o600)
	if err == nil && root {
		err = f.Chown(uid, gid)
	}
	if err == nil {
		_, err = f.WriteString(content)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		remove()
	}
	return err
}

// openSecretsDir opens the secrets folder without following a link, making
// it (0700) when missing. A link or a file in its place is refused. As root,
// a folder it makes is given to uid and gid, and a folder already there
// must belong to root or to uid.
func openSecretsDir(dir string, uid, gid int, root bool) (*os.File, error) {
	created := false
	fi, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(dir, 0o700); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, noDataFolder(dir)
			}
			return nil, err
		}
		created = true
	case err != nil:
		return nil, err
	case fi.Mode()&fs.ModeSymlink != 0:
		return nil, symlinkRefused(dir)
	case !fi.IsDir():
		return nil, fmt.Errorf("%s is not a folder", dir)
	}
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ELOOP) {
		return nil, symlinkRefused(dir)
	}
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: dir, Err: err}
	}
	d := os.NewFile(uintptr(fd), dir)
	if err := settleSecretsDir(d, dir, created, uid, gid, root); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func settleSecretsDir(d *os.File, dir string, created bool, uid, gid int, root bool) error {
	if created {
		if err := d.Chmod(0o700); err != nil {
			return err
		}
		if root {
			return d.Chown(uid, gid)
		}
		return nil
	}
	if !root {
		return nil
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(d.Fd()), &st); err != nil {
		return &fs.PathError{Op: "stat", Path: dir, Err: err}
	}
	if st.Uid != 0 && int(st.Uid) != uid {
		return fmt.Errorf("%s belongs to another user (uid %d), not to root or the console's user (uid %d); give it to the console's user with chown %d %s, then run billing-setup again", dir, st.Uid, uid, uid, dir)
	}
	return nil
}

// secretOwner is who a secret file is given to. As root (root is true) it
// is the owner of the console database (consoleOwner); otherwise nothing is
// given away.
func secretOwner(dbPath string) (uid, gid int, root bool, err error) {
	if os.Geteuid() != 0 {
		return 0, 0, false, nil
	}
	uid, gid, err = consoleOwner(dbPath)
	return uid, gid, true, err
}

// consoleOwner is the uid and gid of the console database, or of its folder
// when the database does not exist yet. A symbolic link at either is
// refused: the console's user could point it at a file of root's.
func consoleOwner(dbPath string) (uid, gid int, err error) {
	folder := filepath.Dir(dbPath)
	dfi, err := os.Lstat(folder)
	if err != nil {
		return 0, 0, fmt.Errorf("the owner of the console database could not be found: %v", err)
	}
	if dfi.Mode()&fs.ModeSymlink != 0 {
		return 0, 0, fmt.Errorf("the console's data folder %s is a symbolic link; billing-setup run as root refuses it. Set HATCHYARD_CONSOLE_DB to the real path", folder)
	}
	fi, err := os.Lstat(dbPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		fi = dfi
	case err != nil:
		return 0, 0, fmt.Errorf("the owner of the console database could not be found: %v", err)
	case fi.Mode()&fs.ModeSymlink != 0:
		return 0, 0, fmt.Errorf("the console database %s is a symbolic link; billing-setup run as root refuses it. Set HATCHYARD_CONSOLE_DB to the real path", dbPath)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, errors.New("the owner of the console database could not be found")
	}
	return int(st.Uid), int(st.Gid), nil
}
