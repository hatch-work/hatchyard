package console

import (
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Failed sign-in limits: within any 15-minute window, 5 attempts for one
// account or 20 from one IP address that did not succeed refuse further
// attempts until the oldest leaves the window.
//
// An attempt is counted (reserved) before its password is checked, under the
// same lock as the check, so concurrent requests cannot all slip past the
// limit. A correct password takes back only its own reservation; failures
// already counted stay, so a known password does not reset a limit early.
//
// The counts live in memory. The console runs as a single instance (ruling
// C5), so that is enough; a restart starts every count from zero.
const (
	signInWindow     = 15 * time.Minute
	signInPerAccount = 5
	signInPerIP      = 20
	// maxTrackedKeys bounds each map. When a map is full, keys with nothing
	// left in the window go first, then the key with the oldest last event.
	maxTrackedKeys = 100_000
	// maxEmailKeyLen bounds the account key (an email can be up to 320 bytes).
	maxEmailKeyLen = 320
	// limitedAuditEvery is how often a refused sign-in for one account and
	// address is written to the audit table.
	limitedAuditEvery = time.Minute
)

// limitLiftsText is what a person refused by the sign-in limits is told.
var limitLiftsText = "Please wait and try again later; the limit lifts within " + plainMinutes(signInWindow.Minutes()) + "."

// window is a sliding-window counter per key. Its caller holds the lock.
type window struct {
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

func (w *window) full(key string, now time.Time) bool {
	return len(w.prune(key, now)) >= w.limit
}

func (w *window) add(key string, now time.Time) {
	ev := w.prune(key, now)
	if ev == nil {
		makeRoom(w.events, now, func(k string) { w.prune(k, now) }, func(v []time.Time) time.Time { return v[len(v)-1] })
	}
	w.events[key] = append(ev, now)
}

// release removes one event at exactly t for key (a reservation that turned
// out to be a success).
func (w *window) release(key string, t time.Time) {
	ev := w.events[key]
	for i := len(ev) - 1; i >= 0; i-- {
		if ev[i].Equal(t) {
			ev = append(ev[:i:i], ev[i+1:]...)
			break
		}
	}
	if len(ev) == 0 {
		delete(w.events, key)
		return
	}
	w.events[key] = ev
}

// makeRoom keeps m under maxTrackedKeys before a new key is added: first by
// pruning every key, then by dropping the key whose last event is oldest.
func makeRoom[V any](m map[string]V, now time.Time, prune func(string), last func(V) time.Time) {
	if len(m) < maxTrackedKeys {
		return
	}
	for k := range m {
		prune(k)
	}
	for len(m) >= maxTrackedKeys {
		oldestKey, oldest := "", time.Time{}
		for k, v := range m {
			if t := last(v); oldestKey == "" || t.Before(oldest) {
				oldestKey, oldest = k, t
			}
		}
		delete(m, oldestKey)
	}
}

// limits are the console's sign-in limits.
type limits struct {
	mu          sync.Mutex
	account     *window
	ip          *window
	lastLimited map[string]time.Time
}

func newLimits() *limits {
	return &limits{
		account:     newWindow(signInPerAccount, signInWindow),
		ip:          newWindow(signInPerIP, signInWindow),
		lastLimited: map[string]time.Time{},
	}
}

func accountKey(email string) string {
	if len(email) > maxEmailKeyLen {
		return email[:maxEmailKeyLen]
	}
	return email
}

// reservation is one counted sign-in attempt.
type reservation struct {
	account, ip string
	at          time.Time
}

// reserve atomically checks both limits and, when neither is reached, counts
// the attempt against both before the password is checked. ok is false when
// the attempt must be refused; audit then says whether this refusal should be
// written to the audit table (at most once a minute per account and address).
func (l *limits) reserve(email, ip string, now time.Time) (r reservation, ok, audit bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := accountKey(email)
	if l.account.full(key, now) || l.ip.full(ip, now) {
		lk := key + "\x00" + ip
		if last, seen := l.lastLimited[lk]; !seen || now.Sub(last) >= limitedAuditEvery {
			makeRoom(l.lastLimited, now, func(k string) {
				if now.Sub(l.lastLimited[k]) >= limitedAuditEvery {
					delete(l.lastLimited, k)
				}
			}, func(t time.Time) time.Time { return t })
			l.lastLimited[lk] = now
			audit = true
		}
		return reservation{}, false, audit
	}
	l.account.add(key, now)
	l.ip.add(ip, now)
	return reservation{account: key, ip: ip, at: now}, true, false
}

// release takes back both counts of an attempt that was not a failed guess:
// the password was right, or it was never checked because the console was
// too busy. Earlier failures stay counted for both the account and the
// address, so a correct password never resets either limit early.
func (l *limits) release(r reservation) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.account.release(r.account, r.at)
	l.ip.release(r.ip, r.at)
}

// clientIP is the address a request came from. With proxyHops 0 it is
// r.RemoteAddr. Behind trusted proxies (HATCHYARD_CONSOLE_TRUST_PROXY=1, with
// HATCHYARD_CONSOLE_TRUST_PROXY_HOPS proxies, default 1) it is the
// X-Forwarded-For entry proxyHops from the right: the address the outermost
// trusted proxy saw. Entries further left are written by the client and are
// never used. A chain shorter than proxyHops, or an entry that is not an IP
// address, falls back to r.RemoteAddr.
func clientIP(r *http.Request, proxyHops int) string {
	if proxyHops > 0 {
		var hops []string
		for _, line := range r.Header.Values("X-Forwarded-For") {
			for _, h := range strings.Split(line, ",") {
				hops = append(hops, strings.TrimSpace(h))
			}
		}
		if len(hops) >= proxyHops {
			if ip := net.ParseIP(hops[len(hops)-proxyHops]); ip != nil {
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

// Adding an install makes up to three requests to an address the person
// chooses, so each account may try at most installAddsPerHour adds in any
// hour. Every attempt counts, whether or not it succeeds.
const (
	installAddWindow   = time.Hour
	installAddsPerHour = 10
)

type installAddLimit struct {
	mu sync.Mutex
	w  *window
}

func newInstallAddLimit() *installAddLimit {
	return &installAddLimit{w: newWindow(installAddsPerHour, installAddWindow)}
}

// take counts one add attempt for the account and reports whether it may go
// ahead. A refused attempt is not counted.
func (l *installAddLimit) take(accountID int64, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := strconv.FormatInt(accountID, 10)
	if l.w.full(key, now) {
		return false
	}
	l.w.add(key, now)
	return true
}
