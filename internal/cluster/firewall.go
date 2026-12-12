package cluster

// The host firewall: Kubernetes' control ports closed to other machines.
//
// k3s listens on all of the server's addresses for its API (6443) and the
// kubelet (10250), and, depending on its settings, for etcd (2379, 2380),
// kube-proxy's health port (10256), the embedded registry (5001) and the
// flannel VXLAN overlay (UDP 8472). None of
// them is meant for the internet, and a server ordered from a cloud gets no
// cloud firewall in front of it. So Hatchyard drops them on the host
// itself, in a chain of its own, HATCHYARD-INPUT, jumped to from INPUT:
//
//   - traffic from this server to itself passes (-i lo). That covers the
//     node, hostNetwork pods, and IP mode's ports on 127.0.0.1. A packet
//     the server sends to one of its own addresses, its public one
//     included, comes in on lo, whatever source address it carries.
//   - traffic from the pod network passes. A pod reaches the API through
//     the kubernetes Service: kube-proxy rewrites 10.43.0.1:443 to the
//     node's address and 6443 in PREROUTING, before INPUT, and does not
//     rewrite the source of traffic that comes from the pod network (its
//     masquerade mark is for sources outside it). So INPUT sees a packet
//     from 10.42.x.x to port 6443, which must pass.
//   - traffic from the service network passes (the install's own range).
//     Both ranges pass for TCP only: a source address is easy to forge,
//     and a forged TCP connection never gets its answer, but a forged
//     VXLAN packet (UDP, one way) would land in the pod network.
//   - traffic from the addresses in firewallAllow passes: the other
//     machines of a cluster of several (none today), and any machine an
//     operator lets in on purpose.
//   - everything else to those ports is dropped. Nothing else is touched:
//     80 and 443 (Traefik through the svclb pods' hostPorts, which are
//     rewritten in PREROUTING and never reach INPUT), SSH, and IP mode's
//     8080 and 8081 are not in the list.
//
// The chain only drops or returns; it never accepts, so it cannot open
// anything another rule closes.
//
// It stays in place on its own: a systemd unit, hatchyard-firewall.service,
// loads the rules before k3s starts at boot, and a timer runs it again every
// minute, so the chain comes back if anything flushes it. Loading is
// iptables-restore --noflush of a file in the config folder: it replaces
// HATCHYARD-INPUT as a whole, in one step, and touches no other chain. The
// jump from INPUT is added at the top only when it is missing, so it does
// not fight kube-router, which keeps its own jump first. Whatever comes
// first, no rule kube-proxy, flannel or kube-router put before it accepts
// outside traffic to these ports.
//
// The iptables used is the server's own (Ubuntu: /usr/sbin/iptables, the
// nft variant on 24.04), which is the one k3s uses too, or k3s's bundled one
// when the server has none. Either way the kernel runs every table's INPUT,
// so a DROP here holds even when another variant accepts the packet.

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	sigsyaml "sigs.k8s.io/yaml"
)

// FirewallChain is Hatchyard's chain in the filter table.
const FirewallChain = "HATCHYARD-INPUT"

// FirewallUnit and FirewallTimer are the systemd units that keep the chain
// in place.
const (
	FirewallUnit  = "hatchyard-firewall.service"
	FirewallTimer = "hatchyard-firewall.timer"
)

// The rules files, in the config folder, one per address family.
const (
	firewallRulesV4 = "firewall-v4.rules"
	firewallRulesV6 = "firewall-v6.rules"
)

// FirewallTCPPorts are the TCP ports closed to other machines: etcd
// (2379, 2380, its metrics 2381), the embedded registry (5001), the
// Kubernetes API (6443) and its inner port (6444), containerd's stream
// server (10010), the kubelet's health (10248), kube-proxy's metrics
// (10249), the kubelet (10250), kube-proxy's health (10256), and the
// controller manager, cloud controller and scheduler (10257 to 10259).
// Several of them listen on 127.0.0.1 only in a default k3s; they are
// closed anyway, so a changed setting cannot open them. multiport takes at
// most 15.
var FirewallTCPPorts = []int{2379, 2380, 2381, 5001, 6443, 6444, 10010, 10248, 10249, 10250, 10256, 10257, 10258, 10259}

// FirewallUDPPorts are the UDP ports closed: flannel's VXLAN overlay
// (8472), which would take packets into the pod network from anyone.
// flannel's WireGuard ports (51820, 51821) are left out on purpose: they
// sit in Linux's range for the server's own outgoing ports, so dropping
// them could drop the answer to one of its DNS queries, and WireGuard
// answers nobody without its key.
var FirewallUDPPorts = []int{8472}

// The k3s defaults, used when its settings name no others.
var (
	defaultPodCIDR     = netip.MustParsePrefix("10.42.0.0/16")
	defaultServiceCIDR = netip.MustParsePrefix("10.43.0.0/16")
)

// k3sAuxDir is where k3s keeps its own iptables, used when the server has
// none. "current" follows k3s upgrades.
const k3sAuxDir = "/var/lib/rancher/k3s/data/current/bin/aux"

// firewallApplyWait bounds one load of the rules.
const firewallApplyWait = time.Minute

// ErrFirewallMissing starts every reason Check gives when the chain is not
// in place.
var ErrFirewallMissing = errors.New("the firewall that keeps the Kubernetes ports (6443, 10250 and the others) closed to other machines is not in place")

// HostFirewall puts the chain in place on this server and checks it. Its
// function fields are the machine; tests replace them.
type HostFirewall struct {
	// ConfigDir holds the rules files (the install's config folder).
	ConfigDir string
	// Allow is the install's firewallAllow: addresses or ranges let through
	// to the closed ports. The other machines of a cluster of several go
	// here; it is empty on a single server.
	Allow []string

	unitDir   string
	readFile  func(string) ([]byte, error)
	writeFile func(path string, data []byte) error
	glob      func(string) ([]string, error)
	lookPath  func(string) (string, error)
	exists    func(string) bool
	// run runs a program with fixed arguments; nothing a person typed is
	// ever one of them except addresses parsed as such.
	run func(ctx context.Context, name string, args ...string) ([]byte, error)
}

// NewHostFirewall is the firewall of this machine.
func NewHostFirewall(configDir string, allow []string) *HostFirewall {
	return &HostFirewall{
		ConfigDir: configDir,
		Allow:     allow,
		unitDir:   k3sUnitDir,
		readFile:  os.ReadFile,
		writeFile: func(p string, b []byte) error { return writeFileAtomic(p, b, 0o644) },
		glob:      filepath.Glob,
		lookPath:  exec.LookPath,
		exists:    fileExists,
		run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
			if err != nil {
				msg := strings.TrimSpace(string(out))
				if msg == "" {
					return out, err
				}
				return out, fmt.Errorf("%v: %s", err, msg)
			}
			return out, nil
		},
	}
}

// iptables is one address family's programs.
type iptables struct {
	cmd, restore, save string
}

// firewallAllowLabel marks the ranges that come from firewallAllow.
const firewallAllowLabel = "firewallAllow"

// firewallPlan is what the rules are made from.
type firewallPlan struct {
	allowV4, allowV6 []netip.Prefix
	// labels name each allowed range in the rules' comments.
	labels   map[netip.Prefix]string
	tcp, udp []int
	v4       iptables
	// v6 is nil on a server without IPv6.
	v6 *iptables
}

// plan reads k3s's settings and finds the programs.
func (f *HostFirewall) plan() (*firewallPlan, error) {
	net, err := readK3sNetwork(f.readFile, f.glob, f.unitDir)
	if err != nil {
		return nil, err
	}
	p := &firewallPlan{labels: map[netip.Prefix]string{}, udp: FirewallUDPPorts}
	add := func(pr netip.Prefix, label string) {
		if _, ok := p.labels[pr]; ok {
			return
		}
		p.labels[pr] = label
		if pr.Addr().Is4() {
			p.allowV4 = append(p.allowV4, pr)
		} else {
			p.allowV6 = append(p.allowV6, pr)
		}
	}
	for _, pr := range net.pods {
		add(pr, "pods")
	}
	for _, pr := range net.services {
		add(pr, "services")
	}
	// Peers: the other machines of a cluster of several, and any address
	// the operator lets in, from firewallAllow. Empty today.
	for _, s := range f.Allow {
		pr, err := ParseFirewallAllow(s)
		if err != nil {
			return nil, err
		}
		add(pr, firewallAllowLabel)
	}
	p.tcp = append([]int(nil), FirewallTCPPorts...)
	if net.apiPort != 0 && !containsInt(p.tcp, net.apiPort) {
		p.tcp = append(p.tcp, net.apiPort)
		sort.Ints(p.tcp)
	}
	v4, err := f.findIPTables("iptables")
	if err != nil {
		return nil, err
	}
	p.v4 = v4
	if f.exists("/proc/net/if_inet6") {
		v6, err := f.findIPTables("ip6tables")
		if err != nil {
			return nil, err
		}
		p.v6 = &v6
	}
	return p, nil
}

func containsInt(s []int, n int) bool {
	for _, v := range s {
		if v == n {
			return true
		}
	}
	return false
}

// safePath is a program path that can go in a unit line as it is.
var safePath = regexp.MustCompile(`^/[A-Za-z0-9/._+-]+$`)

// findIPTables finds name (iptables or ip6tables) and its -restore and
// -save programs in the same folder: the server's own first, then k3s's.
func (f *HostFirewall) findIPTables(name string) (iptables, error) {
	var dirs []string
	if p, err := f.lookPath(name); err == nil && path.IsAbs(filepath.ToSlash(p)) {
		dirs = append(dirs, path.Dir(filepath.ToSlash(p)))
	}
	dirs = append(dirs, k3sAuxDir)
	for _, d := range dirs {
		t := iptables{cmd: d + "/" + name, restore: d + "/" + name + "-restore", save: d + "/" + name + "-save"}
		if !safePath.MatchString(t.cmd) {
			continue
		}
		if f.exists(t.cmd) && f.exists(t.restore) && f.exists(t.save) {
			return t, nil
		}
	}
	return iptables{}, fmt.Errorf("could not find %s, %s-restore and %s-save on this server, which Hatchyard needs to close the Kubernetes ports to other machines. Install them with: sudo apt-get install iptables", name, name, name)
}

// k3sNetwork is what the firewall needs from k3s's settings.
type k3sNetwork struct {
	pods, services []netip.Prefix
	// apiPort is https-listen-port when it is not 6443, else 0.
	apiPort int
}

// readK3sNetwork reads the pod and service ranges and the API port from
// k3s's settings: /etc/rancher/k3s/config.yaml, then the files in
// config.yaml.d, then the flags in k3s.service (flags win, as in k3s).
// What is not set is k3s's default.
func readK3sNetwork(readFile func(string) ([]byte, error), glob func(string) ([]string, error), unitDir string) (k3sNetwork, error) {
	vals := map[string][]string{}
	files := []string{"/etc/rancher/k3s/config.yaml"}
	more, _ := glob("/etc/rancher/k3s/config.yaml.d/*.yaml")
	sort.Strings(more)
	files = append(files, more...)
	for _, file := range files {
		b, err := readFile(file)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return k3sNetwork{}, fmt.Errorf("could not read k3s's settings in %s: %v", file, err)
		}
		if err := k3sConfigValues(b, vals); err != nil {
			return k3sNetwork{}, fmt.Errorf("could not read k3s's settings in %s: %v", file, err)
		}
	}
	unit := unitDir + "/k3s.service"
	if b, err := readFile(unit); err == nil {
		for k, v := range k3sUnitFlags(string(b)) {
			vals[k] = v
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return k3sNetwork{}, fmt.Errorf("could not read k3s's service settings in %s: %v", unit, err)
	}
	var n k3sNetwork
	var err error
	if n.pods, err = k3sRanges(vals["cluster-cidr"], defaultPodCIDR, "cluster-cidr"); err != nil {
		return n, err
	}
	if n.services, err = k3sRanges(vals["service-cidr"], defaultServiceCIDR, "service-cidr"); err != nil {
		return n, err
	}
	if v := vals["https-listen-port"]; len(v) > 0 {
		port, err := strconv.Atoi(strings.TrimSpace(v[len(v)-1]))
		if err != nil || port < 1 || port > 65535 {
			return n, fmt.Errorf("k3s's https-listen-port %q is not a port", v[len(v)-1])
		}
		if port != 6443 {
			n.apiPort = port
		}
	}
	return n, nil
}

// k3sNetworkKeys are the settings readK3sNetwork reads.
var k3sNetworkKeys = []string{"cluster-cidr", "service-cidr", "https-listen-port"}

// k3sConfigValues adds the network keys of one k3s config file to vals. A
// key replaces what an earlier file set; "key+" adds to it.
func k3sConfigValues(b []byte, vals map[string][]string) error {
	m := map[string]any{}
	if err := sigsyaml.Unmarshal(b, &m); err != nil {
		return err
	}
	for _, key := range k3sNetworkKeys {
		for _, k := range []string{key, key + "+"} {
			raw, ok := m[k]
			if !ok {
				continue
			}
			var list []string
			switch v := raw.(type) {
			case string:
				list = splitComma(v)
			case float64:
				list = []string{strconv.FormatFloat(v, 'f', -1, 64)}
			case []any:
				for _, e := range v {
					s, ok := e.(string)
					if !ok {
						return fmt.Errorf("%s is not a list of text", k)
					}
					list = append(list, splitComma(s)...)
				}
			default:
				return fmt.Errorf("%s is not text", k)
			}
			if k == key {
				vals[key] = list
			} else {
				vals[key] = append(vals[key], list...)
			}
		}
	}
	return nil
}

func splitComma(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// k3sUnitFlags reads the network flags from the ExecStart of k3s.service,
// as the k3s installer writes it ('--cluster-cidr=10.42.0.0/16', one word a
// line, ending in a backslash).
func k3sUnitFlags(unit string) map[string][]string {
	out := map[string][]string{}
	joined := strings.ReplaceAll(unit, "\\\n", " ")
	for _, line := range strings.Split(joined, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ExecStart=") {
			continue
		}
		words := strings.Fields(strings.TrimPrefix(line, "ExecStart="))
		for i := range words {
			words[i] = strings.Trim(words[i], `'"`)
		}
		for i, w := range words {
			for _, key := range k3sNetworkKeys {
				flag := "--" + key
				switch {
				case strings.HasPrefix(w, flag+"="):
					out[key] = splitComma(strings.TrimPrefix(w, flag+"="))
				case w == flag && i+1 < len(words):
					out[key] = splitComma(words[i+1])
				}
			}
		}
	}
	return out
}

// k3sRanges parses k3s's ranges for key, or def when none is set. A range
// wider than /8 (IPv4) or /32 (IPv6) is refused: letting it through would
// open the ports to most of the internet.
func k3sRanges(vals []string, def netip.Prefix, key string) ([]netip.Prefix, error) {
	if len(vals) == 0 {
		return []netip.Prefix{def}, nil
	}
	var out []netip.Prefix
	for _, v := range vals {
		p, err := netip.ParsePrefix(v)
		if err != nil {
			return nil, fmt.Errorf("k3s's %s %q is not an address range, so Hatchyard cannot tell which addresses are the cluster's own", key, v)
		}
		p = p.Masked()
		if tooWide(p) {
			return nil, fmt.Errorf("k3s's %s %s is wider than Hatchyard lets through its firewall (/8 for IPv4, /32 for IPv6)", key, p)
		}
		out = append(out, p)
	}
	return out, nil
}

func tooWide(p netip.Prefix) bool {
	if p.Addr().Is4() {
		return p.Bits() < 8
	}
	return p.Bits() < 32
}

// ParseFirewallAllow reads one firewallAllow entry: an address
// (192.0.2.7) or a range (192.0.2.0/24).
func ParseFirewallAllow(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	var p netip.Prefix
	if a, err := netip.ParseAddr(s); err == nil {
		p = netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen())
	} else if p, err = netip.ParsePrefix(s); err != nil {
		return netip.Prefix{}, fmt.Errorf("firewallAllow: %q is not an address or an address range, such as 192.0.2.7 or 192.0.2.0/24", s)
	}
	p = p.Masked()
	// Stricter than for k3s's own ranges: these are machines on the
	// internet, not a private network.
	if (p.Addr().Is4() && p.Bits() < 16) || (!p.Addr().Is4() && p.Bits() < 48) {
		return netip.Prefix{}, fmt.Errorf("firewallAllow: %s is too wide: it would open the Kubernetes ports to a large part of the internet. Name the machines that need them, such as 192.0.2.7", p)
	}
	return p, nil
}

// rules is the iptables-restore input for one family: the whole chain,
// replaced in one step.
func (p *firewallPlan) rules(v6 bool) string {
	allow := p.allowV4
	if v6 {
		allow = p.allowV6
	}
	var b strings.Builder
	b.WriteString("# Written by hatchyard up and hatchyard upgrade, which rewrite it.\n")
	b.WriteString("# Loaded by " + FirewallUnit + " with iptables-restore --noflush: it replaces\n")
	b.WriteString("# the " + FirewallChain + " chain and touches no other. To let a machine in,\n")
	b.WriteString("# add it to firewallAllow in hatchyard.yaml and run: sudo hatchyard upgrade\n")
	b.WriteString("*filter\n")
	b.WriteString(":" + FirewallChain + " - [0:0]\n")
	b.WriteString("-A " + FirewallChain + ` -i lo -m comment --comment "hatchyard: this server itself" -j RETURN` + "\n")
	for _, pr := range allow {
		// The cluster's own ranges pass for TCP only (see the top of
		// this file); the machines in firewallAllow for both.
		proto := " -p tcp"
		if p.labels[pr] == firewallAllowLabel {
			proto = ""
		}
		fmt.Fprintf(&b, "-A %s -s %s%s -m comment --comment \"hatchyard: %s\" -j RETURN\n", FirewallChain, pr, proto, p.labels[pr])
	}
	fmt.Fprintf(&b, "-A %s -p tcp -m multiport --dports %s -m comment --comment \"hatchyard: Kubernetes control ports\" -j DROP\n", FirewallChain, joinPorts(p.tcp))
	fmt.Fprintf(&b, "-A %s -p udp -m multiport --dports %s -m comment --comment \"hatchyard: Kubernetes overlay ports\" -j DROP\n", FirewallChain, joinPorts(p.udp))
	b.WriteString("COMMIT\n")
	return b.String()
}

func joinPorts(ports []int) string {
	s := make([]string, len(ports))
	for i, p := range ports {
		s[i] = strconv.Itoa(p)
	}
	return strings.Join(s, ",")
}

// jumpArgs are the arguments, after the program, that check for the jump
// from INPUT and that add it at the top.
func jumpArgs() (check, insert []string) {
	return []string{"-w", "-C", "INPUT", "-j", FirewallChain}, []string{"-w", "-I", "INPUT", "1", "-j", FirewallChain}
}

// unit is hatchyard-firewall.service.
func (f *HostFirewall) unit(p *firewallPlan) string {
	check, insert := jumpArgs()
	lines := func(t iptables, rules string, optional bool) string {
		dash := ""
		if optional {
			dash = "-"
		}
		return fmt.Sprintf("ExecStart=%s%s -w --noflush %s\nExecStart=%s/bin/sh -c '%s %s 2>/dev/null || %s %s'\n",
			dash, t.restore, systemdWord(rules), dash, t.cmd, strings.Join(check, " "), t.cmd, strings.Join(insert, " "))
	}
	execs := lines(p.v4, f.rulesPath(false), false)
	if p.v6 != nil {
		// A kernel started without IPv6 refuses these; hatchyard status
		// still says when the IPv6 rules are missing.
		execs += lines(*p.v6, f.rulesPath(true), true)
	}
	return `# Written by hatchyard up and hatchyard upgrade, which rewrite it.
[Unit]
Description=Hatchyard firewall: keeps the Kubernetes ports closed to other machines
Documentation=https://github.com/hatch-work/hatchyard/blob/main/docs/install.md#firewall
DefaultDependencies=no
Wants=network-pre.target
After=local-fs.target systemd-modules-load.service nftables.service netfilter-persistent.service ufw.service
Before=network-pre.target k3s.service k3s-agent.service shutdown.target
Conflicts=shutdown.target

[Service]
Type=oneshot
TimeoutStartSec=90
` + execs + `
[Install]
WantedBy=multi-user.target
`
}

// timer runs the unit again every minute, so the chain comes back when
// something flushes it.
func (f *HostFirewall) timer() string {
	return `# Written by hatchyard up and hatchyard upgrade, which rewrite it.
[Unit]
Description=Hatchyard firewall: put the Kubernetes port rules back if they went missing

[Timer]
OnBootSec=1min
OnUnitActiveSec=1min
AccuracySec=10s

[Install]
WantedBy=timers.target
`
}

// systemdWord is a path as one word of a unit line. Paths here come from
// the config folder: % and $ are doubled, and a path with a space or quote
// is quoted.
func systemdWord(s string) string {
	s = strings.NewReplacer("%", "%%", "$", "$$").Replace(s)
	if strings.ContainsAny(s, " \t\"'\\;") {
		return strconv.Quote(s)
	}
	return s
}

func (f *HostFirewall) rulesPath(v6 bool) string {
	name := firewallRulesV4
	if v6 {
		name = firewallRulesV6
	}
	return filepath.ToSlash(filepath.Join(f.ConfigDir, name))
}

func (f *HostFirewall) unitPath(name string) string { return f.unitDir + "/" + name }

// Ensure writes the rules and the units, turns the units on, loads the
// rules now, and checks they are in place. It needs root and systemd.
func (f *HostFirewall) Ensure(ctx context.Context, log func(string)) error {
	if log == nil {
		log = func(string) {}
	}
	if strings.ContainsAny(f.ConfigDir, "'\n") {
		return fmt.Errorf("the config folder %q has a quote or a line break in its name, which the firewall's service settings cannot hold; use another --config-dir", f.ConfigDir)
	}
	p, err := f.plan()
	if err != nil {
		return err
	}
	if err := f.writeRules(p); err != nil {
		return err
	}
	for name, body := range map[string]string{FirewallUnit: f.unit(p), FirewallTimer: f.timer()} {
		if err := f.writeFile(f.unitPath(name), []byte(body)); err != nil {
			return fmt.Errorf("could not write %s: %v", f.unitPath(name), err)
		}
	}
	steps := [][]string{
		{"daemon-reload"},
		{"enable", FirewallUnit, FirewallTimer},
		{"start", FirewallUnit},
		{"restart", FirewallTimer},
	}
	for _, s := range steps {
		c, cancel := context.WithTimeout(ctx, firewallApplyWait)
		_, err := f.run(c, "systemctl", s...)
		cancel()
		if err != nil {
			return fmt.Errorf("systemctl %s failed: %v. See why with: journalctl -u %s", strings.Join(s, " "), err, FirewallUnit)
		}
	}
	if err := f.checkLive(ctx, p); err != nil {
		return err
	}
	log("Closed the Kubernetes ports (6443, 10250 and the others) to other machines; ports 80 and 443 stay open.")
	return nil
}

// ApplyNow writes the rules and loads them, without touching systemd: the
// installer agent's service may not write /etc/systemd. The rules then hold
// until the server restarts, unless the units are already in place.
func (f *HostFirewall) ApplyNow(ctx context.Context, log func(string)) error {
	if log == nil {
		log = func(string) {}
	}
	p, err := f.plan()
	if err != nil {
		return err
	}
	if err := f.writeRules(p); err != nil {
		return err
	}
	fams := []iptables{p.v4}
	paths := []string{f.rulesPath(false)}
	if p.v6 != nil {
		fams, paths = append(fams, *p.v6), append(paths, f.rulesPath(true))
	}
	check, insert := jumpArgs()
	for i, t := range fams {
		c, cancel := context.WithTimeout(ctx, firewallApplyWait)
		if _, err := f.run(c, t.restore, "-w", "--noflush", paths[i]); err != nil {
			cancel()
			return fmt.Errorf("could not load the firewall rules in %s: %v", paths[i], err)
		}
		if _, err := f.run(c, t.cmd, check...); err != nil {
			if _, err := f.run(c, t.cmd, insert...); err != nil {
				cancel()
				return fmt.Errorf("could not add the jump to %s in INPUT: %v", FirewallChain, err)
			}
		}
		cancel()
	}
	if err := f.checkLive(ctx, p); err != nil {
		return err
	}
	log("Closed the Kubernetes ports (6443, 10250 and the others) to other machines; ports 80 and 443 stay open.")
	return nil
}

// Persistent reports whether the units that keep the rules after a restart
// are written and turned on.
func (f *HostFirewall) Persistent() bool {
	return f.exists(f.unitPath(FirewallUnit)) && f.exists(f.unitPath(FirewallTimer)) &&
		f.exists(f.unitPath("multi-user.target.wants/"+FirewallUnit)) &&
		f.exists(f.unitPath("timers.target.wants/"+FirewallTimer))
}

func (f *HostFirewall) writeRules(p *firewallPlan) error {
	if err := f.writeFile(f.rulesPath(false), []byte(p.rules(false))); err != nil {
		return fmt.Errorf("could not write the firewall rules to %s: %v", f.rulesPath(false), err)
	}
	if p.v6 != nil {
		if err := f.writeFile(f.rulesPath(true), []byte(p.rules(true))); err != nil {
			return fmt.Errorf("could not write the firewall rules to %s: %v", f.rulesPath(true), err)
		}
	}
	return nil
}

// Check reports whether the rules are in place now, and kept after a
// restart. Its errors start with ErrFirewallMissing's words.
func (f *HostFirewall) Check(ctx context.Context) error {
	p, err := f.plan()
	if err != nil {
		return err
	}
	if err := f.checkLive(ctx, p); err != nil {
		return err
	}
	if !f.Persistent() {
		return fmt.Errorf("%w after a restart: %s or %s is missing or not turned on", ErrFirewallMissing, FirewallUnit, FirewallTimer)
	}
	return nil
}

// checkLive reads each family's filter table and checks the chain.
func (f *HostFirewall) checkLive(ctx context.Context, p *firewallPlan) error {
	type fam struct {
		t     iptables
		allow []netip.Prefix
		name  string
	}
	fams := []fam{{p.v4, p.allowV4, "IPv4"}}
	if p.v6 != nil {
		fams = append(fams, fam{*p.v6, p.allowV6, "IPv6"})
	}
	for _, fm := range fams {
		c, cancel := context.WithTimeout(ctx, firewallApplyWait)
		out, err := f.run(c, fm.t.save, "-t", "filter")
		cancel()
		if err != nil {
			return fmt.Errorf("could not read the firewall rules with %s (run hatchyard as root): %v", fm.t.save, err)
		}
		if why := firewallGap(string(out), fm.allow, p.tcp, p.udp); why != "" {
			return fmt.Errorf("%w (%s: %s)", ErrFirewallMissing, fm.name, why)
		}
	}
	return nil
}

// firewallGap reads one family's filter table, as iptables-save writes it,
// and says what is wrong with Hatchyard's chain, or "" when it holds. Like
// guarded (loopback.go), only what is certain counts:
//   - INPUT jumps to the chain with no condition, and no rule before the
//     jump accepts everything;
//   - in the chain, every rule that lets traffic go (RETURN or ACCEPT) is
//     for lo or for one of the allowed ranges, and nothing else;
//   - every closed port is in a DROP with nothing narrowing it but its
//     protocol and ports.
func firewallGap(save string, allow []netip.Prefix, tcp, udp []int) string {
	chains := map[string][][]string{}
	declared := false
	for _, line := range strings.Split(save, "\n") {
		f := ruleWords(line)
		if len(f) >= 1 && f[0] == ":"+FirewallChain {
			declared = true
		}
		if len(f) < 2 || f[0] != "-A" {
			continue
		}
		chains[f[1]] = append(chains[f[1]], f[2:])
	}
	if !declared {
		return "there is no " + FirewallChain + " chain"
	}
	jumped := false
	for _, r := range chains["INPUT"] {
		target, cond := after(r, "-j"), conditions(r)
		if target == FirewallChain && len(cond) == 0 {
			jumped = true
			break
		}
		if target == "ACCEPT" && len(cond) == 0 {
			return "a rule in INPUT accepts everything before the jump to " + FirewallChain
		}
	}
	if !jumped {
		return "INPUT does not jump to " + FirewallChain
	}
	allowed := map[netip.Prefix]bool{}
	for _, p := range allow {
		allowed[p] = true
	}
	dropped := map[string]bool{}
	for _, r := range chains[FirewallChain] {
		target, cond := after(r, "-j"), conditions(r)
		switch target {
		case "RETURN", "ACCEPT":
			if len(cond) == 2 && cond[0] == "-i" && cond[1] == "lo" {
				continue
			}
			// -s <range>, alone or for TCP only.
			tcpOnly := len(cond) == 4 && (cond[2] == "-p" || cond[2] == "--protocol") && cond[3] == "tcp"
			if (len(cond) == 2 || tcpOnly) && (cond[0] == "-s" || cond[0] == "--source") {
				if pr, err := parseSaveSource(cond[1]); err == nil && allowed[pr] {
					continue
				}
			}
			return "a rule in " + FirewallChain + " lets through traffic Hatchyard did not put there (" + strings.Join(cond, " ") + ")"
		case "DROP":
			proto, ports, ok := dropPorts(cond)
			if !ok {
				return "a DROP rule in " + FirewallChain + " is narrowed in a way Hatchyard did not write (" + strings.Join(cond, " ") + ")"
			}
			for _, port := range ports {
				dropped[proto+"/"+strconv.Itoa(port)] = true
			}
		default:
			return "a rule in " + FirewallChain + " does something Hatchyard did not put there (-j " + target + ")"
		}
	}
	var open []string
	for _, port := range tcp {
		if !dropped["tcp/"+strconv.Itoa(port)] {
			open = append(open, strconv.Itoa(port))
		}
	}
	for _, port := range udp {
		if !dropped["udp/"+strconv.Itoa(port)] {
			open = append(open, strconv.Itoa(port)+"/udp")
		}
	}
	if len(open) > 0 {
		return "these ports are not closed: " + strings.Join(open, ", ")
	}
	return ""
}

// parseSaveSource reads -s as iptables-save writes it: a range, or an
// address.
func parseSaveSource(s string) (netip.Prefix, error) {
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	return netip.PrefixFrom(a, a.BitLen()), nil
}

// dropPorts reads a DROP rule's conditions: a protocol and its ports, and
// nothing else. Ranges (a:b) are expanded.
func dropPorts(cond []string) (proto string, ports []int, ok bool) {
	for i := 0; i < len(cond); i++ {
		switch cond[i] {
		case "-p", "--protocol":
			if i+1 >= len(cond) {
				return "", nil, false
			}
			proto = cond[i+1]
			i++
		case "-m":
			if i+1 >= len(cond) {
				return "", nil, false
			}
			switch cond[i+1] {
			case "tcp", "udp", "multiport":
			default:
				return "", nil, false
			}
			i++
		case "--dport", "--dports", "--destination-port", "--destination-ports":
			if i+1 >= len(cond) {
				return "", nil, false
			}
			for _, part := range strings.Split(cond[i+1], ",") {
				lo, hi, found := strings.Cut(part, ":")
				a, err := strconv.Atoi(lo)
				if err != nil {
					return "", nil, false
				}
				b := a
				if found {
					if b, err = strconv.Atoi(hi); err != nil || b < a || b-a > 65535 {
						return "", nil, false
					}
				}
				for p := a; p <= b; p++ {
					ports = append(ports, p)
				}
			}
			i++
		default:
			return "", nil, false
		}
	}
	if (proto != "tcp" && proto != "udp") || len(ports) == 0 {
		return "", nil, false
	}
	return proto, ports, true
}
