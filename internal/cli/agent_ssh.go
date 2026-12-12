package cli

// Support shells: a server the console created trusts the console's SSH
// certificate key for one principal, hatchyard-<install id>, mapped to
// root (docs/specs/2026-12-12-operations-panel.md, Phase 2). The key and
// the principal come in the answer to the agent's check-in
// (gateway.CheckinAnswer). The agent writes them to their own folder and
// a drop-in, checks sshd's settings with sshd -t, and only then reloads
// sshd. A check-in answered without a key (a server someone added by
// hand, or a console that no longer looks after it) removes them.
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
	sshDropInDir  = "/etc/ssh/sshd_config.d"
	sshDropInName = "10-hatchyard.conf"
)

// sshDeps is where the files go and how sshd is checked and reloaded.
// Tests replace it.
var sshDeps = struct {
	// root is put before every path; "" on a server.
	root string
	// sshdCheck runs sshd -t; reload reloads sshd. Neither takes anything
	// a request sent.
	sshdCheck func() error
	reload    func() error
}{
	sshdCheck: func() error { return runQuiet("sshd", "-t") },
	reload: func() error {
		if err := runQuiet("systemctl", "reload", "ssh"); err == nil {
			return nil
		}
		return runQuiet("systemctl", "reload", "sshd")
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

// sshFiles are the files a trust writes, by path, with their content.
func sshFiles(ca, principal string) map[string]string {
	return map[string]string{
		sshTrustDir + "/ca.pub":          ca + "\n",
		sshTrustDir + "/principals/root": principal + "\n",
		sshDropInDir + "/" + sshDropInName: "# Written by the Hatchyard installer agent: Hatchyard support signs in with\n" +
			"# short-lived certificates from the console. Do not edit; it is rewritten.\n" +
			"TrustedUserCAKeys " + sshTrustDir + "/ca.pub\n" +
			"AuthorizedPrincipalsFile " + sshTrustDir + "/principals/%u\n",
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
// so. It runs only as root on Linux.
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
	for p, want := range files {
		if have, err := os.ReadFile(sshPath(p)); err != nil || string(have) != want {
			same = false
		}
	}
	if same {
		return nil
	}
	for p, want := range files {
		if err := os.MkdirAll(filepath.Dir(sshPath(p)), 0o755); err != nil {
			return sshWriteErr(err)
		}
		if err := os.WriteFile(sshPath(p), []byte(want), 0o644); err != nil {
			return sshWriteErr(err)
		}
	}
	if err := sshDeps.sshdCheck(); err != nil {
		// sshd would not start with it: take the drop-in away again.
		os.Remove(sshPath(sshDropInDir + "/" + sshDropInName))
		return fmt.Errorf("sshd refused the setting, so it was taken out again: %v", err)
	}
	if err := sshDeps.reload(); err != nil {
		return fmt.Errorf("could not reload sshd: %v", err)
	}
	a.logf(context.Background(), slog.LevelInfo, "support sign-in is set up: this server trusts the console's certificates for %s", principal)
	return nil
}

func (a *agent) removeSSHTrust() error {
	dropIn := sshPath(sshDropInDir + "/" + sshDropInName)
	if _, err := os.Stat(dropIn); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := os.Remove(dropIn); err != nil {
		return sshWriteErr(err)
	}
	os.RemoveAll(sshPath(sshTrustDir))
	if err := sshDeps.reload(); err != nil {
		return fmt.Errorf("could not reload sshd: %v", err)
	}
	a.logf(context.Background(), slog.LevelInfo, "support sign-in is off: this server no longer trusts a console's certificates")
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
