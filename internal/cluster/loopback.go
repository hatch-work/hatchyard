package cluster

// The guard IP mode's 127.0.0.1 promise rests on. Linux drops a packet for
// 127.0.0.0/8 that arrives from another machine, unless route_localnet is
// on for the interface. kube-proxy turns route_localnet on (for NodePorts on
// localhost) and adds its own rule in its place, "block incoming localnet
// connections": a DROP of traffic to 127.0.0.0/8 from outside it. kubelet's
// own 127.0.0.1 ports rely on the same rule. With route_localnet on and the
// rule missing, another machine on the server's network could reach the
// ports IP mode opens on 127.0.0.1, so up refuses.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// loopbackWait is how long up waits for kube-proxy to write its rules.
const loopbackWait = 90 * time.Second

// ErrNoLoopbackGuard is the plain reason up gives when the guard is missing.
var ErrNoLoopbackGuard = errors.New("Hatchyard keeps its ports on 127.0.0.1, which is only safe while this server drops traffic for 127.0.0.0/8 that comes from other machines. " +
	"Here that traffic is let in (net.ipv4.conf.*.route_localnet is 1) and no firewall rule drops it (kube-proxy's \"block incoming localnet connections\" rule is missing), so another machine on the same network could reach those ports. " +
	"Nothing was installed. Add the rule with: sudo iptables -I INPUT ! -s 127.0.0.0/8 -d 127.0.0.0/8 -j DROP, or turn route_localnet off, then run again")

// loopbackProbe reads what the check needs. Tests replace each part.
type loopbackProbe struct {
	glob     func(pattern string) ([]string, error)
	readFile func(path string) ([]byte, error)
	// rules is the filter table as iptables-save writes it, from every
	// iptables variant found (k3s may use the legacy or the nft one).
	rules func(ctx context.Context) (string, error)
}

func defaultLoopbackProbe() loopbackProbe {
	return loopbackProbe{glob: filepath.Glob, readFile: os.ReadFile, rules: iptablesRules}
}

// iptablesSavers are the programs that print the filter table. Fixed
// names, never built from input.
var iptablesSavers = []string{"iptables-save", "iptables-legacy-save", "iptables-nft-save", "/var/lib/rancher/k3s/data/current/bin/aux/iptables-save"}

func iptablesRules(ctx context.Context) (string, error) {
	var out strings.Builder
	found := false
	for _, name := range iptablesSavers {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		b, err := exec.CommandContext(ctx, path, "-t", "filter").Output()
		if err != nil {
			continue
		}
		found = true
		out.Write(b)
		out.WriteByte('\n')
	}
	if !found {
		return "", errors.New("could not read the firewall rules: no iptables-save program was found or none could run (run hatchyard as root)")
	}
	return out.String(), nil
}

// CheckLoopbackGuard checks that traffic for 127.0.0.0/8 from other
// machines cannot reach this server's 127.0.0.1 ports, waiting a while for
// kube-proxy to write its rules. It returns ErrNoLoopbackGuard, or why it
// could not tell.
func CheckLoopbackGuard(ctx context.Context) error {
	return defaultLoopbackProbe().wait(ctx, loopbackWait, 3*time.Second)
}

func (p loopbackProbe) wait(ctx context.Context, timeout, every time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		err := p.check(ctx)
		if err == nil || !errors.Is(err, ErrNoLoopbackGuard) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(every):
		}
	}
}

// check is one look.
func (p loopbackProbe) check(ctx context.Context) error {
	on, err := p.routeLocalnet()
	if err != nil {
		return err
	}
	if !on {
		// The kernel drops such traffic itself.
		return nil
	}
	rules, err := p.rules(ctx)
	if err != nil {
		return err
	}
	if hasLoopbackDrop(rules) {
		return nil
	}
	return ErrNoLoopbackGuard
}

// routeLocalnet reports whether route_localnet is on for any interface
// (the kernel reads "all" or the interface's own setting).
func (p loopbackProbe) routeLocalnet() (bool, error) {
	files, err := p.glob("/proc/sys/net/ipv4/conf/*/route_localnet")
	if err != nil || len(files) == 0 {
		return false, errors.New("could not read net.ipv4.conf.*.route_localnet from /proc; IP mode needs a Linux server")
	}
	for _, f := range files {
		b, err := p.readFile(f)
		if err != nil {
			return false, errors.New("could not read " + f + "; run hatchyard as root")
		}
		if strings.TrimSpace(string(b)) != "0" {
			return true, nil
		}
	}
	return false, nil
}

// hasLoopbackDrop reports whether the filter table drops traffic to
// 127.0.0.0/8 from outside it, in INPUT or in a chain INPUT jumps to.
func hasLoopbackDrop(rules string) bool {
	jumps := map[string]bool{"INPUT": true}
	var dropIn []string
	for _, line := range strings.Split(rules, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "-A" {
			continue
		}
		chain := f[1]
		if j := after(f, "-j"); j != "" && chain == "INPUT" {
			jumps[j] = true
		}
		if after(f, "-j") == "DROP" && after(f, "-d") == "127.0.0.0/8" && negated(f, "-s", "127.0.0.0/8") {
			dropIn = append(dropIn, chain)
		}
	}
	for _, c := range dropIn {
		if jumps[c] {
			return true
		}
	}
	return false
}

// after is the word after flag in f, or "".
func after(f []string, flag string) string {
	for i := 0; i+1 < len(f); i++ {
		if f[i] == flag {
			return f[i+1]
		}
	}
	return ""
}

// negated reports whether f holds "! flag value".
func negated(f []string, flag, value string) bool {
	for i := 0; i+2 < len(f); i++ {
		if f[i] == "!" && f[i+1] == flag && f[i+2] == value {
			return true
		}
	}
	return false
}
