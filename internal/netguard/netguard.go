// Package netguard keeps the Docker edition's egress rules for app
// networks (section 4.5 of docs/specs/2026-12-12-docker-edition.md). For
// traffic from Hatchyard's app range (the /16 internal/subnets picked):
//
//   - replies, and traffic that stays on one app network, pass;
//   - the host's published ports 80 and 443 (Caddy, for an app that calls
//     another app or the console by its public name) pass;
//   - every other private, link-local (the cloud metadata address),
//     loopback, CGNAT and reserved range is dropped;
//   - the internet passes.
//
// Traffic to the host's own addresses is not forwarded but delivered, so a
// second chain on INPUT drops what an app sends to the host itself (its SSH
// port, its databases), but for replies and 80/443.
//
// The rules live in two chains of Hatchyard's own, HY-EGRESS (jumped to
// from Docker's DOCKER-USER chain) and HY-INPUT (from INPUT), so applying
// them again replaces them in one step (iptables-restore --noflush) and
// removing them touches nothing else. An allowed packet RETURNs, so
// Docker's own rules (which keep app networks apart) still run after ours.
//
// Nothing here runs a command by itself: the caller injects the Runner,
// the real one being the iptables programs of a one-shot container on the
// host's network (`hatchyard netguard`), and tests a fake.
package netguard

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"slices"
	"strings"
)

// Chains.
const (
	EgressChain = "HY-EGRESS"
	InputChain  = "HY-INPUT"
	// DockerChain is Docker's chain for rules of the user's own, run
	// before Docker's rules for every forwarded packet.
	DockerChain = "DOCKER-USER"
)

// BlockedV4 are the ranges an app may never reach: the same list as the
// Kubernetes edition's generate.BlockedV4 (a test keeps them equal).
var BlockedV4 = []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "240.0.0.0/4"}

// HostPorts are the host's published ports an app may reach: Caddy's.
var HostPorts = []int{80, 443}

// Config is what the rules are made from.
type Config struct {
	// Range is Hatchyard's app range: every app network is inside it.
	Range netip.Prefix
	// Subnets are the app networks (and shared instances' home networks):
	// traffic inside each one passes.
	Subnets []netip.Prefix
}

func (c Config) check() error {
	if !c.Range.IsValid() || !c.Range.Addr().Is4() || c.Range.Masked() != c.Range || !c.Range.Addr().IsPrivate() {
		return fmt.Errorf("the app range %s is not a private IPv4 range", c.Range)
	}
	for _, s := range c.Subnets {
		if !s.IsValid() || s.Masked() != s || !s.Addr().Is4() || s.Bits() < c.Range.Bits() || !c.Range.Contains(s.Addr()) {
			return fmt.Errorf("the app network %s is not inside the app range %s", s, c.Range)
		}
	}
	return nil
}

// Rules are the rules of both chains, as `iptables -S <chain>` prints
// them, in order.
func Rules(c Config) (egress, input []string, err error) {
	if err := c.check(); err != nil {
		return nil, nil, err
	}
	subnets := slices.Clone(c.Subnets)
	slices.SortFunc(subnets, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })
	subnets = slices.Compact(subnets)

	e := "-A " + EgressChain + " "
	egress = append(egress, e+"-m conntrack --ctstate RELATED,ESTABLISHED -j RETURN")
	for _, s := range subnets {
		egress = append(egress, e+"-s "+s.String()+" -d "+s.String()+" -j RETURN")
	}
	for _, p := range HostPorts {
		// A packet to the host's published port arrives here after Docker
		// changed its destination to Caddy's container: match the port it
		// was sent to.
		egress = append(egress, fmt.Sprintf("%s-p tcp -m conntrack --ctstate DNAT --ctorigdstport %d -j RETURN", e, p))
	}
	for _, b := range BlockedV4 {
		egress = append(egress, e+"-d "+b+" -j DROP")
	}
	egress = append(egress, e+"-j RETURN")

	i := "-A " + InputChain + " "
	input = append(input, i+"-m conntrack --ctstate RELATED,ESTABLISHED -j RETURN")
	for _, p := range HostPorts {
		input = append(input, fmt.Sprintf("%s-p tcp -m tcp --dport %d -j RETURN", i, p))
	}
	input = append(input, i+"-j DROP")
	return egress, input, nil
}

// jumps are the rules that send the app range to the two chains.
func jumps(r netip.Prefix) [][]string {
	return [][]string{
		{DockerChain, "-s", r.String(), "-j", EgressChain},
		{"INPUT", "-s", r.String(), "-j", InputChain},
	}
}

// Runner runs one program with stdin (which may be nil) and returns its
// combined output. An exit code other than 0 is an error.
type Runner func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)

// Guard applies, checks and removes the rules.
type Guard struct {
	Run Runner
	// GOOS is the system it runs on; empty is runtime.GOOS.
	GOOS string
}

// ErrNotLinux is returned on any system but Linux.
var ErrNotLinux = errors.New("the egress rules for apps need Linux's firewall (iptables); Docker Desktop on macOS and Windows runs apps in its own virtual machine, which these rules do not reach, so use local mode there")

func (g Guard) linux() error {
	os := g.GOOS
	if os == "" {
		os = runtime.GOOS
	}
	if os != "linux" {
		return ErrNotLinux
	}
	if g.Run == nil {
		return errors.New("netguard: no command runner")
	}
	return nil
}

func (g Guard) ipt(ctx context.Context, args ...string) ([]byte, error) {
	return g.Run(ctx, nil, "iptables", append([]string{"-w", "5"}, args...)...)
}

// dockerChain checks Docker keeps its DOCKER-USER chain, which it does
// with its iptables firewall backend only.
func (g Guard) dockerChain(ctx context.Context) error {
	if out, err := g.ipt(ctx, "-S", DockerChain); err != nil {
		return fmt.Errorf("Docker's %s chain is not there (%s): Hatchyard's egress rules need Docker's own iptables firewall, and no app runs without them. Docker's nftables backend (\"firewall-backend\": \"nftables\"), \"iptables\": false in /etc/docker/daemon.json, or another firewall manager are not supported yet. Remove those settings, restart Docker (sudo systemctl restart docker), check that sudo iptables -S %s lists the chain, then restart the runner: docker compose -p hatchyard restart runner", DockerChain, strings.TrimSpace(firstLine(out, err)), DockerChain)
	}
	return nil
}

func firstLine(out []byte, err error) string {
	s := strings.TrimSpace(string(out))
	if s == "" && err != nil {
		s = err.Error()
	}
	l, _, _ := strings.Cut(s, "\n")
	return l
}

// Apply makes the rules match c: both chains are replaced in one step,
// then the jumps are added where they are missing. Running it again
// changes nothing.
func (g Guard) Apply(ctx context.Context, c Config) error {
	if err := g.linux(); err != nil {
		return err
	}
	egress, input, err := Rules(c)
	if err != nil {
		return err
	}
	if err := g.dockerChain(ctx); err != nil {
		return err
	}
	var b bytes.Buffer
	b.WriteString("*filter\n")
	// With --noflush, naming a chain makes it, or empties it when it is
	// there; the rules after it fill it, all in one commit.
	b.WriteString(":" + EgressChain + " - [0:0]\n")
	b.WriteString(":" + InputChain + " - [0:0]\n")
	for _, r := range append(egress, input...) {
		b.WriteString(r + "\n")
	}
	b.WriteString("COMMIT\n")
	if out, err := g.Run(ctx, b.Bytes(), "iptables-restore", "-w", "5", "--noflush"); err != nil {
		return fmt.Errorf("could not write the egress rules: %s", firstLine(out, err))
	}
	for _, j := range jumps(c.Range) {
		if _, err := g.ipt(ctx, append([]string{"-C"}, j...)...); err == nil {
			continue
		}
		if out, err := g.ipt(ctx, append([]string{"-I", j[0], "1"}, j[1:]...)...); err != nil {
			return fmt.Errorf("could not send the app range to %s: %s", j[len(j)-1], firstLine(out, err))
		}
	}
	return nil
}

// Check reports whether the rules match c now, and what differs. Docker
// rebuilds its chains when it restarts, so the runner checks every few
// minutes and applies again on a difference.
func (g Guard) Check(ctx context.Context, c Config) (problems []string, err error) {
	if err := g.linux(); err != nil {
		return nil, err
	}
	egress, input, err := Rules(c)
	if err != nil {
		return nil, err
	}
	if err := g.dockerChain(ctx); err != nil {
		return nil, err
	}
	for _, ch := range []struct {
		name string
		want []string
	}{{EgressChain, egress}, {InputChain, input}} {
		out, err := g.ipt(ctx, "-S", ch.name)
		if err != nil {
			problems = append(problems, "the chain "+ch.name+" is missing")
			continue
		}
		var have []string
		for _, l := range strings.Split(string(out), "\n") {
			if l = strings.TrimSpace(l); strings.HasPrefix(l, "-A ") {
				have = append(have, l)
			}
		}
		if !slices.Equal(have, ch.want) {
			problems = append(problems, fmt.Sprintf("the chain %s has %d rules that differ from the %d it should have", ch.name, len(have), len(ch.want)))
		}
	}
	for _, j := range jumps(c.Range) {
		if _, err := g.ipt(ctx, append([]string{"-C"}, j...)...); err != nil {
			problems = append(problems, "the app range is not sent from "+j[0]+" to "+j[len(j)-1])
		}
	}
	return problems, nil
}

// Remove takes the rules away: the jumps of the app range r, then both
// chains. Rules that are not there are fine.
func (g Guard) Remove(ctx context.Context, r netip.Prefix) error {
	if err := g.linux(); err != nil {
		return err
	}
	if err := (Config{Range: r}).check(); err != nil {
		return err
	}
	for _, j := range jumps(r) {
		// A jump added twice by hand is removed twice.
		for n := 0; n < 10; n++ {
			if _, err := g.ipt(ctx, append([]string{"-C"}, j...)...); err != nil {
				break
			}
			if out, err := g.ipt(ctx, append([]string{"-D"}, j...)...); err != nil {
				return fmt.Errorf("could not remove the jump to %s: %s", j[len(j)-1], firstLine(out, err))
			}
		}
	}
	for _, ch := range []string{EgressChain, InputChain} {
		if _, err := g.ipt(ctx, "-S", ch); err != nil {
			continue
		}
		if out, err := g.ipt(ctx, "-F", ch); err != nil {
			return fmt.Errorf("could not empty %s: %s", ch, firstLine(out, err))
		}
		if out, err := g.ipt(ctx, "-X", ch); err != nil {
			return fmt.Errorf("could not remove %s: %s", ch, firstLine(out, err))
		}
	}
	return nil
}
