package model

// Who can reach an app: anyone, or only the networks the customer lists
// ("Apps only a client's network can reach"). The decision lives here, not in any one
// engine: the k8s renderer turns it into a Traefik middleware, the gateway's
// waker checks it itself with Allows, and a Docker edition's own proxy can do
// the same. Nothing here knows Traefik.

import (
	"fmt"
	"net/netip"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The choices of AllowMode. The empty value means AllowAnyone: every app
// recorded before the choice existed is public.
const (
	AllowAnyone   = "anyone"
	AllowNetworks = "networks"
	// AllowTunnel is an app reached only through the team's private
	// network: its connectors and its people's VPN devices. It takes no
	// list. Until the server's private-network entrypoint routes it, it
	// is reachable by nobody (fail closed).
	AllowTunnel = "tunnel"
)

// Restricted reports whether mode limits who can reach an app: networks
// and tunnel. Every check of a mode goes through it, so a new limiting
// mode can't be mistaken for anyone.
func Restricted(mode string) bool {
	return mode == AllowNetworks || mode == AllowTunnel
}

// Limits on the list.
const (
	// MaxAllowEntries is the most networks one app may list.
	MaxAllowEntries = 50
	// MaxAllowLabel is the longest label, in characters.
	MaxAllowLabel = 60
)

// AllowEntry is one network that may reach the app: an address or a range
// in CIDR form (203.0.113.0/24, 2001:db8::/48), and the customer's own
// label for it ("Head office").
type AllowEntry struct {
	CIDR  string `json:"cidr"`
	Label string `json:"label,omitempty"`
}

// AllowError is a list the gateway refuses, in words a person can act on.
type AllowError struct{ Msg string }

func (e *AllowError) Error() string { return e.Msg }

func allowErr(format string, args ...any) error {
	return &AllowError{Msg: fmt.Sprintf(format, args...)}
}

// NormalizeAllow checks a mode and its list and returns them as kept:
//
//   - mode is "anyone" (or ""), "networks" or "tunnel"; "" becomes
//     "anyone".
//   - with "tunnel" the list must be empty: only the team's private
//     network reaches the app.
//   - with "anyone" the list must be empty: anyone may reach the app.
//   - with "networks" the list may be empty: then nobody can reach the app
//     until networks are added. An empty list never means public.
//   - each entry is an IPv4 or IPv6 address or range. A single address
//     becomes /32 or /128, a range is cut to its network address
//     (203.0.113.7/24 becomes 203.0.113.0/24), and an IPv4 address written
//     in IPv6 form is kept as IPv4.
//   - 0.0.0.0/0 and ::/0 (and any /0) are refused: they mean everyone, which
//     is "anyone".
//   - at most MaxAllowEntries entries, none twice, labels at most
//     MaxAllowLabel characters of printable text.
func NormalizeAllow(mode string, entries []AllowEntry) (string, []AllowEntry, error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "", AllowAnyone:
		if len(entries) > 0 {
			return "", nil, allowErr("with anyone, every network can reach the app, so it takes no list of networks; choose networks to limit it to the ones listed")
		}
		return AllowAnyone, []AllowEntry{}, nil
	case AllowTunnel:
		if len(entries) > 0 {
			return "", nil, allowErr("an app reached only through your private network takes no list of networks; choose networks to list them instead")
		}
		return AllowTunnel, []AllowEntry{}, nil
	case AllowNetworks:
	default:
		return "", nil, allowErr("who can reach the app is anyone, networks or tunnel, not %q", mode)
	}
	if len(entries) > MaxAllowEntries {
		return "", nil, allowErr("an app can list at most %d networks; this list has %d", MaxAllowEntries, len(entries))
	}
	out := make([]AllowEntry, 0, len(entries))
	seen := map[netip.Prefix]bool{}
	for _, e := range entries {
		p, err := ParseAllowCIDR(e.CIDR)
		if err != nil {
			return "", nil, err
		}
		if seen[p] {
			return "", nil, allowErr("%s is listed twice", p)
		}
		seen[p] = true
		label := strings.TrimSpace(e.Label)
		if utf8.RuneCountInString(label) > MaxAllowLabel {
			return "", nil, allowErr("the label of %s is longer than %d characters", p, MaxAllowLabel)
		}
		for _, r := range label {
			if !unicode.IsPrint(r) {
				return "", nil, allowErr("the label of %s holds a character that cannot be shown", p)
			}
		}
		out = append(out, AllowEntry{CIDR: p.String(), Label: label})
	}
	return AllowNetworks, out, nil
}

// ParseAllowCIDR reads one network address or range, the way
// NormalizeAllow keeps it.
func ParseAllowCIDR(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return netip.Prefix{}, allowErr("a network address is empty; give an address such as 203.0.113.10 or a range such as 203.0.113.0/24")
	}
	var p netip.Prefix
	if strings.Contains(s, "/") {
		q, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, allowErr("%q is not a network address or range; give an address such as 203.0.113.10 or a range such as 203.0.113.0/24", s)
		}
		a := q.Addr()
		bits := q.Bits()
		if a.Is4In6() {
			if bits < 96 {
				return netip.Prefix{}, allowErr("%q mixes IPv4 and IPv6; write the IPv4 range as such, for example 203.0.113.0/24", s)
			}
			a, bits = a.Unmap(), bits-96
		}
		p = netip.PrefixFrom(a.WithZone(""), bits)
	} else {
		a, err := netip.ParseAddr(s)
		if err != nil || a.Zone() != "" {
			return netip.Prefix{}, allowErr("%q is not a network address or range; give an address such as 203.0.113.10 or a range such as 203.0.113.0/24", s)
		}
		a = a.Unmap()
		p = netip.PrefixFrom(a, a.BitLen())
	}
	if !p.IsValid() {
		return netip.Prefix{}, allowErr("%q is not a network address or range", s)
	}
	if p.Bits() == 0 {
		return netip.Prefix{}, allowErr("%s means every network; choose Anyone instead of listing it", p.Masked())
	}
	if min := MinAllowBits(p.Addr()); p.Bits() < min {
		return netip.Prefix{}, allowErr("%s is too wide: it covers a large part of the internet. List ranges of /%d or narrower, or choose Anyone", p.Masked(), min)
	}
	return p.Masked(), nil
}

// MinAllowBits is the widest range a list may hold for addr's family: /8
// for IPv4 and /16 for IPv6. Wider ranges add up to nearly everyone.
func MinAllowBits(addr netip.Addr) int {
	if addr.Is4() {
		return 8
	}
	return 16
}

// AllowsAddr reports whether a client at addr may reach an app with this
// mode and list. Anyone (or "") allows every client; networks allows a
// client only inside one of the listed ranges, so an empty list allows
// nobody; tunnel allows nobody here (its visitors come through the private
// network's own entrypoint, never a public address). An address that does
// not parse is refused. The list is read as NormalizeAllow keeps it; an
// entry that does not parse is skipped.
func AllowsAddr(mode string, entries []AllowEntry, addr string) bool {
	if !Restricted(mode) {
		return true
	}
	if mode == AllowTunnel {
		return false
	}
	a, err := netip.ParseAddr(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	a = a.Unmap().WithZone("")
	for _, e := range entries {
		p, err := netip.ParsePrefix(e.CIDR)
		if err != nil || p.Bits() == 0 {
			continue
		}
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Restricted says the app is not open to every network: only the listed
// networks, or only the team's private network, may reach it.
func (a App) Restricted() bool { return Restricted(a.AllowMode) }

// Allows reports whether a client at addr may reach the app (AllowsAddr).
func (a App) Allows(addr string) bool { return AllowsAddr(a.AllowMode, a.AllowFrom, addr) }

// AllowCIDRs are the app's listed ranges, in order. A tunnel app has
// none, whatever its record holds.
func (a App) AllowCIDRs() []string {
	out := make([]string, 0, len(a.AllowFrom))
	if a.AllowMode == AllowTunnel {
		return out
	}
	for _, e := range a.AllowFrom {
		out = append(out, e.CIDR)
	}
	return out
}

// RoutesAction is the action of an install request that applies an app's
// routes again and nothing else (gateway/network_routes.go,
// engine/routes.go).
const RoutesAction = "routes"

// HasRoutes reports whether an app in state, placed or not, has routes a
// routes request may apply: only a placed app that runs, sleeps or is
// stopped. One waiting for its setup keeps its address held back, and
// the engine refuses it too. The gateway and the engine both ask this.
func HasRoutes(state string, placed bool) bool {
	switch state {
	case "running", "sleeping", "stopped":
		return placed
	}
	return false
}
