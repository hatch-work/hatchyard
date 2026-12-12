package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/deploy"
	"github.com/hatch-work/hatchyard/internal/config"
)

// fakeSSHDSettings has sshd -T say permitrootlogin is v ("" fails it).
func fakeSSHDSettings(v string) func() (string, error) {
	return func() (string, error) {
		if v == "" {
			return "", errors.New("sshd -T failed")
		}
		return "port 22\npermitrootlogin " + v + "\npasswordauthentication yes\n", nil
	}
}

// On a server with sshd, the drop-in that turns SSH passwords off is
// written, checked with sshd -t and read by sshd; the next start changes
// nothing.
func TestEnsureNoSSHPasswords(t *testing.T) {
	f := newSSHFake(t)
	sshDeps.sshdSettings = fakeSSHDSettings("prohibit-password")
	r, err := ensureNoSSHPasswords()
	if err != nil || r != sshNoPasswordsWritten {
		t.Fatalf("first: %v %v", r, err)
	}
	if f.read(deploy.SSHNoPasswordsPath) != deploy.SSHNoPasswords || f.checks != 1 || strings.Join(f.calls, ";") != "reload ssh.service" {
		t.Fatalf("checks %d calls %v file %q", f.checks, f.calls, f.read(deploy.SSHNoPasswordsPath))
	}
	if !f.runAtCheck {
		t.Fatal("sshd -t ran without /run/sshd")
	}
	if st, err := os.Stat(filepath.Join(f.root, filepath.FromSlash(deploy.SSHNoPasswordsPath))); err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0o644 {
		t.Fatalf("the drop-in is not 0644: %v", err)
	}
	r, err = ensureNoSSHPasswords()
	if err != nil || r != sshNoPasswordsSame || f.checks != 1 || len(f.calls) != 1 {
		t.Fatalf("second: %v %v, checks %d calls %v", r, err, f.checks, f.calls)
	}
	// Only passwords go: keys and certificates keep working for root.
	for _, line := range strings.Split(strings.TrimSpace(deploy.SSHNoPasswords), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		switch line {
		case "PasswordAuthentication no", "KbdInteractiveAuthentication no", "PermitRootLogin prohibit-password":
		default:
			t.Errorf("the drop-in says %q", line)
		}
	}
	if !strings.HasSuffix(deploy.SSHNoPasswordsPath, "/00-hatchyard.conf") {
		t.Fatal("the drop-in must sort before 50-cloud-init.conf")
	}
}

// PermitRootLogin prohibit-password is written only where it lets root in
// no further than before.
func TestEnsureNoSSHPasswordsKeepsRootOut(t *testing.T) {
	for setting, withRoot := range map[string]bool{
		"yes": true, "prohibit-password": true, "without-password": true,
		"no": false, "forced-commands-only": false, "": false,
	} {
		f := newSSHFake(t)
		sshDeps.sshdSettings = fakeSSHDSettings(setting)
		if _, err := ensureNoSSHPasswords(); err != nil {
			t.Fatal(err)
		}
		want := deploy.SSHNoPasswordsWithoutRoot
		if withRoot {
			want = deploy.SSHNoPasswords
		}
		if got := f.read(deploy.SSHNoPasswordsPath); got != want {
			t.Errorf("permitrootlogin %q: wrote %q", setting, got)
		}
	}
	// A drop-in written with the line keeps it: sshd -T then reports the
	// drop-in's own value.
	f := newSSHFake(t)
	sshDeps.sshdSettings = fakeSSHDSettings("no")
	if err := os.WriteFile(filepath.Join(f.root, filepath.FromSlash(deploy.SSHNoPasswordsPath)), []byte(deploy.SSHNoPasswords), 0o644); err != nil {
		t.Fatal(err)
	}
	if r, err := ensureNoSSHPasswords(); err != nil || r != sshNoPasswordsSame || len(f.calls) != 0 {
		t.Fatalf("%v %v %v", r, err, f.calls)
	}
}

// A drop-in that says something else is rewritten; one sshd refuses is
// taken out again and the one from before put back, with no reload.
func TestEnsureNoSSHPasswordsPutsBack(t *testing.T) {
	f := newSSHFake(t)
	sshDeps.sshdSettings = fakeSSHDSettings("prohibit-password")
	path := filepath.Join(f.root, filepath.FromSlash(deploy.SSHNoPasswordsPath))
	if err := os.WriteFile(path, []byte("PasswordAuthentication yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.checkErr = errors.New("bad option")
	if _, err := ensureNoSSHPasswords(); err == nil || !strings.Contains(err.Error(), "put back") {
		t.Fatalf("err %v", err)
	}
	if f.read(deploy.SSHNoPasswordsPath) != "PasswordAuthentication yes\n" || len(f.calls) != 0 {
		t.Fatalf("not put back: %q %v", f.read(deploy.SSHNoPasswordsPath), f.calls)
	}
	os.Remove(path)
	if _, err := ensureNoSSHPasswords(); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused drop-in was left where there was none")
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 0 {
		t.Fatalf("left behind %v", entries)
	}
	f.checkErr = nil
	if r, err := ensureNoSSHPasswords(); err != nil || r != sshNoPasswordsWritten || f.read(deploy.SSHNoPasswordsPath) != deploy.SSHNoPasswords {
		t.Fatalf("%v %v", r, err)
	}
}

// A reload that fails keeps the file, which sshd reads when it starts, and
// says so. With socket-activated ssh and no service running, the socket
// is restarted.
func TestEnsureNoSSHPasswordsReload(t *testing.T) {
	f := newSSHFake(t)
	sshDeps.sshdSettings = fakeSSHDSettings("prohibit-password")
	f.callErr = errors.New("unit failed")
	_, err := ensureNoSSHPasswords()
	if err == nil || !strings.Contains(err.Error(), "next starts") || f.read(deploy.SSHNoPasswordsPath) != deploy.SSHNoPasswords {
		t.Fatalf("err %v", err)
	}
	f = newSSHFake(t)
	sshDeps.sshdSettings = fakeSSHDSettings("prohibit-password")
	f.active = map[string]bool{"ssh.socket": true}
	if _, err := ensureNoSSHPasswords(); err != nil || strings.Join(f.calls, ";") != "restart ssh.socket" {
		t.Fatalf("%v %v", err, f.calls)
	}
}

// A machine without sshd_config.d (no sshd, or one that reads no
// drop-ins) is left alone.
func TestEnsureNoSSHPasswordsWithoutSSHD(t *testing.T) {
	f := newSSHFake(t)
	sshDeps.sshdSettings = fakeSSHDSettings("prohibit-password")
	if err := os.RemoveAll(filepath.Join(f.root, "etc", "ssh")); err != nil {
		t.Fatal(err)
	}
	if r, err := ensureNoSSHPasswords(); err != nil || r != sshNoPasswordsSkipped || f.checks != 0 || len(f.calls) != 0 {
		t.Fatalf("%v %v", r, err)
	}
}

// The agent writes the drop-in when it starts, and says what it did.
func TestAgentStartTurnsSSHPasswordsOff(t *testing.T) {
	f := newSSHFake(t)
	sshDeps.sshdSettings = fakeSSHDSettings("prohibit-password")
	a, errOut := checkinAgent()
	a.ensureNoSSHPasswords(context.Background())
	if f.read(deploy.SSHNoPasswordsPath) != deploy.SSHNoPasswords || !strings.Contains(errOut.String(), "SSH password sign-in is off") {
		t.Fatalf("log %q", errOut.String())
	}
	errOut.Reset()
	a.ensureNoSSHPasswords(context.Background())
	if errOut.Len() != 0 {
		t.Fatalf("an unchanged drop-in was logged: %q", errOut.String())
	}
	f.checkErr = errors.New("bad option")
	os.Remove(filepath.Join(f.root, filepath.FromSlash(deploy.SSHNoPasswordsPath)))
	a.ensureNoSSHPasswords(context.Background())
	if !strings.Contains(errOut.String(), "level=WARN") || !strings.Contains(errOut.String(), "could not make sure this server never accepts SSH passwords") {
		t.Fatalf("log %q", errOut.String())
	}
}

// hatchyard up writes it on every run, an already installed server's
// included.
func TestUpTurnsSSHPasswordsOff(t *testing.T) {
	installFakeUp(t)
	f := newSSHFake(t)
	sshDeps.sshdSettings = fakeSSHDSettings("yes")
	dir := t.TempDir()
	if err := config.SaveInstall(dir, &config.Install{Domain: "example.com"}); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, upArgs(dir)...)
	if code != 0 || f.read(deploy.SSHNoPasswordsPath) != deploy.SSHNoPasswords || !strings.Contains(errOut, "SSH password sign-in is off on this server") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}
