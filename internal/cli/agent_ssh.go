package cli

// Support shells: a server the console created trusts the console's SSH
// certificate key for one principal, hatchyard-<install id>, mapped to
// root (docs/specs/2026-12-12-operations-panel.md, Phase 2). The key and
// the principal come in the answer to the agent's check-in
// (gateway.CheckinAnswer). The agent writes the key and the principal to
// their own folder first and the sshd drop-in that names them last,
// checks sshd's settings with sshd -t, and only then reloads sshd. When
// anything fails, all three files go again, so sshd is never left
// pointing at a half-written trust. A check-in answered without a key (a
// server someone added by hand, or a console that no longer looks after
// it) removes them. A reload that fails is tried again at the next
// check-in.
//
// The agent's service may write only /etc/ssh/hatchyard and
// /etc/ssh/sshd_config.d (agentUnit). On a server whose unit is older
// the writes fail: that is said once, with the command that fixes it.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

const (
	sshTrustDir   = "/etc/ssh/hatchyard"
	sshCAFile     = sshTrustDir + "/ca.pub"
	sshPrincipals = sshTrustDir + "/principals/root"
	sshDropInDir  = "/etc/ssh/sshd_config.d"
	sshDropIn     = sshDropInDir + "/10-hatchyard.conf"
	// sshRunDir is sshd's privilege separation folder. sshd -t refuses to
	// check without it, and on a server whose ssh is socket-activated
	// (Ubuntu 24.04) it is there only once ssh.service has started.
	sshRunDir = "/run/sshd"
)

// sshDeps is where the files go and how sshd is checked and reloaded.
// Tests replace it.
var sshDeps = struct {
	// root is put before every path; "" on a server.
	root string
	// sshdCheck runs sshd -t. systemctl runs systemctl with fixed
	// arguments, and active says whether a unit is active. None of them
	// takes anything a request sent.
	sshdCheck func() error
	// sshdSettings runs sshd -T: the settings sshd would use.
	sshdSettings func() (string, error)
	systemctl    func(args ...string) error
	active       func(unit string) bool
}{
	sshdCheck: func() error { return runQuiet("sshd", "-t") },
	sshdSettings: func() (string, error) {
		out, err := exec.Command("sshd", "-T").Output()
		return string(out), err
	},
	systemctl: func(args ...string) error { return runQuiet("systemctl", args...) },
	active: func(unit string) bool {
		return exec.Command("systemctl", "is-active", "--quiet", unit).Run() == nil
	},
}

func runQuiet(name string, args ...string) error {
	var out bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %v %s", name, strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return nil
}

func sshPath(p string) string { return filepath.Join(sshDeps.root, filepath.FromSlash(p)) }

// sshFile is one file of the trust.
type sshFile struct{ path, content string }

// sshFiles are the files a trust writes, in the order they are written:
// what the drop-in names first, the drop-in last.
func sshFiles(ca, principal string) []sshFile {
	return []sshFile{
		{sshCAFile, ca + "\n"},
		{sshPrincipals, principal + "\n"},
		{sshDropIn, "# Written by the Hatchyard installer agent: Hatchyard support signs in with\n" +
			"# short-lived certificates from the console. Do not edit; it is rewritten.\n" +
			"TrustedUserCAKeys " + sshCAFile + "\n" +
			"AuthorizedPrincipalsFile " + sshTrustDir + "/principals/%u\n"},
	}
}

// checkSSHAnswer refuses a key that is not one ed25519 public key, or a
// principal that is not this server's.
func (a *agent) checkSSHAnswer(ans *gateway.CheckinAnswer) error {
	pub, comment, opts, rest, err := ssh.ParseAuthorizedKey([]byte(ans.SSHCA))
	if err != nil || pub.Type() != ssh.KeyAlgoED25519 || len(opts) != 0 || len(bytes.TrimSpace(rest)) != 0 || strings.ContainsAny(comment, "\r\n") {
		return errors.New("the console's key is not one ed25519 public key")
	}
	if ans.SSHPrincipal != gateway.SSHPrincipalFor(a.installID) {
		return errors.New("the console named another server's principal")
	}
	return nil
}

// applySSHTrust makes the server trust ans's key, or no console key when
// ans is nil or has none. It changes nothing when the files already say
// so and no reload is owed. It runs only as root on Linux.
func (a *agent) applySSHTrust(ctx context.Context, ans *gateway.CheckinAnswer) {
	if sshDeps.root == "" && (agentDeps.goos() != "linux" || agentDeps.euid() != 0) {
		return
	}
	err := func() error {
		if ans == nil || ans.SSHCA == "" {
			return a.removeSSHTrust()
		}
		if err := a.checkSSHAnswer(ans); err != nil {
			return err
		}
		return a.writeSSHTrust(strings.TrimSpace(ans.SSHCA), ans.SSHPrincipal)
	}()
	if err != nil {
		if !a.sshWarned {
			a.logf(ctx, slog.LevelWarn, "could not set up support sign-in on this server: %s", sentence(err))
			a.sshWarned = true
		}
		return
	}
	a.sshWarned = false
}

func (a *agent) writeSSHTrust(ca, principal string) error {
	if _, err := os.Stat(sshPath(sshDropInDir)); err != nil {
		return fmt.Errorf("%s is missing, so sshd would not read the setting", sshDropInDir)
	}
	files := sshFiles(ca, principal)
	same := true
	for _, f := range files {
		if have, err := os.ReadFile(sshPath(f.path)); err != nil || string(have) != f.content {
			same = false
		}
	}
	if same && !a.sshReloadPending {
		return nil
	}
	if !same {
		for _, f := range files {
			if err := os.MkdirAll(filepath.Dir(sshPath(f.path)), 0o755); err != nil {
				removeSSHFiles()
				return sshWriteErr(err)
			}
			if err := os.WriteFile(sshPath(f.path), []byte(f.content), 0o644); err != nil {
				removeSSHFiles()
				return sshWriteErr(err)
			}
		}
		if err := ensureSSHRunDir(); err != nil {
			removeSSHFiles()
			return fmt.Errorf("could not make %s, which sshd -t needs: %v", sshRunDir, err)
		}
		if err := sshDeps.sshdCheck(); err != nil {
			// sshd would not start with it: take it all away again.
			removeSSHFiles()
			return fmt.Errorf("sshd refused the setting, so it was taken out again: %v", err)
		}
	}
	if err := reloadSSHD(); err != nil {
		// Not loaded: take it away, and reload at the next check-in, which
		// writes it again.
		removeSSHFiles()
		a.sshReloadPending = true
		return fmt.Errorf("could not reload sshd, so the setting was taken out until the next check-in: %v", err)
	}
	a.sshReloadPending = false
	a.logf(context.Background(), slog.LevelInfo, "support sign-in is set up: this server trusts the console's certificates for %s", principal)
	return nil
}

func (a *agent) removeSSHTrust() error {
	_, err := os.Stat(sshPath(sshDropIn))
	if errors.Is(err, os.ErrNotExist) && !a.sshReloadPending {
		return nil
	}
	if err := os.Remove(sshPath(sshDropIn)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return sshWriteErr(err)
	}
	removeSSHFiles()
	if err := reloadSSHD(); err != nil {
		a.sshReloadPending = true
		return fmt.Errorf("could not reload sshd: %v", err)
	}
	a.sshReloadPending = false
	a.logf(context.Background(), slog.LevelInfo, "support sign-in is off: this server no longer trusts a console's certificates")
	return nil
}

// removeSSHFiles takes the trust's three files away, the drop-in first.
func removeSSHFiles() {
	os.Remove(sshPath(sshDropIn))
	os.Remove(sshPath(sshPrincipals))
	os.Remove(sshPath(sshCAFile))
	os.Remove(sshPath(filepath.Dir(sshPrincipals)))
}

// ensureSSHRunDir makes sshd's privilege separation folder when it is
// missing, as ssh.service would at its start.
func ensureSSHRunDir() error {
	if _, err := os.Stat(sshPath(sshRunDir)); err == nil {
		return nil
	}
	if err := os.MkdirAll(sshPath(sshRunDir), 0o755); err != nil {
		return err
	}
	return os.Chmod(sshPath(sshRunDir), 0o755)
}

// reloadSSHD has sshd read its settings again: a reload of the ssh
// service that is running; with socket-activated ssh and no service
// running yet, a restart of the socket (open sessions stay); with neither,
// nothing, since sshd reads them when it starts.
func reloadSSHD() error {
	for _, unit := range []string{"ssh.service", "sshd.service"} {
		if sshDeps.active(unit) {
			return sshDeps.systemctl("reload", unit)
		}
	}
	if sshDeps.active("ssh.socket") {
		return sshDeps.systemctl("restart", "ssh.socket")
	}
	return nil
}

// ensureSSHTrustDir makes /etc/ssh/hatchyard on a server with sshd, so
// the agent's service, which may write it but not /etc/ssh, can fill it.
// It runs where the unit is written, as root and outside the service's
// sandbox; anywhere else it does nothing.
func ensureSSHTrustDir() {
	if st, err := os.Stat(sshPath("/etc/ssh")); err != nil || !st.IsDir() {
		return
	}
	_ = os.MkdirAll(sshPath(sshTrustDir), 0o755)
}

func sshWriteErr(err error) error {
	if errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "read-only file system") {
		return errors.New("the installer agent's service may not write /etc/ssh yet. Run sudo hatchyard upgrade once to bring its service settings up to date")
	}
	return err
}
