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
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// sshFake is a server's /etc/ssh in a folder, and systemctl.
type sshFake struct {
	root     string
	checks   int
	checkErr error
	// active are the units systemctl calls active.
	active map[string]bool
	calls  []string
	// callErr fails every systemctl call.
	callErr error
	// runAtCheck says /run/sshd was there when sshd -t ran.
	runAtCheck bool
}

func newSSHFake(t *testing.T) *sshFake {
	f := &sshFake{root: t.TempDir(), active: map[string]bool{"ssh.service": true}}
	if err := os.MkdirAll(filepath.Join(f.root, "etc", "ssh", "sshd_config.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	saved := sshDeps
	t.Cleanup(func() { sshDeps = saved })
	sshDeps.root = f.root
	sshDeps.sshdCheck = func() error {
		f.checks++
		_, err := os.Stat(filepath.Join(f.root, "run", "sshd"))
		f.runAtCheck = err == nil
		return f.checkErr
	}
	sshDeps.systemctl = func(args ...string) error {
		f.calls = append(f.calls, strings.Join(args, " "))
		return f.callErr
	}
	sshDeps.active = func(unit string) bool { return f.active[unit] }
	return f
}

func (f *sshFake) read(p string) string {
	b, _ := os.ReadFile(filepath.Join(f.root, filepath.FromSlash(p)))
	return string(b)
}

// none reports whether none of the trust's three files is there.
func (f *sshFake) none() bool {
	return f.read(sshCAFile) == "" && f.read(sshPrincipals) == "" && f.read(sshDropIn) == ""
}

func testCAKey(t *testing.T) string {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	k, _ := ssh.NewPublicKey(pub)
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

func goodAnswer(t *testing.T) *gateway.CheckinAnswer {
	return &gateway.CheckinAnswer{SSHCA: testCAKey(t), SSHPrincipal: gateway.SSHPrincipalFor(testInstallID)}
}

// The agent writes the console's key, this server's principal for root
// and the drop-in, checks sshd and reloads the running ssh service; the
// same answer again changes nothing; a check-in answered without a key
// removes them and keeps the folder the service may write.
func TestAgentSSHTrust(t *testing.T) {
	f := newSSHFake(t)
	a, errOut := checkinAgent()
	ctx := context.Background()
	ans := goodAnswer(t)
	a.applySSHTrust(ctx, ans)
	if f.read(sshCAFile) != ans.SSHCA+"\n" || f.read(sshPrincipals) != ans.SSHPrincipal+"\n" ||
		!strings.Contains(f.read(sshDropIn), "TrustedUserCAKeys /etc/ssh/hatchyard/ca.pub") || f.checks != 1 || strings.Join(f.calls, ";") != "reload ssh.service" {
		t.Fatalf("after the first answer: checks %d calls %v; %s", f.checks, f.calls, errOut.String())
	}
	a.applySSHTrust(ctx, ans)
	if len(f.calls) != 1 {
		t.Fatal("the same answer reloaded sshd again")
	}
	a.applySSHTrust(ctx, nil)
	if !f.none() || len(f.calls) != 2 {
		t.Fatalf("a check-in without a key left the trust in place: %v", f.calls)
	}
	if st, err := os.Stat(filepath.Join(f.root, "etc", "ssh", "hatchyard")); err != nil || !st.IsDir() {
		t.Fatal("the folder the service may write was removed")
	}
}

// Another server's principal or a key that is not one ed25519 key is not
// written; a setting sshd refuses is taken out again, all of it, and said
// once.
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
	if !f.none() || len(f.calls) != 0 {
		t.Fatal("a refused answer was written")
	}
	if strings.Count(errOut.String(), "could not set up support sign-in") != 1 {
		t.Fatalf("said %q", errOut.String())
	}
	f.checkErr = errors.New("bad option")
	a.applySSHTrust(ctx, goodAnswer(t))
	if !f.none() || len(f.calls) != 0 {
		t.Fatal("a setting sshd refused was kept or loaded")
	}
}

// The drop-in is written last: when it can not be written, the key and
// the principal written before it are taken away too.
func TestAgentSSHTrustWritesTheDropInLast(t *testing.T) {
	f := newSSHFake(t)
	a, _ := checkinAgent()
	// A folder where the drop-in goes makes writing it fail.
	if err := os.MkdirAll(filepath.Join(f.root, filepath.FromSlash(sshDropIn), "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	a.applySSHTrust(context.Background(), goodAnswer(t))
	if f.read(sshCAFile) != "" || f.read(sshPrincipals) != "" || f.checks != 0 || len(f.calls) != 0 {
		t.Fatal("a failed drop-in left the key or the principal, or went on")
	}
}

// sshd -t needs /run/sshd, which a socket-activated ssh (Ubuntu 24.04)
// makes only once its service starts: the agent makes it first. With only
// the socket active the socket is restarted; with nothing running there is
// nothing to reload.
func TestAgentSSHTrustSocketActivated(t *testing.T) {
	f := newSSHFake(t)
	f.active = map[string]bool{"ssh.socket": true}
	a, _ := checkinAgent()
	a.applySSHTrust(context.Background(), goodAnswer(t))
	if !f.runAtCheck {
		t.Fatal("sshd -t ran without /run/sshd")
	}
	if strings.Join(f.calls, ";") != "restart ssh.socket" {
		t.Fatalf("calls %v", f.calls)
	}
	g := newSSHFake(t)
	g.active = map[string]bool{}
	b, _ := checkinAgent()
	b.applySSHTrust(context.Background(), goodAnswer(t))
	if len(g.calls) != 0 || g.read(sshDropIn) == "" {
		t.Fatalf("with no sshd running: calls %v", g.calls)
	}
}

// A reload that fails takes the setting away and is owed: the next
// check-in writes it again and reloads, even with the same answer.
func TestAgentSSHTrustReloadRetried(t *testing.T) {
	f := newSSHFake(t)
	a, _ := checkinAgent()
	ans := goodAnswer(t)
	f.callErr = errors.New("Job for ssh.service failed")
	a.applySSHTrust(context.Background(), ans)
	if !f.none() || !a.sshReloadPending {
		t.Fatal("a failed reload left the setting, or owes nothing")
	}
	f.callErr = nil
	a.applySSHTrust(context.Background(), ans)
	if f.read(sshDropIn) == "" || a.sshReloadPending || len(f.calls) != 2 {
		t.Fatalf("the next check-in did not set it up again: calls %v", f.calls)
	}
	// A removal whose reload failed is reloaded at the next check-in.
	f.callErr = errors.New("Job for ssh.service failed")
	a.applySSHTrust(context.Background(), nil)
	f.callErr = nil
	a.applySSHTrust(context.Background(), nil)
	if a.sshReloadPending || len(f.calls) != 4 {
		t.Fatalf("the owed reload after a removal: calls %v", f.calls)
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
	if f.read(sshCAFile) != ca+"\n" {
		t.Fatal("the answer's key was not written")
	}
	c.status, c.answer = 204, nil
	c.now = c.now.Add(6 * time.Minute)
	a.maybeCheckIn(context.Background())
	if f.read(sshCAFile) != "" {
		t.Fatal("a 204 left the key")
	}
}
