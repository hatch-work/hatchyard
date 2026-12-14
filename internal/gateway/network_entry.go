package gateway

// Who may reach an app through the waker and the door (waker.go, door.go).
// For every mode but tunnel it is model.AllowsAddr on the client address.
// A tunnel-only app answers a request only when both hold: it came in by
// the private network's entrypoint (netpeers.EntryHeader is
// netpeers.EntryTunnel; Traefik's other entrypoints delete the header), and
// its client address is in this workspace's block, as the tunnel says
// (Info.Range, kept for a while). When the block can't be read, nobody is
// let in. Other modes never look at the header.

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/netpeers"
)

// How long the workspace's block is kept, and how long a failed read of it
// stands before the tunnel is asked again.
const (
	tunnelRangeTTL     = 5 * time.Minute
	tunnelRangeFailTTL = 10 * time.Second
)

// tunnelRange is a read of the workspace's block: zero Prefix when it
// failed.
type tunnelRange struct {
	p  netip.Prefix
	at time.Time
}

// rangeCache keeps the last read; it lives in networkState.
type rangeCache = atomic.Pointer[tunnelRange]

// reachAllowed reports whether request r may reach an app with this mode
// and list through the waker or the door.
func (g *Gateway) reachAllowed(r *http.Request, mode string, from []AllowEntry) bool {
	if mode != model.AllowTunnel {
		return model.AllowsAddr(mode, from, clientAddr(r))
	}
	if r.Header.Get(netpeers.EntryHeader) != netpeers.EntryTunnel {
		return false
	}
	block, ok := g.workspaceBlock(r.Context())
	if !ok {
		return false
	}
	a, err := netip.ParseAddr(strings.TrimSpace(clientAddr(r)))
	if err != nil {
		return false
	}
	return block.Contains(a.Unmap().WithZone(""))
}

// workspaceBlock is the workspace's block of the private network, from the
// tunnel (cached); false when it can't be read.
func (g *Gateway) workspaceBlock(ctx context.Context) (netip.Prefix, bool) {
	now := g.now()
	if c := g.net.block.Load(); c != nil {
		ttl := tunnelRangeTTL
		if !c.p.IsValid() {
			ttl = tunnelRangeFailTTL
		}
		if now.Sub(c.at) < ttl {
			return c.p, c.p.IsValid()
		}
	}
	info, _, err := g.tunnelInfo(ctx)
	p := netip.Prefix{}
	if err == nil {
		p = info.Range
	}
	g.net.block.Store(&tunnelRange{p: p, at: now})
	return p, p.IsValid()
}
