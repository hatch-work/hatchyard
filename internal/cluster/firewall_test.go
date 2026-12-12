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
	// meta is each family's metadata chains' rules (mangle), metaChains
	// the chains declared, and prerouting the rules of the mangle table's
	// built-in chains (PREROUTING and FORWARD).
	meta       map[string]string
	metaChains map[string][]string
	prerouting map[string][]string
	calls      []string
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
		table:      map[string]string{},
		meta:       map[string]string{},
		metaChains: map[string][]string{},
		prerouting: map[string][]string{},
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
				h.jumpMeta(fm)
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
		if after(args, "-t") == "mangle" {
			return []byte(h.saveMangle(fam(name))), nil
		}
		return []byte(h.save(fam(name))), nil
	case strings.Contains(call, " -t mangle -C "):
		if h.hasMangleJump(fam(name), after(args, "-C"), after(args, "-j")) {
			return nil, nil
		}
		return nil, errors.New("exit status 1")
	case strings.Contains(call, " -t mangle -I "):
		from := after(args, "-I")
		h.prerouting[fam(name)] = append([]string{"-A " + from + " -j " + after(args, "-j")}, h.prerouting[fam(name)]...)
		return nil, nil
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

// load keeps the chains' rules from an iptables-restore input.
func (h *fakeHost) load(fam, rules string) {
	var chain, meta []string
	for _, line := range strings.Split(rules, "\n") {
		if strings.HasPrefix(line, "-A "+FirewallChain+" ") {
			chain = append(chain, line)
		}
		if strings.HasPrefix(line, "-A "+MetadataChain+" ") || strings.HasPrefix(line, "-A "+MetadataForwardChain+" ") {
			meta = append(meta, line)
		}
	}
	h.table[fam] = strings.Join(chain, "\n")
	var declared []string
	for _, c := range []string{MetadataChain, MetadataForwardChain} {
		if strings.Contains(rules, ":"+c+" ") {
			declared = append(declared, c)
		}
	}
	if len(declared) > 0 {
		h.meta[fam] = strings.Join(meta, "\n")
		h.metaChains[fam] = declared
	}
}

// hasMangleJump says the mangle chain from jumps to chain.
func (h *fakeHost) hasMangleJump(fam, from, chain string) bool {
	for _, r := range h.prerouting[fam] {
		if r == "-A "+from+" -j "+chain {
			return true
		}
	}
	return false
}

// jumpMeta adds both metadata jumps at the top, as the unit does.
func (h *fakeHost) jumpMeta(fam string) {
	for _, j := range [][2]string{{"PREROUTING", MetadataChain}, {"FORWARD", MetadataForwardChain}} {
		if !h.hasMangleJump(fam, j[0], j[1]) {
			h.prerouting[fam] = append([]string{"-A " + j[0] + " -j " + j[1]}, h.prerouting[fam]...)
		}
	}
}

// saveMangle is the mangle table, as iptables-save -t mangle prints it.
func (h *fakeHost) saveMangle(fam string) string {
	var b strings.Builder
	b.WriteString("# Generated by iptables-save v1.8.10 (nf_tables)\n*mangle\n:PREROUTING ACCEPT [0:0]\n:INPUT ACCEPT [0:0]\n:FORWARD ACCEPT [0:0]\n:OUTPUT ACCEPT [0:0]\n:POSTROUTING ACCEPT [0:0]\n")
	for _, c := range h.metaChains[fam] {
		b.WriteString(":" + c + " - [0:0]\n")
	}
	for _, r := range h.prerouting[fam] {
		b.WriteString(r + "\n")
	}
	if t := h.meta[fam]; t != "" {
		b.WriteString(t + "\n")
	}
	b.WriteString("COMMIT\n")
	return b.String()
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
	if !strings.Contains(got, want) {
		t.Fatalf("rules:\n%s\nwant to hold:\n%s", got, want)
	}
	// The cloud metadata service is out of the apps' reach: on its way
	// in, from the pod and service ranges (never the machines in
	// firewallAllow); and whatever is routed through the server to it.
	wantMeta := `COMMIT
*mangle
:HATCHYARD-METADATA - [0:0]
:HATCHYARD-METADATA-FWD - [0:0]
-A HATCHYARD-METADATA -s 10.42.0.0/16 -d 169.254.169.254/32 -m comment --comment "hatchyard: pods to the cloud metadata service" -j DROP
-A HATCHYARD-METADATA -s 10.43.0.0/16 -d 169.254.169.254/32 -m comment --comment "hatchyard: services to the cloud metadata service" -j DROP
-A HATCHYARD-METADATA-FWD -d 169.254.169.254/32 -m comment --comment "hatchyard: anything routed through this server to the cloud metadata service" -j DROP
COMMIT
`
	if !strings.HasSuffix(got, wantMeta) {
		t.Fatalf("rules:\n%s\nwant to end with:\n%s", got, wantMeta)
	}
	// Nothing in either chain accepts: they only return or drop.
	if strings.Contains(got, "ACCEPT") {
		t.Fatal("the chain must never accept")
	}
	// multiport takes at most 15 ports.
	if n := len(FirewallTCPPorts) + 1; n > 15 {
		t.Fatalf("%d TCP ports with a moved API port, more than multiport takes", n)
	}
	// IPv6 has no IPv4 ranges.
	if v6 := p.rules(true); strings.Contains(v6, "10.42.") || strings.Contains(v6, "192.0.2.7") || strings.Contains(v6, "169.254.") {
		t.Fatalf("IPv6 rules hold IPv4 ranges:\n%s", v6)
	}
	// With no IPv6 pod range, the routed drop still holds for IPv6.
	if v6 := p.rules(true); !strings.Contains(v6, "-A HATCHYARD-METADATA-FWD -d fd00:ec2::254/128 ") {
		t.Fatalf("IPv6 rules lack the routed drop:\n%s", v6)
	}
	// A dual-stack cluster's IPv6 pods are kept from the IPv6 metadata
	// address.
	h.files["/etc/rancher/k3s/config.yaml"] = "cluster-cidr: 10.42.0.0/16,2001:db8:42::/56\nservice-cidr: 10.43.0.0/16,2001:db8:43::/112\n"
	p, err = h.firewall("/etc/hatchyard", nil).plan()
	if err != nil {
		t.Fatal(err)
	}
	v6 := p.rules(true)
	for _, want := range []string{
		`-A HATCHYARD-METADATA -s 2001:db8:42::/56 -d fd00:ec2::254/128 -m comment --comment "hatchyard: pods to the cloud metadata service" -j DROP`,
		`-A HATCHYARD-METADATA -s 2001:db8:43::/112 -d fd00:ec2::254/128 -m comment --comment "hatchyard: services to the cloud metadata service" -j DROP`,
	} {
		if !strings.Contains(v6, want) {
			t.Errorf("IPv6 rules lack %q:\n%s", want, v6)
		}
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
	return verdictIn(t, rules, FirewallChain, pk, "")
}

// verdictIn is verdict for any of Hatchyard's chains, with the packet's
// destination address (dst; "" matches no -d).
func verdictIn(t *testing.T, rules, chain string, pk packet, dst string) string {
	t.Helper()
	src := netip.MustParseAddr(pk.src)
	for _, line := range strings.Split(rules, "\n") {
		w := ruleWords(line)
		if len(w) < 2 || w[0] != "-A" || w[1] != chain {
			continue
		}
		r := w[2:]
		if in := after(r, "-i"); in != "" && in != pk.in {
			continue
		}
		if s := after(r, "-s"); s != "" && !netip.MustParsePrefix(s).Contains(src) {
			continue
		}
		if d := after(r, "-d"); d != "" && (dst == "" || !netip.MustParsePrefix(d).Contains(netip.MustParseAddr(dst))) {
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

// A packet that comes in on an interface runs mangle PREROUTING with its
// first destination (HATCHYARD-METADATA, for the pod and service ranges),
// then nat PREROUTING may DNAT it, then, when it is routed on, mangle
// FORWARD with its final destination (HATCHYARD-METADATA-FWD, for every
// source). The server's own packets take OUTPUT and meet neither chain, so
// the server, cloud-init and the agent still reach the service.
func TestFirewallMetadataPaths(t *testing.T) {
	h := newFakeHost()
	p, err := h.firewall("/etc/hatchyard", []string{"192.0.2.0/24"}).plan()
	if err != nil {
		t.Fatal(err)
	}
	v4 := p.rules(false)
	const md = "169.254.169.254"
	for _, c := range []struct {
		name string
		pk   packet
		// dst is where the packet is sent; natDst, when set, where nat
		// PREROUTING DNATs it to.
		dst, natDst string
		// routed: sent on out of the server, not delivered to it.
		routed bool
		want   string
	}{
		{"pod to the metadata service", packet{"cni0", "10.42.0.17", "tcp", 80}, md, "", true, "DROP"},
		{"pod to the metadata service over UDP", packet{"cni0", "10.42.0.17", "udp", 53}, md, "", true, "DROP"},
		{"pod on another machine, over flannel", packet{"flannel.1", "10.42.1.4", "tcp", 80}, md, "", true, "DROP"},
		{"service range to the metadata service", packet{"cni0", "10.43.0.10", "tcp", 80}, md, "", true, "DROP"},
		// Pods keep NET_RAW, so a pod can forge its source address; and
		// k3s's ranges can differ from what the rules were written from.
		{"pod with a forged source", packet{"cni0", "198.51.100.9", "tcp", 80}, md, "", true, "DROP"},
		{"pod outside the ranges the rules know", packet{"cni0", "10.99.0.5", "tcp", 80}, md, "", true, "DROP"},
		// An address that nat PREROUTING rewrites to the metadata service.
		{"pod to an address DNATed to the metadata service", packet{"cni0", "10.42.0.17", "tcp", 80}, "10.43.0.50", md, true, "DROP"},
		// A metadata proxy on the server itself, if one ever answers there.
		{"pod to the metadata address delivered to the server", packet{"cni0", "10.42.0.17", "tcp", 80}, md, "", false, "DROP"},
		{"peer routed through this server to the metadata service", packet{"eth1", "192.0.2.50", "tcp", 80}, md, "", true, "DROP"},
		{"pod to the internet", packet{"cni0", "10.42.0.17", "tcp", 443}, "198.51.100.9", "", true, ""},
		{"pod to another link-local address", packet{"cni0", "10.42.0.17", "tcp", 80}, "169.254.169.253", "", true, ""},
		{"pod to the API through its service", packet{"cni0", "10.42.0.17", "tcp", 443}, "10.43.0.1", "203.0.113.10", false, ""},
		{"peer to the server's own address", packet{"eth1", "192.0.2.50", "tcp", 80}, "203.0.113.10", "", false, ""},
	} {
		got := verdictIn(t, v4, MetadataChain, c.pk, c.dst)
		if got == "" && c.routed {
			final := c.dst
			if c.natDst != "" {
				final = c.natDst
			}
			got = verdictIn(t, v4, MetadataForwardChain, c.pk, final)
		}
		if got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// The chain never lets anything go: it only drops.
	for _, line := range strings.Split(v4[strings.Index(v4, "*mangle"):], "\n") {
		if strings.HasPrefix(line, "-A ") && !strings.HasSuffix(line, "-j DROP") {
			t.Errorf("a metadata rule does not drop: %s", line)
		}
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
		"ExecStart=/bin/sh -c '/usr/sbin/iptables -w -t mangle -C PREROUTING -j HATCHYARD-METADATA 2>/dev/null || /usr/sbin/iptables -w -t mangle -I PREROUTING 1 -j HATCHYARD-METADATA'\n",
		"ExecStart=/bin/sh -c '/usr/sbin/iptables -w -t mangle -C FORWARD -j HATCHYARD-METADATA-FWD 2>/dev/null || /usr/sbin/iptables -w -t mangle -I FORWARD 1 -j HATCHYARD-METADATA-FWD'\n",
		"ExecStart=-/usr/sbin/ip6tables-restore -w --noflush /etc/hatchyard/firewall-v6.rules\n",
		"ExecStart=-/bin/sh -c '/usr/sbin/ip6tables -w -t mangle -C PREROUTING -j HATCHYARD-METADATA 2>/dev/null || /usr/sbin/ip6tables -w -t mangle -I PREROUTING 1 -j HATCHYARD-METADATA'\n",
		"ExecStart=-/bin/sh -c '/usr/sbin/ip6tables -w -t mangle -C FORWARD -j HATCHYARD-METADATA-FWD 2>/dev/null || /usr/sbin/ip6tables -w -t mangle -I FORWARD 1 -j HATCHYARD-METADATA-FWD'\n",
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
		"/usr/sbin/iptables-save -t mangle",
		"/usr/sbin/ip6tables-save -t filter",
		"/usr/sbin/ip6tables-save -t mangle",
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
	if got := strings.Join(h.prerouting["iptables"], "\n"); got != "-A FORWARD -j "+MetadataForwardChain+"\n-A PREROUTING -j "+MetadataChain {
		t.Fatalf("mangle jumps after a second Ensure:\n%s", got)
	}

	// A unit from before the metadata chains loads the new rules file but
	// adds no jump to them after a restart: not kept. Nor one with only
	// the PREROUTING jump.
	for _, old := range []string{
		strings.ReplaceAll(unit, MetadataChain, ""),
		strings.ReplaceAll(unit, MetadataForwardChain, ""),
	} {
		h.files["/etc/systemd/system/"+FirewallUnit] = old
		if f.Persistent() {
			t.Fatalf("a unit without both metadata jumps counts as kept:\n%s", old)
		}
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
		"/usr/sbin/iptables -w -t mangle -C PREROUTING -j HATCHYARD-METADATA",
		"/usr/sbin/iptables -w -t mangle -I PREROUTING 1 -j HATCHYARD-METADATA",
		"/usr/sbin/iptables -w -t mangle -C FORWARD -j HATCHYARD-METADATA-FWD",
		"/usr/sbin/iptables -w -t mangle -I FORWARD 1 -j HATCHYARD-METADATA-FWD",
		"/usr/sbin/iptables-save -t filter",
		"/usr/sbin/iptables-save -t mangle",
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
		if strings.Contains(c, "-I INPUT") || strings.Contains(c, "-I PREROUTING") || strings.Contains(c, "-I FORWARD") {
			t.Fatal("the jump was added again")
		}
	}
}

func TestMetadataGap(t *testing.T) {
	h := newFakeHost()
	p, err := h.firewall("/etc/hatchyard", nil).plan()
	if err != nil {
		t.Fatal(err)
	}
	md := netip.MustParsePrefix("169.254.169.254/32")
	h.load("iptables", p.rules(false))
	h.jumpMeta("iptables")
	good := h.saveMangle("iptables")
	if why := metadataGap(good, p.ownV4, md); why != "" {
		t.Fatalf("in place, but: %s", why)
	}
	for _, c := range []struct{ name, from, to, want string }{
		{"no chain", ":" + MetadataChain + " - [0:0]\n", "", "there is no HATCHYARD-METADATA chain"},
		{"no jump", "-A PREROUTING -j " + MetadataChain + "\n", "", "PREROUTING does not jump to HATCHYARD-METADATA"},
		{"jump narrowed", "-A PREROUTING -j " + MetadataChain + "\n", "-A PREROUTING -i eth0 -j " + MetadataChain + "\n", "PREROUTING does not jump to HATCHYARD-METADATA"},
		{"accept first", "-A PREROUTING -j " + MetadataChain + "\n", "-A PREROUTING -i cni0 -j ACCEPT\n-A PREROUTING -j " + MetadataChain + "\n", "a rule in PREROUTING comes before the jump to HATCHYARD-METADATA and can let traffic skip it (-j ACCEPT)"},
		{"other chain first", "-A PREROUTING -j " + MetadataChain + "\n", "-A PREROUTING -j KUBE-OTHER\n-A PREROUTING -j " + MetadataChain + "\n", "can let traffic skip it (-j KUBE-OTHER)"},
		{"goto first", "-A PREROUTING -j " + MetadataChain + "\n", "-A PREROUTING -g KUBE-OTHER\n-A PREROUTING -j " + MetadataChain + "\n", "can let traffic skip it (-g KUBE-OTHER)"},
		{"no routed chain", ":" + MetadataForwardChain + " - [0:0]\n", "", "there is no HATCHYARD-METADATA-FWD chain"},
		{"no routed jump", "-A FORWARD -j " + MetadataForwardChain + "\n", "", "FORWARD does not jump to HATCHYARD-METADATA-FWD"},
		{"return before the routed jump", "-A FORWARD -j " + MetadataForwardChain + "\n", "-A FORWARD -i cni0 -j RETURN\n-A FORWARD -j " + MetadataForwardChain + "\n", "a rule in FORWARD comes before the jump to HATCHYARD-METADATA-FWD and can let traffic skip it (-j RETURN)"},
		{"routed drop narrowed", "-A HATCHYARD-METADATA-FWD -d", "-A HATCHYARD-METADATA-FWD -i cni0 -d", "HATCHYARD-METADATA-FWD does not drop everything routed to the cloud metadata service"},
		{"routed return", "-A HATCHYARD-METADATA-FWD -d", "-A HATCHYARD-METADATA-FWD -j RETURN\n-A HATCHYARD-METADATA-FWD -d", "a rule in HATCHYARD-METADATA-FWD does something Hatchyard did not put there (-j RETURN)"},
		{"pods left out", "-A HATCHYARD-METADATA -s 10.42.0.0/16", "-A HATCHYARD-METADATA -s 10.99.0.0/16", "these ranges still reach the cloud metadata service: 10.42.0.0/16"},
		{"other address", "-s 10.43.0.0/16 -d 169.254.169.254/32", "-s 10.43.0.0/16 -d 169.254.169.253/32", "these ranges still reach the cloud metadata service: 10.43.0.0/16"},
		{"drop narrowed", "-s 10.42.0.0/16 -d", "-s 10.42.0.0/16 -p tcp -d", "these ranges still reach the cloud metadata service: 10.42.0.0/16"},
		{"return", "-A HATCHYARD-METADATA -s 10.42.0.0/16", "-A HATCHYARD-METADATA -i cni0 -j RETURN\n-A HATCHYARD-METADATA -s 10.42.0.0/16", "a rule in HATCHYARD-METADATA does something Hatchyard did not put there (-j RETURN)"},
	} {
		if !strings.Contains(good, c.from) {
			t.Fatalf("%s: %q not in the table:\n%s", c.name, c.from, good)
		}
		why := metadataGap(strings.Replace(good, c.from, c.to, 1), p.ownV4, md)
		if !strings.Contains(why, c.want) {
			t.Errorf("%s: %q, want %q", c.name, why, c.want)
		}
	}
	// A rule that only marks or logs, before the jump, lets nothing skip it.
	marked := strings.Replace(good, "-A PREROUTING -j "+MetadataChain+"\n", "-A PREROUTING -i cni0 -j MARK --set-xmark 0x1/0x1\n-A PREROUTING -j "+MetadataChain+"\n", 1)
	if why := metadataGap(marked, p.ownV4, md); why != "" {
		t.Fatalf("a MARK rule first: %s", why)
	}
	// No IPv6 pod range: only the routed drop.
	h.load("ip6tables", p.rules(true))
	h.jumpMeta("ip6tables")
	if why := metadataGap(h.saveMangle("ip6tables"), nil, netip.MustParsePrefix("fd00:ec2::254/128")); why != "" {
		t.Fatalf("IPv6 without pods: %s", why)
	}
}

// Check names the metadata rule on its own, so status can say what is
// missing.
func TestFirewallCheckMetadata(t *testing.T) {
	h := newFakeHost()
	f := h.firewall("/etc/hatchyard", nil)
	if err := f.Ensure(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	h.prerouting["iptables"] = nil
	err := f.Check(context.Background())
	if !errors.Is(err, ErrMetadataOpen) || errors.Is(err, ErrFirewallMissing) || !strings.Contains(err.Error(), "(IPv4: PREROUTING does not jump to HATCHYARD-METADATA)") {
		t.Fatalf("Check = %v", err)
	}
	h.prerouting["iptables"] = []string{"-A PREROUTING -j " + MetadataChain}
	err = f.Check(context.Background())
	if !errors.Is(err, ErrMetadataOpen) || !strings.Contains(err.Error(), "(IPv4: FORWARD does not jump to HATCHYARD-METADATA-FWD)") {
		t.Fatalf("Check without the routed jump = %v", err)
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
