package gateway

// Private setup sessions: the "Finish setup" link for an app whose first
// admin can only be made in its own web page (recipe bootstrap: manual,
// such as Uptime Kuma).
//
// Such an app runs with no public address while it waits (state
// needs-setup): whoever opened its setup page first would become its admin.
// The console asks for a session (POST /api/apps/{id}/setup-session, an
// operator route) for its installer or a team admin and sends their
// browser to the URL it gets. The browser then talks to this gateway over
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
// The rules:
//   - A session is bound to one app, made only while that app is in
//     needs-setup and its recipe's setup is manual, and lasts at most
//     SetupTTL. A new session for the app ends the one before; publishing,
//     any other request for the app, a state other than needs-setup and
//     deleting the app end it too. Ending closes its WebSockets.
//   - The entry link carries a 256-bit token, kept here only as a hash and
//     only in memory (a restart ends every session). It works once:
//     entering swaps it for another secret in an HttpOnly, Secure,
//     host-only cookie and redirects to "/", so a link left in the browser's
//     history or a log opens nothing. Cookies left by an earlier session are
//     expired and the site's storage is cleared on entry.
//   - Requests go only to the app's own Service, in its app-<name>
//     namespace (made by Hatchyard, labelled with this app's id), on the
//     port the recipe's setup names. Nothing else is reachable: any other
//     request on the host, a wrong or ended token, another app's id all get
//     the same 404.
//   - The gateway's own headers never reach the app: Authorization and the
//     session cookie are dropped. Answers get Cache-Control: no-store;
//     cookies lose their Domain (host-only) and become Secure; the app's own
//     Content-Security-Policy passes through as it is.
//   - Entering, ending and refusals are audited. Requests are rate limited
//     per session, refusals per client address.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// SetupTTL is how long a setup session lasts, at most.
const SetupTTL = 30 * time.Minute

// SetupHostLabel is the first label of the setup host: the setup proxy is
// served at <SetupHostLabel>.<domain>, beside yard.<domain>.
const SetupHostLabel = "hatchyard-setup"

// SetupHost is the setup proxy's host for the stack's domain.
func SetupHost(domain string) string { return SetupHostLabel + "." + domain }

const (
	// setupCookie holds the session token after entry. __Host- makes the
	// browser keep it only when Secure, host-only and Path=/.
	setupCookie = "__Host-hatchyard-setup"
	// setupEnter is the entry path: /_hatchyard/setup/<app id>/<token>.
	setupEnter = "/_hatchyard/setup/"
	// setupTokenPrefix starts every setup token.
	setupTokenPrefix = "hys_"
	// Limits: requests a second per session (with a burst for a page's
	// assets), open WebSockets per session, refusals a minute per address,
	// and the largest request body.
	setupPerSecond   = 50
	setupBurst       = 300
	setupMaxSockets  = 16
	setupMissPerMin  = 30
	setupMaxBody     = 16 << 20
	setupMaxByLength = 200
)

var setupTokenRe = regexp.MustCompile(`^hys_[A-Za-z0-9_-]{43}$`)

// setupState is the gateway's live sessions and its refusal limiters.
type setupState struct {
	mu       sync.Mutex
	sessions map[[32]byte]*setupSession // by the SHA-256 of its entry token, then of its cookie
	misses   map[string]*rate.Limiter   // by client address
	// owned checks the app's namespace in the cluster (SetSetupNamespaceCheck).
	owned func(ctx context.Context, namespace, appID string) error
}

// setupSession is one live session.
type setupSession struct {
	appID   string
	by      string
	expires time.Time
	target  string // host:port of the app's Service
	ctx     context.Context
	end     context.CancelFunc
	limit   *rate.Limiter
	sockets atomic.Int32
	// The session's keys: the entry token's hash until it is used (once),
	// then the cookie's.
	entryHash, cookieHash [32]byte
	entered               bool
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
	return SetupHost(g.opts.Domain)
}

// setupTarget is where the app's setup requests go.
func (g *Gateway) setupTarget(a App, port int) string {
	if g.opts.SetupTarget != nil {
		return g.opts.SetupTarget(a.Namespace, a.Name, port)
	}
	return net.JoinHostPort(a.Name+"."+a.Namespace+".svc.cluster.local", strconv.Itoa(port))
}

// setupPort checks the app may have a setup session now and returns the
// port its recipe's setup names.
func (g *Gateway) setupPort(ctx context.Context, a App) (int, error) {
	if a.State != "needs-setup" {
		return 0, refuse(http.StatusConflict, "app %s is %s; only an app waiting for its setup has a setup page to open", a.Name, a.State)
	}
	rec, err := g.recipe(a.Recipe)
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
// its own setup page, good for SetupTTL. A session the app had ends.
func (g *Gateway) CreateSetupSession(ctx context.Context, keyName, id string, in SetupSessionInput) (SetupSession, error) {
	host := g.setupHost()
	if host == "" {
		return SetupSession{}, refuse(http.StatusServiceUnavailable, "this gateway does not know the stack's domain (HATCHYARD_DOMAIN), so it has no address for setup pages")
	}
	by := scrubText(in.By, setupMaxByLength)
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return SetupSession{}, err
	}
	port, err := g.setupPort(ctx, a)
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
		appID: a.ID, by: by, expires: now.Add(SetupTTL), target: g.setupTarget(a, port),
		ctx: sctx, end: end, limit: rate.NewLimiter(setupPerSecond, setupBurst),
	}
	g.EndSetupSessions(ctx, a.ID, "a new session was opened")
	g.setup.mu.Lock()
	if g.setup.sessions == nil {
		g.setup.sessions = map[[32]byte]*setupSession{}
	}
	g.sweepSetupLocked(now)
	s.entryHash = sha256.Sum256([]byte(token))
	g.setup.sessions[s.entryHash] = s
	g.setup.mu.Unlock()
	g.audit(ctx, keyName, "apps.setup_session", fmt.Sprintf(`{"app":%q,"name":%q,"by":%q,"expires":%q}`, a.ID, a.Name, by, s.expires.UTC().Format(time.RFC3339)), StatusOK, "")
	u := url.URL{Scheme: "https", Host: host, Path: setupEnter + a.ID + "/" + token}
	return SetupSession{URL: u.String(), ExpiresAt: s.expires.UTC()}, nil
}

// EndSetupSessions ends every setup session of the app and closes its
// connections. why goes into the audit row.
func (g *Gateway) EndSetupSessions(ctx context.Context, appID, why string) {
	g.setup.mu.Lock()
	var ended int
	for h, s := range g.setup.sessions {
		if s.appID == appID {
			s.end()
			delete(g.setup.sessions, h)
			ended++
		}
	}
	g.setup.mu.Unlock()
	if ended > 0 {
		g.audit(ctx, "", "apps.setup_session.end", fmt.Sprintf(`{"app":%q,"why":%q}`, appID, why), StatusOK, "")
	}
}

// SweepSetupSessions drops sessions past their time; it says how many.
// Lookups drop them too, so this only frees memory early.
func (g *Gateway) SweepSetupSessions() int {
	g.setup.mu.Lock()
	defer g.setup.mu.Unlock()
	return g.sweepSetupLocked(g.now())
}

func (g *Gateway) sweepSetupLocked(now time.Time) int {
	n := 0
	for h, s := range g.setup.sessions {
		if !now.Before(s.expires) {
			s.end()
			delete(g.setup.sessions, h)
			n++
		}
	}
	return n
}

func newSetupToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return setupTokenPrefix + base64.RawURLEncoding.EncodeToString(raw), nil
}

// setupSessionFor is the live session for a cookie secret, or for an entry
// token not used yet (entry), or nil.
func (g *Gateway) setupSessionFor(secret string, entry bool) *setupSession {
	if !setupTokenRe.MatchString(secret) {
		return nil
	}
	h := sha256.Sum256([]byte(secret))
	g.setup.mu.Lock()
	defer g.setup.mu.Unlock()
	s, ok := g.setup.sessions[h]
	if !ok {
		return nil
	}
	if !g.now().Before(s.expires) || s.ctx.Err() != nil {
		s.end()
		delete(g.setup.sessions, s.entryHash)
		delete(g.setup.sessions, s.cookieHash)
		return nil
	}
	if entry && (s.entered || h != s.entryHash) || !entry && (!s.entered || h != s.cookieHash) {
		return nil
	}
	return s
}

// enterSetup uses up the session's entry token and gives it a cookie
// secret; "" when the token was used meanwhile.
func (g *Gateway) enterSetup(s *setupSession) (string, error) {
	cookie, err := newSetupToken()
	if err != nil {
		return "", err
	}
	g.setup.mu.Lock()
	defer g.setup.mu.Unlock()
	if s.entered || g.setup.sessions[s.entryHash] != s {
		return "", nil
	}
	s.entered = true
	delete(g.setup.sessions, s.entryHash)
	s.cookieHash = sha256.Sum256([]byte(cookie))
	g.setup.sessions[s.cookieHash] = s
	return cookie, nil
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

// setupHeaders are set on every answer the gateway itself writes on the
// setup host.
func setupHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	h.Set("X-Content-Type-Options", "nosniff")
}

// setupMiss answers a refused request on the setup host: the same 404 for
// every reason, rate limited per address, sampled into the audit log.
func (g *Gateway) setupMiss(w http.ResponseWriter, r *http.Request, why string) {
	addr := clientAddr(r)
	g.setup.mu.Lock()
	if g.setup.misses == nil || len(g.setup.misses) > 10000 {
		g.setup.misses = map[string]*rate.Limiter{}
	}
	lim, ok := g.setup.misses[addr]
	if !ok {
		lim = rate.NewLimiter(rate.Limit(float64(setupMissPerMin)/60), setupMissPerMin)
		g.setup.misses[addr] = lim
	}
	g.setup.mu.Unlock()
	g.recordAnon(r, StatusNotFound, "setup host: "+why)
	setupHeaders(w)
	if !lim.Allow() {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Too many requests. Wait a minute and try again.", http.StatusTooManyRequests)
		return
	}
	http.Error(w, "Not found. This private setup link has ended or is not valid. Open the app's page in the console and choose Finish setup again.", http.StatusNotFound)
}

// missLimited says the address is over its refusal limit, without using
// one up.
func (g *Gateway) missLimited(r *http.Request) bool {
	g.setup.mu.Lock()
	defer g.setup.mu.Unlock()
	lim, ok := g.setup.misses[clientAddr(r)]
	return ok && lim.Tokens() < 1
}

// serveSetup serves every request on the setup host.
func (g *Gateway) serveSetup(w http.ResponseWriter, r *http.Request) {
	if g.missLimited(r) {
		g.setupMiss(w, r, "over the refusal limit")
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, setupEnter); ok {
		g.setupEnterSession(w, r, rest)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/_hatchyard/") {
		g.setupMiss(w, r, "unknown path")
		return
	}
	c, err := r.Cookie(setupCookie)
	if err != nil {
		g.setupMiss(w, r, "no session")
		return
	}
	s := g.setupSessionFor(c.Value, false)
	if s == nil {
		g.setupMiss(w, r, "no live session")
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
	g.setupProxy(s).ServeHTTP(w, r.WithContext(ctx))
}

// setupEnterSession swaps the entry token for the session cookie.
func (g *Gateway) setupEnterSession(w http.ResponseWriter, r *http.Request, rest string) {
	appID, token, ok := strings.Cut(rest, "/")
	if !ok || !appIDRe.MatchString(appID) || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		g.setupMiss(w, r, "bad entry link")
		return
	}
	s := g.setupSessionFor(token, true)
	if s == nil || s.appID != appID {
		g.setupMiss(w, r, "no live session for this app")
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
	cookie, err := g.enterSetup(s)
	if err != nil || cookie == "" {
		g.setupMiss(w, r, "entry link used already")
		return
	}
	setupHeaders(w)
	// What an earlier session left: its cookies (all host-only, Path=/,
	// see fixSetCookie) and its storage.
	for _, old := range r.Cookies() {
		if old.Name != setupCookie {
			http.SetCookie(w, &http.Cookie{Name: old.Name, Value: "", Path: "/", MaxAge: -1, Secure: true})
		}
	}
	w.Header().Set("Clear-Site-Data", `"storage"`)
	http.SetCookie(w, &http.Cookie{
		Name: setupCookie, Value: cookie, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
		MaxAge: int(s.expires.Sub(g.now()).Seconds()),
	})
	g.audit(r.Context(), "", "apps.setup_session.enter", fmt.Sprintf(`{"app":%q,"by":%q,"from":%q}`, appID, s.by, clientAddr(r)), StatusOK, "")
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

// setupProxy is the reverse proxy to the session's app.
func (g *Gateway) setupProxy(s *setupSession) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: s.target}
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
			stripSetupCookie(pr.Out.Header)
			pr.Out.Header.Set("X-Forwarded-For", clientAddr(pr.In))
			pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
			pr.Out.Header.Set("X-Forwarded-Proto", "https")
		},
		ModifyResponse: func(resp *http.Response) error {
			fixSetupResponse(resp.Header, s.target, resp.Request.Host)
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

// stripSetupCookie drops the session cookie from the Cookie header the
// app gets.
func stripSetupCookie(h http.Header) {
	var keep []string
	for _, line := range h.Values("Cookie") {
		for _, part := range strings.Split(line, ";") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			name, _, _ := strings.Cut(p, "=")
			if strings.TrimSpace(name) == setupCookie {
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
// app's internal address made relative, cookies host-only, Secure and at
// Path=/ (so the next session's entry can expire them), and no
// Clear-Site-Data (its "cookies" would reach every site under the domain).
func fixSetupResponse(h http.Header, internal, public string) {
	h.Set("Cache-Control", "no-store")
	h.Del("Expires")
	h.Del("Clear-Site-Data")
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
		if c := fixSetCookie(line); c != "" {
			h.Add("Set-Cookie", c)
		}
	}
}

// fixSetCookie rewrites one Set-Cookie line of the app's, or drops it ("").
func fixSetCookie(line string) string {
	c, err := http.ParseSetCookie(line)
	if err != nil || c.Name == setupCookie || strings.HasPrefix(c.Name, "__Host-hatchyard") {
		return ""
	}
	c.Domain = ""
	c.Path = "/"
	c.Secure = true
	c.Partitioned = false
	return c.String()
}
