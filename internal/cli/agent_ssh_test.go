package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

type sshFake struct {
	root            string
	checks, reloads int
	checkErr        error
}

func newSSHFake(t *testing.T) *sshFake {
	f := &sshFake{root: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(f.root, "etc", "ssh", "sshd_config.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	saved := sshDeps
	t.Cleanup(func() { sshDeps = saved })
	sshDeps.root = f.root
	sshDeps.sshdCheck = func() error { f.checks++; return f.checkErr }
	sshDeps.reload = func() error { f.reloads++; return nil }
	return f
}

func (f *sshFake) read(p string) string {
	b, _ := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(p)))
	return string(b)
}

func testCAKey(t *testing.T) string {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	k, _ := ssh.NewPublicKey(pub)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

// The agent writes the console's key, this server's principal for root
// and the drop-in, checks sshd and reloads it; the same answer again
// changes nothing; a check-in answered without a key removes them.
func TestAgentSSHTrust(t *testing.T) {
	f := newSSHFake(t)
	a, errOut := checkinAgent()
	ctx := context.Background()
	ca := testCAKey(t)
	ans := &gateway.CheckinAnswer{SSHCA: ca, SSHPrincipal: gateway.SSHPrincipalFor(testInstallID)}
	a.applySSHTrust(ctx, ans)
	if f.read("/etc/ssh/hatchyard/ca.pub") != ca+"\n" || f.read("/etc/ssh/hatchyard/principals/root") != ans.SSHPrincipal+"\n" ||
		!strings.Contains(f.read("/etc/ssh/sshd_config.d/10-hatchyard.conf"), "TrustedUserCAKeys /etc/ssh/hatchyard/ca.pub") || f.checks != 1 || f.reloads != 1 {
		t.Fatalf("after the first answer: checks %d reloads %d; %s", f.checks, f.reloads, errOut.String())
	}
	a.applySSHTrust(ctx, ans)
	if f.reloads != 1 {
		t.Fatal("the same answer reloaded sshd again")
	}
	a.applySSHTrust(ctx, nil)
	if _, err := os.Stat(filepath.Join(f.root, "etc", "ssh", "sshd_config.d", "10-hatchyard.conf")); !errors.Is(err, os.ErrNotExist) || f.reloads != 2 {
		t.Fatal("a check-in without a key left the trust in place")
	}
	if f.read("/etc/ssh/hatchyard/ca.pub") != "" {
		t.Fatal("the key file was left")
	}
}

// Another server's principal or a key that is not one ed25519 key is not
// written; a setting sshd refuses is taken out again and said once.
func TestAgentSSHTrustRefusals(t *testing.T) {
	f := newSSHFake(t)
	a, errOut := checkinAgent()
	ctx := context.Background()
	ca := testCAKey(t)
	for _, ans := range []*gateway.CheckinAnswer{
		{SSHCA: ca, SSHPrincipal: gateway.SSHPrincipalFor(strings.Repeat("9", 32))},
		{SSHCA: "ssh-rsa AAAA", SSHPrincipal: gateway.SSHPrincipalFor(testInstallID)},
		{SSHCA: `command="sh" ` + ca, SSHPrincipal: gateway.SSHPrincipalFor(testInstallID)},
	} {
		a.applySSHTrust(ctx, ans)
	}
	if f.read("/etc/ssh/hatchyard/ca.pub") != "" || f.reloads != 0 {
		t.Fatal("a refused answer was written")
	}
	if strings.Count(errOut.String(), "could not set up support sign-in") != 1 {
		t.Fatalf("said %q", errOut.String())
	}
	f.checkErr = errors.New("bad option")
	a.applySSHTrust(ctx, &gateway.CheckinAnswer{SSHCA: ca, SSHPrincipal: gateway.SSHPrincipalFor(testInstallID)})
	if f.read("/etc/ssh/sshd_config.d/10-hatchyard.conf") != "" || f.reloads != 0 {
		t.Fatal("a setting sshd refused was kept or loaded")
	}
}

// The check-in's 200 answer reaches the trust; a 204 removes it.
func TestAgentCheckinAppliesAnswer(t *testing.T) {
	f := newSSHFake(t)
	c := newCheckinFake(t)
	a, _ := checkinAgent()
	ca := testCAKey(t)
	c.status, c.answer = 200, []byte(`{"ssh_ca":"`+ca+`","ssh_principal":"`+gateway.SSHPrincipalFor(testInstallID)+`"}`)
	a.maybeCheckIn(context.Background())
	if f.read("/etc/ssh/hatchyard/ca.pub") != ca+"\n" {
		t.Fatal("the answer's key was not written")
	}
	c.status, c.answer = 204, nil
	c.now = c.now.Add(6 * 60e9)
	a.maybeCheckIn(context.Background())
	if f.read("/etc/ssh/hatchyard/ca.pub") != "" {
		t.Fatal("a 204 left the key")
	}
}
