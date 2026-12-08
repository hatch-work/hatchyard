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
	"Here that traffic is let in (net.ipv4.conf.*.route_localnet is 1), and no firewall rule was found that surely drops it (kube-proxy's \"block incoming localnet connections\" rule is missing, narrowed, or comes after a rule that accepts everything), so another machine on the same network could reach those ports. " +
	"Nothing was installed. Add the rule with: sudo iptables -I INPUT ! -s 127.0.0.0/8 -d 127.0.0.0/8 -j DROP, or turn route_localnet off, then run again")

// loopbackProbe reads what the check needs. Tests replace each part.
type loopbackProbe struct {
	glob     func(pattern string) ([]string, error)
	readFile func(path string) ([]byte, error)
	// rules is the filter table as iptables-save writes it, once for each
	// iptables variant found (k3s may use the legacy or the nft one).
	rules func(ctx context.Context) ([]string, error)
}

func defaultLoopbackProbe() loopbackProbe {
	return loopbackProbe{glob: filepath.Glob, readFile: os.ReadFile, rules: iptablesRules}
}

// iptablesSavers are the programs that print the filter table. Fixed
// names, never built from input.
var iptablesSavers = []string{"iptables-save", "iptables-legacy-save", "iptables-nft-save", "/var/lib/rancher/k3s/data/current/bin/aux/iptables-save"}

func iptablesRules(ctx context.Context) ([]string, error) {
	var out []string
	for _, name := range iptablesSavers {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		b, err := exec.CommandContext(ctx, path, "-t", "filter").Output()
		if err != nil {
			continue
		}
		out = append(out, string(b))
	}
	if len(out) == 0 {
		return nil, errors.New("could not read the firewall rules: no iptables-save program was found or none could run (run hatchyard as root)")
	}
	return out, nil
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
	tables, err := p.rules(ctx)
	if err != nil {
		return err
	}
	// Every variant's rules see every packet, so one sure DROP is enough.
	for _, t := range tables {
		if guarded(t) {
			return nil
		}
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

// guarded reports whether one iptables variant's filter table drops
// traffic to 127.0.0.0/8 from outside it before anything accepts it. Each
// variant is read on its own: a jump in one never pairs with a DROP in
// another. Only what is certain counts, so anything unusual reads as no
// guard:
//   - the DROP has no -i, -p or port match narrowing it;
//   - it is in INPUT, or in a chain INPUT jumps to with no condition;
//   - no rule accepting everything (or, in the chain jumped to, returning
//     everything) comes before it.
func guarded(rules string) bool {
	chains := map[string][][]string{}
	for _, line := range strings.Split(rules, "\n") {
		f := ruleWords(line)
		if len(f) < 2 || f[0] != "-A" {
			continue
		}
		chains[f[1]] = append(chains[f[1]], f[2:])
	}
	for _, r := range chains["INPUT"] {
		target, cond := after(r, "-j"), conditions(r)
		switch {
		case loopbackDrop(r):
			return true
		case target == "ACCEPT" && len(cond) == 0:
			return false
		case len(cond) == 0 && chainDrops(chains[target]):
			return true
		}
	}
	return false
}

// chainDrops reports whether a chain jumped to from INPUT drops the
// traffic before it lets everything go.
func chainDrops(rules [][]string) bool {
	for _, r := range rules {
		target := after(r, "-j")
		switch {
		case loopbackDrop(r):
			return true
		case (target == "ACCEPT" || target == "RETURN") && len(conditions(r)) == 0:
			return false
		}
	}
	return false
}

// loopbackDrop reports whether r is "! -s 127.0.0.0/8 -d 127.0.0.0/8 -j
// DROP" with nothing narrowing it to some interfaces, protocols or ports.
func loopbackDrop(r []string) bool {
	if after(r, "-j") != "DROP" || after(r, "-d") != "127.0.0.0/8" || !negated(r, "-s", "127.0.0.0/8") {
		return false
	}
	for _, w := range r {
		switch w {
		case "-i", "--in-interface", "-p", "--protocol", "--dport", "--dports", "--destination-port", "--destination-ports":
			return false
		}
	}
	return true
}

// conditions is r without its target and comments: what a packet must
// match for r to apply.
func conditions(r []string) []string {
	var out []string
	for i := 0; i < len(r); i++ {
		switch {
		case r[i] == "-j" || r[i] == "--comment":
			i++
		case r[i] == "-m" && i+1 < len(r) && r[i+1] == "comment":
			i++
		default:
			out = append(out, r[i])
		}
	}
	return out
}

// ruleWords splits an iptables-save line into words, keeping a quoted
// comment as one word.
func ruleWords(line string) []string {
	var out []string
	var cur strings.Builder
	quoted, inWord := false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '\\' && quoted && i+1 < len(line):
			i++
			cur.WriteByte(line[i])
		case c == '"':
			quoted, inWord = !quoted, true
		case (c == ' ' || c == '\t' || c == '\r') && !quoted:
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out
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
