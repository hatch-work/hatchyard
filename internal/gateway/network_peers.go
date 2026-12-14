package gateway

// What the machine's tunnel reads from this gateway (netpeers.PeersPath),
// and the member check that keeps people's VPN devices to the team
// (design §10 "Member removal", §11).
//
// People's devices are accepted only while the member list is fresh: the
// tunnel accepts none until the list has been read since this gateway
// started, nor once the last good read is older than peopleReadyFor. A
// read that fails revokes nothing. Connectors are unaffected.

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"sort"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// peersHandler serves netpeers.PeersPath to the holder of the tunnel's
// read token.
func (g *Gateway) peersHandler() http.Handler {
	file := g.net.hashFile
	if file == "" {
		file = netpeers.TokenHashFile
	}
	h := netpeers.PeersHandler(g.NetworkSnapshot, file)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The tunnel calls in-cluster, straight to the gateway: a request
		// that came through Traefik is someone else.
		if r.Header.Get("X-Forwarded-For") != "" {
			writeError(w, http.StatusForbidden, "the private network's devices are read only inside the cluster")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// NetworkSnapshot is the workspace's devices as the tunnel takes them:
// only devices in use that have a key, and the host names of its apps
// reached only through the private network.
func (g *Gateway) NetworkSnapshot(ctx context.Context) (netpeers.Snapshot, error) {
	on, rev, err := g.store.NetworkSettings()
	if err != nil {
		return netpeers.Snapshot{}, err
	}
	peers, err := g.store.TunnelPeers()
	if err != nil {
		return netpeers.Snapshot{}, err
	}
	names, err := g.store.OfficeTargetNames()
	if err != nil {
		return netpeers.Snapshot{}, err
	}
	s := netpeers.Snapshot{Enabled: on, PeopleReady: g.peopleReady(), Rev: rev,
		Devices: []netpeers.Device{}, OfficeTargets: []netpeers.OfficeTarget{}, PrivateNames: []string{}}
	if t := g.net.tunnel.Load(); t != nil {
		s.Workspace = t.ws
	}
	keys := map[string]string{} // connector id -> key
	for _, p := range peers {
		addr, err := netip.ParseAddr(p.Address)
		if p.PublicKey == "" || err != nil {
			continue
		}
		s.Devices = append(s.Devices, netpeers.Device{PublicKey: p.PublicKey, Addr: addr, Kind: p.Kind, Name: p.Name, Version: p.Version})
		if p.Kind == store.PeerConnector {
			keys[p.ID] = p.PublicKey
		}
	}
	for _, t := range names {
		if k, ok := keys[t.Connector]; ok {
			s.OfficeTargets = append(s.OfficeTargets, netpeers.OfficeTarget{Connector: k, Target: t.Target, Name: t.Name})
		}
	}
	if s.PrivateNames, err = g.tunnelHosts(); err != nil {
		return netpeers.Snapshot{}, err
	}
	return s, nil
}

// tunnelHosts are the hosts of the apps reached only through the private
// network, sorted, from the door's cached table.
func (g *Gateway) tunnelHosts() ([]string, error) {
	t := g.buildDoorTable()
	if t == nil {
		return nil, errors.New("the apps could not be read")
	}
	out := []string{}
	for h, e := range t.hosts {
		if e.App.AllowMode == model.AllowTunnel {
			out = append(out, h)
		}
	}
	sort.Strings(out)
	return out, nil
}

// peopleReady reports whether people's devices may be accepted: the
// member list was read since start, within peopleReadyFor.
func (g *Gateway) peopleReady() bool {
	g.net.mu.Lock()
	at := g.net.membersAt
	g.net.mu.Unlock()
	return !at.IsZero() && g.now().Sub(at) < peopleReadyFor
}

// networkMembers reads the team's members, and when: a list the console
// gave within doorMembersTTL. A list kept from before a failed read is a
// failure here.
func (g *Gateway) networkMembers(ctx context.Context) ([]DoorMember, time.Time, error) {
	list, err := g.DoorMembers(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	m := &g.door.members
	m.mu.Lock()
	ok, at := m.ok, m.at
	m.mu.Unlock()
	if !ok || g.now().Sub(at) > doorMembersTTL {
		return nil, time.Time{}, errors.New("the console could not be reached; the member list kept is old")
	}
	return list, at, nil
}

// NetworkTick reads the member list and revokes the VPN devices of anyone
// no longer on the team, made before the list was read. It reports
// whether the list was read.
func (g *Gateway) NetworkTick(ctx context.Context) bool {
	if _, perr := g.store.PruneJoinCodes(g.now().Add(-joinCodeKeep)); perr != nil {
		g.networkLog().WarnContext(ctx, "network: old join codes could not be removed", "err", perr.Error())
	}
	g.pruneUnjoinedConnectors(ctx)
	// While the network is off, or there is no sign-in to read members
	// from, nothing is read: people's devices wait for the next read once
	// it is on.
	on, _, serr := g.store.NetworkSettings()
	if serr != nil || !on || (g.net.members == nil && g.doorClientNow() == nil) {
		g.net.mu.Lock()
		g.net.membersAt = time.Time{}
		g.net.mu.Unlock()
		return false
	}
	read := g.net.members
	if read == nil {
		read = g.networkMembers
	}
	list, at, err := read(ctx)
	if err == nil && len(list) == 0 {
		// A team always has an admin: an empty list is a fault, not
		// everyone leaving.
		err = errors.New("the console gave an empty member list")
	}
	if err != nil {
		g.networkLog().WarnContext(ctx, "network: the team's members could not be read; no VPN device was revoked", "err", err.Error())
		return false
	}
	keep := make(map[string]bool, len(list))
	for _, m := range list {
		keep[itoa64(m.ID)] = true
	}
	revoked, err := g.store.PruneMemberPeers(keep, at, g.now())
	if err != nil {
		g.networkLog().WarnContext(ctx, "network: the VPN devices of people who left could not be revoked", "err", err.Error())
		return false
	}
	for _, p := range revoked {
		g.audit(ctx, "", "network.vpn.prune", `{"device":"`+p.ID+`","member":"`+p.Member+`"}`, StatusOK, "")
	}
	g.net.mu.Lock()
	if at.After(g.net.membersAt) {
		g.net.membersAt = at
	}
	g.net.mu.Unlock()
	return true
}

// pruneUnjoinedConnectors removes the connectors whose join code ended
// unjoinedConnectorKeep ago without being used, so a connector added and
// never started does not stay listed for ever. It runs whether the
// network is on or off.
func (g *Gateway) pruneUnjoinedConnectors(ctx context.Context) {
	now := g.now()
	gone, err := g.store.PruneUnjoinedConnectors(now.Add(-JoinCodeTTL-unjoinedConnectorKeep), now)
	if err != nil {
		g.networkLog().WarnContext(ctx, "network: connectors that never joined could not be removed", "err", err.Error())
		return
	}
	for _, p := range gone {
		g.audit(ctx, "", "network.connector.prune", `{"connector":"`+p.ID+`"}`, StatusOK, "")
	}
}

// RunNetwork checks the members at start and every networkPruneEvery
// until ctx ends; while the list has not been read since start, every
// networkRetryEvery. The tunnel-only apps' routes are looked at every
// networkRetryEvery (NetworkRoutesTick).
func (g *Gateway) RunNetwork(ctx context.Context) {
	var next time.Time
	for {
		if now := time.Now(); !now.Before(next) {
			obs.Safely(ctx, "the private network's member check", func() { g.NetworkTick(ctx) })
			wait := networkPruneEvery
			if !g.peopleReady() {
				wait = networkRetryEvery
			}
			next = now.Add(wait)
		}
		obs.Safely(ctx, "the private network's app routes", func() { g.NetworkRoutesTick(ctx) })
		select {
		case <-ctx.Done():
			return
		case <-time.After(networkRetryEvery):
		}
	}
}
