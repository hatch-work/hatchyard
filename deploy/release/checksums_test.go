package release

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestChecksumsMatchSha256sumSorted(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not available")
	}
	dir := t.TempDir()
	// Sorting is exercised by passing the names out of order below.
	for name, body := range map[string]string{"b-file": "second\n", "a-file": "first\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script, err := filepath.Abs("checksums.sh")
	if err != nil {
		t.Fatal(err)
	}
	run := func(name string, args ...string) string {
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s %v: %v", name, args, err)
		}
		return string(out)
	}
	got := run(sh, script, "b-file", "a-file")
	want := run("sha256sum", "a-file", "b-file")
	if got != want {
		t.Fatalf("checksums.sh output:\n%s\nwant:\n%s", got, want)
	}
}

func TestChecksumsNoArgsExits2(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not available")
	}
	err = exec.Command(sh, "checksums.sh").Run()
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 2 {
		t.Fatalf("want exit 2, got %v", err)
	}
}
