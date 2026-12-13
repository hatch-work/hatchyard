package gateway

// The waker: what a visitor of a sleeping app reaches. While an app sleeps
// or wakes, the waker Ingress routes its addresses to the gateway
// (sleep.go), and every request on one of them comes here, never to the
// gateway's API. It only ever:
//
//   - starts the app's wake (any request but HEAD and OPTIONS; wakes are
//     rate limited across apps, and a waking app is not started twice);
//   - answers 503 with Retry-After: a short page that reloads itself for
//     a browser's GET, a plain sentence for anything else;
//   - for an app a person stopped (appctl.go), starts nothing and answers
//     503 without Retry-After: a calm page that says it is stopped, with
//     nothing of Hatchyard on it (it is the customer's address);
//   - while the workspace is held (hold.go), starts nothing for any app
//     and answers the same way with the hold's sentence.
//
// Before any of that, an app only some networks may reach (apps_allow.go)
// answers anyone else 403 with a plain page that names no address, and
// starts nothing: a refused visit never wakes the app. Traefik checks the
// same list on the app's own routes; the waker's route has no such
// middleware, so the waker checks it here, by the client address Traefik
// adds to X-Forwarded-For.
//
// It reads nothing from the request but its method, its host, its Accept
// header and the client address, proxies nothing, and names nothing but the
// app of that host: never another app, a state or an error.

import (
	"context"
	"html"
	"net/http"
	"strings"

	"golang.org/x/time/rate"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// The waker's limits.
const (
	// wakerVisitsPerMin is how many answers one address gets a minute.
	wakerVisitsPerMin = 120
	// wakerMaxTracked caps the addresses tracked for wakerVisitsPerMin.
	wakerMaxTracked = 4096
	// wakerRetryAfter is the Retry-After of every answer, in seconds, and
	// how often the page reloads itself.
	wakerRetryAfter = "5"
)

// wakerEntry is an app host in the waker's table.
type wakerEntry struct {
	ID, Name string
	// State is the app's state: the waker starts a sleeping app only.
	State  string
	Asleep bool
	// Stopped says a person stopped the app: a visit never starts it.
	Stopped bool
	// AllowMode and AllowFrom are who can reach the app (model.AllowsAddr).
	AllowMode string
	AllowFrom []AllowEntry
}

// RefusedPageText is the 403 a client outside an app's networks gets.
const RefusedPageText = "This app is only available from approved networks. If you should have access, contact the people who run it."

// refreshWakerTable rebuilds the host table from the records: every host
// of every app on the box, so a request for an app's host that reaches
// the gateway (the waker's Ingress lets go a moment after the app is
// ready) is answered by the waker and never by the API.
func (g *Gateway) refreshWakerTable() {
	apps, err := g.store.ListApps()
	if err != nil {
		return
	}
	t := map[string]wakerEntry{}
	for _, a := range apps {
		if a.State == "new" || a.State == "removed" {
			continue
		}
		for _, h := range a.Hosts {
			t[strings.ToLower(h)] = wakerEntry{ID: a.ID, Name: a.Name, State: a.State, Asleep: a.Asleep != nil && withSleepRecord(a.State),
				Stopped: a.Stopped != nil && a.State == "stopped", AllowMode: a.AllowMode, AllowFrom: a.AllowFrom}
		}
	}
	g.sleep.table.Store(&t)
}

// wakerFor finds the app a host belongs to, while sleeping is on.
func (g *Gateway) wakerFor(host string) (wakerEntry, bool) {
	t := g.sleep.table.Load()
	if t == nil {
		return wakerEntry{}, false
	}
	e, ok := (*t)[host]
	return e, ok
}

// visitorLimiter is the address's limiter. When too many addresses are
// tracked, full ones are dropped; if that frees nothing, an address not
// tracked yet is held back.
func (g *Gateway) visitorLimiter(addr string) *rate.Limiter {
	s := &g.sleep
	s.vmu.Lock()
	defer s.vmu.Unlock()
	if s.visitors == nil {
		s.visitors = map[string]*rate.Limiter{}
	}
	if lim, ok := s.visitors[addr]; ok {
		return lim
	}
	if len(s.visitors) >= wakerMaxTracked {
		for a, lim := range s.visitors {
			if lim.Tokens() >= wakerVisitsPerMin {
				delete(s.visitors, a)
			}
		}
		if len(s.visitors) >= wakerMaxTracked {
			return rate.NewLimiter(0, 0)
		}
	}
	lim := rate.NewLimiter(rate.Limit(float64(wakerVisitsPerMin)/60), wakerVisitsPerMin)
	s.visitors[addr] = lim
	return lim
}

// wakerHeaders are set on every answer of the waker.
func wakerHeaders(w http.ResponseWriter) {
	setupHeaders(w)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
}

// serveWaker answers one request for app host e.
func (g *Gateway) serveWaker(w http.ResponseWriter, r *http.Request, e wakerEntry) {
	wakerHeaders(w)
	if !model.AllowsAddr(e.AllowMode, e.AllowFrom, clientAddr(r)) {
		// First: someone outside the app's networks learns nothing, and
		// starts nothing.
		serveRefused(w, r)
		return
	}
	if !g.visitorLimiter(clientAddr(r)).Allow() {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Too many requests. Wait a minute and try again.", http.StatusTooManyRequests)
		return
	}
	// Then the door: a private app is woken only for someone who may open
	// it, or for one of its open paths (a webhook wakes it).
	q := doorRequest{host: hostOnly(r.Host), uri: requestURI(r), method: r.Method, html: acceptsHTML(r), cookie: doorCookieOf(r, DoorCookie)}
	if v := g.doorDecide(r.Context(), q); v.kind != doorPass {
		g.writeDoorVerdict(w, q, v)
		return
	}
	if text := HoldText(g.Hold()); text != "" {
		// Checked first: while the workspace is held, a visit starts
		// nothing, and says why instead of "starting" or "stopped".
		serveHeld(w, r, text)
		return
	}
	if e.Stopped {
		// A stopped app is never started by a visit.
		serveStopped(w, r, e)
		return
	}
	starting := e.Asleep || e.State == "running"
	if e.Asleep && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		g.requestWake(e.ID)
	}
	w.Header().Set("Retry-After", wakerRetryAfter)
	if !starting {
		http.Error(w, e.Name+" is not available right now. Try again later.", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodGet || !acceptsHTML(r) {
		http.Error(w, e.Name+" is starting. Try again in a few seconds.", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusServiceUnavailable)
	name := html.EscapeString(e.Name)
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="` + wakerRetryAfter + `">
<meta name="robots" content="noindex">
<title>Starting ` + name + `…</title>
<style>body{margin:0;font:16px/1.5 system-ui,sans-serif;color:#1c1c1c;background:#fafaf7}main{max-width:32rem;margin:20vh auto;padding:0 1.5rem}h1{font-size:1.4rem;margin:0 0 .5rem}p{margin:0;color:#555}</style>
</head><body><main>
<h1>Starting ` + name + `…</h1>
<p>This page opens it by itself in a few seconds.</p>
</main></body></html>
`))
}

// requestURI is the request's path and query as the client sent them.
func requestURI(r *http.Request) string {
	if r.RequestURI != "" && r.RequestURI[0] == '/' {
		return r.RequestURI
	}
	return r.URL.RequestURI()
}

// serveRefused answers a client outside the app's networks: 403, a plain
// page for a browser's GET and the same sentence as text for anything else.
func serveRefused(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || !acceptsHTML(r) {
		http.Error(w, RefusedPageText, http.StatusForbidden)
		return
	}
	writePlainPage(w, http.StatusForbidden, "Not available", "This app is only available from approved networks.", "If you should have access, contact the people who run it.")
}

// serveStopped answers a visit of a stopped app: 503 with no Retry-After
// (it does not come back by itself), a calm page for a browser's GET and
// the same sentence as plain text for anything else.
func serveStopped(w http.ResponseWriter, r *http.Request, e wakerEntry) {
	if r.Method != http.MethodGet || !acceptsHTML(r) {
		http.Error(w, StoppedPageText, http.StatusServiceUnavailable)
		return
	}
	writeCalmPage(w, e.Name+" is stopped", "This app is stopped.", "A team admin can start it.")
}

// writeCalmPage writes a 503 page with no Retry-After and nothing of
// Hatchyard on it: a title, a heading and one line, each escaped.
func writeCalmPage(w http.ResponseWriter, title, heading, line string) {
	writePlainPage(w, http.StatusServiceUnavailable, title, heading, line)
}

// writePlainPage writes a page with status code: a title, a heading and
// one line, each escaped, and nothing of Hatchyard on it.
func writePlainPage(w http.ResponseWriter, code int, title, heading, line string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex">
<title>` + html.EscapeString(title) + `</title>
<style>body{margin:0;font:16px/1.5 system-ui,sans-serif;color:#1c1c1c;background:#fafaf7}main{max-width:32rem;margin:20vh auto;padding:0 1.5rem}h1{font-size:1.4rem;margin:0 0 .5rem}p{margin:0;color:#555}</style>
</head><body><main>
<h1>` + html.EscapeString(heading) + `</h1>
<p>` + html.EscapeString(line) + `</p>
</main></body></html>
`))
}

// acceptsHTML reports whether the request is a browser's: it asks for an
// HTML page.
func acceptsHTML(r *http.Request) bool {
	for _, v := range r.Header.Values("Accept") {
		if strings.Contains(strings.ToLower(v), "text/html") {
			return true
		}
	}
	return false
}

// requestWake starts an app's wake in the background, within the limit
// on wakes. A waking app is not counted again.
func (g *Gateway) requestWake(id string) {
	s := &g.sleep
	s.mu.Lock()
	on, watching, ctx := s.on, s.watching[id], s.ctx
	s.mu.Unlock()
	if !on || watching || g.Hold() != "" || !s.wakes.Allow() {
		return
	}
	g.goBackground(func() {
		if ctx == nil {
			ctx = context.Background()
		}
		obs.Safely(ctx, "the wake of an app after a visit", func() {
			if err := g.startWake(ctx, id, "a visit"); err != nil {
				g.sleepLog().ErrorContext(ctx, "wake: could not start an app after a visit", "kind", "wake", "app", id, "install", g.installID, "err", err.Error())
			}
		})
	})
}
