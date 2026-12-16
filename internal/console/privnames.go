package console

// Private app names: an app reached only through the team's private
// network (allow_mode tunnel) on a workspace the console names gets its
// own A records, <app>.<slug>.<domain>, pointing at its team's office
// connectors' addresses in the office. An office browser then opens it by
// name, and the workspace's *.<slug> wildcard (the server's public
// address) no longer catches the name. Design:
// docs/superpowers/specs/2026-12-15-private-app-names-design.md.
//
// reconcilePrivateNames works out the wanted records from the network and
// the apps, then, under namesMu, makes what is missing and deletes what is
// left over, by the ids stored in dns_records (app = the app's id). It
// runs every privateNamesEvery, and soon after a member changes how an app
// is reached (kickPrivateNames).

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	// privateNameOfflineAfter is how long after a connector was last seen
	// its office address still counts: a short drop keeps the name.
	privateNameOfflineAfter = 5 * time.Minute
	// privateNameMax is the most office addresses one app name points at.
	privateNameMax = 3
	// privateNameTTL is the records' TTL, in seconds: a change is felt
	// within about a minute.
	privateNameTTL = 60
	// privateNamesEvery is how often every named workspace's private
	// names are checked.
	privateNamesEvery = time.Minute
	// privateNamesTimeout bounds one workspace's reconcile.
	privateNamesTimeout = 30 * time.Second
)

// privateNamesMigration keeps, with each stored record, the private app it
// names ("" for the workspace's own records) and the address it points
// at, so a reconcile knows what to keep without listing the zone.
const privateNamesMigration = `
ALTER TABLE dns_records ADD COLUMN app TEXT NOT NULL DEFAULT '';
ALTER TABLE dns_records ADD COLUMN data TEXT NOT NULL DEFAULT '';
`

// privateNameTargets are the office addresses a private app's name points
// at, from the team's connectors at now: connectors connected, or seen
// within privateNameOfflineAfter, newest first, at most privateNameMax,
// each address once. Only a private IPv4 address counts: a connector's
// report never puts a public address, or anything else, in the zone.
func privateNameTargets(conns []client.Device, now time.Time) []string {
	type cand struct {
		ip   string
		seen time.Time
	}
	var cs []cand
	for _, d := range conns {
		ip, err := netip.ParseAddr(d.LANAddress)
		if err != nil || !ip.Is4() || !ip.IsPrivate() {
			continue
		}
		seen := d.LastSeen
		if d.Connected {
			seen = now
		} else if seen.IsZero() || now.Sub(seen) > privateNameOfflineAfter {
			continue
		}
		cs = append(cs, cand{ip.String(), seen})
	}
	slices.SortStableFunc(cs, func(a, b cand) int { return b.seen.Compare(a.seen) })
	var out []string
	for _, c := range cs {
		if len(out) == privateNameMax {
			break
		}
		if !slices.Contains(out, c.ip) {
			out = append(out, c.ip)
		}
	}
	return out
}

// privateNameOf is the record name of host on workspace slug under
// domain: "<app>.<slug>" when host is exactly one label under
// <slug>.<domain> (dnsRecordName's shape), else "".
func privateNameOf(host, slug, domain string) string {
	label, ok := strings.CutSuffix(strings.ToLower(host), "."+slug+"."+domain)
	if !ok || strings.Contains(label, ".") {
		return ""
	}
	name := label + "." + slug
	if !dnsRecordName.MatchString(name) {
		return ""
	}
	return name
}

// isPrivateApp says a is reached only through the private network and is
// not removed.
func isPrivateApp(a gateway.App) bool {
	return a.AllowMode == client.AllowTunnel && !appGone(a.State) && isInstallID(a.ID)
}

// privateNamesWanted are the records the workspace's private apps want:
// for each record name, its app and the addresses. keep lists the names
// of private apps with no address to point at: their records stay as they
// are (the wildcard's public answer would say less than "not connected").
func privateNamesWanted(apps []gateway.App, slug, domain string, targets []string) (want map[string]privateName, keep map[string]bool) {
	want, keep = map[string]privateName{}, map[string]bool{}
	for _, a := range apps {
		if !isPrivateApp(a) {
			continue
		}
		for _, h := range a.Hosts {
			name := privateNameOf(h, slug, domain)
			if name == "" {
				continue
			}
			if len(targets) == 0 {
				keep[name] = true
				continue
			}
			want[name] = privateName{App: a.ID, Addrs: targets}
		}
	}
	return want, keep
}

// privateName is one wanted name: its app and the addresses.
type privateName struct {
	App   string
	Addrs []string
}

// planPrivateNames compares the stored app records with the wanted ones:
// what to delete (stored, not wanted and not kept) and what to make
// (wanted, not stored). The workspace's own records are never touched.
func planPrivateNames(stored []DNSRecord, want map[string]privateName, keep map[string]bool, domain string) (del, add []DNSRecord) {
	have := map[string]bool{}
	for _, r := range stored {
		if r.App == "" {
			continue
		}
		w, wanted := want[r.Name]
		ok := r.Domain == domain && r.Type == "A" && (keep[r.Name] || wanted && w.App == r.App && slices.Contains(w.Addrs, r.Data))
		key := r.Name + " " + r.Data
		if !ok || have[key] {
			del = append(del, r) // not wanted, or a second row of one record
			continue
		}
		have[key] = true
	}
	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		w := want[name]
		for _, ip := range w.Addrs {
			if !have[name+" "+ip] {
				add = append(add, DNSRecord{Type: "A", Name: name, Data: ip, TTL: privateNameTTL, App: w.App})
			}
		}
	}
	return del, add
}

// errPrivateNamesSkipped is a workspace whose network or apps could not
// be read: nothing is changed, the next run tries again.
var errPrivateNamesSkipped = errors.New("the workspace's private network or apps could not be read")

// reconcilePrivateNames brings order o's private app records in line with
// its network and apps. A workspace whose release has no network, or
// whose network could not be read, is left as it is; a network that is
// off wants no records.
func (s *Server) reconcilePrivateNames(ctx context.Context, o namedOrder) error {
	n := s.liveNames()
	if n == nil {
		return errNamesOff
	}
	in, err := s.store.Install(o.TeamID, o.InstallRow)
	if err != nil {
		return err
	}
	if !s.networkReady(ctx, &in) {
		return errPrivateNamesSkipped
	}
	nw, err := s.readNetwork(ctx, &in, true)
	if err != nil {
		return errPrivateNamesSkipped
	}
	want, keep := map[string]privateName{}, map[string]bool{}
	if nw.Enabled {
		c, ok := s.installClient(&in)
		if !ok {
			return errPrivateNamesSkipped
		}
		lctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
		apps, err := c.ListApps(lctx)
		cancel()
		if err != nil {
			return errPrivateNamesSkipped
		}
		want, keep = privateNamesWanted(apps, o.Slug, n.Domain, privateNameTargets(nw.Connectors, s.now()))
	}
	s.namesMu.Lock()
	defer s.namesMu.Unlock()
	// Read the order again under the lock, as ensureRecords does: a delete
	// that came in meanwhile has dropped its records, and nothing may
	// make them again.
	cur, err := s.store.AnyOrder(o.ID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if cur.State != orderReady {
		want, keep = nil, nil // only deletes
	}
	stored, err := s.store.DNSRecords(o.ID)
	if err != nil {
		return err
	}
	del, add := planPrivateNames(stored, want, keep, n.Domain)
	// Each write has doTimeout of its own, not what is left of ctx: a
	// create cut short after DigitalOcean took it would leave a record
	// whose id is never stored. A run whose ctx ended stops between writes.
	write := func(f func(context.Context) error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), doTimeout)
		defer cancel()
		return f(wctx)
	}
	// Adds first: a name is never left with no record of its own between
	// a delete and the add replacing it (the wildcard would answer with
	// the server's public address). The first failed add stops the run.
	for _, r := range add {
		if err := write(func(c context.Context) error { return s.addStoredRecord(c, n, o.ID, r) }); err != nil {
			return err
		}
	}
	var first error
	for _, r := range del {
		if r.Domain != n.Domain {
			continue // under another zone: dropRecords' errDomainChanged keeps the server
		}
		if err := write(func(c context.Context) error { return s.removeStoredRecord(c, n, r) }); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// sweepPrivateNames reconciles every named workspace's private names,
// one at a time.
func (s *Server) sweepPrivateNames(ctx context.Context) {
	if s.liveNames() == nil {
		return
	}
	orders, err := s.store.namedOrders()
	if err != nil {
		s.log.ErrorContext(ctx, "private names: the named workspaces could not be listed", "err", err)
		return
	}
	for _, o := range orders {
		if ctx.Err() != nil {
			return
		}
		octx, cancel := context.WithTimeout(ctx, privateNamesTimeout)
		err := s.reconcilePrivateNames(octx, o)
		cancel()
		switch {
		case err == nil, errors.Is(err, errPrivateNamesSkipped), errors.Is(err, ErrNotFound):
		default:
			s.log.WarnContext(ctx, "private names: a workspace's app names could not be brought up to date; tried again in a minute", "order_id", o.ID, "err", err)
		}
	}
}

// RunPrivateNames runs sweepPrivateNames at start, every
// privateNamesEvery and soon after kickPrivateNames, until ctx ends.
func (s *Server) RunPrivateNames(ctx context.Context) {
	t := time.NewTicker(privateNamesEvery)
	defer t.Stop()
	for {
		s.sweepPrivateNames(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.privNamesKick:
		}
	}
}

// kickPrivateNames asks RunPrivateNames for a run now: a member changed
// how an app is reached. A kick while one is waiting is the same kick.
func (s *Server) kickPrivateNames() {
	select {
	case s.privNamesKick <- struct{}{}:
	default:
	}
}

// privateNameZone is the workspace slug the console names install row in
// under, or "" when it names none (names off, or not a server it ordered).
func (s *Server) privateNameZone(in *Install) string {
	if s.liveNames() == nil {
		return ""
	}
	o, err := s.store.namedOrderOf(in.ID)
	if err != nil {
		return ""
	}
	return o.Slug
}

// privatePointLines are the reach card's lines for private app a's hosts
// the console does not name: "Point <host> at <office address> in your
// DNS." Empty when no connector has an office address to point at.
func (s *Server) privatePointLines(ctx context.Context, in *Install, a gateway.App) []string {
	if !isPrivateApp(a) || !s.networkReady(ctx, in) {
		return nil
	}
	n, err := s.readNetwork(ctx, in, true)
	if err != nil || !n.Enabled {
		return nil
	}
	targets := privateNameTargets(n.Connectors, s.now())
	if len(targets) == 0 {
		return nil
	}
	slug, domain := s.privateNameZone(in), ""
	if names := s.liveNames(); names != nil {
		domain = names.Domain
	}
	var out []string
	seen := map[string]bool{}
	for _, h := range slices.Concat(a.Hosts, a.ExtraHosts) {
		h = strings.ToLower(h)
		if seen[h] || slug != "" && privateNameOf(h, slug, domain) != "" {
			continue
		}
		seen[h] = true
		out = append(out, privatePointText(h, targets[0]))
	}
	return out
}

// privatePointText is the line for one host the team points itself.
func privatePointText(host, addr string) string {
	return "Point " + host + " at " + addr + " in your DNS, so your office opens it by name."
}
