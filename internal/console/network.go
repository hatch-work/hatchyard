package console

// Private network (design: 2026-12-14 private network connector, §3.6,
// §10 "Owner request" and §11): a team's connectors in its offices and
// its people's VPN devices reach the apps it keeps private, and those apps
// reach office systems through a connector. Each server's gateway holds
// it all (client.Network); the console draws it and sends the changes.
//
// Deny by default, as the gateway does: until a team admin turns the
// network on for a server (Team & invites → Private network, with a
// recent sign-in), no tab, badge, choice or indicator shows anywhere. The
// sidebar, the header and the Apps list never call a gateway: they read
// install_network, the state the console last read or set, which starts
// off.
//
// Roles: team admins turn it on or off, add and remove connectors and name
// office systems; every member gets their own VPN setup and revokes their
// own devices; admins see and revoke everyone's. A site admin viewing an
// account only reads (viewas.go refuses every change).
//
// Secrets: a person's VPN setup holds the device's private key, and a
// connector's join code lets one machine in. The gateway answers each
// once. The console never stores, logs or audits either, and sends each
// only in the answer to the POST that made it (Cache-Control: no-store,
// like every console page): the VPN file as a data: link and a QR code
// drawn here, so no second request can fetch it and nothing waits on the
// console's side to be taken. Reloading that answer asks the browser to
// send the form again, which makes another device, never shows this one.
//
// Acting (the change queue): the person's calls go as the
// signed-in member ("acting: member"); the console's own work goes as the
// operator ("acting: operator"). The gateway takes the VPN device's owner
// from acting, never from a field.

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// networkMigration keeps each server's private network state as the
// console last read or set it, for the pages that must not call a gateway
// (the sidebar, the header, the Apps list): install_network is whether it
// is on (no row: off), install_network_vpn the members with a VPN device
// on it and whether one of theirs is connected.
const networkMigration = `
CREATE TABLE install_network (
  install_id TEXT PRIMARY KEY REFERENCES installs(id) ON DELETE CASCADE,
  enabled    INTEGER NOT NULL CHECK (enabled IN (0, 1)),
  read_at    TEXT NOT NULL
);
CREATE TABLE install_network_vpn (
  install_id TEXT NOT NULL REFERENCES installs(id) ON DELETE CASCADE,
  account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
  connected  INTEGER NOT NULL CHECK (connected IN (0, 1)),
  PRIMARY KEY (install_id, account_id)
);
`

// The words the pages, the header and console.js use (one place).
const (
	netTitle         = "Private network"
	netConnected     = "Connected"
	netNotConnected  = "Not connected"
	netFastPath      = "fast path"
	netFallback      = "fallback"
	netVPNConnected  = "VPN connected"
	netVPNNot        = "VPN not connected"
	netPrivateBadge  = "Private"
	netReachChoice   = "Only through your network"
	netJoinLife      = "1 hour"
	netNoDevicesText = "Add a connector or get a VPN setup on the Private network page first: until one exists, nobody could reach the app."
	netOffText       = "The private network is off for this workspace. A team admin turns it on under Team & invites, Private network."
	// netRestartText is the Private network page on a server whose
	// release has the network but whose tunnel is not set up yet.
	netRestartText   = "Your server needs a short restart to turn this on. We'll arrange a time with you."
	netOldText       = "This workspace's Hatchyard version has no private network yet. A team admin can upgrade it in Workspace settings."
	netUnreachText   = "The workspace could not be reached right now. Nothing was changed. Try again in a minute."
	netNameMax       = 60
	netDownloadName  = "hatchyard-vpn.conf"
	netDefaultDevice = "My laptop"
	netReadFailText  = "The workspace could not be reached right now. Try again in a minute."
	netRowFailText   = "Could not be reached right now. Try again in a minute."
	netListStaleText = "The list below could not be refreshed just now; reload the page in a minute to see it."
	// The setup card alone names the app people install (owner, 12-14).
	netAppPhone = "On a phone: scan this with the WireGuard app."
	netAppFile  = "On a computer: download the file, then open it in the WireGuard app."
	netAppFree  = "The WireGuard app is free, for phones and for computers."
	// netConnectorWhere says where a connector runs, on the add form and
	// the join card: at the network level, never a person's computer
	// (owner, 12-16).
	netConnectorWhere = "Run it on a Linux machine or VM on your office network that stays on, such as a small server: it uses that machine's network, and ports 443 and 80 must be free there. A laptop or desktop with Docker Desktop does not work, because Docker Desktop keeps containers off the office network."
	netOnceUsedVPN    = "This VPN setup was already made. Revoke it below if you did not keep it."
	netOnceUsedJoin   = "This connector was already added. Remove it below if you did not keep its join code."
	netOnceStale      = "The form is out of date. Reload the page and try again. Nothing was changed."
	netOnceFull       = "Try again in a few minutes." // the cap frees as values age out (netOnceLife)
	netMaybeMade      = "We could not tell whether it was made. Check the list below before trying again."
	// netLockedText is an app already reached only through the network on
	// a server whose release does not have it (or is not known): it stays
	// private.
	netLockedText    = "It stays reachable only through your network. Its network settings can't be changed until this server is updated."
	netOffConfirmPre = "Turning it off leaves these apps reachable by nobody until it is on again: "
	netOffConfirmAny = "Apps set to Only through your network become reachable by nobody until it is on again. Their list could not be read just now."
	// reachPrivateValue is the Who can reach it form's value for the
	// choice (client.AllowTunnel is the gateway's).
	reachPrivateValue = "private"
	// netMoveOutRefusal refuses adding a network to an app reached only
	// through the network without choosing Only these networks.
	netMoveOutRefusal = "Adding a network moves this app out of " + netReachChoice + ". Tick Move it to Only these networks to do that. Nothing was changed."
)

// netWays are the three ways people reach a private app, in order, said
// before Get my VPN setup. Only the last names the app to install, as the
// setup card does (owner, 12-14).
var netWays = [3]string{
	"In the office: nothing to install; the app's address opens through your connector.",
	"You already have your own VPN into the office: connect to it, and it works the same way.",
	"Neither: install the free WireGuard app and use the setup this page gives you: a code to scan on a phone, a file on a computer.",
}

// The page's count line under its intro, such as "2 connectors, 1
// connected · 2 VPN devices" (netCountLine), and the words of its
// disclosures.
const (
	netCountConnector  = "connector"
	netCountConnectors = "connectors"
	netCountConnected  = "connected"
	netCountDevice     = "VPN device"
	netCountDevices    = "VPN devices"
	netWaysSummary     = "How people connect"
	netRenameSummary   = "Rename"
)

// netCountLine is the page's count line: the connectors, how many are
// connected when there are any, and the VPN devices the viewer sees.
func netCountLine(connectors, connected, devices int) string {
	plural := func(n int, one, many string) string {
		if n == 1 {
			return "1 " + one
		}
		return strconv.Itoa(n) + " " + many
	}
	line := plural(connectors, netCountConnector, netCountConnectors)
	if connectors > 0 {
		line += ", " + strconv.Itoa(connected) + " " + netCountConnected
	}
	return line + " · " + plural(devices, netCountDevice, netCountDevices)
}

// netMoveOutText is the reach card's line on app name, reached only
// through the network, above adding a network: that moves it and opens it
// to those ranges.
func netMoveOutText(name string) string {
	return "Choosing Only these networks moves " + name + " out of " + netReachChoice + " and lets those network ranges reach it from the internet."
}

// netReadTTL is how long a read of a server's network serves the header's
// polls and the app pages; a change drops it.
const netReadTTL = 20 * time.Second

// netIndicatorEvery is how often console.js asks for the header's VPN
// state, in seconds.
const netIndicatorEvery = 30

// --- the console's copy of each server's state ---

// networkOn says the console last saw the private network on for install
// row id. No row, or a failed read, is off.
func (s *Store) networkOn(id string) bool {
	var on int
	if err := s.db.QueryRow(`SELECT enabled FROM install_network WHERE install_id = ?`, id).Scan(&on); err != nil {
		return false
	}
	return on == 1
}

// vpnOf says account has a VPN device on install row id, as last read, and
// whether one of them is connected. Off is no device.
func (s *Store) vpnOf(id string, account int64) (has, connected bool) {
	var c int
	err := s.db.QueryRow(`SELECT v.connected FROM install_network_vpn v JOIN install_network n ON n.install_id = v.install_id
		WHERE v.install_id = ? AND v.account_id = ? AND n.enabled = 1`, id, account).Scan(&c)
	if err != nil {
		return false, false
	}
	return true, c == 1
}

// noteNetwork records n, read at at, for install rows ids (every row of
// one server): whether it is on, and whose VPN devices it has.
func (s *Store) noteNetwork(ids []string, n client.Network, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if err := noteNetworkIn(tx, id, n, at); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func noteNetworkIn(tx *sql.Tx, id string, n client.Network, at time.Time) error {
	if _, err := tx.Exec(`INSERT INTO install_network (install_id, enabled, read_at) VALUES (?, ?, ?)
		ON CONFLICT (install_id) DO UPDATE SET enabled = excluded.enabled, read_at = excluded.read_at`, id, boolInt(n.Enabled), ts(at)); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM install_network_vpn WHERE install_id = ?`, id); err != nil {
		return err
	}
	if n.Enabled {
		people := map[int64]bool{}
		for _, d := range n.People {
			if acct, err := strconv.ParseInt(d.Member, 10, 64); err == nil && acct > 0 {
				people[acct] = people[acct] || d.Connected
			}
		}
		for acct, conn := range people {
			// Only an account the console has: the gateway's word names it.
			if _, err := tx.Exec(`INSERT INTO install_network_vpn (install_id, account_id, connected) SELECT ?, id, ? FROM accounts WHERE id = ?`,
				id, boolInt(conn), acct); err != nil {
				return err
			}
		}
	}
	return nil
}

// noteNetworkOn records only that the network is on or off for install
// rows ids (every row of one server): what the console just set.
func (s *Store) noteNetworkOn(ids []string, on bool, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.Exec(`INSERT INTO install_network (install_id, enabled, read_at) VALUES (?, ?, ?)
			ON CONFLICT (install_id) DO UPDATE SET enabled = excluded.enabled, read_at = excluded.read_at`, id, boolInt(on), ts(at)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- reading a server's network ---

// netReads holds each server's last network read for netReadTTL.
type netReads struct {
	mu sync.Mutex
	m  map[string]netRead
}

type netRead struct {
	at  time.Time
	n   client.Network
	err error
}

func (c *netReads) get(id string, now time.Time) (netRead, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.m[id]
	if !ok || now.Sub(r.at) >= netReadTTL || now.Before(r.at) {
		return netRead{}, false
	}
	return r, true
}

func (c *netReads) put(id string, r netRead) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]netRead{}
	}
	c.m[id] = r
}

func (c *netReads) drop(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, id)
}

// readNetwork reads in's network from its gateway and records what it
// says; cached says a read from the last netReadTTL will do.
func (s *Server) readNetwork(ctx context.Context, in *Install, cached bool) (client.Network, error) {
	now := s.now()
	if !s.networkReady(ctx, in) {
		return client.Network{}, errNetworkTooOld
	}
	if cached {
		if r, ok := s.netReads.get(in.ID, now); ok {
			return r.n, r.err
		}
	}
	c, ok := s.installClient(in)
	if !ok {
		return client.Network{}, errKeyUnopened
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	n, err := c.Network(ctx) // a read: no acting (observers may too)
	if err == nil {
		n = s.revokeLeavers(ctx, in, c, n)
	}
	switch {
	case err == nil:
		s.noteStack(ctx, in, func(ids []string) error { return s.store.noteNetwork(ids, n, now) })
		s.noteNetworkProblems(ctx, in, n)
	case client.StatusCode(err) == http.StatusNotFound:
		// A gateway without the routes has no network: off.
		s.noteStack(ctx, in, func(ids []string) error { return s.store.noteNetwork(ids, client.Network{}, now) })
		s.noteNetworkProblems(ctx, in, client.Network{})
	}
	s.netReads.put(in.ID, netRead{at: now, n: n, err: err})
	return n, err
}

// noteStack records what put writes for every install row of in's team
// that is the same server as in (stackIdentity, as dedupeStacks): two
// members who each added the server see the same state.
func (s *Server) noteStack(ctx context.Context, in *Install, put func(ids []string) error) {
	ids := []string{in.ID}
	if ins, err := s.store.ListInstalls(in.TeamID); err == nil {
		me := s.stackIdentity(*in)
		for _, o := range ins {
			if o.ID != in.ID && s.stackIdentity(o) == me {
				ids = append(ids, o.ID)
			}
		}
	}
	if err := put(ids); err != nil {
		s.log.ErrorContext(ctx, "a server's private network state could not be recorded", "install", in.ID, "err", err)
	}
	for _, id := range ids[1:] {
		s.netReads.drop(id)
	}
}

// Leaver revoke safeguard: one read revokes none when it would take more
// than this many of a server's person devices, or more than half of them
// on a server with more than leaverSmallServer (leaverHalfRule).
const leaverRevokeMax = 5

// leaverSmallServer is the most person devices a server can have for its
// only VPN users leaving to be no mass revoke: the half rule does not
// apply there (leaverHalfRule).
const leaverSmallServer = 2

// leaverHalfRule reports whether revoking count of all person devices
// would take more than half of a server's, on a server with more than
// leaverSmallServer: one with fewer, whose only users left, is not a
// sign of a wrong member list.
func leaverHalfRule(count, all int) bool {
	return all > leaverSmallServer && 2*count > all
}

// leaverBudgetSpan is how long the leaver revoke's budget and its hold
// after a trip last.
const leaverBudgetSpan = 24 * time.Hour

// Answers of leaverBudget.reserve.
const (
	budgetOK = iota
	budgetHeld
	budgetTripped
	budgetSpent
)

// leaverBudget limits the leaver revoke per server (install id and
// address), in memory: at most leaverRevokeMax devices in any
// leaverBudgetSpan across reads, and none for leaverBudgetSpan after one
// read would take too many at once. The member drop sweep's revokes of
// recorded removals are not counted.
type leaverBudget struct {
	mu    sync.Mutex
	held  map[string]time.Time   // until when
	spent map[string][]time.Time // one per device revoked
}

// reserve books count of devices (of all) on server at now, or says why
// not.
func (b *leaverBudget) reserve(server string, count, all int, now time.Time) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held == nil {
		b.held, b.spent = map[string]time.Time{}, map[string][]time.Time{}
	}
	if until, ok := b.held[server]; ok {
		if now.Before(until) {
			return budgetHeld
		}
		delete(b.held, server)
	}
	if count > leaverRevokeMax || leaverHalfRule(count, all) {
		b.held[server] = now.Add(leaverBudgetSpan)
		return budgetTripped
	}
	recent := slices.DeleteFunc(b.spent[server], func(at time.Time) bool { return now.Sub(at) >= leaverBudgetSpan })
	if len(recent)+count > leaverRevokeMax {
		b.spent[server] = recent
		return budgetSpent
	}
	for range count {
		recent = append(recent, now)
	}
	b.keep(server, recent)
	return budgetOK
}

// keep records server's bookings, and forgets a server with none.
func (b *leaverBudget) keep(server string, recent []time.Time) {
	if len(recent) == 0 {
		delete(b.spent, server)
		return
	}
	b.spent[server] = recent
}

// refund gives back n devices booked on server that were not revoked.
func (b *leaverBudget) refund(server string, n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.spent == nil {
		return
	}
	s := b.spent[server]
	b.keep(server, s[:max(0, len(s)-n)])
}

// consoleOwn marks ctx as the console's own call, not a member's: the
// leaver revoke never goes out as whoever's read found it. A server with
// the network takes acting (minNetworkGatewayVersion), so always the
// operator.
func consoleOwn(ctx context.Context) context.Context { return client.WithOperator(ctx) }

// netAsMember is r's context for a private network change on in, as the
// signed-in member, bounded by gatewayTimeout. Their acting is always sent
// (a server with the network takes it); a request with no member (a site
// admin viewing) sends none, and the gateway refuses the change.
func netAsMember(r *http.Request) (context.Context, context.CancelFunc) {
	ctx := client.WithoutActing(r.Context())
	if who, ok := signedInWho(r); ok {
		ctx = client.WithActing(ctx, &client.Acting{Who: who})
	}
	return context.WithTimeout(ctx, gatewayTimeout)
}

// revokeLeavers revokes, as the console's own call, the VPN devices on in
// of people who left, and returns n without those it revoked. It acts only
// on evidence: the device's member is an account id the console knows,
// and that account is a current member of no team with a row for this
// server, all of whose member lists were read. A team with nobody, a list
// that could not be read, or a pass that would take more than
// leaverRevokeMax, or more than half the person devices of a server with
// more than leaverSmallServer (leaverHalfRule), revokes none.
// The member drop sweep is the path for a single leaver; this catches a
// server that was away when the sweep gave up on the app lists.
func (s *Server) revokeLeavers(ctx context.Context, in *Install, c *client.Client, n client.Network) client.Network {
	if len(n.People) == 0 {
		return n
	}
	current, ok := s.serverMembers(ctx, in)
	if !ok {
		return n
	}
	gone := map[string]bool{}
	for _, d := range n.People {
		if gone[d.Member] {
			continue
		}
		id, err := strconv.ParseInt(d.Member, 10, 64)
		if err != nil || id <= 0 || subjectOf(id) != d.Member {
			continue // not an account id: never a guess
		}
		if current[id] {
			continue
		}
		if _, err := s.store.AccountByID(id); err != nil {
			if !errors.Is(err, ErrNotFound) {
				s.log.ErrorContext(ctx, "an account could not be read to check its VPN devices", "err", err)
			}
			continue
		}
		gone[d.Member] = true
	}
	if len(gone) == 0 {
		return n
	}
	count := 0
	for _, d := range n.People {
		if gone[d.Member] {
			count++
		}
	}
	server := in.InstallID + " " + in.URL
	switch s.leaverBudget.reserve(server, count, len(n.People), s.now()) {
	case budgetHeld:
		return n // held after a trip; said when it tripped
	case budgetTripped:
		s.log.ErrorContext(ctx, "site admins: a check of a server's VPN devices would revoke too many at once, so it revoked none and holds such revokes on this server for 24 hours; check the team's members and the server",
			"install", in.ID, "would_revoke", count, "devices", len(n.People))
		return n
	case budgetSpent:
		s.log.WarnContext(ctx, "site admins: a server's VPN devices of people who left were not revoked by a read, since 5 were already in the last 24 hours; the member drop sweep still revokes recorded removals",
			"install", in.ID, "would_revoke", count)
		return n
	}
	if 2*count > len(n.People) {
		// The server's only VPN users left (leaverSmallServer): no mass
		// revoke, so it goes the usual way, said here rather than as an
		// Error.
		s.log.WarnContext(ctx, "the only VPN users of a server are no longer on the team; revoking their devices",
			"install", in.ID, "would_revoke", count, "devices", len(n.People))
	}
	octx := consoleOwn(ctx)
	for member := range gone {
		if err := c.RemoveMemberVPNs(octx, member); err != nil && client.StatusCode(err) != http.StatusNotFound { // acting: operator
			s.log.WarnContext(ctx, "the VPN devices of someone no longer on the team could not be revoked yet; the next read tries again", "install", in.ID, "err", err)
			delete(gone, member)
			continue
		}
		s.log.InfoContext(ctx, "revoked the VPN devices of someone no longer on the team", "install", in.ID, "member", member)
	}
	revoked := 0
	for _, d := range n.People {
		if gone[d.Member] {
			revoked++
		}
	}
	s.leaverBudget.refund(server, count-revoked)
	n.People = slices.DeleteFunc(slices.Clone(n.People), func(d client.Device) bool { return gone[d.Member] })
	return n
}

// serverMembers is every current member of every team with a row for in's
// server, matched by install id and address alone (wider than
// stackIdentity: more people count as current, which only holds revokes
// back), or false when any list could not be read or any
// of those teams has nobody.
func (s *Server) serverMembers(ctx context.Context, in *Install) (map[int64]bool, bool) {
	ins, err := s.store.allInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "the servers could not be listed to check a server's VPN devices", "err", err)
		return nil, false
	}
	teams := map[int64]bool{in.TeamID: true}
	for _, o := range ins {
		if o.TeamID != in.TeamID && o.InstallID == in.InstallID && o.URL == in.URL {
			teams[o.TeamID] = true
		}
	}
	current := map[int64]bool{}
	for team := range teams {
		ms, err := s.store.TeamMembers(team)
		if err != nil {
			s.log.ErrorContext(ctx, "a team's members could not be read to check its VPN devices", "err", err)
			return nil, false
		}
		any := false
		for _, m := range ms {
			if !m.Expired(s.now()) {
				current[m.AccountID], any = true, true
			}
		}
		if !any {
			return nil, false // a team with nobody: never revoke on a guess
		}
	}
	return current, true
}

// reconcileNetworks reads every server's network, which records its state
// and revokes the VPN devices of people no longer on its team: the issuer
// sweep's pass, so a server that was away is caught when it is back.
func (s *Server) reconcileNetworks(ctx context.Context) {
	ins, err := s.store.allInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "the servers could not be listed to check their private networks", "err", err)
		return
	}
	// One read per server and team: a duplicate row is the same server,
	// and noteStack writes every row of the team.
	seen := map[string]bool{}
	for i := range ins {
		if ctx.Err() != nil {
			return
		}
		key := strconv.FormatInt(ins[i].TeamID, 10) + " " + s.stackIdentity(ins[i])
		if seen[key] || !s.networkReady(ctx, &ins[i]) {
			continue
		}
		seen[key] = true
		s.readNetwork(ctx, &ins[i], false)
	}
}

// --- routes ---

// networkRoutes are the Private network's routes, under withInstall.
// Each answers 404, with no gateway call, for a server whose release has
// no private network (networkReady).
func networkRoutes(s *Server) []installRoute {
	rs := []installRoute{
		{"GET /installs/{id}/network", s.networkPage},
		{"GET /installs/{id}/network/me", s.networkMe},
		{"POST /installs/{id}/network/switch", s.networkSwitch},
		{"POST /installs/{id}/network/connectors", s.networkAddConnector},
		{"POST /installs/{id}/network/connectors/{dev}/remove", s.networkRemoveConnector},
		{"POST /installs/{id}/network/vpn", s.networkAddVPN},
		{"POST /installs/{id}/network/vpn/{dev}/revoke", s.networkRevokeVPN},
		{"POST /installs/{id}/network/office", s.networkNameOffice},
	}
	for i := range rs {
		h := rs[i].h
		rs[i].h = func(w http.ResponseWriter, r *http.Request, in *Install) {
			if !s.networkReady(r.Context(), in) {
				s.notFound(w)
				return
			}
			h(w, r, in)
		}
	}
	return rs
}

// --- the page ---

// networkView is the Private network page.
type networkView struct {
	// Base is the page's address; Admin a team admin, who manages
	// connectors and office systems and sees everyone's VPN devices.
	Base  string
	Admin bool
	// Connectors and People are the devices shown: every connector, and
	// the viewer's own VPN devices (an admin's view: everyone's).
	Connectors []netDeviceRow
	People     []netDeviceRow
	Targets    []netTargetRow
	// Overlap is the gateway's sentence about an office network whose
	// addresses clash with the private network's.
	Overlap string
	// Join and Setup are shown once, in the answer to the POST that made
	// them.
	Join  *netJoinShown
	Setup *netSetupShown
	// Words the page draws, from the constants above.
	JoinLife, VPNName                          string
	ConnectorWhere, AppPhone, AppFile, AppFree string
	// Ways are netWays, under WaysSummary; Rename opens an office
	// system's name form.
	Ways                [3]string
	WaysSummary, Rename string
	// Count is the line under the intro (netCountLine).
	Count   string
	NameMax int
	// OnceConnector and OnceVPN are each create form's own one-time value:
	// a POST sent again with it makes nothing (netOnce).
	OnceConnector, OnceVPN string
	// NotReady, when set, is the page's only line: the server's tunnel is
	// not set up yet (netRestartText), so nothing can join.
	NotReady string
}

// netDeviceRow is one connector or VPN device.
type netDeviceRow struct {
	ID, Name string
	// Owner is the person's email, on an admin's view of people's devices.
	Owner     string
	Connected bool
	// Word is Connected or Not connected; How the path while connected;
	// Seen "last seen 4 minutes ago" or "never connected".
	Word, How, Seen string
	Version, Office string
	// CanRemove: the viewer may remove or revoke it; Confirm: the page
	// asks to confirm that now.
	CanRemove, Confirm bool
}

// netTargetRow is one office system an app may reach.
type netTargetRow struct {
	Connector, ConnectorName, Target, Name string
}

// netShownOnce is what the answer to a create shows once, and the list as
// the handler read it before the create (Prior), drawn if a re-read fails.
type netShownOnce struct {
	Join  *netJoinShown
	Setup *netSetupShown
	Prior client.Network
}

// netOnce remembers the create forms' one-time values for netOnceLife, so
// a form sent twice (a reload, a double click) makes one device.
type netOnce struct {
	mu   sync.Mutex
	seen map[string]onceUse
}

// onceUse is when a one-time value was used, and by which session.
type onceUse struct {
	at      time.Time
	session string
}

// netOnceLife is how long a used one-time value is remembered, and
// netOnceMax the most remembered at once in this process, of which at most
// netOncePerSession for one session.
const (
	netOnceLife       = 10 * time.Minute
	netOnceMax        = 10000
	netOncePerSession = 20
)

// Answers of netOnce.take.
const (
	onceTaken = iota
	onceUsed
	onceFull
)

// take marks v used by session (its id hash) at now: onceUsed when it
// already was, onceFull when netOnceMax values, or netOncePerSession of
// session's, are remembered already.
func (o *netOnce) take(v, session string, now time.Time) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.seen == nil {
		o.seen = map[string]onceUse{}
	}
	mine := 0
	for k, u := range o.seen {
		if now.Sub(u.at) >= netOnceLife {
			delete(o.seen, k)
		} else if u.session == session {
			mine++
		}
	}
	if _, used := o.seen[v]; used {
		return onceUsed
	}
	if len(o.seen) >= netOnceMax || mine >= netOncePerSession {
		return onceFull
	}
	o.seen[v] = onceUse{at: now, session: session}
	return onceTaken
}

// give forgets v: the server refused its create, so the form may be sent
// again.
func (o *netOnce) give(v string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.seen, v)
}

// takeOnce checks the form's one-time value and marks it used, or answers
// why not: a missing one (a page from before this) or one already used.
func (s *Server) takeOnce(w http.ResponseWriter, r *http.Request, in *Install, used string) (string, bool) {
	v := r.PostForm.Get("once")
	if len(v) < 32 || len(v) > 64 || strings.ContainsFunc(v, func(c rune) bool { return c <= ' ' || c > '~' }) {
		s.renderNetwork(w, r, in, http.StatusBadRequest, netOnceStale, "", nil)
		return "", false
	}
	switch s.netOnces.take(v, stateOf(r).session.IDHash, s.now()) {
	case onceUsed:
		s.renderNetwork(w, r, in, http.StatusConflict, used, "", nil)
		return "", false
	case onceFull:
		s.renderNetwork(w, r, in, http.StatusTooManyRequests, netOnceFull, "", nil)
		return "", false
	}
	return v, true
}

// createFailed answers a create the server did not answer with a device.
// Only a definite refusal (4xx) frees the form's one-time value; after a
// timeout or a 5xx the device may exist, so the value stays used.
func (s *Server) createFailed(w http.ResponseWriter, r *http.Request, in *Install, once string, err error) {
	status, msg := netChangeProblem(err)
	if code := client.StatusCode(err); code >= 400 && code < 500 {
		s.netOnces.give(once)
	} else {
		msg = netMaybeMade
	}
	s.renderNetwork(w, r, in, status, msg, "", nil)
}

// netJoinShown is a new connector's join, shown once.
type netJoinShown struct {
	Name, Code, DockerRun string
}

// netSetupShown is a new VPN device's setup, shown once: a QR code for a
// phone and a file for a computer, both from this answer alone.
type netSetupShown struct {
	Name     string
	QR       template.HTML
	Download template.URL
	File     string
}

// networkPage is GET /installs/{id}/network: what the workspace's private
// network has, for every member. Off, or a server without it, is a plain
// page saying so.
func (s *Server) networkPage(w http.ResponseWriter, r *http.Request, in *Install) {
	s.renderNetwork(w, r, in, http.StatusOK, "", "", nil)
}

// renderNetwork draws the page from a fresh read; shown carries a join or
// a setup to show once.
func (s *Server) renderNetwork(w http.ResponseWriter, r *http.Request, in *Install, status int, errMsg, notice string, shown *netShownOnce) {
	n, err := s.readNetwork(r.Context(), in, false)
	if shown != nil && (err != nil || !n.Enabled) {
		// The one moment a join or a setup can be shown: a failed or odd
		// re-read never loses it. Draw the list as the handler read it.
		n, err = shown.Prior, nil
		n.Enabled = true
		if notice == "" {
			notice = netListStaleText
		}
	}
	if err != nil {
		s.networkReadProblem(w, err)
		return
	}
	if !n.Enabled {
		s.message(w, http.StatusNotFound, netTitle+" is off", netOffText)
		return
	}
	st := stateOf(r)
	v := s.networkViewOf(r, in, n)
	if shown != nil {
		v.Join, v.Setup = shown.Join, shown.Setup
	}
	for _, o := range []*string{&v.OnceConnector, &v.OnceVPN} {
		t, err := randomToken()
		if err != nil {
			panic(err)
		}
		*o = t
	}
	row := rowOf(*in)
	s.render(w, status, "network", page{Title: netTitle, Account: st.account, CSRF: st.session.CSRF, Install: &row,
		Net: v, Error: errMsg, Notice: notice, TeamAdmin: s.canAdmin(r)})
}

// networkReadProblem answers a page whose network could not be read.
func (s *Server) networkReadProblem(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errKeyUnopened):
		s.message(w, http.StatusBadGateway, "The workspace could not be read", keyUnreadable)
	case client.StatusCode(err) == http.StatusNotFound:
		s.message(w, http.StatusNotFound, netTitle+" is not available", netOldText)
	default:
		s.message(w, http.StatusBadGateway, "The workspace could not be reached", netReadFailText)
	}
}

// networkViewOf is the page for the viewer, from n.
func (s *Server) networkViewOf(r *http.Request, in *Install, n client.Network) *networkView {
	st := stateOf(r)
	admin := s.canAdmin(r)
	me := subjectOf(st.account.ID)
	now := s.now()
	v := &networkView{Base: "/installs/" + in.ID + "/network", Admin: admin, Overlap: strings.TrimSpace(n.RangeOverlapWarning),
		JoinLife: netJoinLife, NameMax: netNameMax, VPNName: netDefaultDevice,
		ConnectorWhere: netConnectorWhere, AppPhone: netAppPhone, AppFile: netAppFile, AppFree: netAppFree, Ways: netWays,
		WaysSummary: netWaysSummary, Rename: netRenameSummary}
	if !n.TunnelReady {
		v.NotReady = netRestartText
	}
	q := r.URL.Query()
	names := map[string]string{}
	for _, d := range n.Connectors {
		names[d.ID] = d.Name
		row := deviceRowOf(d, now)
		row.CanRemove = admin
		row.Confirm = admin && q.Get("remove") == d.ID
		v.Connectors = append(v.Connectors, row)
	}
	var emails map[string]string
	if admin {
		emails = map[string]string{}
		if ms, err := s.store.TeamMembers(st.member.TeamID); err == nil {
			for _, m := range ms {
				emails[subjectOf(m.AccountID)] = m.Email
			}
		}
	}
	for _, d := range n.People {
		mine := d.Member == me
		if !mine && !admin {
			continue
		}
		row := deviceRowOf(d, now)
		row.CanRemove = true
		row.Confirm = q.Get("revoke") == d.ID
		if admin {
			row.Owner = emails[d.Member]
			if mine {
				row.Owner = "You"
			} else if row.Owner == "" {
				row.Owner = "Someone no longer on the team"
			}
		}
		v.People = append(v.People, row)
	}
	connected := 0
	for _, c := range v.Connectors {
		if c.Connected {
			connected++
		}
	}
	v.Count = netCountLine(len(v.Connectors), connected, len(v.People))
	for _, t := range n.OfficeTargets {
		v.Targets = append(v.Targets, netTargetRow{Connector: t.Connector, ConnectorName: names[t.Connector], Target: t.Target, Name: t.Name})
	}
	return v
}

// deviceRowOf is d as a row, at now.
func deviceRowOf(d client.Device, now time.Time) netDeviceRow {
	row := netDeviceRow{ID: d.ID, Name: d.Name, Connected: d.Connected, Word: netNotConnected, Version: d.Version, Office: d.LANAddress}
	if d.Connected {
		row.Word = netConnected
		switch d.Transport {
		case client.TransportFast:
			row.How = netFastPath
		case client.TransportFallback:
			row.How = netFallback
		}
	}
	switch {
	case !d.LastSeen.IsZero():
		row.Seen = "last seen " + agoText(now, d.LastSeen)
	case !d.Connected:
		row.Seen = "never connected"
	}
	return row
}

// --- the header's indicator ---

// vpnIndicator is the header's VPN line: drawn only while the network is
// on and the viewer has a VPN device there.
type vpnIndicator struct {
	URL       string
	Connected bool
	// Words console.js swaps in, and how often it asks, in ms.
	OnWord, OffWord string
	Every           int
}

// vpnIndicatorFor is the header's line for account on install row id, or
// nil: from the console's copy only, never a gateway call.
func (s *Server) vpnIndicatorFor(id string, account int64) *vpnIndicator {
	has, conn := s.store.vpnOf(id, account)
	if !has {
		return nil
	}
	return &vpnIndicator{URL: "/installs/" + id + "/network/me", Connected: conn, OnWord: netVPNConnected, OffWord: netVPNNot, Every: netIndicatorEvery * 1000}
}

// networkMe is GET /installs/{id}/network/me, the header's poll: the
// viewer's own VPN state and nothing else, {"on":…,"devices":…,"connected":…}.
func (s *Server) networkMe(w http.ResponseWriter, r *http.Request, in *Install) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if !s.networkShown(r.Context(), in) {
		w.Write([]byte(`{"on":false,"devices":0,"connected":false}` + "\n"))
		return
	}
	n, err := s.readNetwork(r.Context(), in, true)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte("{}\n"))
		return
	}
	me := subjectOf(stateOf(r).account.ID)
	devices, connected := 0, false
	if n.Enabled {
		for _, d := range n.People {
			if d.Member == me {
				devices++
				connected = connected || d.Connected
			}
		}
	}
	fmt.Fprintf(w, `{"on":%t,"devices":%d,"connected":%t}`+"\n", n.Enabled, devices, connected)
}

// --- changes ---

// netChangeRefused answers a change the viewer's role does not allow.
func (s *Server) netChangeRefused(w http.ResponseWriter, what string) {
	s.message(w, http.StatusForbidden, "Only team admins can do this", "Only a team admin can "+what+". Ask one of them. Nothing was changed.")
}

// netClient opens in's gateway for a change, or answers why not.
func (s *Server) netClient(w http.ResponseWriter, in *Install) (*client.Client, bool) {
	c, ok := s.installClient(in)
	if !ok {
		s.message(w, http.StatusBadGateway, "The workspace could not be reached", keyUnreadable)
	}
	return c, ok
}

// netChangeProblem is the status and sentence for a change the gateway did not
// make: its own plain sentence for a refusal, else ours.
func netChangeProblem(err error) (int, string) {
	switch code := client.StatusCode(err); code {
	case 0:
		return http.StatusBadGateway, netUnreachText
	case http.StatusNotFound:
		return http.StatusConflict, netOldText
	case http.StatusBadRequest, http.StatusForbidden, http.StatusConflict, http.StatusGone, http.StatusUnprocessableEntity:
		if t := client.RefusalText(err); t != "" {
			return code, sentence(t) + " Nothing was changed."
		}
		return code, "The workspace refused that. Nothing was changed."
	}
	return http.StatusBadGateway, "The workspace could not do that right now. Nothing was changed. Try again in a minute."
}

// netJoinableFor is netEnabledFor for a new connector or VPN setup: the
// server's tunnel must answer too, else nothing could join it.
func (s *Server) netJoinableFor(w http.ResponseWriter, r *http.Request, in *Install) (client.Network, bool) {
	n, ok := s.netEnabledFor(w, r, in)
	if ok && !n.TunnelReady {
		s.message(w, http.StatusConflict, netTitle+" is not ready yet", netRestartText+" Nothing was changed.")
		return n, false
	}
	return n, ok
}

// netEnabledFor reads in's network for a change: on, or the page says
// it is off (or could not be read) and false.
func (s *Server) netEnabledFor(w http.ResponseWriter, r *http.Request, in *Install) (client.Network, bool) {
	n, err := s.readNetwork(r.Context(), in, false)
	if err != nil {
		s.networkReadProblem(w, err)
		return n, false
	}
	if !n.Enabled {
		s.message(w, http.StatusConflict, netTitle+" is off", netOffText+" Nothing was changed.")
		return n, false
	}
	return n, true
}

// deviceName is a connector's or a device's name from the form, or ok
// false.
func deviceName(raw string) (string, bool) { return cleanText(raw, netNameMax) }

// networkSwitch is POST /installs/{id}/network/switch, from Team settings:
// a team admin, signed in within SecretStepUpWindow, turns the server's
// private network on or off. Off refuses every device of the team at once
// and revokes none.
func (s *Server) networkSwitch(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.netChangeRefused(w, "turn the private network on or off")
		return
	}
	if !s.recentlyConfirmed(r) {
		s.renderTeam(w, r, http.StatusForbidden, stepUpWords[stepUpNetwork].Text+" Nothing was changed.", "", "")
		return
	}
	var on bool
	switch r.PostForm.Get("enabled") {
	case "on":
		on = true
	case "off":
	default:
		s.renderTeam(w, r, http.StatusBadRequest, "Choose on or off. Nothing was changed.", "", "")
		return
	}
	c, ok := s.netClient(w, in)
	if !ok {
		return
	}
	ctx, cancel := netAsMember(r)
	defer cancel()
	if !on && r.PostForm.Get("confirm") != "yes" {
		if cf := s.netOffConfirmOf(ctx, in, c); cf != nil {
			s.renderTeamPage(w, r, http.StatusOK, "", "", "", nil, cf)
			return
		}
	}
	if err := c.SetNetwork(ctx, on); err != nil { // acting: member
		status, msg := netChangeProblem(err)
		s.renderTeam(w, r, status, in.Name+": "+msg, "", "")
		return
	}
	s.netReads.drop(in.ID)
	s.noteStack(ctx, in, func(ids []string) error { return s.store.noteNetworkOn(ids, on, s.now()) })
	s.audit(stateOf(r).account.ID, "network_switched", "stack "+in.InstallID+" "+onOff(on))
	notice := netTitle + " is on for " + in.Name + ". Its tab is in the sidebar."
	if !on {
		notice = netTitle + " is off for " + in.Name + ". No connector or VPN device gets in until it is on again; none was removed."
	}
	s.renderTeam(w, r, http.StatusOK, "", notice, "")
}

// networkAddConnector is POST /installs/{id}/network/connectors: a team
// admin adds a connector and is shown its join code and docker run line,
// once.
func (s *Server) networkAddConnector(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.netChangeRefused(w, "add a connector")
		return
	}
	prior, ok := s.netJoinableFor(w, r, in)
	if !ok {
		return
	}
	name, ok := deviceName(r.PostForm.Get("name"))
	if !ok {
		s.renderNetwork(w, r, in, http.StatusBadRequest, "Give the connector a name of up to "+strconv.Itoa(netNameMax)+" characters, such as Head office. Nothing was changed.", "", nil)
		return
	}
	c, ok := s.netClient(w, in)
	if !ok {
		return
	}
	once, ok := s.takeOnce(w, r, in, netOnceUsedJoin)
	if !ok {
		return
	}
	ctx, cancel := netAsMember(r)
	defer cancel()
	j, err := c.AddConnector(ctx, name) // acting: member
	if err != nil {
		s.createFailed(w, r, in, once, err)
		return
	}
	s.netReads.drop(in.ID)
	s.audit(stateOf(r).account.ID, "network_connector_added", "stack "+in.InstallID+" connector "+j.ID)
	prior.Connectors = append(slices.Clone(prior.Connectors), client.Device{ID: j.ID, Name: name, Kind: client.DeviceConnector})
	s.renderNetwork(w, r, in, http.StatusCreated, "", "", &netShownOnce{Join: &netJoinShown{Name: name, Code: j.JoinCode, DockerRun: j.DockerRun}, Prior: prior})
}

// networkRemoveConnector is POST /installs/{id}/network/connectors/{dev}/remove,
// for team admins, after the page asked to confirm.
func (s *Server) networkRemoveConnector(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.netChangeRefused(w, "remove a connector")
		return
	}
	n, ok := s.netEnabledFor(w, r, in)
	if !ok {
		return
	}
	id := r.PathValue("dev")
	i := slices.IndexFunc(n.Connectors, func(d client.Device) bool { return d.ID == id })
	if i < 0 {
		s.renderNetwork(w, r, in, http.StatusNotFound, "That connector is already gone.", "", nil)
		return
	}
	c, ok := s.netClient(w, in)
	if !ok {
		return
	}
	ctx, cancel := netAsMember(r)
	defer cancel()
	if err := c.RemoveConnector(ctx, id); err != nil && client.StatusCode(err) != http.StatusNotFound { // acting: member
		status, msg := netChangeProblem(err)
		s.renderNetwork(w, r, in, status, msg, "", nil)
		return
	}
	s.netReads.drop(in.ID)
	s.audit(stateOf(r).account.ID, "network_connector_removed", "stack "+in.InstallID+" connector "+id)
	done := n.Connectors[i].Name + " was removed. It no longer reaches your office systems."
	if len(n.Connectors) == 1 {
		// The last one: say which apps no office reaches now.
		if names := netPrivateApps(ctx, c); len(names) > 0 {
			done += " " + gateway.StrandedAppsText(names, len(n.People) > 0)
		}
	}
	s.renderNetwork(w, r, in, http.StatusOK, "", done, nil)
}

// networkAddVPN is POST /installs/{id}/network/vpn: any member gets a VPN
// setup for a device of their own, shown once.
func (s *Server) networkAddVPN(w http.ResponseWriter, r *http.Request, in *Install) {
	prior, ok := s.netJoinableFor(w, r, in)
	if !ok {
		return
	}
	name, ok := deviceName(r.PostForm.Get("name"))
	if !ok {
		s.renderNetwork(w, r, in, http.StatusBadRequest, "Give the device a name of up to "+strconv.Itoa(netNameMax)+" characters, such as "+netDefaultDevice+". Nothing was changed.", "", nil)
		return
	}
	c, ok := s.netClient(w, in)
	if !ok {
		return
	}
	once, ok := s.takeOnce(w, r, in, netOnceUsedVPN)
	if !ok {
		return
	}
	ctx, cancel := netAsMember(r)
	defer cancel()
	setup, err := c.AddVPN(ctx, name) // acting: member (the gateway takes the owner from acting)
	if err != nil {
		s.createFailed(w, r, in, once, err)
		return
	}
	s.netReads.drop(in.ID)
	shown, err := vpnSetupShown(name, setup.Config)
	if err != nil {
		// Never the setup itself: only that it could not be drawn.
		s.log.ErrorContext(ctx, "a VPN setup could not be drawn", "install", in.ID, "device", setup.ID, "err", err)
		s.renderNetwork(w, r, in, http.StatusBadGateway, "The VPN setup could not be shown. Revoke "+name+" below and get a new one.", "", nil)
		return
	}
	s.audit(stateOf(r).account.ID, "network_vpn_created", "stack "+in.InstallID+" device "+setup.ID)
	prior.People = append(slices.Clone(prior.People), client.Device{ID: setup.ID, Name: name, Kind: client.DevicePerson, Member: subjectOf(stateOf(r).account.ID)})
	s.renderNetwork(w, r, in, http.StatusCreated, "", "", &netShownOnce{Setup: shown, Prior: prior})
}

// vpnSetupShown is config as a QR code and a download, for name.
func vpnSetupShown(name, config string) (*netSetupShown, error) {
	if strings.TrimSpace(config) == "" {
		return nil, errors.New("the workspace sent an empty setup")
	}
	svg, err := qrSVG(config, "VPN setup for "+name)
	if err != nil {
		return nil, err
	}
	return &netSetupShown{Name: name, QR: svg, File: netDownloadName,
		// Base64 is only A-Z, a-z, 0-9, + / =: safe in an attribute.
		Download: template.URL("data:application/octet-stream;base64," + base64.StdEncoding.EncodeToString([]byte(config)))}, nil
}

// networkRevokeVPN is POST /installs/{id}/network/vpn/{dev}/revoke: its
// owner, or a team admin, revokes a VPN device.
func (s *Server) networkRevokeVPN(w http.ResponseWriter, r *http.Request, in *Install) {
	n, ok := s.netEnabledFor(w, r, in)
	if !ok {
		return
	}
	id := r.PathValue("dev")
	i := slices.IndexFunc(n.People, func(d client.Device) bool { return d.ID == id })
	mine := i >= 0 && n.People[i].Member == subjectOf(stateOf(r).account.ID)
	if i < 0 || (!mine && !s.canAdmin(r)) {
		// Someone else's device is not shown to a member: the same answer
		// as none.
		s.renderNetwork(w, r, in, http.StatusNotFound, "That VPN device is already gone.", "", nil)
		return
	}
	c, ok := s.netClient(w, in)
	if !ok {
		return
	}
	ctx, cancel := netAsMember(r)
	defer cancel()
	if err := c.RemoveVPN(ctx, id); err != nil && client.StatusCode(err) != http.StatusNotFound { // acting: member
		status, msg := netChangeProblem(err)
		s.renderNetwork(w, r, in, status, msg, "", nil)
		return
	}
	s.netReads.drop(in.ID)
	s.audit(stateOf(r).account.ID, "network_vpn_revoked", "stack "+in.InstallID+" device "+id)
	s.renderNetwork(w, r, in, http.StatusOK, "", n.People[i].Name+" was revoked. Its VPN setup no longer works.", nil)
}

// networkNameOffice is POST /installs/{id}/network/office: a team admin
// names an office system.
func (s *Server) networkNameOffice(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.netChangeRefused(w, "name an office system")
		return
	}
	n, ok := s.netEnabledFor(w, r, in)
	if !ok {
		return
	}
	conn, target := r.PostForm.Get("connector"), r.PostForm.Get("target")
	if !slices.ContainsFunc(n.OfficeTargets, func(t client.OfficeTarget) bool { return t.Connector == conn && t.Target == target }) {
		s.renderNetwork(w, r, in, http.StatusNotFound, "That office system is no longer listed. Nothing was changed.", "", nil)
		return
	}
	name, ok := deviceName(r.PostForm.Get("name"))
	if !ok {
		s.renderNetwork(w, r, in, http.StatusBadRequest, "Give the office system a name of up to "+strconv.Itoa(netNameMax)+" characters, such as Orders database. Nothing was changed.", "", nil)
		return
	}
	c, ok := s.netClient(w, in)
	if !ok {
		return
	}
	ctx, cancel := netAsMember(r)
	defer cancel()
	if err := c.NameOfficeTarget(ctx, conn, target, name); err != nil { // acting: member
		status, msg := netChangeProblem(err)
		s.renderNetwork(w, r, in, status, msg, "", nil)
		return
	}
	s.netReads.drop(in.ID)
	s.audit(stateOf(r).account.ID, "network_office_named", "stack "+in.InstallID+" connector "+conn)
	s.renderNetwork(w, r, in, http.StatusOK, "", "Saved.", nil)
}

// --- Team settings: one switch per server ---

// netOffConfirm is the Team card asking to confirm turning a server's
// network off while some of its apps are reached only through it.
type netOffConfirm struct {
	ID, Name, Text string
}

// netPrivateApps are the names of in's apps reached only through the
// private network, sorted; none when they cannot be listed.
func netPrivateApps(ctx context.Context, c *client.Client) []string {
	apps, err := c.ListApps(ctx)
	if err != nil {
		return nil
	}
	var names []string
	for _, a := range apps {
		if a.AllowMode == client.AllowTunnel && !appGone(a.State) {
			names = append(names, a.Name)
		}
	}
	slices.Sort(names)
	return names
}

// netOffConfirmOf is the confirmation turning in's network off needs, or
// nil when no app is set to Only through your network. Apps that cannot
// be listed are assumed to be, and the text says so.
func (s *Server) netOffConfirmOf(ctx context.Context, in *Install, c *client.Client) *netOffConfirm {
	apps, err := c.ListApps(ctx)
	if err != nil {
		if client.StatusCode(err) == http.StatusNotFound {
			return nil // a server without apps
		}
		return &netOffConfirm{ID: in.ID, Name: in.Name, Text: netOffConfirmAny}
	}
	var names []string
	for _, a := range apps {
		if a.AllowMode == client.AllowTunnel && !appGone(a.State) {
			names = append(names, a.Name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	slices.Sort(names)
	return &netOffConfirm{ID: in.ID, Name: in.Name, Text: netOffConfirmPre + strings.Join(names, ", ") + "."}
}

// teamNetworkView is the Team page's Private network card, for team
// admins: each of the team's servers with its switch.
type teamNetworkView struct {
	Rows []teamNetworkRow
	// StepUp, when set, says a sign-in again is needed first.
	StepUp, StepUpHref string
	// Confirm asks to confirm turning one server's network off.
	Confirm *netOffConfirm
}

// teamNetworkRow is one server on the card.
type teamNetworkRow struct {
	ID, Name, Short string
	// Known: the server answered; On its state. Note says why there is
	// no switch.
	Known, On bool
	Note      string
}

// teamNetworkOf reads each of the team's servers' network, at once, for
// the card; nil for a team without servers.
func (s *Server) teamNetworkOf(r *http.Request, teamID int64) *teamNetworkView {
	ins, err := s.store.ListInstalls(teamID)
	if err != nil {
		panic(err)
	}
	short := s.shortIDs(teamID, ins)
	ins = slices.DeleteFunc(s.dedupeStacks(ins, stateOf(r).account.ID), func(in Install) bool { return !s.networkReady(r.Context(), &in) })
	if len(ins) == 0 {
		return nil
	}
	v := &teamNetworkView{Rows: make([]teamNetworkRow, len(ins))}
	var wg sync.WaitGroup
	for i := range ins {
		in := &ins[i]
		v.Rows[i] = teamNetworkRow{ID: in.ID, Name: in.Name, Short: short[in.ID]}
		wg.Add(1)
		go func(row *teamNetworkRow) {
			defer wg.Done()
			n, err := s.readNetwork(r.Context(), in, true)
			switch {
			case err == nil:
				row.Known, row.On = true, n.Enabled
			case client.StatusCode(err) == http.StatusNotFound:
				row.Note = netOldText
			default:
				row.Note = netRowFailText
			}
		}(&v.Rows[i])
	}
	wg.Wait()
	if !s.recentlyConfirmed(r) {
		v.StepUp, v.StepUpHref = stepUpWords[stepUpNetwork].Text, stepUpHrefFor("/team#h-team-network", stepUpNetwork)
	}
	return v
}

// --- member removal ---

// revokeMemberVPNs revokes every VPN device of account on c, as the
// console's own call; a server without the routes has none.
func (s *Server) revokeMemberVPNs(ctx context.Context, c *client.Client, account int64) bool {
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	err := c.RemoveMemberVPNs(consoleOwn(ctx), subjectOf(account)) // acting: operator
	return err == nil || client.StatusCode(err) == http.StatusNotFound
}

// revokeMemberVPNsAll revokes account's VPN devices on every server of
// team teamID, now, when an admin removes them: a server that does not
// answer gets it from the member drop sweep (door_members.go).
func (s *Server) revokeMemberVPNsAll(ctx context.Context, teamID, account int64) {
	ins, err := s.store.ListInstalls(teamID)
	if err != nil {
		s.log.ErrorContext(ctx, "the team's servers could not be listed to revoke a removed member's VPN devices", "err", err)
		return
	}
	// The admin's page waits on this, so every server is asked at once
	// within one short budget; the sweep is the durable path.
	ctx, cancel := context.WithTimeout(ctx, revokeNowBudget)
	defer cancel()
	var wg sync.WaitGroup
	for i := range ins {
		in := &ins[i]
		if !s.networkReady(ctx, in) {
			continue // no network on its release: nothing to revoke
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, ok := s.installClient(in)
			if !ok || !s.revokeMemberVPNs(ctx, c, account) {
				s.log.WarnContext(ctx, "a removed member's VPN devices could not be revoked on a server yet; the sweep tries again", "install", in.ID)
				return
			}
			s.netReads.drop(in.ID)
		}()
	}
	wg.Wait()
}

// revokeNowBudget bounds revoking a removed member's VPN devices while the
// admin waits; a server slower than that gets it from the sweep.
const revokeNowBudget = 5 * time.Second

// --- QR code ---

// qrQuiet is the white border around a QR code, in modules.
const qrQuiet = 4

// qrSVG draws text as a QR code (rsc.io/qr, error correction M) in SVG:
// one path of the dark modules, row runs joined, on a white square. It
// uses only attributes, so the console's CSP (no inline style) allows it.
func qrSVG(text, label string) (template.HTML, error) {
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		return "", err
	}
	side := code.Size + 2*qrQuiet
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="qr" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" role="img" aria-label="%s" shape-rendering="crispEdges">`,
		side, side, side*4, side*4, template.HTMLEscapeString(label))
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#fff"/><path fill="#000" d="`, side, side)
	for y := 0; y < code.Size; y++ {
		for x := 0; x < code.Size; {
			if !code.Black(x, y) {
				x++
				continue
			}
			run := 1
			for x+run < code.Size && code.Black(x+run, y) {
				run++
			}
			fmt.Fprintf(&b, "M%d %dh%dv1h-%dz", x+qrQuiet, y+qrQuiet, run, run)
			x += run
		}
	}
	b.WriteString(`"/></svg>`)
	return template.HTML(b.String()), nil
}
