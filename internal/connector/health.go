package connector

import "time"

// verdict is what the connector concludes about the path in use.
type verdict int

const (
	pending verdict = iota // a fresh session, not answered yet
	working
	failed
)

// pathHealth judges the transport in use from the device's counters.
//
// A path is dead when the connector keeps sending (tx grows) and nothing
// comes back (rx stays flat) for deadAfter. A healthy idle path would look
// the same, since keepalives get no answer; so whenever nothing has come
// back for probeEvery, the connector pings the server's address, which
// answers. On a healthy path rx then never stays flat for long.
//
// Both waits (the first handshake's and the dead path's) count only time
// the connector was looking. It looks every tick; when a look comes more
// than two ticks after the one before (the machine slept, or the process
// got no CPU), no probe went out in between, so the silence of the time
// beyond those two ticks says nothing about the path: it is left out, and
// the path is judged by what it does once looked at again.
type pathHealth struct {
	since     time.Time // when this transport's session started
	lastRx    time.Time // when rx last grew
	rx, txAtR uint64
	lastProbe time.Time
	grace     time.Duration // extra wait for the first handshake
	// lastLook is when observe last ran. waitFrom and quietFrom are since
	// and lastRx moved on by the time the connector was not looking; the
	// two waits count from them.
	lastLook, waitFrom, quietFrom time.Time
}

func (h *pathHealth) reset(now time.Time) {
	*h = pathHealth{since: now, lastRx: now, lastLook: now, waitFrom: now, quietFrom: now}
}

// observe takes the device's last handshake and byte counters at now, and
// says how the path is doing and whether to send a probe.
func (h *pathHealth) observe(now, handshake time.Time, rx, tx uint64, t timings) (verdict, bool) {
	if away := now.Sub(h.lastLook) - 2*t.tick; away > 0 {
		h.waitFrom, h.quietFrom = h.waitFrom.Add(away), h.quietFrom.Add(away)
	}
	if now.After(h.lastLook) {
		h.lastLook = now
	}
	if rx != h.rx { // grew, or the counters restarted
		if rx > h.rx {
			h.lastRx, h.quietFrom = now, now
		}
		h.rx, h.txAtR = rx, tx
	}
	probe := now.Sub(h.lastRx) >= t.probeEvery && now.Sub(h.lastProbe) >= t.probeEvery
	if probe {
		h.lastProbe = now
	}
	if handshake.IsZero() || handshake.Before(h.since) {
		if now.Sub(h.waitFrom) >= t.firstWait+h.grace {
			return failed, probe
		}
		return pending, probe
	}
	if now.Sub(h.quietFrom) >= t.deadAfter && tx > h.txAtR {
		return failed, probe
	}
	return working, probe
}
