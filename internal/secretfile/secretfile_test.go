package secretfile_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/secretfile"
)

func TestPathAndPair(t *testing.T) {
	dir := t.TempDir()
	def := filepath.Join(dir, "token")
	s, err := secretfile.Path("EXAMPLE_FILE", "", def)
	if err != nil || s.Set() {
		t.Fatalf("missing default: %+v %v", s, err)
	}
	if _, err := secretfile.Path("EXAMPLE_FILE", filepath.Join(dir, "absent"), def); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing file from the variable: %v", err)
	}
	if err := os.WriteFile(def, []byte("example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err = secretfile.Path("EXAMPLE_FILE", "", def)
	if err != nil || s.Value != def || s.FromEnv {
		t.Fatalf("default: %+v %v", s, err)
	}
	u, err := secretfile.Value("EXAMPLE_USER", "", filepath.Join(dir, "user"))
	if err != nil || u.Set() {
		t.Fatalf("no user: %+v %v", u, err)
	}
	if on, err := secretfile.Pair("example", s, u); on || err == nil ||
		!strings.Contains(err.Error(), def+" exists but EXAMPLE_USER is not set and "+filepath.Join(dir, "user")+" does not exist") {
		t.Fatalf("half: %v %v", on, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "user"), []byte(" someone \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	u, err = secretfile.Value("EXAMPLE_USER", "", filepath.Join(dir, "user"))
	if err != nil || u.Value != "someone" {
		t.Fatalf("user file: %+v %v", u, err)
	}
	if on, err := secretfile.Pair("example", s, u); !on || err != nil {
		t.Fatalf("both: %v %v", on, err)
	}
	if on, err := secretfile.Pair("example", secretfile.Setting{}, secretfile.Setting{}); on || err != nil {
		t.Fatalf("neither: %v %v", on, err)
	}
}

func TestLooseAndUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no group or other permission bits")
	}
	def := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(def, []byte("example\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := secretfile.Path("EXAMPLE_FILE", "", def); err == nil || !strings.Contains(err.Error(), "run chmod 600 "+def) {
		t.Fatalf("loose: %v", err)
	}
	if os.Geteuid() == 0 {
		return // root reads everything
	}
	if err := os.Chmod(def, 0o000); err != nil {
		t.Fatal(err)
	}
	if err := secretfile.CheckReadable(def); err == nil || !strings.Contains(err.Error(), "run chown hatchyard "+def+" and chmod 600 "+def) {
		t.Fatalf("unreadable: %v", err)
	}
}
