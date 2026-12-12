package datadisk

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// hostPath is the PATH the programs run with: the system's own folders
// only.
const hostPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// RealHost is this machine.
func RealHost() Host { return realHost{} }

type realHost struct{}

func (realHost) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = []string{"PATH=" + hostPath, "LC_ALL=C"}
	if cmd.SysProcAttr = procAttr(name); cmd.SysProcAttr != nil {
		// The parent-death signal follows the thread that started the
		// program: kept on one thread until it ends, it fires only when
		// hatchyard does.
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return out.Bytes(), &CmdError{Name: name, Code: ee.ExitCode(), Output: out.String()}
	}
	return out.Bytes(), err
}

func (realHost) ReadFile(name string) ([]byte, error) { return os.ReadFile(name) }

func (realHost) WriteFile(name string, data []byte, perm fs.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(name), "."+filepath.Base(name)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

func (realHost) MkdirAll(name string, perm fs.FileMode) error { return os.MkdirAll(name, perm) }
func (realHost) Rename(oldpath, newpath string) error         { return os.Rename(oldpath, newpath) }
func (realHost) Remove(name string) error                     { return os.Remove(name) }

func (realHost) Exists(name string) bool {
	_, err := os.Lstat(name)
	return err == nil
}

func (realHost) Entries(dir string) ([]string, error) {
	es, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(es))
	for _, e := range es {
		names = append(names, e.Name())
	}
	return names, nil
}

func (realHost) EvalSymlinks(name string) (string, error) { return filepath.EvalSymlinks(name) }

func (realHost) Usage(name string) (size, used uint64, err error) { return usage(name) }

// Tree walks dir without following links and counts what it holds.
func (realHost) Tree(dir string) (TreeCount, error) {
	var t TreeCount
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		switch {
		case d.IsDir():
			t.Dirs++
		case d.Type()&fs.ModeSymlink != 0:
			t.Links++
		case d.Type().IsRegular():
			info, err := d.Info()
			if err != nil {
				return err
			}
			t.Files++
			t.Bytes += info.Size()
		default:
			t.Other++
		}
		return nil
	})
	return t, err
}
