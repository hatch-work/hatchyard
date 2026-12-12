package netguard

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
)

// fakeTables is iptables' filter table in memory, for the commands Guard
// runs.
type fakeTables struct {
	chains map[string][]string // chain -> rules as -S prints them
	runs   []string
}

func newTables() *fakeTables {
	return &fakeTables{chains: map[string][]string{"INPUT": nil, "FORWARD": nil, DockerChain: {"-A DOCKER-USER -j RETURN"}}}
}

func (f *fakeTables) run(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.runs = append(f.runs, name+" "+strings.Join(args, " "))
	if len(args) >= 2 && args[0] == "-w" {
		args = args[2:]
	}
	switch name {
	case "iptables-restore":
		if !slices.Contains(args, "--noflush") {
			return nil, errors.New("would flush the whole table")
		}
		for _, l := range strings.Split(string(stdin), "\n") {
			switch {
			case strings.HasPrefix(l, ":"):
				ch, _, _ := strings.Cut(l[1:], " ")
				f.chains[ch] = nil
			case strings.HasPrefix(l, "-A "):
				ch := strings.Fields(l)[1]
				f.chains[ch] = append(f.chains[ch], l)
			}
		}
		return nil, nil
	case "iptables":
	default:
		return nil, errors.New("unknown program")
	}
	op, ch := args[0], args[1]
	rules, ok := f.chains[ch]
	if !ok {
		return []byte("iptables: No chain/target/match by that name."), errors.New("exit status 1")
	}
	switch op {
	case "-S":
		out := "-N " + ch + "\n" + strings.Join(rules, "\n")
		return []byte(out), nil
	case "-C", "-D":
		r := "-A " + ch + " " + strings.Join(args[2:], " ")
		i := slices.Index(rules, r)
		if i < 0 {
			return []byte("Bad rule"), errors.New("exit status 1")
		}
		if op == "-D" {
			f.chains[ch] = slices.Delete(rules, i, i+1)
		}
	case "-I":
		r := "-A " + ch + " " + strings.Join(args[3:], " ")
		f.chains[ch] = append([]string{r}, rules...)
	case "-F":
		f.chains[ch] = nil
	case "-X":
		delete(f.chains, ch)
	default:
		return nil, errors.New("unknown option " + op)
	}
	return nil, nil
}

var cfg = Config{
	Range:   netip.MustParsePrefix("10.213.0.0/16"),
	Subnets: []netip.Prefix{netip.MustParsePrefix("10.213.0.32/27"), netip.MustParsePrefix("10.213.0.0/27")},
}

func TestBlockedMatchesKubernetes(t *testing.T) {
	if !slices.Equal(BlockedV4, generate.BlockedV4) {
		t.Errorf("BlockedV4 %v differs from generate.BlockedV4 %v", BlockedV4, generate.BlockedV4)
	}
}

func TestRules(t *testing.T) {
	egress, input, err := Rules(cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"-A HY-EGRESS -m conntrack --ctstate RELATED,ESTABLISHED -j RETURN",
		"-A HY-EGRESS -s 10.213.0.0/27 -d 10.213.0.0/27 -j RETURN",
		"-A HY-EGRESS -s 10.213.0.32/27 -d 10.213.0.32/27 -j RETURN",
		"-A HY-EGRESS -p tcp -m conntrack --ctstate DNAT --ctorigdstport 80 -j RETURN",
		"-A HY-EGRESS -p tcp -m conntrack --ctstate DNAT --ctorigdstport 443 -j RETURN",
	}
	if !slices.Equal(egress[:len(want)], want) {
		t.Errorf("egress starts %q", egress[:len(want)])
	}
	if !slices.Contains(egress, "-A HY-EGRESS -d 169.254.0.0/16 -j DROP") || !slices.Contains(egress, "-A HY-EGRESS -d 10.0.0.0/8 -j DROP") {
		t.Error("the metadata address or private ranges are not dropped")
	}
	// Allowed traffic returns to Docker's rules; nothing is accepted here.
	for _, r := range append(slices.Clone(egress), input...) {
		if strings.Contains(r, "ACCEPT") {
			t.Errorf("%q accepts, skipping Docker's own isolation", r)
		}
	}
	if egress[len(egress)-1] != "-A HY-EGRESS -j RETURN" || input[len(input)-1] != "-A HY-INPUT -j DROP" {
		t.Errorf("last rules %q %q", egress[len(egress)-1], input[len(input)-1])
	}

	for _, bad := range []Config{
		{Range: netip.MustParsePrefix("203.0.113.0/24")},
		{Range: netip.MustParsePrefix("10.213.0.0/15")},
		{Range: netip.MustParsePrefix("10.213.1.0/16")},
		{Range: cfg.Range, Subnets: []netip.Prefix{netip.MustParsePrefix("10.214.0.0/27")}},
		{Range: cfg.Range, Subnets: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}},
		{},
	} {
		if _, _, err := Rules(bad); err == nil {
			t.Errorf("%+v made rules", bad)
		}
	}
}

func TestApplyCheckRemove(t *testing.T) {
	ft := newTables()
	g := Guard{Run: ft.run, GOOS: "linux"}
	ctx := context.Background()
	if err := g.Apply(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	egress, input, _ := Rules(cfg)
	if !slices.Equal(ft.chains[EgressChain], egress) || !slices.Equal(ft.chains[InputChain], input) {
		t.Fatalf("chains %v", ft.chains)
	}
	if ft.chains[DockerChain][0] != "-A DOCKER-USER -s 10.213.0.0/16 -j HY-EGRESS" || ft.chains["INPUT"][0] != "-A INPUT -s 10.213.0.0/16 -j HY-INPUT" {
		t.Fatalf("jumps %v %v", ft.chains[DockerChain], ft.chains["INPUT"])
	}
	if p, err := g.Check(ctx, cfg); err != nil || len(p) != 0 {
		t.Fatalf("check after apply: %v %v", p, err)
	}

	// Again: the chains are replaced, the jumps are not added twice.
	if err := g.Apply(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if len(ft.chains[DockerChain]) != 2 || len(ft.chains["INPUT"]) != 1 {
		t.Fatalf("jumps after a second apply %v %v", ft.chains[DockerChain], ft.chains["INPUT"])
	}

	// A new app network is a difference; so is Docker rebuilding its chain.
	more := cfg
	more.Subnets = append(slices.Clone(cfg.Subnets), netip.MustParsePrefix("10.213.0.64/27"))
	if p, _ := g.Check(ctx, more); len(p) != 1 {
		t.Errorf("check with a new network: %v", p)
	}
	ft.chains[DockerChain] = []string{"-A DOCKER-USER -j RETURN"}
	if p, _ := g.Check(ctx, cfg); len(p) != 1 || !strings.Contains(p[0], DockerChain) {
		t.Errorf("check after Docker restarted: %v", p)
	}
	if err := g.Apply(ctx, more); err != nil {
		t.Fatal(err)
	}
	if p, _ := g.Check(ctx, more); len(p) != 0 {
		t.Errorf("check after a new apply: %v", p)
	}

	if err := g.Remove(ctx, cfg.Range); err != nil {
		t.Fatal(err)
	}
	if _, ok := ft.chains[EgressChain]; ok {
		t.Error("HY-EGRESS is still there")
	}
	if _, ok := ft.chains[InputChain]; ok {
		t.Error("HY-INPUT is still there")
	}
	if !slices.Equal(ft.chains[DockerChain], []string{"-A DOCKER-USER -j RETURN"}) || len(ft.chains["INPUT"]) != 0 {
		t.Errorf("left behind %v %v", ft.chains[DockerChain], ft.chains["INPUT"])
	}
	// Twice is fine.
	if err := g.Remove(ctx, cfg.Range); err != nil {
		t.Fatal(err)
	}
	for _, r := range ft.runs {
		if strings.HasPrefix(r, "iptables ") && !strings.HasPrefix(r, "iptables -w 5 ") {
			t.Errorf("%q does not wait for the xtables lock", r)
		}
	}
}

func TestRefusals(t *testing.T) {
	ctx := context.Background()
	ft := newTables()
	if err := (Guard{Run: ft.run, GOOS: "darwin"}).Apply(ctx, cfg); !errors.Is(err, ErrNotLinux) {
		t.Errorf("darwin: %v", err)
	}
	if err := (Guard{Run: ft.run, GOOS: "windows"}).Remove(ctx, cfg.Range); !errors.Is(err, ErrNotLinux) {
		t.Errorf("windows: %v", err)
	}
	if len(ft.runs) != 0 {
		t.Errorf("ran %v off Linux", ft.runs)
	}
	delete(ft.chains, DockerChain)
	err := Guard{Run: ft.run, GOOS: "linux"}.Apply(ctx, cfg)
	if err == nil || !strings.Contains(err.Error(), "DOCKER-USER") || !strings.Contains(err.Error(), "nftables") || !strings.Contains(err.Error(), "systemctl restart docker") || !strings.Contains(err.Error(), "restart runner") {
		t.Errorf("no DOCKER-USER: %v", err)
	}
	if _, ok := ft.chains[EgressChain]; ok {
		t.Error("rules were written without Docker's chain")
	}
	if err := (Guard{GOOS: "linux"}).Apply(ctx, cfg); err == nil {
		t.Error("applied without a runner")
	}
}
