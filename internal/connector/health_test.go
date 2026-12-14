package connector

import (
	"testing"
	"time"
)

// simLink models the device on an idle link, second by second: a
// keepalive every 25 s that gets no answer, a rekey every 2 min that does,
// and an answer to each probe the next second.
type simLink struct {
	rx, tx    uint64
	handshake time.Time
	pending   bool // a probe answer arrives next second
	dead      bool
}

func runSim(t *testing.T, h *pathHealth, start time.Time, seconds int, deadAt int) (firstFail int) {
	t.Helper()
	tm := defaultTimings
	l := simLink{handshake: start}
	for s := 1; s <= seconds; s++ {
		now := start.Add(time.Duration(s) * time.Second)
		if s == deadAt {
			l.dead = true
		}
		if l.pending && !l.dead {
			l.rx += 100
		}
		l.pending = false
		if s%tm.keepalive == 0 {
			l.tx += 32 // keepalive: no answer
		}
		if s%120 == 0 {
			l.tx += 148
			if !l.dead {
				l.rx += 92
				l.handshake = now
			}
		}
		v, probe := h.observe(now, l.handshake, l.rx, l.tx, tm)
		if probe {
			l.tx += 100
			l.pending = true
		}
		if v == failed {
			return s
		}
	}
	return 0
}

func TestHealthyIdleLinkNeverFails(t *testing.T) {
	start := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	var h pathHealth
	h.reset(start)
	if s := runSim(t, &h, start, 3600, 0); s != 0 {
		t.Fatalf("a healthy idle link failed at %d s", s)
	}
}

func TestDeadLinkFailsAfterMissedProbes(t *testing.T) {
	start := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	var h pathHealth
	h.reset(start)
	s := runSim(t, &h, start, 3600, 600)
	if s == 0 {
		t.Fatal("a dead link never failed")
	}
	if took := time.Duration(s-600) * time.Second; took > DeadAfter+ProbeEvery {
		t.Fatalf("took %s to notice, want under %s", took, DeadAfter+ProbeEvery)
	}
}

func TestFreshSessionWaitsForItsHandshake(t *testing.T) {
	start := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	var h pathHealth
	h.reset(start)
	old := start.Add(-time.Minute) // a handshake from before this session
	if v, _ := h.observe(start.Add(time.Second), old, 0, 0, defaultTimings); v != pending {
		t.Fatalf("got %v, want pending", v)
	}
	if v, _ := h.observe(start.Add(FirstHandshakeWait), old, 0, 0, defaultTimings); v != failed {
		t.Fatalf("got %v, want failed", v)
	}
	h.reset(start)
	if v, _ := h.observe(start.Add(time.Second), start.Add(500*time.Millisecond), 92, 148, defaultTimings); v != working {
		t.Fatalf("got %v, want working", v)
	}
}

func TestDeadAfterIsMissedHandshakes(t *testing.T) {
	if DeadAfter < MissedHandshakes*HandshakeRetry {
		t.Fatalf("DeadAfter %s is shorter than %d handshake retries", DeadAfter, MissedHandshakes)
	}
}
