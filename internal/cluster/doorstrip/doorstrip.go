// Package doorstrip is a Traefik middleware plugin for Hatchyard's front
// door of private apps. It runs in two places, set by its settings:
//
//   - At the websecure entry point, with headerPrefix X-Hatchyard-: it
//     removes every request header that starts with it (but those listed
//     in keep), so a visitor can never send X-Hatchyard-User or
//     X-Hatchyard-Role. On a private app's router the door's forwardAuth
//     then adds its own, which are the only ones the app sees.
//   - On a private app's router, after forwardAuth, with cookiePrefix
//     __Host-hatchyard-door: it removes the door's cookies from the
//     request, so the app never sees a visitor's session, and drops any
//     Set-Cookie the app sends for a cookie of that name.
//
// Traefik runs it in Yaegi, its Go interpreter, from source: Hatchyard
// mounts this file and .traefik.yml into the Traefik pod
// (internal/cluster/doorstrip.go). So it imports the standard library
// only, and stays with plain Go that Yaegi runs: no generics, no unsafe.
//
// Requests that ask for a protocol upgrade (WebSocket) have their headers
// and cookies stripped too, but their responses pass unfiltered: Yaegi
// hands Traefik a writer without Hijack, which would break them, and a
// 101 response sets no cookie a browser keeps.
package doorstrip

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
)

// Config is the middleware's settings, from the Middleware object's
// spec.plugin.doorstrip.
type Config struct {
	// HeaderPrefix: request headers whose name starts with it are removed.
	HeaderPrefix string `json:"headerPrefix,omitempty"`
	// Keep are header names HeaderPrefix leaves alone.
	Keep []string `json:"keep,omitempty"`
	// CookiePrefix: cookies whose name starts with it are removed from
	// the request, and Set-Cookie headers for them from the response.
	CookiePrefix string `json:"cookiePrefix,omitempty"`
}

// CreateConfig is the default, empty settings. Traefik calls it.
func CreateConfig() *Config {
	return &Config{}
}

// Strip is the middleware.
type Strip struct {
	next         http.Handler
	headerPrefix string
	keep         map[string]bool
	cookiePrefix string
}

// out is where New writes its notes: Traefik's log. Tests replace it.
var out io.Writer = os.Stdout

var (
	announceMu sync.Mutex
	announced  = map[string]bool{}
)

func announce(line string) {
	announceMu.Lock()
	defer announceMu.Unlock()
	if announced[line] {
		return
	}
	announced[line] = true
	fmt.Fprintln(out, line)
}

// New makes the middleware. Settings with neither prefix leave requests as
// they are and say so on Traefik's log: failing here would take down
// every route that uses the middleware.
func New(ctx context.Context, next http.Handler, config *Config, name string) (http.Handler, error) {
	s := &Strip{next: next, keep: map[string]bool{}}
	s.headerPrefix = strings.ToLower(strings.TrimSpace(config.HeaderPrefix))
	for _, k := range config.Keep {
		s.keep[strings.ToLower(strings.TrimSpace(k))] = true
	}
	s.cookiePrefix = strings.TrimSpace(config.CookiePrefix)
	if s.headerPrefix == "" && s.cookiePrefix == "" {
		announce("doorstrip " + name + ": no headerPrefix or cookiePrefix is set, so requests pass unchanged")
		return next, nil
	}
	announce("doorstrip " + name + ": on, headers " + s.headerPrefix + ", cookies " + s.cookiePrefix)
	return s, nil
}

// ServeHTTP strips the request, and the response's Set-Cookie for the
// door's cookies.
func (s *Strip) ServeHTTP(rw http.ResponseWriter, req *http.Request) {
	if s.headerPrefix != "" {
		s.stripHeaders(req.Header)
	}
	if s.cookiePrefix == "" {
		s.next.ServeHTTP(rw, req)
		return
	}
	s.stripCookies(req.Header)
	if req.Header.Get("Upgrade") != "" {
		s.next.ServeHTTP(rw, req)
		return
	}
	w := &writer{rw: rw, strip: s}
	if f, ok := rw.(http.Flusher); ok {
		w.flusher = f
	}
	s.next.ServeHTTP(w, req)
}

// stripHeaders removes every header that starts with the prefix, whatever
// its case, but those kept.
func (s *Strip) stripHeaders(h http.Header) {
	for k := range h {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, s.headerPrefix) && !s.keep[lk] {
			delete(h, k)
		}
	}
}

// doorCookie reports whether a cookie name is one of the door's.
func (s *Strip) doorCookie(name string) bool {
	name = strings.TrimSpace(name)
	return len(name) >= len(s.cookiePrefix) && strings.EqualFold(name[:len(s.cookiePrefix)], s.cookiePrefix)
}

// stripCookies removes the door's cookies from every Cookie header, and a
// header left empty.
func (s *Strip) stripCookies(h http.Header) {
	for k, values := range h {
		if !strings.EqualFold(k, "Cookie") {
			continue
		}
		var kept []string
		for _, v := range values {
			var parts []string
			for _, p := range strings.Split(v, ";") {
				name := p
				if i := strings.Index(p, "="); i >= 0 {
					name = p[:i]
				}
				if strings.TrimSpace(p) == "" || s.doorCookie(name) {
					continue
				}
				parts = append(parts, strings.TrimSpace(p))
			}
			if len(parts) > 0 {
				kept = append(kept, strings.Join(parts, "; "))
			}
		}
		if len(kept) == 0 {
			delete(h, k)
		} else {
			h[k] = kept
		}
	}
}

// filter removes the Set-Cookie values for the door's cookies.
func (s *Strip) filter(h http.Header) {
	for k, values := range h {
		if !strings.EqualFold(k, "Set-Cookie") {
			continue
		}
		var kept []string
		for _, v := range values {
			name := v
			if i := strings.IndexAny(v, "=;"); i >= 0 {
				name = v[:i]
			}
			if !s.doorCookie(name) {
				kept = append(kept, v)
			}
		}
		if len(kept) == 0 {
			delete(h, k)
		} else {
			h[k] = kept
		}
	}
}

// writer filters Set-Cookie when the headers go out: at WriteHeader, the
// first Write or the first Flush.
type writer struct {
	rw      http.ResponseWriter
	strip   *Strip
	flusher http.Flusher
	wrote   bool
	stream  bool
}

func (w *writer) Header() http.Header {
	return w.rw.Header()
}

func (w *writer) WriteHeader(code int) {
	if !w.wrote {
		w.strip.filter(w.rw.Header())
		if code >= 200 || code == http.StatusSwitchingProtocols {
			w.headersOut()
		}
	}
	w.rw.WriteHeader(code)
}

func (w *writer) Write(b []byte) (int, error) {
	if !w.wrote {
		w.strip.filter(w.rw.Header())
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
		w.strip.filter(w.rw.Header())
		w.headersOut()
	}
	if w.flusher != nil {
		w.flusher.Flush()
	}
}

func (w *writer) headersOut() {
	w.wrote = true
	h := w.rw.Header()
	ct := strings.ToLower(strings.TrimSpace(h.Get("Content-Type")))
	w.stream = h.Get("Content-Length") == "" || strings.HasPrefix(ct, "text/event-stream")
}
