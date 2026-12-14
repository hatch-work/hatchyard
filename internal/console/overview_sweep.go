package console

// The overview sweep keeps every team's stored apps (overview_cache) fresh
// without anyone opening the team overview: the bell, the team overview,
// search and How it fits together read them, and an app's address can stop
// or start answering with nobody acting. It asks each stack only for its
// apps, one gateway call that already carries each app's health; full
// reads stay with the team overview, while someone looks at it. Pages that
// read the apps live write them in as well (keepLiveApps), so the bell
// follows a page at once. The newest apps win, whoever wrote them.

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// overviewSweepEvery is how often the sweep reads the apps of every stack
// whose apps are older than overviewFresh. Each stack is one call, at most
// overviewGlobal at once (the overview's own limit), so every stack is
// read each round.
const overviewSweepEvery = 3 * time.Minute

// RunOverviewSweep runs SweepOverview at start and every
// overviewSweepEvery until ctx ends.
func (s *Server) RunOverviewSweep(ctx context.Context) {
	t := time.NewTicker(overviewSweepEvery)
	defer t.Stop()
	for {
		s.SweepOverview(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SweepOverview reads the apps of every stack whose stored apps are stale
// and waits for them.
func (s *Server) SweepOverview(ctx context.Context) {
	ins, err := s.store.allInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "the overview sweep could not list the workspaces", "err", err)
		return
	}
	at, err := s.store.overviewAppsAt()
	if err != nil {
		s.log.ErrorContext(ctx, "the overview sweep could not read when each workspace's apps were read", "err", err)
		return
	}
	var wg sync.WaitGroup
	for _, in := range overviewSweepPick(ins, at, s.now()) {
		select {
		case s.overviewSem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Go(func() {
			defer func() { <-s.overviewSem }()
			s.sweepApps(ctx, &in)
		})
	}
	wg.Wait()
}

// overviewSweepPick is the stacks whose stored apps are older than
// overviewFresh, or were never read.
func overviewSweepPick(ins []Install, appsAt map[string]time.Time, now time.Time) []Install {
	var out []Install
	for _, in := range ins {
		at, ok := appsAt[in.ID]
		if age := now.Sub(at); ok && !at.IsZero() && age < overviewFresh && age >= 0 {
			continue
		}
		out = append(out, in)
	}
	return out
}

// sweepApps reads one stack's apps with its overview key and keeps them.
// A stack that does not answer keeps what it has; the team overview says
// why when someone opens it.
func (s *Server) sweepApps(ctx context.Context, in *Install) {
	ctx, cancel := context.WithTimeout(ctx, s.overviewTimeout)
	defer cancel()
	lock := s.stackLock(in.ID)
	lock.Lock()
	defer lock.Unlock()
	plain, _, err := s.overviewReader(ctx, in)
	if err != nil {
		return
	}
	begun := s.now()
	apps, err := s.installGateway(in, plain).ListApps(ctx)
	if code := client.StatusCode(err); code == http.StatusUnauthorized || code == http.StatusForbidden {
		// The key was revoked: make another, as a full read does.
		if plain, _, err = s.mintOverviewKey(ctx, in); err != nil {
			return
		}
		begun = s.now()
		apps, err = s.installGateway(in, plain).ListApps(ctx)
	}
	if err != nil {
		return
	}
	s.keepLiveApps(ctx, in, apps, begun)
}

// keepLiveApps writes apps, read live from workspace in from at on, into
// its stored read, so the bell and the team's pages agree with the page
// or sweep that read them. Only the apps change, and only when they are
// newer than those stored.
func (s *Server) keepLiveApps(ctx context.Context, in *Install, apps []gateway.App, at time.Time) {
	body, err := json.Marshal(s.snapAppsOf(apps))
	if err != nil {
		return
	}
	changed, err := s.store.PutOverviewApps(in.ID, string(body), at)
	if err != nil {
		s.log.ErrorContext(ctx, "the console could not keep the apps it read", "install_id", in.ID, "err", err)
		return
	}
	if changed {
		s.bell.forget(in.TeamID)
	}
}
