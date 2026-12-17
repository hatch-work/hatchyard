package cli

// The tunnel's side of the netpeers seam: it reads each workspace's devices
// from that workspace's gateway and applies them to the running tunnel, and
// answers the gateways' questions about the tunnel (info and status).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// tunnelWorkspace is one --workspace: name=<ns>,gateway=<url>,range=<cidr>.
type tunnelWorkspace struct {
	name    string
	gateway string
	block   netip.Prefix
}

// workspaceFlags collects --workspace.
type workspaceFlags []tunnelWorkspace

func (w *workspaceFlags) String() string { return "" }
func (w *workspaceFlags) Set(v string) error {
	var ws tunnelWorkspace
	for _, part := range strings.Split(v, ",") {
		k, val, ok := strings.Cut(part, "=")
		if !ok {
			return fmt.Errorf("--workspace must look like name=<namespace>,gateway=<url>,range=<block>, not %q", v)
		}
		switch k {
		case "name":
			ws.name = val
		case "gateway":
			if !strings.HasPrefix(val, "http://") && !strings.HasPrefix(val, "https://") {
				return fmt.Errorf("--workspace: the gateway %q is not an http address", val)
			}
			ws.gateway = val
		case "range":
			p, err := netip.ParsePrefix(val)
			if err != nil || p.Bits() != tunnel.WorkspaceBits || p != p.Masked() || !tunnel.Range.Contains(p.Addr()) {
				return fmt.Errorf("--workspace: the block %q is not a /%d of %s", val, tunnel.WorkspaceBits, tunnel.Range)
			}
			ws.block = p
		default:
			return fmt.Errorf("--workspace: %q is not one of name, gateway or range", k)
		}
	}
	if ws.name == "" || ws.gateway == "" || !ws.block.IsValid() {
		return fmt.Errorf("--workspace needs a name, a gateway and a range, as in name=<namespace>,gateway=<url>,range=<block>")
	}
	for _, o := range *w {
		if o.name == ws.name {
			return fmt.Errorf("--workspace %s is given twice", ws.name)
		}
		if o.block.Overlaps(ws.block) {
			return fmt.Errorf("--workspace %s and %s share the block %s", o.name, ws.name, ws.block)
		}
	}
	*w = append(*w, ws)
	return nil
}

// deviceSink is what the sync needs from the running tunnel.
type deviceSink interface {
	SetDevice(d tunnel.Device) error
	RemovePeer(pub tunnel.PublicKey) error
	SetPrivateNames(workspace string, names []string)
}

// tunnelPeers applies every workspace's snapshot to the tunnel. A public
// key belongs to the first workspace that listed it: another workspace
// listing the same key is refused, never last-wins, so no gateway can move
// another workspace's device. Once the holder drops the key, the next poll
// of the other may take it.
type tunnelPeers struct {
	sink deviceSink
	log  *slog.Logger
	// self is the tunnel's own public key, which no device may have.
	self tunnel.PublicKey

	mu     sync.Mutex
	owner  map[tunnel.PublicKey]string                   // key -> workspace
	have   map[string]map[tunnel.PublicKey]tunnel.Device // workspace -> applied
	blocks map[string]netip.Prefix
	// good is each workspace's last snapshot read, and when.
	good map[string]goodRead
}

// goodRead is a workspace's last snapshot its gateway gave, and when.
type goodRead struct {
	at   time.Time
	snap netpeers.Snapshot
}

func newTunnelPeers(sink deviceSink, self tunnel.PublicKey, log *slog.Logger, ws []tunnelWorkspace) *tunnelPeers {
	p := &tunnelPeers{sink: sink, self: self, log: log, owner: map[tunnel.PublicKey]string{}, have: map[string]map[tunnel.PublicKey]tunnel.Device{}, blocks: map[string]netip.Prefix{}, good: map[string]goodRead{}}
	for _, w := range ws {
		p.blocks[w.name] = w.block
		p.have[w.name] = map[tunnel.PublicKey]tunnel.Device{}
	}
	return p
}

// apply makes the tunnel hold exactly the devices snap allows for ws:
//   - none while the network is off (Enabled false);
//   - no person device until the gateway has a fresh member list
//     (PeopleReady false); connectors are unaffected;
//   - only addresses inside the workspace's own block.
//
// The workspace's private names follow the same switch.
func (p *tunnelPeers) apply(ws string, snap netpeers.Snapshot) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	block, ok := p.blocks[ws]
	if !ok {
		return fmt.Errorf("the tunnel does not serve workspace %s", ws)
	}
	if snap.Workspace != ws {
		return fmt.Errorf("the gateway of workspace %s answered for workspace %q; nothing was changed", ws, snap.Workspace)
	}
	want := map[tunnel.PublicKey]tunnel.Device{}
	if snap.Enabled {
		for _, d := range snap.Devices {
			pub, err := tunnel.ParsePublicKey(d.PublicKey)
			if err != nil {
				p.log.Warn("tunnel: a device's key is not valid; it is left out", "workspace", ws, "name", d.Name)
				continue
			}
			kind := tunnel.Kind(d.Kind)
			if kind != tunnel.KindConnector && kind != tunnel.KindPerson {
				p.log.Warn("tunnel: a device of an unknown kind is left out", "workspace", ws, "name", d.Name, "kind", d.Kind)
				continue
			}
			if kind == tunnel.KindPerson && !snap.PeopleReady {
				continue
			}
			if !block.Contains(d.Addr) || tunnel.ValidPeerAddr(d.Addr) != nil {
				p.log.Warn("tunnel: a device's address is outside its workspace's block; it is left out", "workspace", ws, "name", d.Name, "addr", d.Addr.String())
				continue
			}
			if pub == p.self {
				p.log.Warn("tunnel: a device has the tunnel's own key; it is left out", "workspace", ws, "name", d.Name)
				continue
			}
			if o, taken := p.owner[pub]; taken && o != ws {
				p.log.Warn("tunnel: a device's key already belongs to another workspace; it is left out",
					"workspace", ws, "holder", o, "name", d.Name, "key", keyPrefix(pub))
				continue
			}
			if _, twice := want[pub]; twice {
				p.log.Warn("tunnel: a workspace lists the same key twice; the first is kept", "workspace", ws, "name", d.Name, "key", keyPrefix(pub))
				continue
			}
			want[pub] = tunnel.Device{PublicKey: pub, Addr: d.Addr, Workspace: ws, Kind: kind, Name: d.Name, Version: d.Version}
		}
	}
	have := p.have[ws]
	var errs []error
	// Removed first, so an address freed by one device can be taken by
	// another in the same snapshot.
	for pub := range have {
		if _, keep := want[pub]; keep {
			continue
		}
		if err := p.sink.RemovePeer(pub); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(have, pub)
		delete(p.owner, pub)
	}
	for pub, d := range want {
		if old, ok := have[pub]; ok && old == d {
			continue
		}
		if err := p.sink.SetDevice(d); err != nil {
			errs = append(errs, fmt.Errorf("device %s: %w", d.Name, err))
			continue
		}
		have[pub] = d
		p.owner[pub] = ws
	}
	if snap.Enabled {
		p.sink.SetPrivateNames(ws, snap.PrivateNames)
	} else {
		p.sink.SetPrivateNames(ws, nil)
	}
	// Office targets: hook. They need the pod-namespace check (the
	// tunnel's SourceAllowed) and a Service per target in the workspace's
	// namespace; until both exist, office listeners refuse everything, so
	// none is opened here.
	return errors.Join(errs...)
}

// poll reads ws's gateway every `every` (netpeers.PollEvery) until ctx
// ends; an unchanged workspace costs a 304.
func (p *tunnelPeers) poll(ctx context.Context, ws string, src netpeers.Source, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		err := p.sync(ctx, ws, src, time.Now())
		if err != nil && ctx.Err() == nil {
			p.log.Warn("tunnel: the workspace's devices could not all be applied", "workspace", ws, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sync reads ws's gateway once, at now, and applies what it gave. A
// failed read keeps what the tunnel holds, so a gateway restart does not
// cut every device off; but once the last good read is
// netpeers.PeopleFreshFor old, the workspace's people are dropped, as the
// gateway itself would no longer vouch for its member list. Its
// connectors stay: an office is not cut off by its gateway being down.
func (p *tunnelPeers) sync(ctx context.Context, ws string, src netpeers.Source, now time.Time) error {
	snap, err := src.Snapshot(ctx)
	if err == nil {
		p.mu.Lock()
		p.good[ws] = goodRead{at: now, snap: snap}
		p.mu.Unlock()
		return p.apply(ws, snap)
	}
	p.mu.Lock()
	last, ok := p.good[ws]
	stale := ok && last.snap.PeopleReady && now.Sub(last.at) >= netpeers.PeopleFreshFor
	if stale {
		last.snap.PeopleReady = false
		p.good[ws] = last
	}
	p.mu.Unlock()
	if !stale {
		return err
	}
	p.log.Warn("tunnel: the workspace's gateway has not been read for a week; its people's VPN devices are no longer accepted until it is", "workspace", ws)
	return errors.Join(err, p.apply(ws, last.snap))
}

// tunnelInfoMux serves netpeers.InfoPath and StatusPath. allowed is the
// pod-namespace check: with one workspace, the NetworkPolicy that admits
// only that workspace's gateway to this port is the check; with more, it
// refuses until the tunnel can tell which namespace a caller is in (hook).
func tunnelInfoMux(srv *tunnel.Server, ws []tunnelWorkspace, endpoint string) *http.ServeMux {
	blocks := map[string]netip.Prefix{}
	for _, w := range ws {
		blocks[w.name] = w.block
	}
	allowed := func(_ netip.AddrPort, name string) bool {
		_, ok := blocks[name]
		return ok && len(blocks) == 1
	}
	info := func(name string) (netpeers.Info, error) {
		b, ok := blocks[name]
		if !ok {
			return netpeers.Info{}, fmt.Errorf("unknown workspace %s", name)
		}
		return netpeers.Info{PublicKey: srv.PublicKey().String(), Range: b, Endpoint: endpoint}, nil
	}
	status := func(name string) ([]netpeers.Status, error) {
		st, err := srv.StatusFor(name)
		if err != nil {
			return nil, err
		}
		return toNetStatus(st), nil
	}
	mux := http.NewServeMux()
	mux.Handle(netpeers.InfoPath, netpeers.InfoHandler(info, allowed))
	mux.Handle(netpeers.StatusPath, netpeers.StatusHandler(status, allowed))
	return mux
}

func toNetStatus(st []tunnel.DeviceStatus) []netpeers.Status {
	out := make([]netpeers.Status, 0, len(st))
	for _, s := range st {
		out = append(out, netpeers.Status{
			Name: s.Name, Address: s.Address, Workspace: s.Workspace, Kind: string(s.Kind), Connected: s.Connected,
			Transport: s.Transport, LastSeen: s.LastSeen, RxBytes: s.RxBytes, TxBytes: s.TxBytes, Version: s.Version,
		})
	}
	return out
}

// keyPrefix is the start of a public key, enough to tell keys apart in a
// log without printing one in full.
func keyPrefix(k tunnel.PublicKey) string { return k.String()[:8] + "..." }
