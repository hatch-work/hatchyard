package console

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Failed sign-in limits: within any 15-minute window, 5 failures for one
// account or 20 from one IP address refuse further attempts until the oldest
// failure leaves the window.
//
// The counts live in memory. The console runs as a single instance (ruling
// C5), so that is enough; a restart starts every count from zero.
const (
	signInWindow     = 15 * time.Minute
	signInPerAccount = 5
	signInPerIP      = 20
	// maxTrackedKeys bounds memory under a flood of distinct addresses or
	// emails; past it, keys with no failure in the window are dropped first.
	maxTrackedKeys = 100_000
)

// window is a sliding-window failure counter per key.
type window struct {
	mu     sync.Mutex
	limit  int
	span   time.Duration
	events map[string][]time.Time
}

func newWindow(limit int, span time.Duration) *window {
	return &window{limit: limit, span: span, events: map[string][]time.Time{}}
}

// prune drops events older than the window for key and returns what is left.
func (w *window) prune(key string, now time.Time) []time.Time {
	ev := w.events[key]
	cut := 0
	for cut < len(ev) && !ev[cut].After(now.Add(-w.span)) {
		cut++
	}
	ev = ev[cut:]
	if len(ev) == 0 {
		delete(w.events, key)
		return nil
	}
	w.events[key] = ev
	return ev
}

// Blocked reports whether key already has limit failures in the window.
func (w *window) Blocked(key string, now time.Time) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.prune(key, now)) >= w.limit
}

// Fail records one failure for key.
func (w *window) Fail(key string, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	ev := w.prune(key, now)
	if ev == nil && len(w.events) >= maxTrackedKeys {
		for k := range w.events {
			w.prune(k, now)
		}
	}
	w.events[key] = append(ev, now)
}

// Reset forgets key's failures.
func (w *window) Reset(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.events, key)
}

// limits are the console's sign-in limits.
type limits struct {
	account *window
	ip      *window
}

func newLimits() *limits {
	return &limits{account: newWindow(signInPerAccount, signInWindow), ip: newWindow(signInPerIP, signInWindow)}
}

// clientIP is the address a request came from: r.RemoteAddr, or, only when
// trustProxy is set (HATCHYARD_CONSOLE_TRUST_PROXY=1, for a console behind the
// container host's proxy, which sets the header), the first hop of
// X-Forwarded-For. A header that is not an IP address is ignored.
func clientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			first, _, _ := strings.Cut(xff, ",")
			if ip := net.ParseIP(strings.TrimSpace(first)); ip != nil {
				return ip.String()
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String()
	}
	return host
}
