package console

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// The console hosts each ordered workspace at <slug>.<domain>, so every
// workspace shares the parent domain. The gateway's cookie filter makes
// Traefik drop cookies an app sets for that shared domain, or for another
// workspace under it. syncCookieZoneOnce sends each server the console
// ordered, once it runs cookieZoneSince or later, one policy request to
// turn the filter on for the configured domain. Each attempt restarts
// Traefik on the customer's server, so a failed one is not tried again
// for cookieZoneBackOff. None of this is shown to customers.

// cookieZoneSince is the first release whose gateway takes cookie_zone
// and says the zone in force and its own release.
const cookieZoneSince = "v0.3.12"

// cookieZoneRequestedBy is who the cookie zone requests are from, as the
// gateway's request list shows them.
const cookieZoneRequestedBy = "console:cookies"

// cookieZoneBackOff is how long a server whose request failed, or was
// done without the zone in force, waits before it is sent another.
const cookieZoneBackOff = 6 * time.Hour

// problemCookieFilter is the Health page's problem for a server the
// cookie filter could not be turned on for. The console raises it; no
// gateway reports it.
const problemCookieFilter = "cookie_filter"

// cookieZoneState is what syncCookieZoneOnce remembers between sweeps, by
// console install id. It holds only servers the console ordered whose
// filter is not on yet, and lives in memory: a restart may send one more.
type cookieZoneState struct {
	mu        sync.Mutex
	byInstall map[string]cookieZoneTry
}

// cookieZoneTry is one server's attempts so far.
type cookieZoneTry struct {
	reqID     string    // the request waiting for the installer agent, or ""
	sentAt    time.Time // when it was sent
	notBefore time.Time // no request is sent before this
	failedAt  time.Time // the last failure, zero when none
	message   string    // why it failed, as the agent or gateway said
}

func (st *cookieZoneState) get(id string) cookieZoneTry {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.byInstall[id]
}

func (st *cookieZoneState) put(id string, t cookieZoneTry) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.byInstall == nil {
		st.byInstall = map[string]cookieZoneTry{}
	}
	st.byInstall[id] = t
}

func (st *cookieZoneState) forget(id string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.byInstall, id)
}

// keepOnly forgets every server not in keep.
func (st *cookieZoneState) keepOnly(keep map[string]Order) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for id := range st.byInstall {
		if _, ok := keep[id]; !ok {
			delete(st.byInstall, id)
		}
	}
}

// problem is the failure the Health page shows for install id, if any.
func (st *cookieZoneState) problem(id string) (since time.Time, message string, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	t, found := st.byInstall[id]
	if !found || t.failedAt.IsZero() {
		return time.Time{}, "", false
	}
	return t.failedAt, t.message, true
}

// cookieProblemRow is the Health page's row for install id's failed
// cookie filter, if it has one.
func (s *Server) cookieProblemRow(id string, now time.Time) (problemRow, bool) {
	since, msg, ok := s.cookieZone.problem(id)
	if !ok {
		return problemRow{}, false
	}
	return problemRow{id: problemCookieFilter, kind: problemCookieFilter, Label: problemLabel(problemCookieFilter),
		What: "Whole server", Since: agoText(now, since), Detail: shorten(obs.HidePII(msg))}, true
}

// syncCookieZoneOnce sends the cookie zone to each server the console
// ordered that needs it. A server someone connected themselves is theirs
// to set, and is left alone.
func (s *Server) syncCookieZoneOnce(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, s.sweepDeadline)
	defer cancel()
	zone := s.workspaceDomain()
	ordered, installs, ok := s.orderedInstalls(ctx, "cookie filter")
	if !ok {
		return
	}
	// Only a workspace with its own address is at <slug>.<zone>.
	for id, o := range ordered {
		if o.Slug == "" || zone == "" {
			delete(ordered, id)
		}
	}
	s.cookieZone.keepOnly(ordered)
	s.eachOrderedInstall(ctx, ordered, installs, func(in *Install, _ Order) { s.syncCookieZone(ctx, in, zone) })
}

// syncCookieZone sends install in the cookie zone request if its gateway
// takes one, the filter is off, none is waiting, and the last attempt is
// not too recent.
func (s *Server) syncCookieZone(ctx context.Context, in *Install, zone string) {
	c, ok := s.installClient(in)
	if !ok {
		return
	}
	readCtx, cancelRead := context.WithTimeout(ctx, s.healthTimeout)
	defer cancelRead()
	info, err := c.Install(readCtx)
	if err != nil {
		// Not reached now: what is known stays as it is.
		return
	}
	if info.CookieZone != "" || !versionAtLeast(info.Version, cookieZoneSince) {
		// On, so any problem is over; or a gateway too old to ask.
		s.cookieZone.forget(in.ID)
		return
	}
	now := s.now()
	try := s.cookieZone.get(in.ID)
	if try.reqID != "" {
		state, msg, known := cookieRequestState(readCtx, c, try.reqID)
		switch {
		case !known || state == "pending" || state == "running":
			return
		case state == "failed":
			try.reqID, try.failedAt, try.message, try.notBefore = "", now, msg, now.Add(cookieZoneBackOff)
			s.cookieZone.put(in.ID, try)
			s.log.ErrorContext(ctx, "cookie filter: the server could not turn it on; it is tried again in 6 hours",
				"install_id", in.InstallID, "zone", zone, "message", msg)
			return
		default:
			// Done without the zone in force, or gone from the recent
			// requests: wait as after a failure, from when it was sent.
			try.reqID, try.notBefore = "", try.sentAt.Add(cookieZoneBackOff)
			s.cookieZone.put(in.ID, try)
		}
	}
	if now.Before(try.notBefore) {
		return
	}

	sendCtx, cancelSend := context.WithTimeout(ctx, s.healthTimeout)
	defer cancelSend()
	q, err := c.QueueCookieZone(sendCtx, zone, cookieZoneRequestedBy)
	code := client.StatusCode(err)
	switch {
	case err == nil:
		try.reqID, try.sentAt = q.ID, now
		s.cookieZone.put(in.ID, try)
		s.log.InfoContext(ctx, "cookie filter: asked the server to turn it on", "install_id", in.InstallID, "zone", zone)
	case code == 0 || code == http.StatusConflict:
		// Not reached, or another policy request is open: the next sweep
		// tries again.
	default:
		try.failedAt, try.message, try.notBefore = now, err.Error(), now.Add(cookieZoneBackOff)
		s.cookieZone.put(in.ID, try)
		s.log.ErrorContext(ctx, "cookie filter: the gateway refused the request to turn it on; it is tried again in 6 hours",
			"install_id", in.InstallID, "zone", zone, "status", code, "err", err)
	}
}

// cookieRequestState is the state and message of the request with id
// among the gateway's recent requests: "" when it is no longer there.
// known is false when the list could not be read.
func cookieRequestState(ctx context.Context, c *client.Client, id string) (state, message string, known bool) {
	reqs, err := c.ListInstalls(ctx, callDaysRequestLimit)
	if err != nil {
		return "", "", false
	}
	for _, q := range reqs {
		if q.ID == id {
			return q.State, q.Message, true
		}
	}
	return "", "", true
}
