package console

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// syncUpgradesOnce keeps each server the console ordered on the release
// the console pins for ordered servers (pinnedVersion), so a security
// release reaches them. A server below the pin whose gateway can upgrade
// itself is sent one upgrade request. An upgrade restarts Hatchyard on the
// customer's server, so the sweep upgrades one server at a time: it sends
// at most one request per sweep, and none while any ordered server still
// has an upgrade open. A held workspace is never upgraded, and a failed
// upgrade is not tried again for upgradeBackOff. None of this is shown to
// customers; a failure shows on the Health page only.

// upgradeSince is the first release whose gateway takes an upgrade
// request and whose agent carries it out.
const upgradeSince = "v0.3.14"

// upgradeRequestedBy is who the upgrade requests are from, as the
// gateway's request list shows them.
const upgradeRequestedBy = "console:upgrade"

// upgradeBackOff is how long a server whose upgrade failed, or was done
// without the server reaching the release, waits before it is sent
// another.
const upgradeBackOff = 6 * time.Hour

// upgradeRequestLimit is how many of a gateway's recent requests are read
// to find its upgrade requests.
const upgradeRequestLimit = 100

// problemUpgrade is the Health page's problem for a server whose upgrade
// failed. The console raises it; no gateway reports it.
const problemUpgrade = "hatchyard_upgrade"

// upgradeState is what syncUpgradesOnce remembers between sweeps, by
// console install id. Like cookieZoneState it is not what keeps the
// 6-hour wait: the gateway's own list of requests is read every sweep.
type upgradeState struct {
	mu        sync.Mutex
	byInstall map[string]upgradeTry
	// blocks is, by console install id, the building blocks the newest
	// finished upgrade left on their old version (upgrade_blocks.go). It
	// is kept apart from byInstall, which is forgotten once a server is on
	// the release.
	blocks map[string][]blockMiss
}

// upgradeTry is one server's upgrades so far.
type upgradeTry struct {
	notBefore time.Time // no request is sent before this
	failedAt  time.Time // when the problem started, zero when none
	message   string    // why the last upgrade failed, as the agent or gateway said
	seen      string    // the gateway's id of the last ended request logged
	// open is whether the server had an upgrade open when last read, or
	// was just sent one. While the server cannot be read it still counts,
	// so no other server is upgraded at the same time.
	open bool
}

func (st *upgradeState) get(id string) upgradeTry {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.byInstall[id]
}

func (st *upgradeState) put(id string, t upgradeTry) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.byInstall == nil {
		st.byInstall = map[string]upgradeTry{}
	}
	st.byInstall[id] = t
}

func (st *upgradeState) forget(id string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.byInstall, id)
}

// keepOnly forgets every server not in keep.
func (st *upgradeState) keepOnly(keep map[string]Order) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for id := range st.byInstall {
		if _, ok := keep[id]; !ok {
			delete(st.byInstall, id)
		}
	}
	for id := range st.blocks {
		if _, ok := keep[id]; !ok {
			delete(st.blocks, id)
		}
	}
}

// problem is the failure the Health page shows for install id, if any.
func (st *upgradeState) problem(id string) (since time.Time, message string, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	t, found := st.byInstall[id]
	if !found || t.failedAt.IsZero() {
		return time.Time{}, "", false
	}
	return t.failedAt, t.message, true
}

// upgradeProblemRow is the Health page's row for install id's failed
// upgrade, if it has one.
func (s *Server) upgradeProblemRow(id string, now time.Time) (problemRow, bool) {
	since, msg, ok := s.upgrades.problem(id)
	if !ok {
		return problemRow{}, false
	}
	return problemRow{id: problemUpgrade, kind: problemUpgrade, Label: problemLabel(problemUpgrade),
		What: "Whole server", Since: agoText(now, since), Detail: shorten(obs.HidePII(msg))}, true
}

// upgradePin is the release ordered servers are kept on, or "" when the
// console orders no servers or is not a release build.
func (s *Server) upgradePin() string {
	if s.provision == nil {
		return ""
	}
	return pinnedVersion(s.provision.Version)
}

// upgradeLook is what one sweep found on one server.
type upgradeLook struct {
	c    *client.Client
	due  bool   // it may be sent an upgrade now
	open bool   // it has an upgrade open, or may have
	from string // the release it runs
}

// syncUpgradesOnce reads every server the console ordered, then sends one
// upgrade, to the first server due one, unless some server already has an
// upgrade open. A server someone connected themselves is left alone.
func (s *Server) syncUpgradesOnce(ctx context.Context) {
	pin := s.upgradePin()
	if pin == "" || s.upgradesWaitForTestRun(ctx, pin) {
		// Ordered servers move to a release only after a test run on it
		// passed (testrun.go), when this console makes test runs.
		return
	}
	ctx, cancel := context.WithTimeout(ctx, s.sweepDeadline)
	defer cancel()
	ordered, installs, ok := s.orderedInstalls(ctx, "hatchyard upgrade")
	if !ok {
		return
	}
	s.upgrades.keepOnly(ordered)
	var mu sync.Mutex
	looks := map[string]upgradeLook{}
	s.eachOrderedInstall(ctx, ordered, installs, func(in *Install, _ Order) {
		l := s.lookUpgrade(ctx, in, pin)
		mu.Lock()
		looks[in.ID] = l
		mu.Unlock()
	})
	for _, l := range looks {
		if l.open {
			return
		}
	}
	for i := range installs {
		if l, ok := looks[installs[i].ID]; ok && l.due {
			s.sendUpgrade(ctx, &installs[i].Install, l, pin)
			return
		}
	}
}

// lookUpgrade reads install in: whether it has an upgrade open, and
// whether it is due one, which also notes a failed upgrade.
func (s *Server) lookUpgrade(ctx context.Context, in *Install, pin string) upgradeLook {
	try := s.upgrades.get(in.ID)
	c, ok := s.installClient(in)
	if !ok {
		return upgradeLook{open: try.open}
	}
	readCtx, cancelRead := context.WithTimeout(ctx, s.healthTimeout)
	defer cancelRead()
	info, err := c.Install(readCtx)
	if err != nil {
		// Not reached now, as during an upgrade's restart: what is known
		// stays as it is.
		return upgradeLook{open: try.open}
	}
	if !versionAtLeast(info.Version, upgradeSince) {
		// Too old to upgrade from the console, or a local build.
		s.upgrades.forget(in.ID)
		return upgradeLook{}
	}
	reqs, err := c.ListInstalls(readCtx, upgradeRequestLimit)
	if err != nil {
		return upgradeLook{open: try.open}
	}
	s.noteBlockUpgrades(ctx, in, reqs)
	open, last := upgradeRequests(reqs)
	if open {
		// Waiting for the installer agent, whoever asked.
		try.open = true
		s.upgrades.put(in.ID, try)
		return upgradeLook{open: true}
	}
	try.open = false
	if versionAtLeast(info.Version, pin) {
		// On the release, so any problem is over.
		s.upgrades.forget(in.ID)
		return upgradeLook{}
	}
	s.upgrades.put(in.ID, try)
	if info.Hold != "" || s.teamHeld(ctx, in) {
		// Stopped or held: the gateway refuses an upgrade, and the
		// workspace is not to be restarted.
		return upgradeLook{}
	}
	now := s.now()
	if now.Before(try.notBefore) {
		return upgradeLook{}
	}
	// The gateway's list is the record of what was sent: a request the
	// console sent before it restarted, or whose reply was lost, counts.
	if last != nil {
		ended := last.FinishedAt
		if ended.IsZero() {
			ended = last.UpdatedAt
		}
		switch {
		case last.State == "failed" && now.Before(ended.Add(upgradeBackOff)):
			if try.failedAt.IsZero() {
				try.failedAt = ended
			}
			try.message, try.notBefore = last.Message, ended.Add(upgradeBackOff)
			if try.seen != last.ID {
				try.seen = last.ID
				s.log.WarnContext(ctx, "hatchyard upgrade: the server could not upgrade; the console tries again in 6 hours",
					"install_id", in.InstallID, "version", last.Version, "running", info.Version, "message", last.Message)
			}
			s.upgrades.put(in.ID, try)
			return upgradeLook{}
		case last.State == "done" && versionAtLeast(last.Version, pin) && now.Before(ended.Add(upgradeBackOff)):
			try.notBefore = ended.Add(upgradeBackOff)
			if try.seen != last.ID {
				try.seen = last.ID
				s.log.WarnContext(ctx, "hatchyard upgrade: the request finished but the server does not report the release; the console tries again in 6 hours",
					"install_id", in.InstallID, "version", last.Version, "running", info.Version)
			}
			s.upgrades.put(in.ID, try)
			return upgradeLook{}
		}
	}
	return upgradeLook{c: c, due: true, from: info.Version}
}

// teamHeld reports whether install in's team is held (Stopped) in the
// console's billing. One whose hold cannot be read counts as held.
func (s *Server) teamHeld(ctx context.Context, in *Install) bool {
	_, _, err := s.store.Hold(in.TeamID)
	switch {
	case errors.Is(err, ErrNotFound):
		return false
	case err != nil:
		s.log.WarnContext(ctx, "hatchyard upgrade: the team's hold could not be read, so the server is not upgraded now",
			"install_id", in.InstallID, "err", err)
	}
	return true
}

// sendUpgrade sends install in the upgrade request to pin.
func (s *Server) sendUpgrade(ctx context.Context, in *Install, l upgradeLook, pin string) {
	try := s.upgrades.get(in.ID)
	now := s.now()
	// The console's own upgrade of the server's Hatchyard.
	sendCtx, cancelSend := context.WithTimeout(s.asConsoleAt(ctx, *in, l.from), s.healthTimeout)
	defer cancelSend()
	_, err := l.c.QueueUpgrade(sendCtx, pin, upgradeRequestedBy)
	code := client.StatusCode(err)
	switch {
	case err == nil:
		try.open = true
		s.upgrades.put(in.ID, try)
		s.log.InfoContext(ctx, "hatchyard upgrade: asked the server to upgrade", "install_id", in.InstallID, "version", pin, "running", l.from)
		return
	case code == 0 || code == http.StatusConflict:
		// Not reached in time, another upgrade is open, or the workspace
		// was held meanwhile: the next sweep reads the list again and
		// sends only if nothing came of this one.
		return
	}
	// Refused, or the gateway failed: the request may have been kept, so
	// it waits like a failure.
	if try.failedAt.IsZero() {
		try.failedAt = now
	}
	try.message, try.notBefore = err.Error(), now.Add(upgradeBackOff)
	s.upgrades.put(in.ID, try)
	what := "hatchyard upgrade: the gateway refused the request; the console tries again in 6 hours"
	if code >= 500 {
		what = "hatchyard upgrade: the gateway had an error with the request; the console tries again in 6 hours"
	}
	s.log.WarnContext(ctx, what, "install_id", in.InstallID, "version", pin, "status", code, "err", err)
}

// upgradeRequests reports whether any upgrade request among reqs is still
// open, whoever sent it, and the newest one the console sent, or nil.
func upgradeRequests(reqs []gateway.InstallRequest) (open bool, last *gateway.InstallRequest) {
	for i := range reqs {
		q := &reqs[i]
		if q.Kind != "upgrade" {
			continue
		}
		if q.State == "pending" || q.State == "running" {
			open = true
		}
		if q.RequestedBy != upgradeRequestedBy {
			continue
		}
		if last == nil || !q.CreatedAt.Before(last.CreatedAt) {
			last = q
		}
	}
	return open, last
}
