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
// within connectorOfflineAfter, newest first, at most privateNameMax,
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
		} else if seen.IsZero() || now.Sub(seen) > connectorOfflineAfter {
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

// privateNamesSkip is a workspace a run left as it is, and why: nothing
// is changed, the next run tries again. The sweep logs each reason at most
// once per privateNamesSkipLogEvery per workspace, so a workspace that is
// never brought up to date says why instead of staying silent.
type privateNamesSkip struct{ reason string }

func (e privateNamesSkip) Error() string { return "skipped: " + e.reason }

// Is makes errors.Is(err, errPrivateNamesSkipped) true for any skip.
func (e privateNamesSkip) Is(target error) bool { _, ok := target.(privateNamesSkip); return ok }

// The reasons a workspace's private names are left as they are.
var (
	skipNetworkNotReady = privateNamesSkip{"its server has no private network yet (its release, or no tunnel)"}
	skipNetworkUnread   = privateNamesSkip{"its private network could not be read"}
	skipNoClient        = privateNamesSkip{"the console has no key for its server"}
	skipAppsUnread      = privateNamesSkip{"its apps could not be listed"}
)

// errPrivateNamesSkipped matches every privateNamesSkip (errors.Is).
var errPrivateNamesSkipped = privateNamesSkip{}

// privateNamesSkipLogEvery is how often one workspace's same skip reason
// is logged again.
const privateNamesSkipLogEvery = time.Hour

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
		return skipNetworkNotReady
	}
	nw, err := s.readNetwork(ctx, &in, true)
	if err != nil {
		return skipNetworkUnread
	}
	want, keep := map[string]privateName{}, map[string]bool{}
	if nw.Enabled {
		c, ok := s.installClient(&in)
		if !ok {
			return skipNoClient
		}
		lctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
		apps, err := c.ListApps(lctx)
		cancel()
		if err != nil {
			return skipAppsUnread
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
		var skip privateNamesSkip
		switch {
		case errors.As(err, &skip):
			if s.privNamesSkipNew(o.ID, skip.reason) {
				s.log.InfoContext(ctx, "private names: a workspace's app names were left as they are; tried again in a minute", "order_id", o.ID, "why", skip.reason)
			}
		case err == nil, errors.Is(err, ErrNotFound):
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

// privNamesSkipNew says whether order id's skip reason is due to be logged
// (first time, or not within privateNamesSkipLogEvery), and notes it. Only
// the sweep calls it.
func (s *Server) privNamesSkipNew(id, reason string) bool {
	key := id + " " + reason
	if at, ok := s.privNamesSkipped[key]; ok && s.now().Sub(at) < privateNamesSkipLogEvery {
		return false
	}
	if s.privNamesSkipped == nil {
		s.privNamesSkipped = map[string]time.Time{}
	}
	s.privNamesSkipped[key] = s.now()
	return true
}

// privateReachChanged follows a member's change of how app a is reached
// to mode: when it goes to or from the private network, the app's name
// follows (a run now). On a server the console does not name (one set up
// by hand), no name can follow: the log says so, and the app's reach card
// shows the line to add to the server's DNS.
func (s *Server) privateReachChanged(ctx context.Context, in *Install, a gateway.App, mode string) {
	if mode == a.AllowMode || (mode != client.AllowTunnel && a.AllowMode != client.AllowTunnel) {
		return
	}
	if mode == client.AllowTunnel && s.privateNameZone(in) == "" {
		s.log.InfoContext(ctx, "private names: an app on a server the console does not name went private; its name is not changed, its reach card shows the line to add", "install_row", in.ID, "app", a.ID)
	}
	s.kickPrivateNames()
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
