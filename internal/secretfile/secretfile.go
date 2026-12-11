// Package secretfile finds the console's secret files. Each setting can be
// named by an environment variable; when the variable is unset, a file of a
// fixed name in the console's secrets folder is used if it exists. A
// feature turns on when both halves of its pair are present. Errors name
// files, never their contents.
package secretfile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
)

// Setting is one half of a feature's pair, as found by Path or Value.
type Setting struct {
	Env     string // the variable that overrides the default
	Default string // the default file, "" when there is none
	Value   string // the file's path (Path) or its content (Value); "" when not set
	FromEnv bool   // Value came from Env
}

// Set reports whether the setting was found.
func (s Setting) Set() bool { return s.Value != "" }

// Path finds a secret file: the variable's value when it is set, else the
// default file when it exists, else nothing. A variable naming a file that
// is missing or cannot be read is an error, and so is a default file that
// group or others can read or the console cannot read.
func Path(env, value, def string) (Setting, error) {
	s := Setting{Env: env, Default: def}
	if v := strings.TrimSpace(value); v != "" {
		s.Value, s.FromEnv = v, true
		if err := CheckReadable(v); err != nil {
			return s, err
		}
		return s, nil
	}
	if def == "" {
		return s, nil
	}
	// One open: the mode is checked on the file that was opened.
	f, err := os.Open(def)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return s, nil
	case errors.Is(err, fs.ErrPermission):
		return s, unreadable(def)
	case err != nil:
		return s, fmt.Errorf("%s could not be read: %v", def, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return s, fmt.Errorf("%s could not be read: %v", def, err)
	}
	if err := checkMode(def, fi); err != nil {
		return s, err
	}
	s.Value = def
	return s, nil
}

// Value finds a plain setting such as a user name: the variable's value when
// it is set, else the default file's content, trimmed, when it exists.
func Value(env, value, def string) (Setting, error) {
	s := Setting{Env: env, Default: def}
	if v := strings.TrimSpace(value); v != "" {
		s.Value, s.FromEnv = v, true
		return s, nil
	}
	if def == "" {
		return s, nil
	}
	b, err := os.ReadFile(def)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return s, nil
	case errors.Is(err, fs.ErrPermission):
		return s, unreadable(def)
	case err != nil:
		return s, fmt.Errorf("%s could not be read: %v", def, err)
	}
	v := strings.TrimSpace(string(b))
	if v == "" || strings.ContainsAny(v, "\r\n") {
		return s, fmt.Errorf("%s must hold one line and nothing else", def)
	}
	s.Value = v
	return s, nil
}

// checkMode refuses a file that group or others can read. Windows has no
// such bits, so it is not checked there.
func checkMode(path string, fi fs.FileInfo) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s must be readable only by its owner: run chmod 600 %s", path, path)
	}
	return nil
}

// CheckReadable opens path and says plainly how to fix it when it is
// missing or the console may not read it.
func CheckReadable(path string) error {
	f, err := os.Open(path)
	switch {
	case err == nil:
		return f.Close()
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s does not exist", path)
	case errors.Is(err, fs.ErrPermission):
		return unreadable(path)
	default:
		return fmt.Errorf("%s could not be read: %v", path, err)
	}
}

func unreadable(path string) error {
	return fmt.Errorf("%s cannot be read by the console: run chown hatchyard %s and chmod 600 %s", path, path, path)
}

// Pair reports whether a feature is on: both halves set is on, neither is
// off, and one alone is an error that says where the other half goes.
func Pair(feature string, a, b Setting) (bool, error) {
	switch {
	case a.Set() && b.Set():
		return true, nil
	case !a.Set() && !b.Set():
		return false, nil
	case b.Set():
		a, b = b, a
	}
	return false, fmt.Errorf("%s but %s. Set both to turn %s on, or neither.", a.present(), b.missing(), feature)
}

func (s Setting) present() string {
	if s.FromEnv || s.Default == "" {
		return s.Env + " is set"
	}
	return s.Default + " exists"
}

func (s Setting) missing() string {
	if s.Default == "" {
		return s.Env + " is not set"
	}
	return s.Env + " is not set and " + s.Default + " does not exist"
}
