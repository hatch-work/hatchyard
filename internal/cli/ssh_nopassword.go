package cli

// Servers never accept SSH passwords. A server the console orders gets
// /etc/ssh/sshd_config.d/00-hatchyard.conf at first boot (the console's
// user data); hatchyard up and the agent write the same file on every
// start, so a server set up by hand, or before the user data did, gets it
// too. sshd keeps the first value it reads, and it reads sshd_config.d's
// files in name order, so 00- wins over cloud-init's 50-cloud-init.conf.
//
// The file turns password and keyboard-interactive sign-in off. Keys and
// Hatchyard support's certificates (agent_ssh.go) keep working. It also
// says PermitRootLogin prohibit-password, but only where that lets root in
// no further than before: on a server whose sshd says PermitRootLogin no
// (or forced-commands-only), the line is left out.

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/hatch-work/hatchyard/deploy"
)

// sshNoPasswordsResult says what ensureNoSSHPasswords did.
type sshNoPasswordsResult int

const (
	sshNoPasswordsSkipped sshNoPasswordsResult = iota // not a server with sshd, or not root
	sshNoPasswordsSame                                // the file was already there
	sshNoPasswordsWritten                             // written, and sshd read it
)

// ensureNoSSHPasswords makes sure this server's sshd never accepts a
// password. It runs only as root on Linux, on a machine with
// /etc/ssh/sshd_config.d. When sshd refuses the file, the file from before
// is put back.
func ensureNoSSHPasswords() (sshNoPasswordsResult, error) {
	if sshDeps.root == "" && (agentDeps.goos() != "linux" || agentDeps.euid() != 0) {
		return sshNoPasswordsSkipped, nil
	}
	if st, err := os.Stat(sshPath(sshDropInDir)); err != nil || !st.IsDir() {
		return sshNoPasswordsSkipped, nil
	}
	path := sshPath(deploy.SSHNoPasswordsPath)
	old, readErr := os.ReadFile(path)
	had := readErr == nil
	if err := ensureSSHRunDir(); err != nil {
		return 0, fmt.Errorf("could not make %s, which sshd needs to check its settings: %v", sshRunDir, err)
	}
	want := deploy.SSHNoPasswordsWithoutRoot
	if (had && string(old) == deploy.SSHNoPasswords) || rootLineLetsNoMoreIn() {
		want = deploy.SSHNoPasswords
	}
	if had && string(old) == want {
		return sshNoPasswordsSame, nil
	}
	if err := writeFileAtomic(path, want); err != nil {
		return 0, sshWriteErr(err)
	}
	if err := sshDeps.sshdCheck(); err != nil {
		putBack(path, old, had)
		return 0, fmt.Errorf("sshd refused %s, so the file from before was put back: %v", deploy.SSHNoPasswordsPath, err)
	}
	if err := reloadSSHD(); err != nil {
		// The file stays: sshd reads it when it next starts.
		return 0, fmt.Errorf("wrote %s, but could not have sshd read it; it applies when sshd next starts: %v", deploy.SSHNoPasswordsPath, err)
	}
	return sshNoPasswordsWritten, nil
}

// rootLineLetsNoMoreIn says whether PermitRootLogin prohibit-password lets
// root in no further than sshd does now: true when sshd now says yes,
// prohibit-password or without-password; false when it says no or
// forced-commands-only, or cannot be asked.
func rootLineLetsNoMoreIn() bool {
	out, err := sshDeps.sshdSettings()
	if err != nil {
		return false
	}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		k, v, _ := strings.Cut(strings.TrimSpace(sc.Text()), " ")
		if strings.EqualFold(k, "permitrootlogin") {
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "yes", "prohibit-password", "without-password":
				return true
			}
			return false
		}
	}
	return false
}

func writeFileAtomic(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".00-hatchyard-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func putBack(path string, old []byte, had bool) {
	if had {
		_ = writeFileAtomic(path, string(old))
		return
	}
	_ = os.Remove(path)
}

// noSSHPasswordsNote is what up and the agent say after
// ensureNoSSHPasswords, or "" when there is nothing to say.
func noSSHPasswordsNote(r sshNoPasswordsResult, err error) string {
	switch {
	case err != nil:
		return "could not make sure this server never accepts SSH passwords: " + sentence(err)
	case r == sshNoPasswordsWritten:
		return "SSH password sign-in is off on this server (" + deploy.SSHNoPasswordsPath + "); sign in with a key"
	}
	return ""
}

// ensureNoSSHPasswords is ensureNoSSHPasswords for the agent, at its
// start: it logs what it did, and a failure as a warning.
func (a *agent) ensureNoSSHPasswords(ctx context.Context) {
	r, err := ensureNoSSHPasswords()
	note := noSSHPasswordsNote(r, err)
	switch {
	case err != nil:
		a.logf(ctx, slog.LevelWarn, "%s", note)
	case note != "":
		a.logf(ctx, slog.LevelInfo, "%s", note)
	}
}
