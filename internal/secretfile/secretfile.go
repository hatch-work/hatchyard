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

// Setting is one half of a feature's pair, as found by Path, Value or
// PathOrSecret.
type Setting struct {
	Env      string // the variable that overrides the default
	ValueEnv string // PathOrSecret: the variable that may hold the secret itself
	Default  string // the default file, "" when there is none
	Value    string // the file's path (Path) or its content (Value); "" when not set
	FromEnv  bool   // the setting came from a variable: Env, or ValueEnv when Secret is set
	// secret is the secret itself when it came from ValueEnv. It sits
	// behind a pointer, so printing a Setting shows an address, never the
	// value.
	secret *string
}

// Set reports whether the setting was found.
func (s Setting) Set() bool { return s.Value != "" || s.secret != nil }

// Secret returns the secret itself when PathOrSecret took it from ValueEnv;
// ok is false when the setting is a file (Value) or not set.
func (s Setting) Secret() (secret string, ok bool) {
	if s.secret == nil {
		return "", false
	}
	return *s.secret, true
}

// Source names where the setting came from, for messages: the variable, or
// the default file. It never holds the secret.
func (s Setting) Source() string {
	switch {
	case s.secret != nil:
		return s.ValueEnv
	case s.FromEnv || s.Default == "":
		return s.Env
	default:
		return s.Default
	}
}

// OnlyOne refuses a secret given both as a file (fileEnv) and as the value
// itself (valueEnv). The error names the two variables, never a value.
func OnlyOne(fileEnv, file, valueEnv, value string) error {
	if strings.TrimSpace(file) != "" && strings.TrimSpace(value) != "" {
		return fmt.Errorf("%s and %s are both set. Set only one: %s names a file holding the secret, %s holds the secret itself.", fileEnv, valueEnv, fileEnv, valueEnv)
	}
	return nil
}

// PathOrSecret finds a secret that may be given as a file or as the value
// itself. In order: the file fileEnv names, then the secret valueEnv holds,
// then the default file when it exists. Setting both variables is an error
// (OnlyOne). The secret from valueEnv must be one word, with no spaces or
// line breaks. Errors name variables and files, never the secret.
func PathOrSecret(fileEnv, file, valueEnv, value, def string) (Setting, error) {
	if err := OnlyOne(fileEnv, file, valueEnv, value); err != nil {
		return Setting{Env: fileEnv, ValueEnv: valueEnv, Default: def}, err
	}
	if strings.TrimSpace(file) == "" {
		if v := strings.TrimSpace(value); v != "" {
			s := Setting{Env: fileEnv, ValueEnv: valueEnv, Default: def, FromEnv: true}
			if strings.IndexFunc(v, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
				return s, fmt.Errorf("%s must hold the secret alone, with no spaces or line breaks", valueEnv)
			}
			s.secret = &v
			return s, nil
		}
	}
	s, err := Path(fileEnv, file, def)
	s.ValueEnv = valueEnv
	return s, err
}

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
		return s.Source() + " is set"
	}
	return s.Default + " exists"
}

func (s Setting) missing() string {
	env := s.Env + " is not set"
	if s.ValueEnv != "" {
		env = "neither " + s.Env + " nor " + s.ValueEnv + " is set"
	}
	if s.Default == "" {
		return env
	}
	return env + " and " + s.Default + " does not exist"
}
