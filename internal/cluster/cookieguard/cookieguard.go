// Package cookieguard is a Traefik middleware plugin that drops Set-Cookie
// headers which would reach other workspaces.
//
// Every workspace is served under one shared parent domain, its zone: the
// workspace acme gets acme.example.com and its apps blog.acme.example.com.
// Until the zone is on the Public Suffix List, browsers let a page under
// it set a cookie for the whole zone (Domain=example.com), which every
// other workspace's apps then receive: cookie tossing. This plugin removes
// such Set-Cookie headers from responses on their way out.
//
// Traefik runs it in Yaegi, its Go interpreter, from source: Hatchyard
// mounts this file and .traefik.yml into the Traefik pod
// (internal/cluster/cookieguard.go). So it imports the standard library
// only, and stays with plain Go that Yaegi runs: no generics, no unsafe.
//
// The rule, for each Set-Cookie header, with the request's host:
//   - No Domain attribute (a host-only cookie): kept.
//   - Domain is the zone or a parent of it: dropped.
//   - Domain is a workspace domain of this server, or under one: kept.
//   - The host is under a workspace domain of this server: dropped (the
//     Domain is a sibling workspace, or nothing a browser would take).
//   - Otherwise (a custom domain of an app): kept only when Domain is the
//     host or a parent of it, as browsers require anyway.
//
// A cookie with several Domain attributes is dropped when any of them would
// be. Every other header, and every kept Set-Cookie, passes unchanged.
//
// Requests that ask for a protocol upgrade (WebSocket) pass through
// unfiltered: Yaegi hands Traefik a writer without Hijack, which would
// break them on Traefik releases that do not work around it, and Traefik
// writes the 101 response's headers itself after hijacking anyway.
package cookieguard

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
)

// Config is the middleware's settings, from the Middleware object's
// spec.plugin.cookieguard.
type Config struct {
	// Zone is the parent domain every workspace shares, such as
	// example.com.
	Zone string `json:"zone,omitempty"`
	// Domains are this server's own workspace domains, such as
	// acme.example.com (two while the server moves to a new name).
	Domains []string `json:"domains,omitempty"`
}

// CreateConfig is the default, empty settings. Traefik calls it.
func CreateConfig() *Config {
	return &Config{}
}

// Guard is the middleware.
type Guard struct {
	next    http.Handler
	zone    string
	domains []string
}

// out is where New writes its notes: Traefik's log, which is the pod's
// standard output. Tests replace it.
var out io.Writer = os.Stdout

// announced holds the notes New has written, so each is written once per
// Traefik process although Traefik calls New for every router.
var (
	announceMu sync.Mutex
	announced  = map[string]bool{}
)

// announce writes line to out the first time it is seen.
func announce(line string) {
	announceMu.Lock()
	defer announceMu.Unlock()
	if announced[line] {
		return
	}
	announced[line] = true
	fmt.Fprintln(out, line)
}

// New makes the middleware. Settings without a zone leave responses as
// they are, and say so on Traefik's log: failing here would take down
// every route that uses the middleware. With a zone it writes
// "cookieguard <name>: on for zone <zone>, ..." to the log once: Hatchyard
// waits for that line to know Traefik built the filter.
func New(ctx context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	zone := normalize(config.Zone)
	if zone == "" || !strings.Contains(zone, ".") {
		announce("cookieguard " + name + ": no zone of two labels or more is set, so Set-Cookie headers pass unchanged")
		return next, nil
	}
	var domains []string
	for _, d := range config.Domains {
		d = normalize(d)
		if d != "" && strings.HasSuffix(d, "."+zone) {
			domains = append(domains, d)
		}
	}
	announce("cookieguard " + name + ": on for zone " + zone + ", workspace domains " + strings.Join(domains, " "))
	return &Guard{next: next, zone: zone, domains: domains}, nil
}

// ServeHTTP filters the response's Set-Cookie headers before they are sent.
func (g *Guard) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	if req.Header.Get("Upgrade") != "" {
		g.next.ServeHTTP(rw, req)
		return
	}
	w := &writer{rw: rw, guard: g, host: requestHost(req.Host)}
	if f, ok := rw.(http.Flusher); ok {
		w.flusher = f
	}
	g.next.ServeHTTP(w, req)
}

// writer filters Set-Cookie when the headers go out: at WriteHeader, the
// first Write or the first Flush.
type writer struct {
	rw      http.ResponseWriter
	guard   *Guard
	host    string
	flusher http.Flusher
	// wrote is set once the final headers (status 200 or more) are out.
	wrote bool
	// stream is set for a response with no Content-Length or of Server-Sent
	// Events. Each write of one is flushed at once, as Traefik's proxy asks
	// for: Yaegi gives the proxy a writer with no Flush of its own.
	stream bool
}

func (w *writer) Header() http.Header {
	return w.rw.Header()
}

func (w *writer) WriteHeader(code int) {
	if !w.wrote {
		w.guard.filter(w.rw.Header(), w.host)
		if code >= 200 || code == http.StatusSwitchingProtocols {
			w.headersOut()
		}
	}
	w.rw.WriteHeader(code)
}

func (w *writer) Write(b []byte) (int, error) {
	if !w.wrote {
		w.guard.filter(w.rw.Header(), w.host)
		w.headersOut()
	}
	n, err := w.rw.Write(b)
	if w.stream && w.flusher != nil {
		w.flusher.Flush()
	}
	return n, err
}

// Flush sends what is buffered, for callers that assert http.Flusher.
func (w *writer) Flush() {
	if !w.wrote {
		w.guard.filter(w.rw.Header(), w.host)
		w.headersOut()
	}
	if w.flusher != nil {
		w.flusher.Flush()
	}
}

// headersOut notes that the final headers are out, and whether the body
// streams.
func (w *writer) headersOut() {
	w.wrote = true
	h := w.rw.Header()
	ct := strings.ToLower(strings.TrimSpace(h.Get("Content-Type")))
	w.stream = h.Get("Content-Length") == "" || strings.HasPrefix(ct, "text/event-stream")
}

// filter removes the Set-Cookie values Keep refuses. Kept values stay as
// they were, in their order.
func (g *Guard) filter(h http.Header, host string) {
	for key, values := range h {
		if len(key) != len("Set-Cookie") || !strings.EqualFold(key, "Set-Cookie") {
			continue
		}
		drop := false
		for _, v := range values {
			if !g.Keep(v, host) {
				drop = true
				break
			}
		}
		if !drop {
			continue
		}
		kept := make([]string, 0, len(values))
		for _, v := range values {
			if g.Keep(v, host) {
				kept = append(kept, v)
			}
		}
		if len(kept) == 0 {
			delete(h, key)
		} else {
			h[key] = kept
		}
	}
}

// Keep reports whether the Set-Cookie value cookie may go out on a response
// to host (lower case, no port).
func (g *Guard) Keep(cookie, host string) bool {
	parts := strings.Split(cookie, ";")
	for _, attr := range parts[1:] {
		name := attr
		value := ""
		if i := strings.Index(attr, "="); i >= 0 {
			name, value = attr[:i], attr[i+1:]
		}
		if !strings.EqualFold(strings.TrimSpace(name), "domain") {
			continue
		}
		d := normalize(value)
		if d == "" {
			// Browsers ignore an empty Domain: the cookie is host-only.
			continue
		}
		if !g.keepDomain(d, host) {
			return false
		}
	}
	return true
}

// keepDomain is the rule for one Domain value d.
func (g *Guard) keepDomain(d, host string) bool {
	if d == g.zone || strings.HasSuffix(g.zone, "."+d) {
		return false
	}
	if g.own(d) {
		return true
	}
	if g.own(host) {
		return false
	}
	return host == d || strings.HasSuffix(host, "."+d)
}

// own reports whether name is one of the workspace domains or under one.
func (g *Guard) own(name string) bool {
	for _, d := range g.domains {
		if name == d || strings.HasSuffix(name, "."+d) {
			return true
		}
	}
	return false
}

// normalize is a domain as browsers compare it: no spaces, no leading or
// trailing dot, lower case.
func normalize(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, ".")
	s = strings.TrimSuffix(s, ".")
	return strings.ToLower(s)
}

// requestHost is the request's host without its port, normalized.
func requestHost(h string) string {
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return normalize(h)
}
