package secretfile_test

import (
	"fmt"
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

// PathOrSecret: the _FILE variable, then the value variable, then the
// default file; both variables is an error; the value never shows.
func TestPathOrSecret(t *testing.T) {
	dir := t.TempDir()
	def := filepath.Join(dir, "key")
	named := filepath.Join(dir, "named")
	for _, p := range []string{def, named} {
		if err := os.WriteFile(p, []byte("from-file\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const value = "example-secret-value"

	// Both variables: an error naming both, never the value.
	_, err := secretfile.PathOrSecret("EX_FILE", named, "EX_VALUE", value, def)
	if err == nil || !strings.Contains(err.Error(), "EX_FILE and EX_VALUE are both set") || strings.Contains(err.Error(), value) {
		t.Fatalf("both set: %v", err)
	}
	if err := secretfile.OnlyOne("EX_FILE", named, "EX_VALUE", value); err == nil {
		t.Fatal("OnlyOne took both")
	}
	if err := secretfile.OnlyOne("EX_FILE", "", "EX_VALUE", value); err != nil {
		t.Fatalf("OnlyOne refused one: %v", err)
	}
	// The _FILE variable alone wins over the default file.
	s, err := secretfile.PathOrSecret("EX_FILE", named, "EX_VALUE", "", def)
	if _, inline := s.Secret(); err != nil || inline || s.Value != named || !s.FromEnv || s.Source() != "EX_FILE" {
		t.Fatalf("file variable: %+v %v", s, err)
	}
	// The value variable wins over the default file.
	s, err = secretfile.PathOrSecret("EX_FILE", "", "EX_VALUE", "  "+value+"\n", def)
	if v, inline := s.Secret(); err != nil || !inline || v != value || s.Value != "" || !s.Set() || s.Source() != "EX_VALUE" {
		t.Fatalf("value variable: %+v %v", s, err)
	}
	for _, f := range []string{"%v", "%+v", "%#v"} {
		if out := fmt.Sprintf(f, s); strings.Contains(out, value) {
			t.Fatalf("%s shows the secret: %s", f, out)
		}
	}
	// Neither variable: the default file.
	s, err = secretfile.PathOrSecret("EX_FILE", "", "EX_VALUE", "", def)
	if _, inline := s.Secret(); err != nil || inline || s.Value != def || s.FromEnv || s.Source() != def {
		t.Fatalf("default file: %+v %v", s, err)
	}
	// A value of two lines is refused, and the error does not hold it. A
	// space inside is kept: passwords may have one.
	if _, err := secretfile.PathOrSecret("EX_FILE", "", "EX_VALUE", "two\nlines", def); err == nil || !strings.Contains(err.Error(), "EX_VALUE") || strings.Contains(err.Error(), "lines") {
		t.Fatalf("two lines: %v", err)
	}
	if s, err := secretfile.PathOrSecret("EX_FILE", "", "EX_VALUE", "two words", def); err != nil {
		t.Fatalf("a space: %v", err)
	} else if v, _ := s.Secret(); v != "two words" {
		t.Fatal("a space was not kept")
	}
	// Nothing at all is not set, and one half alone names both variables
	// of the missing half.
	none, err := secretfile.PathOrSecret("NO_FILE", "", "NO_VALUE", "", filepath.Join(dir, "absent"))
	if err != nil || none.Set() {
		t.Fatalf("nothing: %+v %v", none, err)
	}
	inline, _ := secretfile.PathOrSecret("EX_FILE", "", "EX_VALUE", value, def)
	if _, err := secretfile.Pair("example", inline, none); err == nil || strings.Contains(err.Error(), value) ||
		!strings.Contains(err.Error(), "EX_VALUE is set but neither NO_FILE nor NO_VALUE is set and "+filepath.Join(dir, "absent")+" does not exist") {
		t.Fatalf("pair: %v", err)
	}
}
