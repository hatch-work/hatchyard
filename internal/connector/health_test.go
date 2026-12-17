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
	for at := 2 * CheckEvery; at < FirstHandshakeWait; at += CheckEvery { // a look every CheckEvery
		if v, _ := h.observe(start.Add(at), old, 0, 0, defaultTimings); v != pending {
			t.Fatalf("at %s got %v, want pending", at, v)
		}
	}
	if v, _ := h.observe(start.Add(FirstHandshakeWait), old, 0, 0, defaultTimings); v != failed {
		t.Fatalf("got %v, want failed", v)
	}
	h.reset(start)
	if v, _ := h.observe(start.Add(time.Second), start.Add(500*time.Millisecond), 92, 148, defaultTimings); v != working {
		t.Fatalf("got %v, want working", v)
	}
}

func TestDeadAfterCoversMissedProbes(t *testing.T) {
	if DeadAfter < MissedProbes*ProbeEvery {
		t.Fatalf("DeadAfter %s is shorter than %d probes", DeadAfter, MissedProbes)
	}
}

// A lossy link: each probe's answer is lost with the given pattern. Fewer
// than MissedProbes losses in a row never fail the path.
func TestLossyLinkNeedsMissedProbesInARow(t *testing.T) {
	start := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	tm := defaultTimings
	run := func(lostInARow int) bool {
		var h pathHealth
		h.reset(start)
		var rx, tx uint64
		lost := 0
		for s := 1; s <= 600; s++ {
			now := start.Add(time.Duration(s) * time.Second)
			v, probe := h.observe(now, start, rx, tx, tm)
			if v == failed {
				return true
			}
			if probe {
				tx += 100
				if lost < lostInARow {
					lost++ // this answer is lost
				} else {
					lost = 0
					rx += 100
				}
			}
		}
		return false
	}
	if run(MissedProbes - 1) {
		t.Fatalf("%d lost probes in a row failed the path", MissedProbes-1)
	}
	if !run(MissedProbes + 1) {
		t.Fatalf("%d lost probes in a row did not fail the path", MissedProbes+1)
	}
}

func TestFallbackDialGetsGrace(t *testing.T) {
	start := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	var h pathHealth
	h.reset(start)
	h.grace = FallbackDialTimeout
	// The connector looks every CheckEvery.
	for at := CheckEvery; at < FirstHandshakeWait+FallbackDialTimeout; at += CheckEvery {
		if v, _ := h.observe(start.Add(at), time.Time{}, 0, 0, defaultTimings); v != pending {
			t.Fatalf("a slow fallback dial counted as failed at %s: %v", at, v)
		}
	}
	if v, _ := h.observe(start.Add(FirstHandshakeWait+FallbackDialTimeout), time.Time{}, 0, 0, defaultTimings); v != failed {
		t.Fatalf("no failure after the grace: %v", v)
	}
}

// The connector did not look for a while (the machine slept, or the
// process got no CPU), so it sent no probes: the silence of that time does
// not fail a working path, nor count toward a first handshake's wait. A
// dead path is still noticed once the connector looks again.
func TestTimeNotLookingIsNotSilence(t *testing.T) {
	start := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	tm := defaultTimings
	var h pathHealth
	h.reset(start)
	// Working and idle, then a stall far past DeadAfter; the keepalive
	// went out on waking and nothing has come back yet.
	if v, _ := h.observe(start.Add(time.Second), start, 92, 148, tm); v != working {
		t.Fatalf("before the stall: %v", v)
	}
	woke := start.Add(time.Hour)
	v, probe := h.observe(woke, start, 92, 180, tm)
	if v != working || !probe {
		t.Fatalf("on waking: %v, probe %v; want working and a probe", v, probe)
	}
	// The probe is answered: still working.
	if v, _ := h.observe(woke.Add(time.Second), start, 192, 280, tm); v != working {
		t.Fatalf("after the probe's answer: %v", v)
	}
	// Then the path dies: noticed within DeadAfter of looking, plus a probe.
	tx := uint64(280)
	failedAt := time.Duration(0)
	for at := 2 * CheckEvery; at <= 2*DeadAfter; at += CheckEvery {
		v, probe := h.observe(woke.Add(at), start, 192, tx, tm)
		if probe {
			tx += 100
		}
		if v == failed {
			failedAt = at
			break
		}
	}
	if failedAt == 0 || failedAt > DeadAfter+ProbeEvery+time.Second {
		t.Fatalf("a dead path after a stall failed at %s, want by %s", failedAt, DeadAfter+ProbeEvery+time.Second)
	}

	// A fresh session's wait: a stall does not use it up.
	h.reset(start)
	if v, _ := h.observe(start.Add(time.Hour), time.Time{}, 0, 0, tm); v != pending {
		t.Fatalf("a stall used up the first wait: %v", v)
	}
	failedAt = 0
	for at := CheckEvery; at <= FirstHandshakeWait; at += CheckEvery {
		if v, _ := h.observe(start.Add(time.Hour+at), time.Time{}, 0, 0, tm); v == failed {
			failedAt = at
			break
		}
	}
	if failedAt == 0 {
		t.Fatal("no failure a first wait after the stall")
	}
}
