package cluster

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"strconv"
	"strings"
	"testing"
)

// fakeHost is a machine for HostFirewall: files in a map, programs that
// exist, and a fake iptables whose filter table is the rules last loaded.
type fakeHost struct {
	files    map[string]string
	programs map[string]bool
	ipv6     bool
	// table is each family's filter table, as iptables-save prints it.
	table map[string]string
	// input is the INPUT chain before Hatchyard's jump is added.
	input map[string][]string
	calls []string
	// fail makes a call fail when it starts with this text.
	fail string
	// systemd is false when systemctl start does not load the rules.
	noLoad bool
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		files: map[string]string{},
		programs: map[string]bool{
			"/usr/sbin/iptables": true, "/usr/sbin/iptables-restore": true, "/usr/sbin/iptables-save": true,
			"/usr/sbin/ip6tables": true, "/usr/sbin/ip6tables-restore": true, "/usr/sbin/ip6tables-save": true,
		},
		table: map[string]string{},
		input: map[string][]string{
			// What a running k3s has: kube-router's and kube-proxy's jumps.
			"iptables": {
				`-A INPUT -m comment --comment "kube-router netpol - 4IA2OSFRMVNDXBVV" -j KUBE-ROUTER-INPUT`,
				`-A INPUT -m conntrack --ctstate NEW -m comment --comment "kubernetes load balancer firewall" -j KUBE-PROXY-FIREWALL`,
				`-A INPUT -m comment --comment "kubernetes health check service ports" -j KUBE-NODEPORTS`,
				`-A INPUT -j KUBE-FIREWALL`,
			},
			"ip6tables": {`-A INPUT -j KUBE-FIREWALL`},
		},
	}
}

func (h *fakeHost) firewall(dir string, allow []string) *HostFirewall {
	return &HostFirewall{
		ConfigDir: dir,
		Allow:     allow,
		unitDir:   "/etc/systemd/system",
		readFile: func(p string) ([]byte, error) {
			b, ok := h.files[p]
			if !ok {
				return nil, fs.ErrNotExist
			}
			return []byte(b), nil
		},
		writeFile: func(p string, b []byte) error { h.files[p] = string(b); return nil },
		glob: func(pattern string) ([]string, error) {
			var out []string
			prefix := strings.TrimSuffix(pattern, "*.yaml")
			for p := range h.files {
				if strings.HasPrefix(p, prefix) && strings.HasSuffix(p, ".yaml") && !strings.Contains(strings.TrimPrefix(p, prefix), "/") {
					out = append(out, p)
				}
			}
			return out, nil
		},
		lookPath: func(name string) (string, error) {
			if h.programs["/usr/sbin/"+name] {
				return "/usr/sbin/" + name, nil
			}
			return "", errors.New("not found")
		},
		exists: func(p string) bool {
			if p == "/proc/net/if_inet6" {
				return h.ipv6
			}
			if h.programs[p] {
				return true
			}
			_, ok := h.files[p]
			return ok
		},
		run: h.run,
	}
}

func (h *fakeHost) run(_ context.Context, name string, args ...string) ([]byte, error) {
	call := strings.TrimSpace(name + " " + strings.Join(args, " "))
	h.calls = append(h.calls, call)
	if h.fail != "" && strings.HasPrefix(call, h.fail) {
		return nil, errors.New("exit status 1")
	}
	fam := func(prog string) string {
		base := prog[strings.LastIndex(prog, "/")+1:]
		return strings.TrimSuffix(strings.TrimSuffix(base, "-restore"), "-save")
	}
	switch {
	case name == "systemctl":
		if len(args) == 2 && args[0] == "start" && args[1] == FirewallUnit {
			if h.noLoad {
				return nil, nil
			}
			// What the unit's ExecStart lines do.
			for _, fm := range []string{"iptables", "ip6tables"} {
				path := "/etc/hatchyard/firewall-v4.rules"
				if fm == "ip6tables" {
					if !h.ipv6 {
						continue
					}
					path = "/etc/hatchyard/firewall-v6.rules"
				}
				h.load(fm, h.files[path])
				h.jump(fm)
			}
		}
		if len(args) >= 1 && args[0] == "enable" {
			for _, u := range args[1:] {
				target := "multi-user.target.wants/"
				if strings.HasSuffix(u, ".timer") {
					target = "timers.target.wants/"
				}
				h.files["/etc/systemd/system/"+target+u] = "link"
			}
		}
		return nil, nil
	case strings.HasSuffix(name, "-restore"):
		h.load(fam(name), h.files[args[len(args)-1]])
		return nil, nil
	case strings.HasSuffix(name, "-save"):
		return []byte(h.save(fam(name))), nil
	case strings.Contains(call, " -C INPUT "):
		if h.hasJump(fam(name)) {
			return nil, nil
		}
		return nil, errors.New("exit status 1")
	case strings.Contains(call, " -I INPUT 1 "):
		h.input[fam(name)] = append([]string{"-A INPUT -j " + FirewallChain}, h.input[fam(name)]...)
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected call %q", call)
}

// load keeps the chain's rules from an iptables-restore input.
func (h *fakeHost) load(fam, rules string) {
	var chain []string
	for _, line := range strings.Split(rules, "\n") {
		if strings.HasPrefix(line, "-A "+FirewallChain+" ") {
			chain = append(chain, line)
		}
	}
	h.table[fam] = strings.Join(chain, "\n")
}

func (h *fakeHost) hasJump(fam string) bool {
	for _, r := range h.input[fam] {
		if r == "-A INPUT -j "+FirewallChain {
			return true
		}
	}
	return false
}

func (h *fakeHost) jump(fam string) {
	if !h.hasJump(fam) {
		h.input[fam] = append([]string{"-A INPUT -j " + FirewallChain}, h.input[fam]...)
	}
}

func (h *fakeHost) save(fam string) string {
	var b strings.Builder
	b.WriteString("# Generated by iptables-save v1.8.10 (nf_tables)\n*filter\n:INPUT ACCEPT [0:0]\n:FORWARD ACCEPT [0:0]\n:OUTPUT ACCEPT [0:0]\n")
	if _, ok := h.table[fam]; ok {
		b.WriteString(":" + FirewallChain + " - [0:0]\n")
	}
	b.WriteString(":KUBE-FIREWALL - [0:0]\n")
	for _, r := range h.input[fam] {
		b.WriteString(r + "\n")
	}
	if t := h.table[fam]; t != "" {
		b.WriteString(t + "\n")
	}
	b.WriteString(`-A KUBE-FIREWALL ! -s 127.0.0.0/8 -d 127.0.0.0/8 -m comment --comment "block incoming localnet connections" -m conntrack ! --ctstate RELATED,ESTABLISHED,DNAT -j DROP` + "\n")
	b.WriteString("COMMIT\n")
	return b.String()
}

func TestK3sNetworkDefaults(t *testing.T) {
	h := newFakeHost()
	n, err := readK3sNetwork(h.firewall("/etc/hatchyard", nil).readFile, h.firewall("/etc/hatchyard", nil).glob, "/etc/systemd/system")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(n.pods) != "[10.42.0.0/16]" || fmt.Sprint(n.services) != "[10.43.0.0/16]" || n.apiPort != 0 {
		t.Fatalf("got %+v, want the k3s defaults", n)
	}
}

func TestK3sNetworkFromSettings(t *testing.T) {
	h := newFakeHost()
	h.files["/etc/rancher/k3s/config.yaml"] = "cluster-cidr: 10.60.0.0/16,2001:db8:42::/56\nservice-cidr:\n  - 10.61.0.0/16\nwrite-kubeconfig-mode: \"0644\"\n"
	h.files["/etc/rancher/k3s/config.yaml.d/10-more.yaml"] = "service-cidr+: [\"2001:db8:43::/112\"]\nhttps-listen-port: 7443\n"
	f := h.firewall("/etc/hatchyard", nil)
	n, err := readK3sNetwork(f.readFile, f.glob, "/etc/systemd/system")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(n.pods); got != "[10.60.0.0/16 2001:db8:42::/56]" {
		t.Errorf("pods = %s", got)
	}
	if got := fmt.Sprint(n.services); got != "[10.61.0.0/16 2001:db8:43::/112]" {
		t.Errorf("services = %s", got)
	}
	if n.apiPort != 7443 {
		t.Errorf("apiPort = %d, want 7443", n.apiPort)
	}

	// Flags in k3s.service win over the config files, as in k3s.
	h.files["/etc/systemd/system/k3s.service"] = "[Service]\nExecStart=/usr/local/bin/k3s \\\n    server \\\n\t'--cluster-cidr=10.70.0.0/16' \\\n\t'--service-cidr' '10.71.0.0/16' \\\n\nRestart=always\n"
	n, err = readK3sNetwork(f.readFile, f.glob, "/etc/systemd/system")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(n.pods) != "[10.70.0.0/16]" || fmt.Sprint(n.services) != "[10.71.0.0/16]" {
		t.Fatalf("got %+v, want the unit's flags", n)
	}
}

func TestK3sNetworkRefusesBadRanges(t *testing.T) {
	for _, c := range []struct{ config, want string }{
		{"cluster-cidr: not-a-range\n", "is not an address range"},
		{"cluster-cidr: 0.0.0.0/0\n", "wider than Hatchyard lets through"},
		{"service-cidr: \"2001:db8::/16\"\n", "wider than Hatchyard lets through"},
		{"https-listen-port: lots\n", "is not a port"},
		{"cluster-cidr: [1, 2]\n", "not a list of text"},
	} {
		h := newFakeHost()
		h.files["/etc/rancher/k3s/config.yaml"] = c.config
		f := h.firewall("/etc/hatchyard", nil)
		_, err := readK3sNetwork(f.readFile, f.glob, "/etc/systemd/system")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want %q", c.config, err, c.want)
		}
	}
}

func TestParseFirewallAllow(t *testing.T) {
	for in, want := range map[string]string{"192.0.2.7": "192.0.2.7/32", " 198.51.100.0/24 ": "198.51.100.0/24", "198.51.100.9/24": "198.51.100.0/24", "2001:db8::5": "2001:db8::5/128"} {
		p, err := ParseFirewallAllow(in)
		if err != nil || p.String() != want {
			t.Errorf("%q = %v, %v; want %s", in, p, err, want)
		}
	}
	for _, bad := range []string{"", "example.com", "0.0.0.0/0", "10.0.0.0/7", "203.0.0.0/15", "2001:db8::/32", "::/0", "192.0.2.7; rm -rf /"} {
		if _, err := ParseFirewallAllow(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestFirewallRules(t *testing.T) {
	h := newFakeHost()
	f := h.firewall("/etc/hatchyard", []string{"192.0.2.7"})
	p, err := f.plan()
	if err != nil {
		t.Fatal(err)
	}
	want := `*filter
:HATCHYARD-INPUT - [0:0]
-A HATCHYARD-INPUT -i lo -m comment --comment "hatchyard: this server itself" -j RETURN
-A HATCHYARD-INPUT -s 10.42.0.0/16 -p tcp -m comment --comment "hatchyard: pods" -j RETURN
-A HATCHYARD-INPUT -s 10.43.0.0/16 -p tcp -m comment --comment "hatchyard: services" -j RETURN
-A HATCHYARD-INPUT -s 192.0.2.7/32 -m comment --comment "hatchyard: firewallAllow" -j RETURN
-A HATCHYARD-INPUT -p tcp -m multiport --dports 2379,2380,2381,5001,6443,6444,10010,10248,10249,10250,10256,10257,10258,10259 -m comment --comment "hatchyard: Kubernetes control ports" -j DROP
-A HATCHYARD-INPUT -p udp -m multiport --dports 8472 -m comment --comment "hatchyard: Kubernetes overlay ports" -j DROP
COMMIT
`
	got := p.rules(false)
	if !strings.HasSuffix(got, want) {
		t.Fatalf("rules:\n%s\nwant to end with:\n%s", got, want)
	}
	// Nothing in the chain accepts: it only returns or drops.
	if strings.Contains(got, "ACCEPT") {
		t.Fatal("the chain must never accept")
	}
	// multiport takes at most 15 ports.
	if n := len(FirewallTCPPorts) + 1; n > 15 {
		t.Fatalf("%d TCP ports with a moved API port, more than multiport takes", n)
	}
	// IPv6 has no IPv4 ranges.
	if v6 := p.rules(true); strings.Contains(v6, "10.42.") || strings.Contains(v6, "192.0.2.7") {
		t.Fatalf("IPv6 rules hold IPv4 ranges:\n%s", v6)
	}
}

// packet is what the chain looks at.
type packet struct {
	in, src, proto string
	dport          int
}

// verdict walks the chain as the kernel would, from an iptables-restore
// input: "RETURN", "DROP", or "" when no rule matched (the packet goes on
// through INPUT).
func verdict(t *testing.T, rules string, pk packet) string {
	t.Helper()
	src := netip.MustParseAddr(pk.src)
	for _, line := range strings.Split(rules, "\n") {
		w := ruleWords(line)
		if len(w) < 2 || w[0] != "-A" || w[1] != FirewallChain {
			continue
		}
		r := w[2:]
		if in := after(r, "-i"); in != "" && in != pk.in {
			continue
		}
		if s := after(r, "-s"); s != "" && !netip.MustParsePrefix(s).Contains(src) {
			continue
		}
		if p := after(r, "-p"); p != "" {
			if p != pk.proto {
				continue
			}
			hit := after(r, "--dports") == ""
			for _, port := range strings.Split(after(r, "--dports"), ",") {
				if n, _ := strconv.Atoi(port); n == pk.dport {
					hit = true
				}
			}
			if !hit {
				continue
			}
		}
		return after(r, "-j")
	}
	return ""
}

// The paths that must keep working, and the ones that must not.
func TestFirewallRulesPaths(t *testing.T) {
	h := newFakeHost()
	p, err := h.firewall("/etc/hatchyard", nil).plan()
	if err != nil {
		t.Fatal(err)
	}
	v4 := p.rules(false)
	for _, c := range []struct {
		name string
		pk   packet
		want string
	}{
		// kube-proxy turns 10.43.0.1:443 into the node's address and 6443
		// in PREROUTING; INPUT sees the pod's own address.
		{"pod to the API through the kubernetes service", packet{"cni0", "10.42.0.17", "tcp", 6443}, "RETURN"},
		{"pod on another node, over flannel", packet{"flannel.1", "10.42.1.4", "tcp", 6443}, "RETURN"},
		{"metrics-server to the kubelet", packet{"cni0", "10.42.0.9", "tcp", 10250}, "RETURN"},
		// The node and hostNetwork pods reach the API on lo, from the
		// node's public address.
		{"hostNetwork pod to the node's address", packet{"lo", "203.0.113.10", "tcp", 6443}, "RETURN"},
		{"the node to itself", packet{"lo", "127.0.0.1", "tcp", 6443}, "RETURN"},
		{"the API server to the kubelet", packet{"lo", "203.0.113.10", "tcp", 10250}, "RETURN"},
		{"service range", packet{"cni0", "10.43.0.10", "tcp", 6443}, "RETURN"},
		{"internet to the API", packet{"eth0", "198.51.100.9", "tcp", 6443}, "DROP"},
		{"internet to the kubelet", packet{"eth0", "198.51.100.9", "tcp", 10250}, "DROP"},
		{"internet to etcd", packet{"eth0", "198.51.100.9", "tcp", 2379}, "DROP"},
		{"internet to etcd peers", packet{"eth0", "198.51.100.9", "tcp", 2380}, "DROP"},
		{"internet to kube-proxy's health port", packet{"eth0", "198.51.100.9", "tcp", 10256}, "DROP"},
		{"internet to flannel's VXLAN", packet{"eth0", "198.51.100.9", "udp", 8472}, "DROP"},
		{"private network to the API", packet{"eth1", "192.0.2.50", "tcp", 6443}, "DROP"},
		// A forged pod address gets no TCP answer, but VXLAN is one way.
		{"forged pod address to flannel's VXLAN", packet{"eth0", "10.42.0.17", "udp", 8472}, "DROP"},
		{"forged service address to flannel's VXLAN", packet{"eth0", "10.43.0.1", "udp", 8472}, "DROP"},
		{"internet to WireGuard (an outgoing port's answer)", packet{"eth0", "198.51.100.9", "udp", 51820}, ""},
		// Untouched: ingress, SSH, IP mode's public ports.
		{"internet to https", packet{"eth0", "198.51.100.9", "tcp", 443}, ""},
		{"internet to http", packet{"eth0", "198.51.100.9", "tcp", 80}, ""},
		{"internet to SSH", packet{"eth0", "198.51.100.9", "tcp", 22}, ""},
		{"internet to IP mode's gateway", packet{"eth0", "198.51.100.9", "tcp", 8080}, ""},
		{"internet to IP mode's setup port", packet{"eth0", "198.51.100.9", "tcp", 8081}, ""},
		{"UDP to 6443 is not TCP", packet{"eth0", "198.51.100.9", "udp", 6443}, ""},
	} {
		if got := verdict(t, v4, c.pk); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}

	// A peer from firewallAllow gets in.
	p, err = h.firewall("/etc/hatchyard", []string{"192.0.2.0/24"}).plan()
	if err != nil {
		t.Fatal(err)
	}
	if got := verdict(t, p.rules(false), packet{"eth1", "192.0.2.50", "tcp", 6443}); got != "RETURN" {
		t.Fatalf("peer: %q, want RETURN", got)
	}
	// A peer's overlay traffic too.
	if got := verdict(t, p.rules(false), packet{"eth1", "192.0.2.50", "udp", 8472}); got != "RETURN" {
		t.Fatalf("peer VXLAN: %q, want RETURN", got)
	}
}

func TestFirewallEnsure(t *testing.T) {
	h := newFakeHost()
	h.ipv6 = true
	f := h.firewall("/etc/hatchyard", nil)
	var logged []string
	if err := f.Ensure(context.Background(), func(s string) { logged = append(logged, s) }); err != nil {
		t.Fatal(err)
	}
	unit := h.files["/etc/systemd/system/"+FirewallUnit]
	for _, want := range []string{
		"Before=network-pre.target k3s.service k3s-agent.service",
		"DefaultDependencies=no",
		"Type=oneshot",
		"ExecStart=/usr/sbin/iptables-restore -w --noflush /etc/hatchyard/firewall-v4.rules\n",
		"ExecStart=/bin/sh -c '/usr/sbin/iptables -w -C INPUT -j HATCHYARD-INPUT 2>/dev/null || /usr/sbin/iptables -w -I INPUT 1 -j HATCHYARD-INPUT'\n",
		"ExecStart=-/usr/sbin/ip6tables-restore -w --noflush /etc/hatchyard/firewall-v6.rules\n",
		"WantedBy=multi-user.target",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	timer := h.files["/etc/systemd/system/"+FirewallTimer]
	if !strings.Contains(timer, "OnUnitActiveSec=1min") || !strings.Contains(timer, "WantedBy=timers.target") {
		t.Errorf("timer:\n%s", timer)
	}
	if h.files["/etc/hatchyard/firewall-v4.rules"] == "" || h.files["/etc/hatchyard/firewall-v6.rules"] == "" {
		t.Fatal("rules files not written")
	}
	wantCalls := []string{
		"systemctl daemon-reload",
		"systemctl enable " + FirewallUnit + " " + FirewallTimer,
		"systemctl start " + FirewallUnit,
		"systemctl restart " + FirewallTimer,
		"/usr/sbin/iptables-save -t filter",
		"/usr/sbin/ip6tables-save -t filter",
	}
	if strings.Join(h.calls, "\n") != strings.Join(wantCalls, "\n") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(h.calls, "\n"), strings.Join(wantCalls, "\n"))
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "ports 80 and 443 stay open") {
		t.Fatalf("logged %q", logged)
	}
	if err := f.Check(context.Background()); err != nil {
		t.Fatalf("Check after Ensure: %v", err)
	}

	// Ensure again changes nothing and adds no second jump.
	if err := f.Ensure(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(strings.Join(h.input["iptables"], "\n"), "-j "+FirewallChain); n != 1 {
		t.Fatalf("%d jumps after a second Ensure, want 1", n)
	}
}

func TestFirewallEnsureFailsWhenRulesDoNotLoad(t *testing.T) {
	h := newFakeHost()
	h.noLoad = true
	err := h.firewall("/etc/hatchyard", nil).Ensure(context.Background(), nil)
	if !errors.Is(err, ErrFirewallMissing) || !strings.Contains(err.Error(), "no HATCHYARD-INPUT chain") {
		t.Fatalf("err = %v", err)
	}

	h = newFakeHost()
	h.fail = "systemctl start"
	err = h.firewall("/etc/hatchyard", nil).Ensure(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "journalctl -u "+FirewallUnit) {
		t.Fatalf("err = %v", err)
	}
}

func TestFirewallNeedsIPTables(t *testing.T) {
	h := newFakeHost()
	h.programs = map[string]bool{}
	err := h.firewall("/etc/hatchyard", nil).Ensure(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "apt-get install iptables") {
		t.Fatalf("err = %v", err)
	}
	// k3s's own iptables does when the server has none.
	for _, n := range []string{"iptables", "iptables-restore", "iptables-save"} {
		h.programs[k3sAuxDir+"/"+n] = true
	}
	if err := h.firewall("/etc/hatchyard", nil).Ensure(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(h.files["/etc/systemd/system/"+FirewallUnit], "ExecStart="+k3sAuxDir+"/iptables-restore ") {
		t.Fatal("the unit does not use k3s's iptables")
	}
}

func TestFirewallApplyNow(t *testing.T) {
	h := newFakeHost()
	f := h.firewall("/etc/hatchyard", nil)
	if err := f.ApplyNow(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/usr/sbin/iptables-restore -w --noflush /etc/hatchyard/firewall-v4.rules",
		"/usr/sbin/iptables -w -C INPUT -j HATCHYARD-INPUT",
		"/usr/sbin/iptables -w -I INPUT 1 -j HATCHYARD-INPUT",
		"/usr/sbin/iptables-save -t filter",
	}
	if strings.Join(h.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s", strings.Join(h.calls, "\n"))
	}
	// No systemd: live now, but not kept after a restart.
	if err := f.Check(context.Background()); !errors.Is(err, ErrFirewallMissing) || !strings.Contains(err.Error(), "after a restart") {
		t.Fatalf("Check = %v", err)
	}
	// Again: the jump is there, so it is not added twice.
	h.calls = nil
	if err := f.ApplyNow(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	for _, c := range h.calls {
		if strings.Contains(c, "-I INPUT") {
			t.Fatal("the jump was added again")
		}
	}
}

func TestFirewallGap(t *testing.T) {
	h := newFakeHost()
	f := h.firewall("/etc/hatchyard", nil)
	p, err := f.plan()
	if err != nil {
		t.Fatal(err)
	}
	h.load("iptables", p.rules(false))
	h.jump("iptables")
	good := h.save("iptables")
	if why := firewallGap(good, p.allowV4, p.tcp, p.udp); why != "" {
		t.Fatalf("in place, but: %s", why)
	}
	// kube-router puts its own jump first: still in place.
	h.input["iptables"] = append(h.input["iptables"][1:2], append([]string{h.input["iptables"][0]}, h.input["iptables"][2:]...)...)
	if why := firewallGap(h.save("iptables"), p.allowV4, p.tcp, p.udp); why != "" {
		t.Fatalf("kube-router first, but: %s", why)
	}
	// A wider allowed range written by Hatchyard counts as wrong once the
	// install's ranges say otherwise.
	narrow := []netip.Prefix{netip.MustParsePrefix("10.42.0.0/16")}

	for _, c := range []struct {
		name, from, to string
		allow          []netip.Prefix
		want           string
	}{
		{"no chain", ":" + FirewallChain + " - [0:0]\n", "", nil, "there is no HATCHYARD-INPUT chain"},
		{"no jump", "-A INPUT -j " + FirewallChain + "\n", "", nil, "INPUT does not jump"},
		{"accept all first", "*filter\n", "*filter\n-A INPUT -j ACCEPT\n", nil, "accepts everything before the jump"},
		{"jump narrowed", "-A INPUT -j " + FirewallChain + "\n", "-A INPUT -i eth1 -j " + FirewallChain + "\n", nil, "INPUT does not jump"},
		{"port left out", "10249,10250,", "10249,", nil, "these ports are not closed: 10250"},
		{"udp left out", "--dports 8472 ", "--dports 8473 ", nil, "these ports are not closed: 8472/udp"},
		{"extra return", "-A HATCHYARD-INPUT -i lo", "-A HATCHYARD-INPUT -p tcp --dport 6443 -j RETURN\n-A HATCHYARD-INPUT -i lo", nil, "lets through traffic Hatchyard did not put there (-p tcp --dport 6443)"},
		{"unknown range", "", "", narrow, "lets through traffic Hatchyard did not put there (-s 10.43.0.0/16 -p tcp)"},
		{"range for udp", "-s 10.42.0.0/16 -p tcp", "-s 10.42.0.0/16 -p udp", nil, "lets through traffic Hatchyard did not put there (-s 10.42.0.0/16 -p udp)"},
		{"drop narrowed", "-p tcp -m multiport", "-i eth0 -p tcp -m multiport", nil, "narrowed in a way"},
		{"other target", "-j DROP\n-A HATCHYARD-INPUT -p udp", "-j DROP\n-A HATCHYARD-INPUT -j ACCEPT\n-A HATCHYARD-INPUT -p udp", nil, "lets through traffic"},
		{"log", "-j DROP\n-A HATCHYARD-INPUT -p udp", "-j DROP\n-A HATCHYARD-INPUT -j LOG\n-A HATCHYARD-INPUT -p udp", nil, "does something Hatchyard did not put there (-j LOG)"},
	} {
		save := good
		if c.from != "" {
			if !strings.Contains(save, c.from) {
				t.Fatalf("%s: %q not in the table", c.name, c.from)
			}
			save = strings.Replace(save, c.from, c.to, 1)
		}
		allow := p.allowV4
		if c.allow != nil {
			allow = c.allow
		}
		why := firewallGap(save, allow, p.tcp, p.udp)
		if !strings.Contains(why, c.want) {
			t.Errorf("%s: %q, want %q", c.name, why, c.want)
		}
	}
}

func TestDropPortsRanges(t *testing.T) {
	proto, ports, ok := dropPorts([]string{"-p", "tcp", "-m", "multiport", "--dports", "10248:10250,6443"})
	if !ok || proto != "tcp" || fmt.Sprint(ports) != "[10248 10249 10250 6443]" {
		t.Fatalf("%s %v %v", proto, ports, ok)
	}
	if _, _, ok := dropPorts([]string{"-p", "tcp", "-m", "multiport", "--dports", "9:1"}); ok {
		t.Fatal("a backwards range was read")
	}
	if _, _, ok := dropPorts([]string{"-p", "icmp"}); ok {
		t.Fatal("a rule with no ports was read")
	}
}

// The rules files live in the config folder, which may be anywhere.
func TestFirewallRulesPathInUnit(t *testing.T) {
	h := newFakeHost()
	dir := "/srv/hatch yard"
	if err := h.firewall(dir, nil).Ensure(context.Background(), nil); err != nil {
		// The fake runs the unit's rules from the default folder; only the
		// unit's text matters here.
		if !errors.Is(err, ErrFirewallMissing) {
			t.Fatal(err)
		}
	}
	if !strings.Contains(h.files["/etc/systemd/system/"+FirewallUnit], `--noflush "/srv/hatch yard/firewall-v4.rules"`) {
		t.Fatalf("unit:\n%s", h.files["/etc/systemd/system/"+FirewallUnit])
	}
	if err := h.firewall("/srv/it's", nil).Ensure(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "quote") {
		t.Fatalf("err = %v", err)
	}
}

// Hatchyard's chain, jumped to first, does not hide kube-proxy's guard
// for 127.0.0.0/8 from IP mode's check (loopback.go).
func TestFirewallKeepsLoopbackGuard(t *testing.T) {
	h := newFakeHost()
	p, err := h.firewall("/etc/hatchyard", []string{"192.0.2.7"}).plan()
	if err != nil {
		t.Fatal(err)
	}
	h.load("iptables", p.rules(false))
	h.jump("iptables")
	on := map[string]string{"/proc/sys/net/ipv4/conf/all/route_localnet": "1"}
	if err := fakeProbe(on, h.save("iptables"), nil).check(context.Background()); err != nil {
		t.Fatalf("the loopback guard is no longer seen: %v", err)
	}
}
