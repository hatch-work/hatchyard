package cli

// The outside check on the console: the console raises every alert itself,
// so if it stops answering, nothing would say so. Each agent whose gateway
// has a console link (agent_checkin.go) asks the console's /healthz every
// consoleProbeEvery, beside the install loop (an install that runs long
// never holds it up). After consoleDownAfter misses in a row it logs one
// Error, which reaches Sentry like every Error of the agent: every server
// says the same words, so they make one issue. When the console answers
// again it says so once. A server that lost its own network cannot reach
// Sentry either, so it raises nothing.
//
// The probe is a plain GET, with no key, no signature and nothing about
// this server: the console learns nothing from it that the check-in does
// not already tell it.
// Design: docs/superpowers/specs/2026-12-16-solo-ops-design.md, item 2.

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

const (
	// consoleProbeEvery is how often the agent asks the console.
	consoleProbeEvery = time.Minute
	// consoleProbeTimeout bounds one probe, well under consoleProbeEvery.
	consoleProbeTimeout = 20 * time.Second
	// consoleDownAfter is how many misses in a row make the console down:
	// five minutes, longer than a console redeploy.
	consoleDownAfter = 5
)

// consoleWatchDeps is how the agent asks the console, and its own clock:
// the watch never shares a tick with the heartbeat. Tests replace them.
var consoleWatchDeps = struct {
	get    func(ctx context.Context, url string) (int, error)
	ticker func(d time.Duration) (<-chan time.Time, func())
}{
	ticker: func(d time.Duration) (<-chan time.Time, func()) {
		t := time.NewTicker(d)
		return t.C, t.Stop
	},
	get: func(ctx context.Context, u string) (int, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("User-Agent", "hatchyard-agent")
		resp, err := parkReportClient.Do(req)
		if err != nil {
			return 0, err
		}
		resp.Body.Close()
		return resp.StatusCode, nil
	},
}

// consoleHealthURL is the /healthz address of the console whose check-in
// address is checkin, or "" for one that is not an https address.
func consoleHealthURL(checkin string) string {
	u, err := url.Parse(checkin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return ""
	}
	return "https://" + u.Host + "/healthz"
}

// consoleWatch is the probe's state: misses in a row, and whether the
// console was said to be down.
type consoleWatch struct {
	misses int
	down   bool
}

// Words step returns.
const (
	consoleSaysNothing = iota
	consoleSaysDown
	consoleSaysBack
)

// step records one probe: ok says the console answered 200. It says
// down once, at the consoleDownAfter-th miss in a row, and back once, at
// the first answer after that.
func (w *consoleWatch) step(ok bool) int {
	if ok {
		w.misses = 0
		if w.down {
			w.down = false
			return consoleSaysBack
		}
		return consoleSaysNothing
	}
	w.misses++
	if w.misses >= consoleDownAfter && !w.down {
		w.down = true
		return consoleSaysDown
	}
	return consoleSaysNothing
}

// consoleLinkURL is the check-in address the last check-in read from the
// gateway's console link, "" for none. The check-in sets it; the watch
// reads it.
type consoleLinkURL struct{ p atomic.Pointer[string] }

func (c *consoleLinkURL) set(u string) { c.p.Store(&u) }

func (c *consoleLinkURL) get() string {
	if p := c.p.Load(); p != nil {
		return *p
	}
	return ""
}

// watchConsole probes the console every consoleProbeEvery until ctx ends.
func (a *agent) watchConsole(ctx context.Context) {
	tick, stop := consoleWatchDeps.ticker(consoleProbeEvery)
	defer stop()
	var w consoleWatch
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
		}
		obs.Safely(ctx, "the check on the console", func() { a.probeConsole(ctx, &w) })
	}
}

// probeConsole asks the console once and says what w's step says. Only a
// 200 counts as an answer: a redirect is a miss. With no console link
// there is nothing to ask, and the count starts again.
func (a *agent) probeConsole(ctx context.Context, w *consoleWatch) {
	u := consoleHealthURL(a.consoleLink.get())
	if u == "" {
		*w = consoleWatch{}
		return
	}
	pctx, cancel := context.WithTimeout(ctx, consoleProbeTimeout)
	code, err := consoleWatchDeps.get(pctx, u)
	cancel()
	if ctx.Err() != nil {
		return
	}
	host := reportHostOf(u)
	switch w.step(err == nil && code == http.StatusOK) {
	case consoleSaysDown:
		a.logf(ctx, slog.LevelError, "the console at %s has not answered for %d minutes", host, consoleDownAfter*int(consoleProbeEvery/time.Minute))
	case consoleSaysBack:
		a.logf(ctx, slog.LevelWarn, "the console at %s answers again", host)
	}
}
