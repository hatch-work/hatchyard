package gateway

import (
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/netpeers"
)

// A tunnel-only app is reached through the waker and the door only with
// the tunnel entrypoint's header and from the workspace's own block; other
// modes never look at the header.
func TestReachAllowedTunnelEntry(t *testing.T) {
	list := []AllowEntry{{CIDR: "203.0.113.0/24"}}
	cases := []struct {
		name     string
		mode     string
		from     []AllowEntry
		header   string
		addr     string
		infoDown bool
		want     bool
	}{
		{"tunnel, header, in range", model.AllowTunnel, nil, netpeers.EntryTunnel, "100.96.5.7", false, true},
		{"tunnel, no header", model.AllowTunnel, nil, "", "100.96.5.7", false, false},
		{"tunnel, other header value", model.AllowTunnel, nil, "websecure", "100.96.5.7", false, false},
		{"tunnel, another team's block", model.AllowTunnel, nil, netpeers.EntryTunnel, "100.96.6.7", false, false},
		{"tunnel, a public address", model.AllowTunnel, nil, netpeers.EntryTunnel, "203.0.113.9", false, false},
		{"tunnel, info unavailable", model.AllowTunnel, nil, netpeers.EntryTunnel, "100.96.5.7", true, false},
		{"networks, header, listed", model.AllowNetworks, list, netpeers.EntryTunnel, "203.0.113.9", false, true},
		{"networks, header, from the block", model.AllowNetworks, list, netpeers.EntryTunnel, "100.96.5.7", false, false},
		{"networks, no header, listed", model.AllowNetworks, list, "", "203.0.113.9", false, true},
		{"anyone, header", model.AllowAnyone, nil, netpeers.EntryTunnel, "198.51.100.1", false, true},
		{"anyone, no header", model.AllowAnyone, nil, "", "198.51.100.1", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newNetHarness(t)
			if c.infoDown {
				h.tun.infoErr = errors.New("down")
			}
			r := httptest.NewRequest("GET", "https://wiki.team-a.example.test/", nil)
			r.RemoteAddr = "10.42.0.9:5555" // Traefik's pod
			r.Header.Set("X-Forwarded-For", c.addr)
			if c.header != "" {
				r.Header.Set(netpeers.EntryHeader, c.header)
			}
			if got := h.g.reachAllowed(r, c.mode, c.from); got != c.want {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

// The block is kept for a while; a failed read is retried soon, and until
// then nobody is let in.
func TestWorkspaceBlockCache(t *testing.T) {
	h := newNetHarness(t)
	h.tun.infoErr = errors.New("down")
	if _, ok := h.g.workspaceBlock(t.Context()); ok {
		t.Fatal("a block without the tunnel")
	}
	h.tun.infoErr = nil
	if _, ok := h.g.workspaceBlock(t.Context()); ok {
		t.Fatal("the failure was not kept for a moment")
	}
	h.advance(tunnelRangeFailTTL)
	if p, ok := h.g.workspaceBlock(t.Context()); !ok || p.String() != "100.96.5.0/24" {
		t.Fatalf("%v %v", p, ok)
	}
	h.tun.infoErr = errors.New("down")
	h.advance(time.Minute)
	if _, ok := h.g.workspaceBlock(t.Context()); !ok {
		t.Fatal("the block was not kept")
	}
}
