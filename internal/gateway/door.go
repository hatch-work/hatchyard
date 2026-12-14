package gateway

// The front door of private apps. An app with Access "members" may be
// opened only by its team's members, after a Hatchyard sign-in at the
// console (model/access.go decides who). The gateway is the door, an
// OpenID Connect client of the console with the door client
// (door_client.go):
//
//   - Traefik asks GET /api/door/check (forwardAuth) before every request
//     to a private app. The route answers only on the gateway's in-cluster
//     name (model.DoorCheckHost), which no public Ingress serves.
//   - Each private app's addresses route /.hatchyard/door/ to the gateway
//     (the door Ingress, door_routes.go): start, callback and signout.
//   - A sleeping private app's waker (waker.go) asks the same question
//     before it wakes the app, so a visitor who is not signed in never
//     wakes it.
//
// A sign-in is code + PKCE, with a state and a nonce held here for ten
// minutes and bound to the browser by a short state cookie, so a sign-in
// started in one browser cannot be finished in another (login CSRF).
// Where the visitor goes back to is kept with the state, never read from
// the callback, and is always a path on the same address.
//
// A session is one browser on one app: a random 32-byte cookie,
// __Host-hatchyard-door (host-only, Secure, HttpOnly, SameSite=Lax),
// stored only as its SHA-256, with the person's id, team and role and the
// console's refresh token, sealed. Traefik's strip plugin removes the
// cookie before the request reaches the app, and drops any Set-Cookie the
// app sends for it.
//
// Every ten minutes a session is checked again with the console (a
// refresh), one refresh at a time per session. A refused refresh (the
// grant was revoked, the person left the team, the account was disabled)
// ends the session. When the console cannot be reached the session keeps
// working for a grace of 20 minutes more, then is refused with "can't
// check your sign-in right now" until the console answers.
//
// Nothing here logs a cookie, a code, a token or an Authorization header.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"html"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// The door's names and limits.
const (
	// DoorCookie names a door session's cookie on a private app's address.
	DoorCookie = "__Host-hatchyard-door"
	// DoorStateCookie names the cookie that binds a sign-in in progress to
	// the browser that started it.
	DoorStateCookie = "__Host-hatchyard-door-state"
	// DoorCheckPath is Traefik's forwardAuth route.
	DoorCheckPath = "/api/door/check"
	// DoorUserHeader and DoorRoleHeader carry the signed-in person's email
	// and team role to a private app. Traefik's strip plugin removes any
	// X-Hatchyard-* a visitor sends, so only the door's reach the app.
	DoorUserHeader = "X-Hatchyard-User"
	DoorRoleHeader = "X-Hatchyard-Role"

	// doorRecheck is how long a session goes without asking the console.
	doorRecheck = 10 * time.Minute
	// doorGrace is how much longer a session keeps working while the
	// console cannot be reached; past it the visitor gets the 503 page.
	doorGrace = 20 * time.Minute
	// doorRetryEvery is the least time between two refreshes of one
	// session that failed for want of the console.
	doorRetryEvery = 30 * time.Second
	// doorSessionTTL is the longest a session lives; then the visitor
	// signs in again (a redirect only, while their console session lasts).
	doorSessionTTL = 12 * time.Hour
	// doorStateTTL is how long a started sign-in may take.
	doorStateTTL = 10 * time.Minute
	// doorMaxPending caps the sign-ins in progress, and
	// doorMaxPendingPerAddr those started from one client address, so one
	// visitor cannot fill the table for everyone.
	doorMaxPending        = 10000
	doorMaxPendingPerAddr = 20
	// doorTableTTL is the longest the host table is used before it is read
	// again from the records. A change to who may open an app rebuilds it
	// at once.
	doorTableTTL = 10 * time.Second
	// doorScope is what a sign-in asks for.
	doorScope = "openid email hatchyard:team"
	// doorRefreshPurpose names a sealed refresh token.
	doorRefreshPurpose = "door-refresh"
)

// The door's words, shown to visitors.
const (
	DoorNoAccessText  = "You don't have access to this app. Ask a team admin to add you."
	DoorNotTeamText   = "You don't have access to this app. Ask a team admin to invite you."
	DoorCantCheckText = "We can't check your sign-in right now. Try again in a minute."
	DoorNotSetUpText  = "Sign-in for this app isn't set up yet. Ask a team admin."
	DoorSignInText    = "Sign in to open this app."
)

// doorEntry is an app host in the door's table.
type doorEntry struct {
	App  App
	Open []string // the recipe's open paths
}

type doorTable struct {
	hosts map[string]doorEntry
	at    time.Time
}

// doorPending is a sign-in in progress, by its state.
type doorPending struct {
	appID, host, to, addr   string
	verifier, nonce, cookie string
	at                      time.Time
}

// doorState is the door's memory.
type doorState struct {
	client atomic.Pointer[doorClient]
	table  atomic.Pointer[doorTable]
	tblMu  sync.Mutex

	mu      sync.Mutex
	pending map[string]*doorPending
	// pendingBy counts the pending sign-ins by client address.
	pendingBy map[string]int
	// sessions caches sessions read from the store, by id hash.
	sessions map[string]store.DoorSession
	// failedAt is when a session's refresh last failed for want of the
	// console, by id hash.
	failedAt map[string]time.Time
	flights  singleflight.Group

	// The console's ID-token keys and the team's members (door_console.go).
	jwks    consoleCache[[]byte]
	members consoleCache[[]DoorMember]

	// Routing (door_routes.go).
	cluster  atomic.Pointer[doorClusterBox]
	kick     chan struct{}
	pushedMu sync.Mutex
	pushed   string
	pushedAt time.Time
}

// resetConsoleCaches forgets what was read from a console.
func (d *doorState) resetConsoleCaches() {
	d.jwks.reset()
	d.members.reset()
	d.pushedMu.Lock()
	d.pushed, d.pushedAt = "", time.Time{}
	d.pushedMu.Unlock()
}

// endDoorSessions ends every door session: the door client went, or now
// belongs to another console or team.
func (g *Gateway) endDoorSessions() {
	if err := g.store.DeleteDoorSessions(); err != nil {
		slog.Default().Warn("door: the sessions could not be ended", "kind", "door", "err", err.Error())
	}
	g.door.mu.Lock()
	g.door.sessions, g.door.failedAt, g.door.pending, g.door.pendingBy = nil, nil, nil, nil
	g.door.mu.Unlock()
}

// invalidateDoorTable makes the next lookup read the records again.
func (g *Gateway) invalidateDoorTable() { g.door.table.Store(nil) }

// doorEntryFor finds the app a host belongs to.
func (g *Gateway) doorEntryFor(host string) (doorEntry, bool) {
	t := g.door.table.Load()
	if t == nil || g.now().Sub(t.at) > doorTableTTL {
		t = g.buildDoorTable()
	}
	if t == nil {
		return doorEntry{}, false
	}
	e, ok := t.hosts[host]
	if !ok && g.now().Sub(t.at) > time.Second {
		// A host just added: read the records again, at most once a second
		// however many ask (unknown hosts are anyone's to send).
		if t = g.rereadDoorTable(); t != nil {
			e, ok = t.hosts[host]
		}
	}
	return e, ok
}

// rereadDoorTable reads the table again, unless it was read within the
// last second: callers wait for one read and share it.
func (g *Gateway) rereadDoorTable() *doorTable {
	g.door.tblMu.Lock()
	if t := g.door.table.Load(); t != nil && g.now().Sub(t.at) <= time.Second {
		g.door.tblMu.Unlock()
		return t
	}
	g.door.table.Store(nil)
	g.door.tblMu.Unlock()
	return g.buildDoorTable()
}

// buildDoorTable reads every app host from the records.
func (g *Gateway) buildDoorTable() *doorTable {
	g.door.tblMu.Lock()
	defer g.door.tblMu.Unlock()
	if t := g.door.table.Load(); t != nil && g.now().Sub(t.at) <= doorTableTTL {
		return t
	}
	apps, err := g.store.ListApps()
	if err != nil {
		return g.door.table.Load()
	}
	t := &doorTable{hosts: map[string]doorEntry{}, at: g.now()}
	for _, a := range apps {
		if a.State == "new" || a.State == "removed" {
			continue
		}
		var open []string
		if r, ok := g.recipes[a.Recipe]; ok && a.Template == "" {
			open = r.OpenPaths
		}
		for _, h := range a.Hosts {
			t.hosts[strings.ToLower(h)] = doorEntry{App: a, Open: open}
		}
	}
	g.door.table.Store(t)
	return t
}

// privateHostsOf are the hosts of every private app in t, sorted: all of
// them, those the public door routes, and those of apps reached only
// through the private network, which only the door's tunnel Ingress
// routes. Every host is in all and in exactly one of the other two, from
// the one table, so a host whose app can't be told is never public: a
// nil table gives none.
func privateHostsOf(t *doorTable) (all, public, tunnel []string) {
	if t == nil {
		return nil, nil, nil
	}
	for h, e := range t.hosts {
		if !e.App.Private() {
			continue
		}
		all = append(all, h)
		if e.App.AllowMode == AllowTunnel {
			tunnel = append(tunnel, h)
		} else {
			public = append(public, h)
		}
	}
	sort.Strings(all)
	sort.Strings(public)
	sort.Strings(tunnel)
	return all, public, tunnel
}

// buildDoorTableFresh reads the table again now.
func (g *Gateway) buildDoorTableFresh() *doorTable {
	g.invalidateDoorTable()
	if t := g.buildDoorTable(); t != nil {
		return t
	}
	return &doorTable{hosts: map[string]doorEntry{}}
}

// --- the decision ---

// doorKind is what the door answers.
type doorKind int

const (
	doorPass      doorKind = iota // 200
	doorSignIn                    // 302 to the sign-in (a browser), 401 otherwise
	doorNoAccess                  // 403: on the team, not on the app's list
	doorNotTeam                   // 403: not on the team
	doorCantCheck                 // 503: the console cannot be reached, past the grace
	doorNotSetUp                  // 403: a private app on a server with no door client
	doorUnknown                   // 403: not an app host the gateway knows
)

// doorVerdict is the door's answer to one request.
type doorVerdict struct {
	kind  doorKind
	entry doorEntry
	// user and role go to the app on a pass of a signed-in person.
	user, role string
}

// doorRequest is what the door reads of a request: where it goes and
// the session cookie, never anything else of it.
type doorRequest struct {
	host, uri, method string
	html              bool
	cookie            string
}

// doorDecide answers whether a request may reach the app. The network
// allowlist is checked before it (Traefik's ipAllowList, or the waker
// itself).
func (g *Gateway) doorDecide(ctx context.Context, q doorRequest) doorVerdict {
	e, ok := g.doorEntryFor(q.host)
	if !ok {
		return doorVerdict{kind: doorUnknown}
	}
	v := doorVerdict{entry: e}
	if !e.App.Private() || model.OpenPathMatch(e.Open, q.uri) {
		v.kind = doorPass
		return v
	}
	c := g.doorClientNow()
	if c == nil {
		v.kind = doorNotSetUp
		return v
	}
	s, ok := g.doorSession(q.cookie)
	if !ok || s.AppID != e.App.ID || s.TeamID != c.TeamID {
		v.kind = doorSignIn
		return v
	}
	now := g.now()
	if now.Sub(s.CheckedAt) >= doorRecheck {
		var outcome refreshOutcome
		s, outcome = g.refreshDoorSession(ctx, c, s)
		switch outcome {
		case refreshRevoked:
			v.kind = doorSignIn
			return v
		case refreshUnreachable:
			if now.Sub(s.CheckedAt) >= doorRecheck+doorGrace {
				v.kind = doorCantCheck
				return v
			}
		}
	}
	claims := model.DoorClaims{Sub: s.Sub, TeamID: s.TeamID, Role: s.Role}
	switch {
	case claims.TeamID != c.TeamID:
		v.kind = doorNotTeam
	case !model.AccessAllows(e.App, c.TeamID, claims):
		v.kind = doorNoAccess
	default:
		v.kind, v.user, v.role = doorPass, headerSafe(s.Email), headerSafe(s.Role)
	}
	return v
}

// headerSafe is s with every control character dropped, for a header.
func headerSafe(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// doorSession reads the session a cookie names; false when there is none
// or it ended.
func (g *Gateway) doorSession(cookie string) (store.DoorSession, bool) {
	if !validDoorCookie(cookie) {
		return store.DoorSession{}, false
	}
	h := doorHash(cookie)
	g.door.mu.Lock()
	s, ok := g.door.sessions[h]
	g.door.mu.Unlock()
	if !ok {
		var err error
		if s, err = g.store.GetDoorSession(h); err != nil {
			return store.DoorSession{}, false
		}
		g.cacheDoorSession(s)
	}
	if !g.now().Before(s.ExpiresAt) {
		g.dropDoorSession(h)
		return store.DoorSession{}, false
	}
	return s, true
}

func (g *Gateway) cacheDoorSession(s store.DoorSession) {
	g.door.mu.Lock()
	defer g.door.mu.Unlock()
	if g.door.sessions == nil || len(g.door.sessions) >= 10000 {
		g.door.sessions = map[string]store.DoorSession{}
	}
	g.door.sessions[s.IDHash] = s
}

func (g *Gateway) dropDoorSession(h string) {
	g.door.mu.Lock()
	delete(g.door.sessions, h)
	delete(g.door.failedAt, h)
	g.door.mu.Unlock()
	_ = g.store.DeleteDoorSession(h)
}

// validDoorCookie reports whether v looks like a session cookie: 43
// base64url characters (32 random bytes).
func validDoorCookie(v string) bool {
	if len(v) != 43 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// doorHash is how a cookie is kept: the hex SHA-256 of it.
func doorHash(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// doorRandom is n random bytes, base64url.
func doorRandom(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("door: no randomness: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// refreshOutcome is how a refresh with the console went.
type refreshOutcome int

const (
	refreshOK refreshOutcome = iota
	refreshRevoked
	refreshUnreachable
	// refreshUnchecked: the console answered without an ID token. The
	// session (with its rotated refresh token, not checked) is kept, and
	// the caller sees refreshUnreachable.
	refreshUnchecked
)

// refreshDoorSession checks a session with the console, one refresh at a
// time per session: a second caller waits for the first's answer. It
// returns the session as it is now.
func (g *Gateway) refreshDoorSession(ctx context.Context, c *doorClient, s store.DoorSession) (store.DoorSession, refreshOutcome) {
	type result struct {
		s       store.DoorSession
		outcome refreshOutcome
	}
	g.door.mu.Lock()
	failed := g.door.failedAt[s.IDHash]
	g.door.mu.Unlock()
	if !failed.IsZero() && g.now().Sub(failed) < doorRetryEvery {
		return s, refreshUnreachable
	}
	v, _, _ := g.door.flights.Do(s.IDHash, func() (any, error) {
		// Another caller may have refreshed it a moment ago.
		cur, err := g.store.GetDoorSession(s.IDHash)
		if err != nil {
			return result{s, refreshRevoked}, nil
		}
		if g.now().Sub(cur.CheckedAt) < doorRecheck {
			g.cacheDoorSession(cur)
			return result{cur, refreshOK}, nil
		}
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		next, outcome := g.doorRefresh(cctx, c, cur)
		switch outcome {
		case refreshOK:
			if err := g.store.PutDoorSession(next); err != nil {
				return result{cur, refreshUnreachable}, nil
			}
			g.door.mu.Lock()
			delete(g.door.failedAt, cur.IDHash)
			g.door.mu.Unlock()
			g.cacheDoorSession(next)
			return result{next, refreshOK}, nil
		case refreshRevoked:
			g.dropDoorSession(cur.IDHash)
			return result{cur, refreshRevoked}, nil
		case refreshUnchecked:
			if err := g.store.PutDoorSession(next); err == nil {
				g.cacheDoorSession(next)
				cur = next
			}
			fallthrough
		default:
			g.door.mu.Lock()
			if g.door.failedAt == nil {
				g.door.failedAt = map[string]time.Time{}
			}
			g.door.failedAt[cur.IDHash] = g.now()
			g.door.mu.Unlock()
			return result{cur, refreshUnreachable}, nil
		}
	})
	r := v.(result)
	return r.s, r.outcome
}

// --- HTTP: the check ---

// isDoorCheck reports whether r is Traefik's forwardAuth call: the check
// route on the gateway's in-cluster name.
func isDoorCheck(r *http.Request) bool {
	return r.URL.Path == DoorCheckPath && hostOnly(r.Host) == model.DoorCheckHost
}

// serveDoorCheck answers Traefik's forwardAuth. Traefik sends the
// request's host, path and method in X-Forwarded-Host, -Uri and -Method
// (it sets them itself: trustForwardHeader is off), and the Accept and
// Cookie headers. It never logs them.
func (g *Gateway) serveDoorCheck(w http.ResponseWriter, r *http.Request) {
	setupHeaders(w)
	q := doorRequest{
		host:   hostOnly(r.Header.Get("X-Forwarded-Host")),
		uri:    r.Header.Get("X-Forwarded-Uri"),
		method: r.Header.Get("X-Forwarded-Method"),
		html:   acceptsHTML(r),
		cookie: doorCookieOf(r, DoorCookie),
	}
	if q.uri == "" {
		q.uri = "/"
	}
	g.writeDoorVerdict(w, q, g.doorDecide(r.Context(), q))
}

// doorCookieOf is the value of the named cookie, or "".
func doorCookieOf(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil {
		return ""
	}
	return c.Value
}

// writeDoorVerdict writes the door's answer: an empty 200 with the
// person's headers, or the sign-in redirect, or a refusal page.
func (g *Gateway) writeDoorVerdict(w http.ResponseWriter, q doorRequest, v doorVerdict) {
	browser := q.html && (q.method == "" || q.method == http.MethodGet || q.method == http.MethodHead)
	if v.kind != doorPass {
		// Traefik hands this answer to the visitor: it is the door's, not
		// the app's (the uptime probe tells them apart by it).
		w.Header().Set(model.DoorHeader, model.DoorHeaderValue)
	}
	switch v.kind {
	case doorPass:
		if v.user != "" || v.role != "" {
			w.Header().Set(DoorUserHeader, v.user)
			w.Header().Set(DoorRoleHeader, v.role)
		}
		w.WriteHeader(http.StatusOK)
	case doorSignIn:
		if !browser {
			http.Error(w, DoorSignInText, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Location", "https://"+q.host+model.DoorPrefix+"start?to="+url.QueryEscape(model.SafeReturnPath(q.uri)))
		w.WriteHeader(http.StatusFound)
	case doorNoAccess:
		g.doorRefusal(w, q, http.StatusForbidden, "No access", "You don't have access to this app.", "Ask a team admin to add you.", DoorNoAccessText, v.entry)
	case doorNotTeam:
		g.doorRefusal(w, q, http.StatusForbidden, "No access", "You don't have access to this app.", "Ask a team admin to invite you.", DoorNotTeamText, doorEntry{})
	case doorCantCheck:
		w.Header().Set("Retry-After", "60")
		g.doorRefusal(w, q, http.StatusServiceUnavailable, "Try again in a minute", "We can't check your sign-in right now.", "Try again in a minute.", DoorCantCheckText, doorEntry{})
	case doorNotSetUp:
		g.doorRefusal(w, q, http.StatusForbidden, "Not available", "Sign-in for this app isn't set up yet.", "Ask a team admin.", DoorNotSetUpText, doorEntry{})
	default:
		g.doorRefusal(w, q, http.StatusForbidden, "Not available", "This app is not available.", "Check the address.", "This app is not available.", doorEntry{})
	}
}

// doorRefusal writes a refusal: a plain page for a browser, the sentence
// for anything else. A member of the team who is not on the app's list
// gets a link to ask for access at the console (e.entry set).
func (g *Gateway) doorRefusal(w http.ResponseWriter, q doorRequest, code int, title, heading, line, text string, e doorEntry) {
	wakerHeaders(w)
	if !q.html {
		http.Error(w, text, code)
		return
	}
	extra := ""
	if c := g.doorClientNow(); c != nil && e.App.ID != "" {
		u := c.Issuer + "/access/request?install=" + url.QueryEscape(itoa64(c.InstallID)) + "&app=" + url.QueryEscape(e.App.Name)
		extra = `<p style="margin-top:1rem"><a href="` + html.EscapeString(u) + `">Request access</a></p>`
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex">
<title>` + html.EscapeString(title) + `</title>
<style>body{margin:0;font:16px/1.5 system-ui,sans-serif;color:#1c1c1c;background:#fafaf7}main{max-width:32rem;margin:20vh auto;padding:0 1.5rem}h1{font-size:1.4rem;margin:0 0 .5rem}p{margin:0;color:#555}a{color:#1c1c1c}</style>
</head><body><main>
<h1>` + html.EscapeString(heading) + `</h1>
<p>` + html.EscapeString(line) + `</p>` + extra + `
</main></body></html>
`))
}

// --- HTTP: start, callback, signout ---

// serveDoor answers /.hatchyard/door/ on a private app's address.
func (g *Gateway) serveDoor(w http.ResponseWriter, r *http.Request, e doorEntry) {
	wakerHeaders(w)
	w.Header().Set(model.DoorHeader, model.DoorHeaderValue)
	q := doorRequest{host: hostOnly(r.Host), uri: requestURI(r), method: r.Method, html: acceptsHTML(r)}
	if !g.reachAllowed(r, e.App.AllowMode, e.App.AllowFrom) {
		// The door Ingress has no ipAllowList: the network is checked here.
		serveRefused(w, r)
		return
	}
	if !g.visitorLimiter(clientAddr(r)).Allow() {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Too many requests. Wait a minute and try again.", http.StatusTooManyRequests)
		return
	}
	switch strings.TrimPrefix(r.URL.Path, model.DoorPrefix) {
	case "start":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
			return
		}
		g.serveDoorStart(w, r, q, e)
	case "callback":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
			return
		}
		g.serveDoorCallback(w, r, q, e)
	case "signout":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
			return
		}
		g.serveDoorSignout(w, r, q)
	default:
		http.NotFound(w, r)
	}
}

// serveDoorStart starts a sign-in: it keeps a state, a nonce and a PKCE
// verifier for ten minutes, binds them to this browser with the state
// cookie, and sends the browser to the console.
func (g *Gateway) serveDoorStart(w http.ResponseWriter, r *http.Request, q doorRequest, e doorEntry) {
	c := g.doorClientNow()
	if !e.App.Private() {
		http.Redirect(w, r, model.SafeReturnPath(r.URL.Query().Get("to")), http.StatusFound)
		return
	}
	if c == nil {
		g.writeDoorVerdict(w, q, doorVerdict{kind: doorNotSetUp})
		return
	}
	p := &doorPending{appID: e.App.ID, host: q.host, to: model.SafeReturnPath(r.URL.Query().Get("to")), addr: doorAddrKey(clientAddr(r)),
		verifier: doorRandom(48), nonce: doorRandom(24), cookie: doorRandom(32), at: g.now()}
	state := doorRandom(24)
	g.door.mu.Lock()
	g.prunePendingLocked()
	if len(g.door.pending) >= doorMaxPending || g.door.pendingBy[p.addr] >= doorMaxPendingPerAddr {
		g.door.mu.Unlock()
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Too many sign-ins at once. Try again in a minute.", http.StatusServiceUnavailable)
		return
	}
	if g.door.pending == nil {
		g.door.pending, g.door.pendingBy = map[string]*doorPending{}, map[string]int{}
	}
	g.door.pending[state] = p
	g.door.pendingBy[p.addr]++
	g.door.mu.Unlock()
	sum := sha256.Sum256([]byte(p.verifier))
	v := url.Values{
		"response_type":         {"code"},
		"client_id":             {c.ClientID},
		"redirect_uri":          {doorRedirectURI(q.host)},
		"scope":                 {doorScope},
		"state":                 {state},
		"nonce":                 {p.nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	http.SetCookie(w, &http.Cookie{Name: DoorStateCookie, Value: p.cookie, Path: "/", MaxAge: int(doorStateTTL / time.Second),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	w.Header().Set("Location", c.authorizeURL()+"?"+v.Encode())
	w.WriteHeader(http.StatusFound)
}

// doorAddrKey is the address a sign-in counts against: an IPv6 address
// by its /64, since one client is commonly handed a whole /64.
func doorAddrKey(addr string) string {
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return addr
	}
	ip = ip.Unmap()
	if ip.Is4() {
		return ip.String()
	}
	return netip.PrefixFrom(ip.WithZone(""), 64).Masked().String()
}

// doorRedirectURI is the callback address of a host, as registered with
// the console.
func doorRedirectURI(host string) string { return "https://" + host + model.DoorPrefix + "callback" }

// dropPendingLocked forgets the sign-in of state. Holds mu.
func (g *Gateway) dropPendingLocked(state string) {
	p, ok := g.door.pending[state]
	if !ok {
		return
	}
	delete(g.door.pending, state)
	if g.door.pendingBy[p.addr]--; g.door.pendingBy[p.addr] <= 0 {
		delete(g.door.pendingBy, p.addr)
	}
}

// prunePendingLocked drops sign-ins older than doorStateTTL. Holds mu.
func (g *Gateway) prunePendingLocked() {
	now := g.now()
	for k, p := range g.door.pending {
		if now.Sub(p.at) > doorStateTTL {
			g.dropPendingLocked(k)
		}
	}
}

// serveDoorCallback finishes a sign-in: the state must be one this
// gateway started, for this host, within ten minutes, from this browser
// (the state cookie); the code is exchanged and the ID token checked; the
// person must be on the team. Then the session is stored, its cookie set
// and the browser sent where it started.
func (g *Gateway) serveDoorCallback(w http.ResponseWriter, r *http.Request, q doorRequest, e doorEntry) {
	clearState := &http.Cookie{Name: DoorStateCookie, Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode}
	qs := r.URL.Query()
	state := qs.Get("state")
	g.door.mu.Lock()
	p := g.door.pending[state]
	if p != nil {
		g.dropPendingLocked(state) // one use only
	}
	g.door.mu.Unlock()
	bound := p != nil && subtle.ConstantTimeCompare([]byte(doorCookieOf(r, DoorStateCookie)), []byte(p.cookie)) == 1
	if p == nil || !bound || p.host != q.host || p.appID != e.App.ID || g.now().Sub(p.at) > doorStateTTL {
		http.SetCookie(w, clearState)
		g.doorAgainPage(w, q.host, "This sign-in link has expired or was opened in another browser.")
		return
	}
	http.SetCookie(w, clearState)
	c := g.doorClientNow()
	if c == nil {
		g.writeDoorVerdict(w, q, doorVerdict{kind: doorNotSetUp})
		return
	}
	if qs.Get("error") != "" {
		g.doorAgainPage(w, q.host, "The sign-in did not finish.")
		return
	}
	if iss := qs.Get("iss"); iss != "" && iss != c.Issuer {
		g.doorAgainPage(w, q.host, "The sign-in came from somewhere else.")
		return
	}
	code := qs.Get("code")
	if code == "" || len(code) > 512 {
		g.doorAgainPage(w, q.host, "The sign-in did not finish.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tok, status, err := g.doorToken(ctx, c, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {doorRedirectURI(q.host)},
		"code_verifier": {p.verifier},
	})
	if err != nil {
		if status == 0 || status >= 500 {
			g.writeDoorVerdict(w, q, doorVerdict{kind: doorCantCheck})
			return
		}
		g.doorAgainPage(w, q.host, "The sign-in did not finish.")
		return
	}
	claims, err := g.verifyDoorIDToken(ctx, c, tok.IDToken, p.nonce)
	if err != nil {
		g.doorLog().WarnContext(ctx, "door: a sign-in's ID token was refused", "kind", "door", "app", e.App.ID, "err", err.Error())
		g.doorAgainPage(w, q.host, "The sign-in could not be checked.")
		return
	}
	dc := doorClaimsOf(claims)
	if dc.TeamID != c.TeamID {
		g.writeDoorVerdict(w, q, doorVerdict{kind: doorNotTeam})
		return
	}
	cookie := doorRandom(32)
	h := doorHash(cookie)
	var sealed []byte
	if tok.RefreshToken != "" {
		if sealed, err = g.secrets.SealInternal(doorRefreshPurpose, h, []byte(tok.RefreshToken)); err != nil {
			g.writeDoorVerdict(w, q, doorVerdict{kind: doorCantCheck})
			return
		}
	}
	now := g.now().UTC()
	s := store.DoorSession{IDHash: h, AppID: e.App.ID, Sub: dc.Sub, Email: claims.Email, TeamID: dc.TeamID, Role: dc.Role,
		Refresh: sealed, CheckedAt: now, ExpiresAt: now.Add(doorSessionTTL), CreatedAt: now}
	if err := g.store.PutDoorSession(s); err != nil {
		g.writeDoorVerdict(w, q, doorVerdict{kind: doorCantCheck})
		return
	}
	g.cacheDoorSession(s)
	if n, _ := g.store.PruneDoorSessions(now); n > 0 {
		g.door.mu.Lock()
		g.door.sessions = nil
		g.door.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: DoorCookie, Value: cookie, Path: "/", MaxAge: int(doorSessionTTL / time.Second),
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	// Where it started, kept with the state: a path on this address.
	w.Header().Set("Location", model.SafeReturnPath(p.to))
	w.WriteHeader(http.StatusFound)
}

// doorClaimsOf are the door's claims of an ID token.
func doorClaimsOf(c idClaims) model.DoorClaims {
	d := model.DoorClaims{Sub: c.Subject}
	if c.TeamClaims != nil {
		if c.TeamID != nil {
			d.TeamID = *c.TeamID
		}
		if c.Role != nil {
			d.Role = *c.Role
		}
	}
	return d
}

// doorAgainPage says a sign-in did not finish, with a link to start again.
func (g *Gateway) doorAgainPage(w http.ResponseWriter, host, why string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusBadRequest)
	start := model.DoorPrefix + "start?to=%2F"
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex">
<title>Sign in again</title>
<style>body{margin:0;font:16px/1.5 system-ui,sans-serif;color:#1c1c1c;background:#fafaf7}main{max-width:32rem;margin:20vh auto;padding:0 1.5rem}h1{font-size:1.4rem;margin:0 0 .5rem}p{margin:0;color:#555}a{color:#1c1c1c}</style>
</head><body><main>
<h1>Sign in again</h1>
<p>` + html.EscapeString(why) + ` <a href="` + html.EscapeString(start) + `">Sign in again</a>.</p>
</main></body></html>
`))
}

// serveDoorSignout ends the browser's session on this app. It takes a
// POST from a page of the same address only (Origin, or Sec-Fetch-Site),
// since every workspace shares one site and SameSite=Lax would not stop
// another workspace's page.
func (g *Gateway) serveDoorSignout(w http.ResponseWriter, r *http.Request, q doorRequest) {
	origin := r.Header.Get("Origin")
	site := r.Header.Get("Sec-Fetch-Site")
	if !(origin == "https://"+q.host || (origin == "" && site == "same-origin")) {
		http.Error(w, "Sign out from the app's own page.", http.StatusForbidden)
		return
	}
	if v := doorCookieOf(r, DoorCookie); validDoorCookie(v) {
		h := doorHash(v)
		if s, err := g.store.GetDoorSession(h); err == nil {
			g.revokeDoorRefresh(r.Context(), s)
		}
		g.dropDoorSession(h)
	}
	http.SetCookie(w, &http.Cookie{Name: DoorCookie, Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	writePlainPage(w, http.StatusOK, "Signed out", "You're signed out of this app.", "Close this page, or open the app again to sign in.")
}

// doorLog is where the door writes.
func (g *Gateway) doorLog() *slog.Logger { return g.sleepLog() }
