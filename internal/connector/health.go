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
type pathHealth struct {
	since     time.Time // when this transport's session started
	lastRx    time.Time // when rx last grew
	rx, txAtR uint64
	lastProbe time.Time
	grace     time.Duration // extra wait for the first handshake
}

func (h *pathHealth) reset(now time.Time) {
	*h = pathHealth{since: now, lastRx: now}
}

// observe takes the device's last handshake and byte counters at now, and
// says how the path is doing and whether to send a probe.
func (h *pathHealth) observe(now, handshake time.Time, rx, tx uint64, t timings) (verdict, bool) {
	if rx != h.rx { // grew, or the counters restarted
		if rx > h.rx {
			h.lastRx = now
		}
		h.rx, h.txAtR = rx, tx
	}
	probe := now.Sub(h.lastRx) >= t.probeEvery && now.Sub(h.lastProbe) >= t.probeEvery
	if probe {
		h.lastProbe = now
	}
	if handshake.IsZero() || handshake.Before(h.since) {
		if now.Sub(h.since) >= t.firstWait+h.grace {
			return failed, probe
		}
		return pending, probe
	}
	if now.Sub(h.lastRx) >= t.deadAfter && tx > h.txAtR {
		return failed, probe
	}
	return working, probe
}
