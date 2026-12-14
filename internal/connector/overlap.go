package connector

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sort"
	"strings"

	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// overlapWarning names the local networks that use part of the private
// network's range, in plain words, or is empty when there are none.
func overlapWarning(local []netip.Prefix) string {
	seen := map[netip.Prefix]bool{}
	var hits []string
	for _, p := range local {
		p = p.Masked()
		// A default route covers everything and says nothing about a clash.
		if p.Bits() == 0 || !p.Addr().Is4() || seen[p] || !p.Overlaps(tunnel.Range) {
			continue
		}
		seen[p] = true
		hits = append(hits, p.String())
	}
	if len(hits) == 0 {
		return ""
	}
	sort.Strings(hits)
	return fmt.Sprintf("This machine already uses addresses in %s, the range Hatchyard's private network uses (%s). "+
		"Another VPN or your internet provider may be using it. The connector still works, but if your apps "+
		"don't open through it, turn off the other VPN on this machine or tell Hatchyard support.",
		tunnel.Range, strings.Join(hits, ", "))
}

// localPrefixes lists this machine's interface networks and, on Linux, its
// routes. Elsewhere only interface addresses are checked: the connector
// mostly runs in Docker on Linux, and on Windows and macOS a clashing VPN
// shows up as an interface address too.
func localPrefixes() []netip.Prefix {
	var out []netip.Prefix
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if p, err := netip.ParsePrefix(n.String()); err == nil {
					out = append(out, p)
				}
			}
		}
	}
	if raw, err := os.ReadFile("/proc/net/route"); err == nil {
		out = append(out, parseProcRoute(string(raw))...)
	}
	return out
}

// parseProcRoute reads Linux's /proc/net/route: destination and mask in
// little-endian hex.
func parseProcRoute(raw string) []netip.Prefix {
	var out []netip.Prefix
	for i, line := range strings.Split(raw, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 8 {
			continue
		}
		dst, ok1 := leHexAddr(f[1])
		mask, ok2 := leHexAddr(f[7])
		if !ok1 || !ok2 {
			continue
		}
		m := mask.As4()
		bits, _ := net.IPMask(m[:]).Size()
		out = append(out, netip.PrefixFrom(dst, bits))
	}
	return out
}

func leHexAddr(s string) (netip.Addr, bool) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 4 {
		return netip.Addr{}, false
	}
	var a [4]byte
	binary.BigEndian.PutUint32(a[:], binary.LittleEndian.Uint32(b))
	return netip.AddrFrom4(a), true
}
