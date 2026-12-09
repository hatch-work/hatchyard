package gateway

// Private setup sessions: the "Finish setup" link for an app whose first
// admin can only be made in its own web page (recipe bootstrap: manual,
// such as Uptime Kuma).
//
// Such an app runs with no public address while it waits (state
// needs-setup): whoever opened its setup page first would become its admin.
// The console that installed the app asks for a session (POST
// /api/apps/{id}/setup-session, with the app's setup token, which only that
// console holds) for the app's installer or a team admin, and sends their
// browser to the link it gets. The browser then talks to this gateway over
// its own TLS name, never through the console.
//
// Why a host of its own (hatchyard-setup.<domain>) and not a path under
// yard.<domain>: apps like Uptime Kuma cannot run under a path prefix.
// Their pages load /assets/… and open /socket.io/ from the site's root,
// built into their JavaScript, which no rewriting of HTML or redirects
// reaches. On a host of its own the app is at its root, exactly as it will
// be once published, so its pages, redirects and WebSockets work unchanged.
// The name starts with "hatchyard", which no app may take, it is under the
// wildcard the stack's apps already use, and it is never shared with the
// operator API: on that host the gateway serves nothing but this proxy.
//
// The tradeoff: one host, one origin, for every app's setup. Two apps'
// setup pages open at once in one browser would share cookies, storage and
// service workers, and one could act on the other's session. So a stack
// has at most ONE live setup session, for any app: making one ends the one
// before (the console says which app's setup is open), entering clears the
// origin's storage and cache, and no service worker can be
// registered on the host. The handoff expires the cookies an earlier setup
// left, and only cookies the current app set are forwarded to it.
//
// What this cannot stop: a tab of an earlier app's setup page left open.
// Clear-Site-Data does not stop running pages, so that tab's script is
// still on the setup origin, and once the next session's cookie is set it
// is sent with the old tab's requests too, to the new app. It takes a
// malicious or compromised frontend in the earlier app and a tab left
// open; the console's notice names the open setup page, and people should
// close a setup tab when they are done. A host per session
// (hatchyard-setup-<id>.<domain>) would separate them fully, but needs a
// certificate per host, or a wildcard certificate the stack does not have
// yet: later work.
//
// The rules:
//   - A session is bound to one app, made only while that app is in
//     needs-setup and its recipe's setup is manual, and lasts at most
//     SetupTTL. Publishing, any other request for the app, a state other
//     than needs-setup, deleting the app and a newer session (for any app)
//     end it. Ending closes its WebSockets.
//   - The entry link carries a 256-bit token, kept here only as a hash and
//     only in memory (a restart ends every session). It works once (HEAD
//     does not use it up): entering answers a small page that clears the
//     origin's data (Clear-Site-Data: "cache", "storage"; not "cookies",
//     which would reach every site on the domain) and moves
//     on, from the setup host itself, to a one-time handoff path that sets
//     the session cookie (another secret; __Host-, HttpOnly, Secure,
//     SameSite=Strict) and redirects to "/". The extra hop is what lets a
//     Strict cookie work: a redirect chain the console started is
//     cross-site, so the cookie would not be sent at its end; a navigation
//     the setup host's own page starts is same-origin.
//   - Only the setup page itself may drive it: a request with an Origin
//     other than the setup host's, or a same-site or cross-site request
//     that is not a top-level GET navigation (Sec-Fetch-*), is refused, so
//     another app on the stack's domain cannot post to the setup page or
//     open its WebSocket. Upgrades are for WebSocket only.
//   - Requests go only to the app's own Service, in its app-<name>
//     namespace (made by Hatchyard, labelled with this app's id), on the
//     port the recipe's setup names. Nothing else is reachable: any other
//     request on the host, a wrong or ended token, another app's id all get
//     the same 404.
//   - The gateway's own headers never reach the app: Authorization, the
//     session cookie and any __Host- or hatchyard cookie are dropped.
//     Answers get Cache-Control: no-store; cookies lose their Domain
//     (host-only) and become Secure; Clear-Site-Data and
//     Service-Worker-Allowed are dropped; the app's own
//     Content-Security-Policy passes through as it is.
//   - Making, refusing, entering and ending are audited. Requests are rate
//     limited per session, refusals per client address.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// SetupTTL is how long a setup session lasts, at most.
const SetupTTL = 30 * time.Minute

// SetupHostLabel is the first label of the setup host: the setup proxy is
// served at <SetupHostLabel>.<domain>, beside yard.<domain>.
const SetupHostLabel = "hatchyard-setup"

// SetupHost is the setup proxy's host for the stack's domain.
func SetupHost(domain string) string { return SetupHostLabel + "." + domain }

const (
	// setupCookie holds the session's cookie secret. __Host- makes the
	// browser keep it only when Secure, host-only and Path=/.
	setupCookie = "__Host-hatchyard-setup"
	// setupCookieIP is the session cookie in IP mode, where the setup
	// page may be plain http: __Host- needs Secure, which a browser does
	// not keep over http. Still HttpOnly, SameSite=Strict, Path=/, and
	// tied to the client address that entered the session.
	setupCookieIP = "hatchyard-setup"
	// setupEnter is the entry path: /_hatchyard/setup/<app id>/<token>.
	setupEnter = "/_hatchyard/setup/"
	// setupHandoff is the one-time path the entry page moves on to:
	// /_hatchyard/continue/<code>.
	setupHandoff = "/_hatchyard/continue/"
	// setupClearSiteData is what entering clears: the setup origin's cache
	// and storage (service workers included), never cookies (see
	// setupEnterSession).
	setupClearSiteData = `"cache", "storage"`
	// setupHandoffTTL is how long the handoff code lasts.
	setupHandoffTTL = 2 * time.Minute
	// setupTokenPrefix starts every setup secret.
	setupTokenPrefix = "hys_"
	// appSetupToken is where the hash of an app's setup token is kept.
	appSetupToken = "meta.setup_token"
	// Limits: requests a second per session (with a burst for a page's
	// assets), open WebSockets per session, refusals a minute per address
	// (and how many addresses are tracked), and the largest request body.
	setupPerSecond   = 50
	setupBurst       = 300
	setupMaxSockets  = 16
	setupMissPerMin  = 30
	setupMaxTracked  = 10000
	setupMaxBody     = 16 << 20
	setupMaxByLength = 200
)

var setupTokenRe = regexp.MustCompile(`^hys_[A-Za-z0-9_-]{43}$`)

// setupState is the stack's one live session and the refusal limiters.
type setupState struct {
	// create is the stack's setup lock: one session is made at a time,
	// so two can never both be live.
	create sync.Mutex
	mu     sync.Mutex
	cur    *setupSession
	misses map[string]*rate.Limiter // by client address
	// owned checks the app's namespace in the cluster (SetSetupNamespaceCheck).
	owned func(ctx context.Context, namespace, appID string) error
}

// Stages of a session: made (its entry token works), entered (its handoff
// code works), live (its cookie works).
const (
	stageMade = iota
	stageEntered
	stageLive
)

// setupSession is one session.
type setupSession struct {
	appID, appName, by string
	expires            time.Time
	target             string // host:port of the app's Service
	ctx                context.Context
	end                context.CancelFunc
	limit              *rate.Limiter
	sockets            atomic.Int32
	// cookies are the names of the cookies the app set during this
	// session: the only ones forwarded to it.
	cookieMu sync.Mutex
	cookies  map[string]bool
	// Guarded by setupState.mu.
	// client is the address that used the entry link (IP mode): the
	// handoff and every request after must come from it.
	client                             string
	stage                              int
	entryHash, handoffHash, cookieHash [32]byte
	handoffUntil                       time.Time
}

// setupMaxCookies bounds the cookie names a session remembers.
const setupMaxCookies = 64

func (s *setupSession) addCookie(name string) {
	s.cookieMu.Lock()
	defer s.cookieMu.Unlock()
	if s.cookies == nil {
		s.cookies = map[string]bool{}
	}
	if len(s.cookies) < setupMaxCookies {
		s.cookies[name] = true
	}
}

func (s *setupSession) hasCookie(name string) bool {
	s.cookieMu.Lock()
	defer s.cookieMu.Unlock()
	return s.cookies[name]
}

// SetSetupNamespaceCheck sets how the gateway checks that a namespace in
// the cluster is the app's: made by Hatchyard and labelled with its id.
// Without it (a gateway outside a cluster) no session is made.
func (g *Gateway) SetSetupNamespaceCheck(f func(ctx context.Context, namespace, appID string) error) {
	g.setup.mu.Lock()
	defer g.setup.mu.Unlock()
	g.setup.owned = f
}

// setupHost is this gateway's setup host, or "" when it has no domain.
func (g *Gateway) setupHost() string {
	if g.opts.Domain == "" {
		return ""
	}
	return SetupHost(strings.ToLower(g.opts.Domain))
}

// setupTarget is where the app's setup requests go.
func (g *Gateway) setupTarget(a App, port int) string {
	if g.opts.SetupTarget != nil {
		return g.opts.SetupTarget(a.Namespace, a.Name, port)
	}
	return net.JoinHostPort(a.Name+"."+a.Namespace+".svc.cluster.local", strconv.Itoa(port))
}

// mintSetupToken makes the app's setup token and keeps its SHA-256. Only
// the create answer carries the token itself.
func (g *Gateway) mintSetupToken(ctx context.Context, id string) (string, error) {
	if g.secrets == nil {
		return "", nil
	}
	tok := randomHex(32)
	sum := sha256.Sum256([]byte(tok))
	if err := g.secrets.Put(ctx, store.AppSecretScope(id), appSetupToken, []byte(hex.EncodeToString(sum[:]))); err != nil {
		return "", fmt.Errorf("the app's setup token could not be stored")
	}
	return tok, nil
}

// checkSetupToken refuses a token that is not the app's.
func (g *Gateway) checkSetupToken(ctx context.Context, a App, token string) error {
	if g.secrets == nil {
		return refuse(http.StatusServiceUnavailable, "this gateway has no secret store")
	}
	want, err := g.secrets.Get(ctx, store.AppSecretScope(a.ID), appSetupToken)
	if errors.Is(err, ErrSecretNotFound) {
		return refuse(http.StatusConflict, "%s was installed before private setup pages existed, so no console holds its setup token; remove it and install it again (its setup was never finished, so it holds nothing to keep)", a.Name)
	}
	if err != nil {
		return errors.New("the app's setup token could not be read")
	}
	sum := sha256.Sum256([]byte(token))
	if token == "" || subtle.ConstantTimeCompare(want, []byte(hex.EncodeToString(sum[:]))) != 1 {
		return refuse(http.StatusForbidden, "only the console that installed %s can open its setup page", a.Name)
	}
	return nil
}

// setupPort checks the app may have a setup session now and returns the
// port its recipe's setup names.
func (g *Gateway) setupPort(ctx context.Context, a App) (int, error) {
	if a.State != "needs-setup" {
		return 0, refuse(http.StatusConflict, "app %s is %s; only an app waiting for its setup has a setup page to open", a.Name, a.State)
	}
	rec, err := g.appRecipe(a)
	if err != nil {
		return 0, err
	}
	b := rec.Bootstrap
	if b == nil || !b.Manual {
		return 0, refuse(http.StatusConflict, "%s sets itself up; there is no setup page to open", a.Recipe)
	}
	if a.Namespace != AppNamespace(a.Name) {
		return 0, refuse(http.StatusConflict, "app %s is not in its own namespace", a.Name)
	}
	port := 0
	for _, p := range rec.Run.Ports {
		if p.Name == b.Port {
			port = p.Port
		}
	}
	if port < 1 || port > 65535 {
		return 0, refuse(http.StatusConflict, "%s's setup port %s is not one of its ports", a.Recipe, b.Port)
	}
	g.setup.mu.Lock()
	owned := g.setup.owned
	g.setup.mu.Unlock()
	if owned == nil {
		return 0, refuse(http.StatusServiceUnavailable, "this gateway does not run in the cluster, so it cannot open an app's setup page")
	}
	if err := owned(ctx, a.Namespace, a.ID); err != nil {
		return 0, refuse(http.StatusConflict, "app %s's namespace cannot be used: %s", a.Name, err.Error())
	}
	return port, nil
}

// CreateSetupSession opens a private setup session for the app: a link to
// its own setup page, good for SetupTTL. The stack's session before, for
// any app, ends.
func (g *Gateway) CreateSetupSession(ctx context.Context, keyName, id string, in SetupSessionInput) (SetupSession, error) {
	var base *url.URL
	switch host := g.setupHost(); {
	case host != "":
		base = &url.URL{Scheme: "https", Host: host}
	case g.ipMode() && g.opts.SetupURL != "":
		u, err := url.Parse(g.opts.SetupURL)
		if err != nil {
			return SetupSession{}, refuse(http.StatusServiceUnavailable, "this gateway's setup address (HATCHYARD_SETUP_URL) is not valid; run hatchyard upgrade on the server")
		}
		base = &url.URL{Scheme: u.Scheme, Host: u.Host}
	case g.ipMode():
		return SetupSession{}, refuse(http.StatusServiceUnavailable, "this gateway has no address for setup pages (HATCHYARD_SETUP_URL); run hatchyard upgrade on the server")
	default:
		return SetupSession{}, refuse(http.StatusServiceUnavailable, "this gateway does not know the stack's domain (HATCHYARD_DOMAIN), so it has no address for setup pages")
	}
	by := scrubText(in.By, setupMaxByLength)
	g.setup.create.Lock()
	defer g.setup.create.Unlock()
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return SetupSession{}, err
	}
	port, err := g.setupPort(ctx, a)
	if err == nil {
		err = g.checkSetupToken(ctx, a, in.Token)
	}
	if err != nil {
		g.audit(ctx, keyName, "apps.setup_session", fmt.Sprintf(`{"app":%q,"by":%q}`, id, by), StatusRefused, err.Error())
		return SetupSession{}, err
	}
	token, err := newSetupToken()
	if err != nil {
		return SetupSession{}, err
	}
	now := g.now()
	sctx, end := context.WithDeadline(context.Background(), now.Add(SetupTTL))
	s := &setupSession{
		appID: a.ID, appName: a.Name, by: by, expires: now.Add(SetupTTL), target: g.setupTarget(a, port),
		ctx: sctx, end: end, limit: rate.NewLimiter(setupPerSecond, setupBurst),
		entryHash: sha256.Sum256([]byte(token)),
	}
	g.setup.mu.Lock()
	old := g.setup.cur
	ended := ""
	if old != nil {
		old.end()
		if now.Before(old.expires) {
			ended = old.appName
		}
	}
	g.setup.cur = s
	g.setup.mu.Unlock()
	if ended != "" {
		g.audit(ctx, keyName, "apps.setup_session.end", fmt.Sprintf(`{"app":%q,"why":"a setup session for %s was opened"}`, old.appID, a.Name), StatusOK, "")
	}
	g.audit(ctx, keyName, "apps.setup_session", fmt.Sprintf(`{"app":%q,"name":%q,"by":%q,"expires":%q}`, a.ID, a.Name, by, s.expires.UTC().Format(time.RFC3339)), StatusOK, "")
	u := url.URL{Scheme: base.Scheme, Host: base.Host, Path: setupEnter + a.ID + "/" + token}
	return SetupSession{URL: u.String(), AppID: a.ID, AppName: a.Name, ExpiresAt: s.expires.UTC(), Ended: ended}, nil
}

// CurrentSetupSession is the stack's live setup session, without its link.
func (g *Gateway) CurrentSetupSession() (SetupSession, bool) {
	g.setup.mu.Lock()
	defer g.setup.mu.Unlock()
	g.sweepSetupLocked(g.now())
	s := g.setup.cur
	if s == nil {
		return SetupSession{}, false
	}
	return SetupSession{AppID: s.appID, AppName: s.appName, ExpiresAt: s.expires.UTC()}, true
}

// EndSetupSessions ends the app's setup session, if the stack's live one
// is the app's, and closes its connections. why goes into the audit row.
func (g *Gateway) EndSetupSessions(ctx context.Context, appID, why string) {
	g.setup.mu.Lock()
	s := g.setup.cur
	if s == nil || s.appID != appID {
		g.setup.mu.Unlock()
		return
	}
	s.end()
	g.setup.cur = nil
	g.setup.mu.Unlock()
	g.audit(ctx, "", "apps.setup_session.end", fmt.Sprintf(`{"app":%q,"why":%q}`, appID, why), StatusOK, "")
}

// SweepSetupSessions drops a session past its time; it says how many.
// Lookups drop it too, so this only frees memory early.
func (g *Gateway) SweepSetupSessions() int {
	g.setup.mu.Lock()
	defer g.setup.mu.Unlock()
	return g.sweepSetupLocked(g.now())
}

func (g *Gateway) sweepSetupLocked(now time.Time) int {
	if s := g.setup.cur; s != nil && (!now.Before(s.expires) || s.ctx.Err() != nil) {
		s.end()
		g.setup.cur = nil
		return 1
	}
	return 0
}

func newSetupToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return setupTokenPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// setupSessionAt is the live session whose secret of the given stage is
// secret, or nil.
func (g *Gateway) setupSessionAt(secret string, stage int) *setupSession {
	if !setupTokenRe.MatchString(secret) {
		return nil
	}
	h := sha256.Sum256([]byte(secret))
	g.setup.mu.Lock()
	defer g.setup.mu.Unlock()
	now := g.now()
	g.sweepSetupLocked(now)
	s := g.setup.cur
	if s == nil || s.stage != stage {
		return nil
	}
	var want [32]byte
	switch stage {
	case stageMade:
		want = s.entryHash
	case stageEntered:
		if !now.Before(s.handoffUntil) {
			return nil
		}
		want = s.handoffHash
	case stageLive:
		want = s.cookieHash
	}
	if subtle.ConstantTimeCompare(h[:], want[:]) != 1 {
		return nil
	}
	return s
}

// advanceSetup moves s from stage from to the next, keyed by a new secret
// it returns; "" when another request moved it first. Entering records
// client, the address that used the entry link; the handoff must come from
// the same address (in IP mode, where setupClientOK checks it).
func (g *Gateway) advanceSetup(s *setupSession, from int, client string) (string, error) {
	secret, err := newSetupToken()
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(secret))
	g.setup.mu.Lock()
	defer g.setup.mu.Unlock()
	if g.setup.cur != s || s.stage != from {
		return "", nil
	}
	if from == stageEntered && g.ipMode() && client != s.client {
		return "", nil
	}
	s.stage = from + 1
	switch s.stage {
	case stageEntered:
		s.client = client
		s.entryHash = [32]byte{}
		s.handoffHash, s.handoffUntil = h, g.now().Add(setupHandoffTTL)
	case stageLive:
		s.handoffHash = [32]byte{}
		s.cookieHash = h
	}
	return secret, nil
}

// clientAddr is the browser's address: the last X-Forwarded-For entry,
// which Traefik in front of the gateway appends, else the peer.
func clientAddr(r *http.Request) string {
	if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
		parts := strings.Split(xff[len(xff)-1], ",")
		if ip := strings.TrimSpace(parts[len(parts)-1]); ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// peerIP is the address of whoever connected. In IP mode the setup
// listener reads it from the forwarder's PROXY line, so it is the browser
// itself, or a program on the server (an SSH tunnel, a reverse proxy).
func peerIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// fromLoopback reports whether the connection came from the server itself.
func fromLoopback(r *http.Request) bool {
	ip := net.ParseIP(peerIP(r))
	return ip != nil && ip.IsLoopback()
}

// setupClient is the browser's address on the setup proxy. In domain mode
// it is clientAddr (Traefik is in front). In IP mode it is the peer, unless
// the peer is a program on the server itself (a reverse proxy), whose last
// X-Forwarded-For entry is then taken: nobody off the server can reach
// 127.0.0.1 to forge it.
func (g *Gateway) setupClient(r *http.Request) string {
	if !g.ipMode() {
		return clientAddr(r)
	}
	if fromLoopback(r) {
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			parts := strings.Split(xff[len(xff)-1], ",")
			if ip := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(ip) != nil {
				return ip
			}
		}
	}
	return peerIP(r)
}

// setupSecure reports whether the browser reached the setup page over
// https. Always in domain mode; in IP mode only when a reverse proxy on the
// server itself says so.
func (g *Gateway) setupSecure(r *http.Request) bool {
	if !g.ipMode() {
		return true
	}
	return fromLoopback(r) && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

// setupCookieName is the session cookie's name for this gateway's mode.
func (g *Gateway) setupCookieName() string {
	if g.ipMode() {
		return setupCookieIP
	}
	return setupCookie
}

// setupClientOK reports whether r comes from the address that entered s.
// Only IP mode ties a session to an address: there every door shares one
// cookie jar, so another app's server could otherwise replay the cookie.
func (g *Gateway) setupClientOK(s *setupSession, r *http.Request) bool {
	if !g.ipMode() {
		return true
	}
	g.setup.mu.Lock()
	want := s.client
	g.setup.mu.Unlock()
	return want != "" && g.setupClient(r) == want
}

// SetupHandler serves the setup proxy on a listener of its own: IP mode's
// setup port, where there is no host name to tell it from the operator
// API. It serves nothing else.
func (g *Gateway) SetupHandler() http.Handler {
	return trace(requestID(recovery(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.serveSetup(w, r, "")
	}))))
}

// setupHeaders are set on every answer the gateway itself writes on the
// setup host.
func setupHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	h.Set("X-Content-Type-Options", "nosniff")
}

// missLimiter is the address's refusal limiter. When too many addresses
// are tracked, full ones are dropped; if that frees nothing, an address
// not tracked yet is held back.
func (g *Gateway) missLimiter(addr string) *rate.Limiter {
	g.setup.mu.Lock()
	defer g.setup.mu.Unlock()
	if g.setup.misses == nil {
		g.setup.misses = map[string]*rate.Limiter{}
	}
	if lim, ok := g.setup.misses[addr]; ok {
		return lim
	}
	if len(g.setup.misses) >= setupMaxTracked {
		for a, lim := range g.setup.misses {
			if lim.Tokens() >= setupMissPerMin {
				delete(g.setup.misses, a)
			}
		}
		if len(g.setup.misses) >= setupMaxTracked {
			return rate.NewLimiter(0, 0)
		}
	}
	lim := rate.NewLimiter(rate.Limit(float64(setupMissPerMin)/60), setupMissPerMin)
	g.setup.misses[addr] = lim
	return lim
}

// setupMiss answers a refused request on the setup host: the same 404 for
// every reason, rate limited per address, sampled into the audit log. A
// request with a live session never comes here, so a busy address does not
// hold back a session.
func (g *Gateway) setupMiss(w http.ResponseWriter, r *http.Request, why string) {
	lim := g.missLimiter(g.setupClient(r))
	g.recordAnon(r, StatusNotFound, "setup host: "+why)
	setupHeaders(w)
	if !lim.Allow() {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Too many requests. Wait a minute and try again.", http.StatusTooManyRequests)
		return
	}
	http.Error(w, "Not found. This private setup link has ended or is not valid. Open the app's page in the console and choose Finish setup again.", http.StatusNotFound)
}

// setupForbidden refuses a request the setup page itself would not send.
func (g *Gateway) setupForbidden(w http.ResponseWriter, r *http.Request, why string) {
	g.recordAnon(r, StatusRefused, "setup host: "+why)
	setupHeaders(w)
	http.Error(w, "Refused: only the setup page itself may send this request.", http.StatusForbidden)
}

// browserRefusal says why the browser's own headers show the request did
// not come from the setup page itself, or "". origins are the setup page's
// own origins.
func browserRefusal(r *http.Request, origins []string) string {
	if o := r.Header.Values("Origin"); len(o) > 0 && (len(o) > 1 || !slices.ContainsFunc(origins, func(want string) bool { return strings.EqualFold(o[0], want) })) {
		return "origin " + strings.Join(o, ",")
	}
	switch site := r.Header.Get("Sec-Fetch-Site"); site {
	case "same-site", "cross-site":
		if r.Method != http.MethodGet || r.Header.Get("Sec-Fetch-Mode") != "navigate" || r.Header.Get("Sec-Fetch-Dest") != "document" {
			return site + " request that is not a page navigation"
		}
	}
	if r.Header.Get("Service-Worker") != "" {
		return "service worker script"
	}
	if up := r.Header.Values("Upgrade"); len(up) > 0 && (len(up) > 1 || !strings.EqualFold(strings.TrimSpace(up[0]), "websocket")) {
		return "upgrade to " + strings.Join(up, ",")
	}
	return ""
}

// serveSetup serves every request on the setup host, or, with host "", on
// IP mode's setup listener.
func (g *Gateway) serveSetup(w http.ResponseWriter, r *http.Request, host string) {
	origins := []string{"https://" + host}
	if host == "" {
		// No name to check: the page's origin is the scheme and the
		// request's own host. That holds on the bare port and behind a
		// reverse proxy with a name, and still refuses another app's port.
		origins = []string{"http://" + r.Host, "https://" + r.Host}
	}
	if why := browserRefusal(r, origins); why != "" {
		g.setupForbidden(w, r, why)
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, setupEnter); ok {
		g.setupEnterSession(w, r, rest)
		return
	}
	if code, ok := strings.CutPrefix(r.URL.Path, setupHandoff); ok {
		g.setupHandoffSession(w, r, code)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/_hatchyard/") {
		g.setupMiss(w, r, "unknown path")
		return
	}
	var s *setupSession
	if c, err := r.Cookie(g.setupCookieName()); err == nil {
		s = g.setupSessionAt(c.Value, stageLive)
	}
	if s == nil {
		g.setupMiss(w, r, "no live session")
		return
	}
	if !g.setupClientOK(s, r) {
		g.setupMiss(w, r, "session cookie from another address")
		return
	}
	a, err := g.GetApp(r.Context(), s.appID)
	if err != nil || a.State != "needs-setup" {
		g.EndSetupSessions(r.Context(), s.appID, "the app no longer waits for its setup")
		g.setupMiss(w, r, "app not waiting for setup")
		return
	}
	if !s.limit.Allow() {
		setupHeaders(w)
		w.Header().Set("Retry-After", "5")
		http.Error(w, "Too many requests. Wait a moment and try again.", http.StatusTooManyRequests)
		return
	}
	if isUpgrade(r) {
		if s.sockets.Add(1) > setupMaxSockets {
			s.sockets.Add(-1)
			setupHeaders(w)
			http.Error(w, "Too many open connections to this setup page.", http.StatusTooManyRequests)
			return
		}
		defer s.sockets.Add(-1)
	}
	if r.ContentLength > setupMaxBody {
		setupHeaders(w)
		http.Error(w, "The request is too large.", http.StatusRequestEntityTooLarge)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, setupMaxBody)
	// The request, and a WebSocket it opens, end with the session.
	ctx, cancel := context.WithDeadline(r.Context(), s.expires)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	g.setupProxy(s, g.setupSecure(r)).ServeHTTP(w, r.WithContext(ctx))
}

// setupEnterSession uses up the entry link: it clears the site's data and
// answers a page that moves on to the handoff path.
func (g *Gateway) setupEnterSession(w http.ResponseWriter, r *http.Request, rest string) {
	appID, token, ok := strings.Cut(rest, "/")
	if r.Method == http.MethodHead {
		// Link checkers and prefetchers: nothing is used up or told.
		setupHeaders(w)
		w.WriteHeader(http.StatusOK)
		return
	}
	if !ok || !appIDRe.MatchString(appID) || r.Method != http.MethodGet {
		g.setupMiss(w, r, "bad entry link")
		return
	}
	s := g.setupSessionAt(token, stageMade)
	if s == nil || s.appID != appID {
		g.setupMiss(w, r, "no session for this app and link")
		return
	}
	a, err := g.GetApp(r.Context(), appID)
	if err == nil {
		_, err = g.setupPort(r.Context(), a)
	}
	if err != nil {
		g.EndSetupSessions(r.Context(), appID, "the app cannot be set up now")
		g.setupMiss(w, r, "app cannot be set up now")
		return
	}
	code, err := g.advanceSetup(s, stageMade, g.setupClient(r))
	if err != nil || code == "" {
		g.setupMiss(w, r, "entry link used already")
		return
	}
	setupHeaders(w)
	// Whatever an earlier session left on this origin: its storage,
	// service workers and cache. Storage is per origin, so only the setup
	// host is cleared. Not "cookies": browsers clear those for the whole
	// registrable domain, which would sign the person out of every app on
	// the stack's domain. The handoff overwrites the old session cookie,
	// and the app's own cookies never reach another app's setup as a
	// session (one session per stack; __Host-/hatchyard names are dropped).
	w.Header().Set("Clear-Site-Data", setupClearSiteData)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	next := html.EscapeString(setupHandoff + code)
	fmt.Fprintf(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=%s"><title>Opening the setup page</title></head><body><p>Opening %s's setup page… <a href="%s">Continue</a></p></body></html>`,
		next, html.EscapeString(a.Name), next)
}

// setupHandoffSession uses up the handoff code: it sets the session cookie
// and redirects to the app.
func (g *Gateway) setupHandoffSession(w http.ResponseWriter, r *http.Request, code string) {
	if r.Method != http.MethodGet {
		g.setupMiss(w, r, "bad handoff")
		return
	}
	// Only the entry page moves on to here.
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		g.setupForbidden(w, r, "handoff from "+site)
		return
	}
	s := g.setupSessionAt(code, stageEntered)
	if s == nil {
		g.setupMiss(w, r, "no session for this handoff")
		return
	}
	if !g.setupClientOK(s, r) {
		g.setupMiss(w, r, "handoff from another address")
		return
	}
	cookie, err := g.advanceSetup(s, stageEntered, g.setupClient(r))
	if err != nil || cookie == "" {
		g.setupMiss(w, r, "handoff used already")
		return
	}
	secure := g.setupSecure(r)
	setupHeaders(w)
	// The handoff is same-origin, so it carries every host-only cookie of
	// the setup host: what an earlier app's setup left (cookies are not
	// in the entry's Clear-Site-Data, see setupEnterSession). Each is
	// expired here, so the new app never gets them. Other sites' Domain=
	// cookies are not touched: a host-only deletion does not reach them.
	for _, old := range r.Cookies() {
		if !platformCookie(old.Name) {
			http.SetCookie(w, &http.Cookie{Name: old.Name, Value: "", Path: "/", MaxAge: -1, Secure: secure})
		}
	}
	// In IP mode over plain http the cookie cannot be Secure (a browser
	// would not keep it); it is tied to the entering address instead.
	http.SetCookie(w, &http.Cookie{
		Name: g.setupCookieName(), Value: cookie, Path: "/", Secure: secure, HttpOnly: true, SameSite: http.SameSiteStrictMode,
		MaxAge: int(s.expires.Sub(g.now()).Seconds()),
	})
	g.audit(r.Context(), "", "apps.setup_session.enter", fmt.Sprintf(`{"app":%q,"by":%q,"from":%q}`, s.appID, s.by, g.setupClient(r)), StatusOK, "")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func isUpgrade(r *http.Request) bool {
	for _, v := range r.Header.Values("Connection") {
		for _, t := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), "upgrade") {
				return true
			}
		}
	}
	return false
}

// setupTransport is the proxy's own transport: no proxy from the
// environment, bounded waits and headers.
var setupTransport = &http.Transport{
	Proxy:                  nil,
	DialContext:            (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ResponseHeaderTimeout:  60 * time.Second,
	MaxResponseHeaderBytes: 64 << 10,
	IdleConnTimeout:        90 * time.Second,
	MaxIdleConnsPerHost:    8,
	ForceAttemptHTTP2:      false,
}

// setupProxy is the reverse proxy to the session's app. secure says the
// browser came over https.
func (g *Gateway) setupProxy(s *setupSession, secure bool) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: s.target}
	proto := "https"
	if !secure {
		proto = "http"
	}
	return &httputil.ReverseProxy{
		Transport: setupTransport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// The app sees the host the browser used, as it will behind
			// its own Ingress (Uptime Kuma checks a WebSocket's Origin
			// against it).
			pr.Out.Host = pr.In.Host
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("Proxy-Authorization")
			stripSetupCookies(pr.Out.Header, s.hasCookie)
			pr.Out.Header.Set("X-Forwarded-For", g.setupClient(pr.In))
			pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
			pr.Out.Header.Set("X-Forwarded-Proto", proto)
		},
		ModifyResponse: func(resp *http.Response) error {
			fixSetupResponse(resp.Header, s.target, resp.Request.Host, s.addCookie, secure)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			setupHeaders(w)
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				http.Error(w, "This private setup session has ended.", http.StatusGone)
				return
			}
			http.Error(w, "The app did not answer. It may still be starting; try again in a moment.", http.StatusBadGateway)
		},
	}
}

// platformCookie says a cookie name is the gateway's or could pass for it:
// the session cookie, any __Host- cookie and any hatchyard one.
func platformCookie(name string) bool {
	n := strings.ToLower(name)
	return strings.HasPrefix(n, "__host-") || strings.HasPrefix(n, "hatchyard") || strings.HasPrefix(n, "__secure-hatchyard")
}

// stripSetupCookies keeps in the Cookie header the app gets only cookies
// the app itself set during this session (set, by name): never the session
// cookie or another __Host- or hatchyard cookie, nor what another app or
// site on the domain left. A cookie the app's own script makes with
// document.cookie is not forwarded either; Uptime Kuma uses none.
func stripSetupCookies(h http.Header, set func(name string) bool) {
	var keep []string
	for _, line := range h.Values("Cookie") {
		for _, part := range strings.Split(line, ";") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			name, _, _ := strings.Cut(p, "=")
			name = strings.TrimSpace(name)
			if platformCookie(name) || !set(name) {
				continue
			}
			keep = append(keep, p)
		}
	}
	h.Del("Cookie")
	if len(keep) > 0 {
		h.Set("Cookie", strings.Join(keep, "; "))
	}
}

// fixSetupResponse cleans the app's answer: no caching, redirects to the
// app's internal address made relative, cookies host-only, Secure (when the browser came over https) and at
// Path=/, no Clear-Site-Data (its "cookies" would reach every site under
// the domain) and no Service-Worker-Allowed. set is told each cookie name
// the app sets.
func fixSetupResponse(h http.Header, internal, public string, set func(name string), secure bool) {
	h.Set("Cache-Control", "no-store")
	h.Del("Expires")
	h.Del("Clear-Site-Data")
	h.Del("Service-Worker-Allowed")
	if loc := h.Get("Location"); loc != "" {
		if u, err := url.Parse(loc); err == nil && u.IsAbs() && (strings.EqualFold(u.Host, internal) || strings.EqualFold(u.Host, public) || strings.EqualFold(u.Hostname(), strings.Split(internal, ":")[0])) {
			rel := u.EscapedPath()
			if rel == "" {
				rel = "/"
			}
			if u.RawQuery != "" {
				rel += "?" + u.RawQuery
			}
			if u.Fragment != "" {
				rel += "#" + u.EscapedFragment()
			}
			h.Set("Location", rel)
		}
	}
	cookies := h.Values("Set-Cookie")
	h.Del("Set-Cookie")
	for _, line := range cookies {
		if c, name := fixSetCookie(line, secure); c != "" {
			h.Add("Set-Cookie", c)
			set(name)
		}
	}
}

// fixSetCookie rewrites one Set-Cookie line of the app's, or drops it
// (""), and says the cookie's name.
func fixSetCookie(line string, secure bool) (string, string) {
	c, err := http.ParseSetCookie(line)
	if err != nil || platformCookie(c.Name) {
		return "", ""
	}
	c.Domain = ""
	c.Path = "/"
	c.Secure = secure
	if !secure && c.SameSite == http.SameSiteNoneMode {
		// A browser refuses SameSite=None without Secure.
		c.SameSite = http.SameSiteLaxMode
	}
	c.Partitioned = false
	return c.String(), c.Name
}
