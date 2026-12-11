package deploy

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

const fakeBinary = "#!/bin/sh\necho \"$@\" > \"$(dirname \"$0\")/args.txt\"\n"

type release struct {
	srv      *httptest.Server
	requests atomic.Int32
}

func arch() string {
	if runtime.GOARCH == "arm64" {
		return "arm64"
	}
	return "amd64"
}

// newRelease serves a fake release. sums is the SHA256SUMS body; when empty it
// is built from the binary the server also serves.
func newRelease(t *testing.T, tag, binary, sums string) *release {
	t.Helper()
	asset := fmt.Sprintf("hatchyard_%s_linux_%s", tag, arch())
	if sums == "" {
		sums = fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(binary)), asset)
	}
	r := &release{}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		r.requests.Add(1)
		switch req.URL.Path {
		case "/" + asset:
			fmt.Fprint(w, binary)
		case "/SHA256SUMS":
			fmt.Fprint(w, sums)
		default:
			http.NotFound(w, req)
		}
	})
	r.srv = httptest.NewServer(mux)
	t.Cleanup(r.srv.Close)
	return r
}

// pathWithoutCosign returns PATH with cosign hidden, so the signature check is
// skipped the same way on every machine.
func pathWithoutCosign(t *testing.T) string {
	t.Helper()
	var dirs []string
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if _, err := os.Stat(filepath.Join(d, "cosign")); err != nil {
			dirs = append(dirs, d)
			continue
		}
		shim := t.TempDir()
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if e.Name() != "cosign" {
				_ = os.Symlink(filepath.Join(d, e.Name()), filepath.Join(shim, e.Name()))
			}
		}
		dirs = append(dirs, shim)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

func needTools(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("install.sh only runs on Linux")
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	for _, tool := range []string{"curl", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	return sh
}

func runInstall(t *testing.T, url string, args ...string) (string, error, string) {
	t.Helper()
	return runInstallPath(t, "", url, args...)
}

// runInstallPath is runInstall with extraDir (if set) first on PATH.
func runInstallPath(t *testing.T, extraDir, url string, args ...string) (string, error, string) {
	t.Helper()
	sh := needTools(t)
	script, err := filepath.Abs("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	cmd := exec.Command(sh, append([]string{script}, args...)...)
	cmd.Env = append(os.Environ(),
		"HATCHYARD_DOWNLOAD_URL="+url,
		"HATCHYARD_BIN_DIR="+bin,
		"PATH="+extraDir+string(os.PathListSeparator)+pathWithoutCosign(t),
	)
	out, err := cmd.CombinedOutput()
	return string(out), err, bin
}

func TestInstallHappyPath(t *testing.T) {
	needTools(t)
	r := newRelease(t, "v0.1.0", fakeBinary, "")
	out, err, bin := runInstall(t, r.srv.URL)
	if err != nil {
		t.Fatalf("install failed: %v\n%s", err, out)
	}
	fi, err := os.Stat(filepath.Join(bin, "hatchyard"))
	if err != nil {
		t.Fatalf("binary not installed: %v\n%s", err, out)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v, want 0755", fi.Mode().Perm())
	}
	// The program is in its own folder next to the bin folder, and the
	// command links to it.
	want := filepath.Join(filepath.Dir(bin), "lib", "hatchyard", "hatchyard")
	if link, err := os.Readlink(filepath.Join(bin, "hatchyard")); err != nil || link != want {
		t.Fatalf("command links to %q (%v), want %q", link, err, want)
	}
	if fi, err := os.Lstat(want); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o755 {
		t.Fatalf("program %s: %v %v", want, fi, err)
	}
	if ents, _ := os.ReadDir(filepath.Dir(want)); len(ents) != 1 {
		t.Fatalf("program folder holds %d files", len(ents))
	}
	if !strings.Contains(out, "Installed hatchyard v0.1.0") || !strings.Contains(out, "up --domain <your domain>") {
		t.Fatalf("unexpected output:\n%s", out)
	}
	if !strings.Contains(out, "Check a release") {
		t.Fatalf("output should say the signature was not checked and point to docs/install.md:\n%s", out)
	}
}

func TestInstallRunsUpWithArgs(t *testing.T) {
	needTools(t)
	if os.Geteuid() != 0 {
		t.Skip("runs as root; the non-root case is TestInstallRunsUpThroughSudoWhenNotRoot")
	}
	r := newRelease(t, "v0.1.0", fakeBinary, "")
	out, err, bin := runInstall(t, r.srv.URL, "--domain", "a.example", "--email", "b@example.com")
	if err != nil {
		t.Fatalf("install failed: %v\n%s", err, out)
	}
	got, err := os.ReadFile(filepath.Join(bin, "args.txt"))
	if err != nil {
		t.Fatalf("fake binary did not run: %v\n%s", err, out)
	}
	if want := "up --domain a.example --email b@example.com\n"; string(got) != want {
		t.Fatalf("args = %q, want %q", got, want)
	}
}

func TestInstallChecksumMismatch(t *testing.T) {
	needTools(t)
	asset := "hatchyard_v0.1.0_linux_" + arch()
	sums := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte("something else")), asset)
	r := newRelease(t, "v0.1.0", fakeBinary, sums)
	out, err, bin := runInstall(t, r.srv.URL)
	if err == nil {
		t.Fatalf("expected failure\n%s", out)
	}
	if !strings.Contains(out, "does not match its checksum") {
		t.Fatalf("output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(bin, "hatchyard")); err == nil {
		t.Fatal("binary was installed despite a bad checksum")
	}
}

func TestInstallMissingChecksumLine(t *testing.T) {
	needTools(t)
	sums := fmt.Sprintf("%x  hatchyard_v0.1.0_linux_other\n", sha256.Sum256([]byte("x")))
	r := newRelease(t, "v0.1.0", fakeBinary, sums)
	out, err, bin := runInstall(t, r.srv.URL)
	if err == nil {
		t.Fatalf("expected failure\n%s", out)
	}
	if !strings.Contains(out, "has no checksum") {
		t.Fatalf("output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(bin, "hatchyard")); err == nil {
		t.Fatal("binary was installed without a checksum")
	}
}

func TestInstallTruncatedScriptRunsNothing(t *testing.T) {
	sh := needTools(t)
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	r := newRelease(t, "v0.1.0", fakeBinary, "")
	bin := t.TempDir()
	cmd := exec.Command(sh)
	cmd.Stdin = strings.NewReader(string(script[:len(script)/2]))
	cmd.Env = append(os.Environ(), "HATCHYARD_DOWNLOAD_URL="+r.srv.URL, "HATCHYARD_BIN_DIR="+bin)
	_ = cmd.Run() // a half script may fail to parse; what matters is below
	if n := r.requests.Load(); n != 0 {
		t.Fatalf("truncated script made %d requests", n)
	}
	if entries, _ := os.ReadDir(bin); len(entries) != 0 {
		t.Fatalf("truncated script installed something: %v", entries)
	}
}

func TestInstallRefusesPlainHTTP(t *testing.T) {
	needTools(t)
	out, err, bin := runInstall(t, "http://example.invalid")
	if err == nil {
		t.Fatalf("expected failure\n%s", out)
	}
	if !strings.Contains(out, "https") {
		t.Fatalf("message should explain the https rule:\n%s", out)
	}
	if entries, _ := os.ReadDir(bin); len(entries) != 0 {
		t.Fatalf("installed something: %v", entries)
	}
}

// A non-root user with sudo must get `hatchyard up` run through sudo even when
// the bin folder is writable by them. The install itself needs no sudo then.
// This runs as a normal user only (in a container: --user 65534); as root it
// skips, because root never calls sudo.
func TestInstallRunsUpThroughSudoWhenNotRoot(t *testing.T) {
	needTools(t)
	if os.Geteuid() == 0 {
		t.Skip("needs a non-root user; run the test binary with --user 65534")
	}
	shim := t.TempDir()
	log := filepath.Join(shim, "sudo.log")
	fake := "#!/bin/sh\necho \"$@\" >> \"" + log + "\"\nexec \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shim, "sudo"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	r := newRelease(t, "v0.1.0", fakeBinary, "")
	out, err, bin := runInstallPath(t, shim, r.srv.URL, "--domain", "a.example", "--email", "b@example.com")
	if err != nil {
		t.Fatalf("install failed: %v\n%s", err, out)
	}
	got, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("sudo was never called, so up would run without root: %v\n%s", err, out)
	}
	want := filepath.Join(bin, "hatchyard") + " up --domain a.example --email b@example.com\n"
	if string(got) != want {
		t.Fatalf("sudo was called with %q, want %q", got, want)
	}
}
