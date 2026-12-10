package console

import (
	"context"
	"strconv"
	"sync"
	"time"
)

// The token endpoints' limits (ruling Task 5 I1). Hosted Hatch sends every
// user's calls from one address, so nothing here ever counts a call whose
// client proved itself: only failed client authentications are counted, and
// a correct secret is never refused for volume.

const (
	// tokenFailsPerAddr failed client authentications from one address
	// within tokenFailWindow make further failures from it answer 429 rather
	// than 401. A right secret still gets in.
	tokenFailsPerAddr = 30
	tokenFailWindow   = time.Minute
	// clientAuthAuditsPerMinute is how many failed client authentication
	// lines the audit table takes in a minute, from every address together.
	// Past it, one summary line a minute counts the rest.
	clientAuthAuditsPerMinute = 60
)

// addrFails counts failed client authentications per address. A call
// reserves a slot before its client is checked, under the same lock as
// the check, so concurrent calls cannot all slip past the limit; a call
// whose client proved itself releases it, so only failures stay counted.
type addrFails struct {
	mu sync.Mutex
	w  *window
}

func newAddrFails() *addrFails {
	return &addrFails{w: newWindow(tokenFailsPerAddr, tokenFailWindow)}
}

// reserve counts one call from addr at now, and reports false (counting
// nothing) when addr has reached the limit.
func (a *addrFails) reserve(addr string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.w.full(addr, now) {
		return false
	}
	a.w.add(addr, now)
	return true
}

// release takes back the call reserved at now: it was not a failure.
func (a *addrFails) release(addr string, now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.w.release(addr, now)
}

// authAuditCap bounds the failed client authentication lines written to
// the audit table, from all addresses together, per one-minute window.
type authAuditCap struct {
	mu      sync.Mutex
	start   time.Time // the current window's start; zero before the first
	written int
	dropped int
	// raised is set by the first line dropped in an episode, and cleared
	// by a window that drops none, so a flood is reported once.
	raised bool
}

// rollLocked starts a new window once the current one is a minute old,
// and returns how many lines the ended window did not record. c.mu is held.
func (c *authAuditCap) rollLocked(now time.Time) (unrecorded int) {
	if !c.start.IsZero() && now.Sub(c.start) < time.Minute {
		return 0
	}
	unrecorded = c.dropped
	if unrecorded == 0 {
		c.raised = false
	}
	c.start, c.written, c.dropped = now, 0, 0
	return unrecorded
}

// admit reports whether one more line may be written now. unrecorded is
// the count the window that just ended dropped, for its summary line; raise
// is true for the first line dropped in an episode.
func (c *authAuditCap) admit(now time.Time) (write bool, unrecorded int, raise bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	unrecorded = c.rollLocked(now)
	if c.written < clientAuthAuditsPerMinute {
		c.written++
		return true, unrecorded, false
	}
	c.dropped++
	if !c.raised {
		c.raised = true
		raise = true
	}
	return false, unrecorded, raise
}

// flush ends a window that is a minute old and returns how many lines it
// did not record.
func (c *authAuditCap) flush(now time.Time) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rollLocked(now)
}

// auditClientFailure writes one failed client authentication line, within
// the global cap. Past the cap the line is only counted, the first one
// logs an Error (a health problem), and the summary line of the minute is
// written when the minute ends.
func (s *Server) auditClientFailure(ctx context.Context, action, detail string) {
	write, unrecorded, raise := s.clientAuthAudits.admit(s.now())
	s.auditUnrecorded(unrecorded)
	if write {
		s.audit(0, action, detail)
		return
	}
	if raise {
		s.log.ErrorContext(ctx, "wrong client secrets are arriving faster than the audit log records them, from many addresses; one line a minute counts the rest",
			"recorded_per_minute", clientAuthAuditsPerMinute)
	}
}

// auditUnrecorded writes the summary line for a minute that dropped n.
func (s *Server) auditUnrecorded(n int) {
	if n > 0 {
		s.audit(0, "oauth_client_auth_failed_unrecorded", strconv.Itoa(n)+" more failed client sign-ins not recorded")
	}
}

// FlushClientAuthAudits writes the summary line of a minute that ended
// with failed client sign-ins it did not record. The console's one-minute
// housekeeping calls it, so the line is written without waiting for the
// next failure.
func (s *Server) FlushClientAuthAudits() {
	s.auditUnrecorded(s.clientAuthAudits.flush(s.now()))
}
