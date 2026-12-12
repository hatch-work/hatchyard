package cli

// The host firewall (cluster/firewall.go, docs/install.md "Firewall"): up
// and upgrade close k3s's ports (6443, 10250 and the others) to other
// machines and the cloud metadata service to the apps, and status says
// when either is no longer so.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
)

// hostFirewall is what the firewall does to this machine. Tests replace
// it (firewall_test.go turns it off for every test).
type hostFirewall interface {
	Ensure(ctx context.Context, log func(string)) error
	ApplyNow(ctx context.Context, log func(string)) error
	Persistent() bool
	Check(ctx context.Context) error
}

var firewallDeps = struct {
	newFirewall func(dir string, allow []string) hostFirewall
	goos        func() string
	euid        func() int
	// byAgent reports whether the installer agent runs this upgrade; its
	// service may not write /etc/systemd.
	byAgent func() bool
}{
	newFirewall: func(dir string, allow []string) hostFirewall { return cluster.NewHostFirewall(dir, allow) },
	goos:        func() string { return upDeps.goos() },
	euid:        func() int { return upDeps.euid() },
	byAgent:     upgradeStartedByAgent,
}

// closeControlPorts is up's and upgrade's one step for the firewall, on a
// server where Hatchyard runs k3s. Run by hand, it writes the rules and the
// systemd units that keep them, and loads them. Run by the installer
// agent, it loads them now and says how to keep them after a restart when
// the units are not there yet.
func closeControlPorts(ctx context.Context, io IO, dir string, cfg *config.Install, log func(string)) error {
	if firewallDeps.goos() != "linux" {
		return nil
	}
	var allow []string
	if cfg != nil {
		allow = cfg.FirewallAllow
	}
	fw := firewallDeps.newFirewall(dir, allow)
	log("Closing the Kubernetes ports (6443, 10250 and the others) to other machines…")
	if firewallDeps.euid() != 0 {
		return errors.New("closing the Kubernetes ports to other machines needs root (try: sudo hatchyard …)")
	}
	if firewallDeps.byAgent() {
		if err := fw.ApplyNow(ctx, log); err != nil {
			return fmt.Errorf("could not close the Kubernetes ports to other machines: %s", sentence(err))
		}
		if !fw.Persistent() {
			fmt.Fprintln(io.Stdout, "The Kubernetes ports are closed now, but not yet after a restart of the server. To keep them closed, run once on the server: sudo hatchyard upgrade")
		}
		return nil
	}
	if err := fw.Ensure(ctx, log); err != nil {
		return fmt.Errorf("could not close the Kubernetes ports to other machines: %s", sentence(err))
	}
	return nil
}

// firewallLine is hatchyard status's line about the firewall, "" when
// there is nothing to say, and whether all is well. It looks only on a
// Linux server running Hatchyard's k3s, as root (reading the rules needs
// it).
func firewallLine(ctx context.Context, dir string, cfg *config.Install) (string, bool) {
	if cfg.Kubeconfig != cluster.K3sKubeconfig || firewallDeps.goos() != "linux" || firewallDeps.euid() != 0 {
		return "", true
	}
	err := firewallDeps.newFirewall(dir, cfg.FirewallAllow).Check(ctx)
	switch {
	case err == nil:
		return "", true
	case errors.Is(err, cluster.ErrFirewallMissing), errors.Is(err, cluster.ErrMetadataOpen):
		return "Firewall: " + upperFirst(sentence(err)) + " Put it back with: sudo hatchyard upgrade", false
	}
	return "Firewall: could not check it (" + strings.TrimSuffix(sentence(err), ".") + ").", false
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
