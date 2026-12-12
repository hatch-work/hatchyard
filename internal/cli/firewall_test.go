package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
)

// No test touches this machine's firewall: up and upgrade's step does
// nothing unless a test puts its own fake in (withFakeFirewall).
func init() {
	firewallDeps.goos = func() string { return "test" }
}

type fakeFirewall struct {
	dir        string
	allow      []string
	calls      []string
	err        error
	persistent bool
	checkErr   error
}

func (f *fakeFirewall) Ensure(context.Context, func(string)) error {
	f.calls = append(f.calls, "ensure")
	return f.err
}

func (f *fakeFirewall) ApplyNow(context.Context, func(string)) error {
	f.calls = append(f.calls, "apply")
	return f.err
}

func (f *fakeFirewall) Persistent() bool { return f.persistent }

func (f *fakeFirewall) Check(context.Context) error {
	f.calls = append(f.calls, "check")
	return f.checkErr
}

// withFakeFirewall makes the firewall step run, as root on Linux, on fw.
func withFakeFirewall(t *testing.T, fw *fakeFirewall, byAgent bool) {
	t.Helper()
	old := firewallDeps
	t.Cleanup(func() { firewallDeps = old })
	firewallDeps.goos = func() string { return "linux" }
	firewallDeps.euid = func() int { return 0 }
	firewallDeps.byAgent = func() bool { return byAgent }
	firewallDeps.newFirewall = func(dir string, allow []string) hostFirewall {
		fw.dir, fw.allow = dir, allow
		return fw
	}
}

func TestCloseControlPortsByHand(t *testing.T) {
	fw := &fakeFirewall{}
	withFakeFirewall(t, fw, false)
	var out bytes.Buffer
	cfg := &config.Install{FirewallAllow: []string{"192.0.2.7"}}
	if err := closeControlPorts(context.Background(), IO{Stdout: &out, Stderr: &out}, "/etc/hatchyard", cfg, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(fw.calls) != "[ensure]" || fw.dir != "/etc/hatchyard" || fmt.Sprint(fw.allow) != "[192.0.2.7]" {
		t.Fatalf("calls %v dir %q allow %v", fw.calls, fw.dir, fw.allow)
	}

	fw.err = errors.New("systemctl start hatchyard-firewall.service failed: exit status 1")
	err := closeControlPorts(context.Background(), IO{Stdout: &out, Stderr: &out}, "/etc/hatchyard", nil, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "could not close the Kubernetes ports to other machines: systemctl start") {
		t.Fatalf("err = %v", err)
	}
}

func TestCloseControlPortsByAgent(t *testing.T) {
	fw := &fakeFirewall{}
	withFakeFirewall(t, fw, true)
	var out bytes.Buffer
	if err := closeControlPorts(context.Background(), IO{Stdout: &out, Stderr: &out}, "/etc/hatchyard", nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(fw.calls) != "[apply]" {
		t.Fatalf("calls %v; the agent may not write /etc/systemd", fw.calls)
	}
	if !strings.Contains(out.String(), "run once on the server: sudo hatchyard upgrade") {
		t.Fatalf("out = %q", out.String())
	}
	// With the units in place there is nothing to add.
	out.Reset()
	fw.persistent = true
	if err := closeControlPorts(context.Background(), IO{Stdout: &out, Stderr: &out}, "/etc/hatchyard", nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("out = %q", out.String())
	}
}

func TestCloseControlPortsNeedsRoot(t *testing.T) {
	fw := &fakeFirewall{}
	withFakeFirewall(t, fw, false)
	firewallDeps.euid = func() int { return 1000 }
	err := closeControlPorts(context.Background(), IO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, "/etc/hatchyard", nil, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "needs root") || len(fw.calls) != 0 {
		t.Fatalf("err = %v, calls %v", err, fw.calls)
	}
}

func TestCloseControlPortsOffLinux(t *testing.T) {
	fw := &fakeFirewall{}
	withFakeFirewall(t, fw, false)
	firewallDeps.goos = func() string { return "darwin" }
	if err := closeControlPorts(context.Background(), IO{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, "/etc/hatchyard", nil, func(string) {}); err != nil || len(fw.calls) != 0 {
		t.Fatalf("err = %v, calls %v", err, fw.calls)
	}
}

func TestFirewallStatusLine(t *testing.T) {
	fw := &fakeFirewall{}
	withFakeFirewall(t, fw, false)
	k3s := &config.Install{Kubeconfig: cluster.K3sKubeconfig}
	if line, ok := firewallLine(context.Background(), "/etc/hatchyard", k3s); line != "" || !ok {
		t.Fatalf("in place: %q %v", line, ok)
	}
	fw.checkErr = fmt.Errorf("%w (IPv4: INPUT does not jump to HATCHYARD-INPUT)", cluster.ErrFirewallMissing)
	line, ok := firewallLine(context.Background(), "/etc/hatchyard", k3s)
	want := "Firewall: The firewall that keeps the Kubernetes ports (6443, 10250 and the others) closed to other machines is not in place (IPv4: INPUT does not jump to HATCHYARD-INPUT). Put it back with: sudo hatchyard upgrade"
	if ok || line != want {
		t.Fatalf("missing:\n%q\nwant\n%q", line, want)
	}
	fw.checkErr = fmt.Errorf("%w (IPv4: PREROUTING does not jump to HATCHYARD-METADATA)", cluster.ErrMetadataOpen)
	line, ok = firewallLine(context.Background(), "/etc/hatchyard", k3s)
	want = "Firewall: The rule that keeps apps from reaching the cloud metadata service (169.254.169.254), which holds the server's first-boot settings, is not in place (IPv4: PREROUTING does not jump to HATCHYARD-METADATA). Put it back with: sudo hatchyard upgrade"
	if ok || line != want {
		t.Fatalf("metadata open:\n%q\nwant\n%q", line, want)
	}
	fw.checkErr = errors.New("could not read the firewall rules with /usr/sbin/iptables-save: exit status 4")
	if line, ok := firewallLine(context.Background(), "/etc/hatchyard", k3s); ok || !strings.HasPrefix(line, "Firewall: could not check it (could not read") {
		t.Fatalf("unreadable: %q", line)
	}
	// Someone else's cluster is not this machine's to check.
	fw.calls = nil
	if line, _ := firewallLine(context.Background(), "/etc/hatchyard", &config.Install{Kubeconfig: "/home/me/.kube/config"}); line != "" || len(fw.calls) != 0 {
		t.Fatalf("own cluster: %q %v", line, fw.calls)
	}
}

// up closes the ports right after k3s is in place, before anything is
// installed in the cluster, and stops when it cannot.
func TestUpClosesControlPortsAfterK3s(t *testing.T) {
	f := installFakeUp(t)
	fw := &fakeFirewall{}
	withFakeFirewall(t, fw, false)
	dir := t.TempDir()
	code, _, errOut := run(t, upArgs(dir)...)
	if code != 0 || fmt.Sprint(fw.calls) != "[ensure]" || fw.dir != dir || len(fw.allow) != 0 || !f.called("ensureK3s") {
		t.Fatalf("exit %d firewall %v dir %q: %s", code, fw.calls, fw.dir, errOut)
	}

	f = installFakeUp(t)
	fw = &fakeFirewall{err: errors.New("could not find iptables")}
	withFakeFirewall(t, fw, false)
	code, _, errOut = run(t, upArgs(t.TempDir())...)
	if code != 1 || !f.called("ensureK3s") || f.called("connect") || !strings.Contains(errOut, "could not close the Kubernetes ports to other machines: could not find iptables") {
		t.Fatalf("exit %d calls %v: %s", code, f.calls, errOut)
	}

	// Someone else's cluster: not this machine's firewall.
	installFakeUp(t)
	fw = &fakeFirewall{}
	withFakeFirewall(t, fw, false)
	if code, _, errOut := run(t, upArgs(t.TempDir(), "--kubeconfig", "/srv/kube.yaml")...); code != 0 || len(fw.calls) != 0 {
		t.Fatalf("exit %d firewall %v: %s", code, fw.calls, errOut)
	}
}

// upgrade closes them too, so servers set up before get them, with the
// install's firewallAllow, before the gateway changes.
func TestUpgradeClosesControlPorts(t *testing.T) {
	installFakes(t)
	fw := &fakeFirewall{}
	withFakeFirewall(t, fw, false)
	dir := t.TempDir()
	writeInstallK3s(t, dir)
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	in.FirewallAllow = []string{"192.0.2.7"}
	if err := config.SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 0 || fmt.Sprint(fw.calls) != "[ensure]" || fmt.Sprint(fw.allow) != "[192.0.2.7]" {
		t.Fatalf("exit %d firewall %v allow %v: %s", code, fw.calls, fw.allow, errOut)
	}

	f := installFakes(t)
	fw = &fakeFirewall{err: errors.New("systemctl start hatchyard-firewall.service failed")}
	withFakeFirewall(t, fw, false)
	code, _, errOut = run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", dir)
	if code != 1 || f.ensureCalls != 0 || !strings.Contains(errOut, "The gateway was not changed") {
		t.Fatalf("exit %d ensure calls %d: %s", code, f.ensureCalls, errOut)
	}

	// With a kubeconfig of its own, the cluster is not on this machine.
	installFakes(t)
	fw = &fakeFirewall{}
	withFakeFirewall(t, fw, false)
	other := t.TempDir()
	writeInstall(t, other, nil)
	if code, _, errOut := run(t, "upgrade", "--gateway-image", "img:1", "--config-dir", other); code != 0 || len(fw.calls) != 0 {
		t.Fatalf("exit %d firewall %v: %s", code, fw.calls, errOut)
	}
}
