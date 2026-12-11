//go:build unix

package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The owner is the database's, or its folder's before the database exists.
func TestConsoleOwner(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "console.db")
	uid, gid, err := consoleOwner(db)
	if err != nil || uid != os.Getuid() || gid != os.Getgid() {
		t.Fatalf("no database yet: %d %d %v", uid, gid, err)
	}
	if err := os.WriteFile(db, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	uid, gid, err = consoleOwner(db)
	if err != nil || uid != os.Getuid() || gid != os.Getgid() {
		t.Fatalf("database: %d %d %v", uid, gid, err)
	}
	if _, _, err := consoleOwner(filepath.Join(dir, "absent", "console.db")); err == nil {
		t.Fatal("a missing folder gave an owner")
	}
}

// A symbolic link at the database or its folder is refused: the console's
// user could point it at root's files.
func TestConsoleOwnerRefusesSymlinks(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.db")
	if err := os.WriteFile(real, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "console.db")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := consoleOwner(link); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("symlinked database: %v", err)
	}
	folderLink := filepath.Join(t.TempDir(), "data")
	if err := os.Symlink(dir, folderLink); err != nil {
		t.Fatal(err)
	}
	if _, _, err := consoleOwner(filepath.Join(folderLink, "real.db")); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("symlinked data folder: %v", err)
	}
}

// A symbolic link in place of the secrets folder is refused, and nothing is
// written where it points.
func TestSecretFileRefusesSymlinkedFolder(t *testing.T) {
	data := t.TempDir()
	elsewhere := t.TempDir()
	sec := filepath.Join(data, "secrets")
	if err := os.Symlink(elsewhere, sec); err != nil {
		t.Fatal(err)
	}
	err := writeNewSecretFile(filepath.Join(sec, "stripe-webhook-secret"), "whsec_symlinkexample", filepath.Join(data, "console.db"), true)
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("symlinked folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "stripe-webhook-secret")); !os.IsNotExist(err) {
		t.Fatal("the secret was written through the link")
	}
}

// A symbolic link planted at the secret file is never followed.
func TestSecretFileRefusesSymlinkedFile(t *testing.T) {
	data := t.TempDir()
	sec := filepath.Join(data, "secrets")
	if err := os.Mkdir(sec, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, []byte("untouched\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path        string
		inSecretDir bool
	}{
		{filepath.Join(sec, "stripe-webhook-secret"), true},
		{filepath.Join(data, "named-by-variable"), false},
	} {
		if err := os.Symlink(target, c.path); err != nil {
			t.Fatal(err)
		}
		err := writeNewSecretFile(c.path, "whsec_symlinkexample", filepath.Join(data, "console.db"), c.inSecretDir)
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("%s: %v, want it to exist and be kept", c.path, err)
		}
		if b, _ := os.ReadFile(target); string(b) != "untouched\n" {
			t.Fatalf("%s: the link's target was written: %q", c.path, b)
		}
		if fi, _ := os.Stat(target); fi.Mode().Perm() != 0o644 {
			t.Fatalf("%s: the link's target mode changed", c.path)
		}
	}
}

// A file in place of the secrets folder is refused.
func TestSecretFileRefusesFileForFolder(t *testing.T) {
	data := t.TempDir()
	sec := filepath.Join(data, "secrets")
	if err := os.WriteFile(sec, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeNewSecretFile(filepath.Join(sec, "x"), "whsec_example", filepath.Join(data, "console.db"), true); err == nil || !strings.Contains(err.Error(), "not a folder") {
		t.Fatalf("file for folder: %v", err)
	}
}
