// Package ports is IP mode's port forwarder: a server with no domain
// answers on its IP address, one port per door (the gateway, the setup
// proxy, later each building block and app port), and this forwarder opens
// those ports on the server and copies each connection to the Service
// behind it, inside the cluster.
//
// It runs as `hatchyard ports serve` in a pod on the host network
// (cluster.GatewayManifests), reads the port table from a file (a ConfigMap
// mounted as a volume) and opens and closes listeners as the table changes.
// Every listener binds one address only: 127.0.0.1 by default, or the
// server's own IP when the person chose --listen public. Never 0.0.0.0, so a
// second address on the server (a private network, IPv6) is not opened by
// accident.
//
// The package imports only the standard library.
package ports

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// The fixed doors and their ports (docs/specs/notes/ip-mode.md).
const (
	// GatewayPort is the gateway's door: the operator API and MCP.
	GatewayPort = 8080
	// SetupPort is the setup proxy's door: manual apps' first-run pages.
	SetupPort = 8081
)

// Where the port table lives in the cluster.
const (
	// Namespace is the forwarder's namespace, and the port table's.
	Namespace = "hatchyard-ports"
	// TableConfigMap is the ConfigMap that holds the port table.
	TableConfigMap = "ports"
	// TableKey is the table's key in that ConfigMap, and its file name
	// where the ConfigMap is mounted.
	TableKey = "ports"
)

// Owners of the fixed doors' lines in the table. Lines owned by anything
// else (app/<id>/<port>, later) are kept when up or upgrade rewrites the
// fixed doors.
const (
	OwnerGateway = "gateway"
	OwnerSetup   = "gateway/setup"
)

// MaxEntries bounds the table.
const MaxEntries = 2000

// Ports below MinPort need a capability to bind; the forwarder has none.
const MinPort = 1024

// clusterSuffix ends every target: the forwarder copies only to Services
// inside the cluster, never to an address outside it.
const clusterSuffix = ".svc.cluster.local"

var (
	ownerRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,127}$`)
	labelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// Entry is one line of the port table: connections to Port on the server
// go to Target, a Service inside the cluster.
type Entry struct {
	Port int
	// Target is <service>.<namespace>.svc.cluster.local:<port>.
	Target string
	// Owner says who wrote the line: gateway, gateway/setup, app/<id>/<port>.
	Owner string
	// Proxy sends the client's address first, as a PROXY protocol v1 line,
	// so the Service behind (the gateway's setup listener) knows who
	// connected. Only for Services that expect it.
	Proxy bool
}

// String is the entry as a line of the table.
func (e Entry) String() string {
	s := fmt.Sprintf("%d %s %s", e.Port, e.Target, e.Owner)
	if e.Proxy {
		s += " proxy"
	}
	return s
}

// Check refuses an entry the forwarder must not serve.
func (e Entry) Check() error {
	if e.Port < MinPort || e.Port > 65535 {
		return fmt.Errorf("port %d is not between %d and 65535", e.Port, MinPort)
	}
	if err := checkTarget(e.Target); err != nil {
		return fmt.Errorf("port %d: %v", e.Port, err)
	}
	if !ownerRe.MatchString(e.Owner) {
		return fmt.Errorf("port %d: the owner %q is not valid; use lower-case letters, digits, '.', '_', '/' and '-'", e.Port, e.Owner)
	}
	return nil
}

// checkTarget accepts only <service>.<namespace>.svc.cluster.local:<port>.
func checkTarget(t string) error {
	host, port, err := net.SplitHostPort(t)
	if err != nil {
		return fmt.Errorf("the target %q is not host:port", t)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return fmt.Errorf("the target %q has no valid port", t)
	}
	name, ok := strings.CutSuffix(host, clusterSuffix)
	if !ok {
		return fmt.Errorf("the target %q is not a Service inside the cluster (<service>.<namespace>%s)", t, clusterSuffix)
	}
	parts := strings.Split(name, ".")
	if len(parts) != 2 || !labelRe.MatchString(parts[0]) || !labelRe.MatchString(parts[1]) {
		return fmt.Errorf("the target %q is not a Service inside the cluster (<service>.<namespace>%s)", t, clusterSuffix)
	}
	svc, ns := parts[0], parts[1]
	if ns == "default" || strings.HasPrefix(ns, "kube-") || ns == Namespace || ns == "hatchyard-backups" {
		return fmt.Errorf("the target %q is in namespace %s, which Hatchyard or Kubernetes keeps for itself", t, ns)
	}
	// In the gateway's own namespace only the gateway's Service, on its
	// API and setup ports, may be a door.
	if ns == gatewayNamespace && (svc != gatewayNamespace || (n != 80 && n != 8081)) {
		return fmt.Errorf("the target %q is not one of the gateway's doors", t)
	}
	return nil
}

// gatewayNamespace is where the gateway and its Service (also named
// hatchyard) run.
const gatewayNamespace = "hatchyard"

// DialAddress is the address the forwarder dials for a target: the
// cluster name with a trailing dot, so it is never tried under the
// server's own DNS search domains (where a wildcard record could answer
// with an address outside the cluster).
func DialAddress(target string) string {
	host, port, err := net.SplitHostPort(target)
	if err != nil || strings.HasSuffix(host, ".") {
		return target
	}
	return net.JoinHostPort(host+".", port)
}

// ServiceTarget is the target for port on Service svc in namespace ns.
func ServiceTarget(svc, ns string, port int) string {
	return net.JoinHostPort(svc+"."+ns+clusterSuffix, strconv.Itoa(port))
}

// Parse reads a port table: one entry a line, "<port> <target> <owner>
// [proxy]". Blank lines and lines starting with # are skipped. Any bad
// line refuses the whole table, so a broken edit never half-applies.
func Parse(text string) ([]Entry, error) {
	var out []Entry
	seen := map[int]bool{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 3 || len(f) > 4 {
			return nil, fmt.Errorf("line %d of the port table is not \"<port> <target> <owner> [proxy]\"", i+1)
		}
		port, err := strconv.Atoi(f[0])
		if err != nil {
			return nil, fmt.Errorf("line %d of the port table: %q is not a port number", i+1, f[0])
		}
		e := Entry{Port: port, Target: f[1], Owner: f[2]}
		if len(f) == 4 {
			if f[3] != "proxy" {
				return nil, fmt.Errorf("line %d of the port table: the last word may only be proxy, not %q", i+1, f[3])
			}
			e.Proxy = true
		}
		if err := e.Check(); err != nil {
			return nil, fmt.Errorf("line %d of the port table: %v", i+1, err)
		}
		if seen[port] {
			return nil, fmt.Errorf("line %d of the port table: port %d is listed twice", i+1, port)
		}
		seen[port] = true
		out = append(out, e)
		if len(out) > MaxEntries {
			return nil, fmt.Errorf("the port table has more than %d entries", MaxEntries)
		}
	}
	return out, nil
}

// Render writes entries as a port table, sorted by port.
func Render(entries []Entry) string {
	sorted := append([]Entry(nil), entries...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Port < sorted[j].Port })
	var b strings.Builder
	b.WriteString("# Hatchyard port table: <port on the server> <Service inside the cluster> <owner> [proxy]\n")
	for _, e := range sorted {
		b.WriteString(e.String())
		b.WriteByte('\n')
	}
	return b.String()
}

// Merge lays fixed over the lines in current: a line of current whose owner
// is one of fixed's owners, or whose port fixed takes, is replaced; every
// other line (apps' ports) is kept.
func Merge(current, fixed []Entry) []Entry {
	owners := map[string]bool{}
	taken := map[int]bool{}
	for _, e := range fixed {
		owners[e.Owner] = true
		taken[e.Port] = true
	}
	out := append([]Entry(nil), fixed...)
	for _, e := range current {
		if !owners[e.Owner] && !taken[e.Port] {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

// CheckBind accepts the address the forwarder may listen on: one IP
// address, never one that means every address (0.0.0.0, ::).
func CheckBind(s string) (netip.Addr, error) {
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" {
		return netip.Addr{}, fmt.Errorf("%q is not an IP address; give 127.0.0.1 or this server's own address", s)
	}
	a = a.Unmap()
	if a.IsUnspecified() {
		return netip.Addr{}, errors.New(a.String() + " means every address on the server, which the port forwarder never listens on; give 127.0.0.1 or this server's own address")
	}
	if a.IsMulticast() {
		return netip.Addr{}, fmt.Errorf("%s is a multicast address; give 127.0.0.1 or this server's own address", a)
	}
	return a, nil
}

// DoorURL is the plain-http address of a door on bind, such as
// http://127.0.0.1:8080 or http://[2001:db8::1]:8080.
func DoorURL(bind string, port int) string {
	return "http://" + net.JoinHostPort(bind, strconv.Itoa(port))
}
