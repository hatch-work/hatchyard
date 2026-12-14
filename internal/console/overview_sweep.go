package console

// The overview sweep keeps every team's stored apps (overview_cache) fresh
// without anyone opening the team overview: the bell, the team overview,
// search and How it fits together read them, and an app's address can stop
// or start answering with nobody acting. It asks each stack only for its
// apps (which carry each app's health) and building blocks, two light
// gateway calls; full reads stay with the team overview, while someone looks at it. Pages that
// read the apps live write them in as well (keepLiveApps), so the bell
// follows a page at once. The newest apps win, whoever wrote them.

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	// overviewSweepEvery is how often the sweep reads the apps and blocks
	// of every stack whose apps are older than overviewFresh: two light
	// calls per stack.
	overviewSweepEvery = 3 * time.Minute
	// overviewSweepParallel is how many stacks the sweep reads at once. It
	// has slots of its own, so the team overview's reads (overviewGlobal)
	// never wait behind it.
	overviewSweepParallel = 4
	// overviewSweepBackoffMax caps the gap before a stack that did not
	// answer is tried again: the gap starts at one sweep and doubles with
	// each failed try. A good read resets it.
	overviewSweepBackoffMax = time.Hour
)

// sweepState is the sweep's own: its slots, and the stacks that did not
// answer it, by install row.
type sweepState struct {
	mu    sync.Mutex
	fails map[string]*sweepFail
	slots chan struct{}
}

// sweepFail is a stack's failed tries in a row, and how many more sweeps
// leave it out.
type sweepFail struct {
	n, skip int
}

func newSweepState() sweepState {
	return sweepState{fails: map[string]*sweepFail{}, slots: make(chan struct{}, overviewSweepParallel)}
}

// overviewSweepGap is how many sweeps apart a stack is tried after n
// failed tries in a row: 1, 2, 4, ... up to overviewSweepBackoffMax.
func overviewSweepGap(n int) int {
	most := int(overviewSweepBackoffMax / overviewSweepEvery)
	gap := 1
	for i := 1; i < n && gap < most; i++ {
		gap *= 2
	}
	return min(gap, most)
}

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

// SweepOverview reads the apps of every stack whose stored apps are stale,
// leaving out parked servers and stacks backing off, and waits for them.
// Each call is one sweep for the back-off.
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
	// A server stopping, stopped or starting is not expected to answer.
	parked, err := s.store.ParkedInstalls()
	if err != nil {
		s.log.WarnContext(ctx, "the overview sweep could not read the stopped servers; it tries them all", "err", err)
	}
	picked := s.sweepDue(overviewSweepPick(ins, at, parked, s.now()), ins)
	var wg sync.WaitGroup
	for _, in := range picked {
		select {
		case s.sweep.slots <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Go(func() {
			defer func() { <-s.sweep.slots }()
			s.sweepNoted(in.ID, s.sweepApps(ctx, &in))
		})
	}
	wg.Wait()
}

// overviewSweepPick is the stacks, not parked, whose stored apps are older
// than overviewFresh, or were never read.
func overviewSweepPick(ins []Install, appsAt map[string]time.Time, parked map[string]bool, now time.Time) []Install {
	var out []Install
	for _, in := range ins {
		if parked[in.ID] {
			continue
		}
		at, ok := appsAt[in.ID]
		if age := now.Sub(at); ok && !at.IsZero() && age < overviewFresh && age >= 0 {
			continue
		}
		out = append(out, in)
	}
	return out
}

// sweepDue leaves out of picked the stacks still backing off, counting
// this sweep, and forgets the failures of stacks that are gone.
func (s *Server) sweepDue(picked, all []Install) []Install {
	s.sweep.mu.Lock()
	defer s.sweep.mu.Unlock()
	known := map[string]bool{}
	for _, in := range all {
		known[in.ID] = true
	}
	for id := range s.sweep.fails {
		if !known[id] {
			delete(s.sweep.fails, id)
		}
	}
	var out []Install
	for _, in := range picked {
		if f := s.sweep.fails[in.ID]; f != nil && f.skip > 0 {
			f.skip--
			continue
		}
		out = append(out, in)
	}
	return out
}

// sweepNoted records how a stack's sweep read went: a failure lengthens
// its gap, a good read ends it.
func (s *Server) sweepNoted(id string, ok bool) {
	s.sweep.mu.Lock()
	defer s.sweep.mu.Unlock()
	if ok {
		delete(s.sweep.fails, id)
		return
	}
	f := s.sweep.fails[id]
	if f == nil {
		f = &sweepFail{}
		s.sweep.fails[id] = f
	}
	f.n++
	f.skip = overviewSweepGap(f.n) - 1
}

// sweepApps reads one stack's apps and blocks with its overview key and
// keeps them, reporting whether it could. A stack that does not answer
// keeps what it has; the team overview says why when someone opens it.
func (s *Server) sweepApps(ctx context.Context, in *Install) bool {
	ctx, cancel := context.WithTimeout(ctx, s.overviewTimeout)
	defer cancel()
	lock := s.stackLock(in.ID)
	lock.Lock()
	defer lock.Unlock()
	plain, _, err := s.overviewReader(ctx, in)
	if err != nil {
		return false
	}
	begun := s.now()
	rc := s.installGateway(in, plain)
	apps, err := rc.ListApps(ctx)
	if code := client.StatusCode(err); code == http.StatusUnauthorized || code == http.StatusForbidden {
		// The key was revoked: make another, as a full read does.
		if plain, _, err = s.mintOverviewKey(ctx, in); err != nil {
			return false
		}
		begun = s.now()
		rc = s.installGateway(in, plain)
		apps, err = rc.ListApps(ctx)
	}
	if err != nil {
		return false
	}
	live := overviewLive{Apps: s.snapAppsOf(apps), At: begun}
	if bs, err := rc.ListBundles(ctx); err == nil {
		live.BundlesRead = true
		for _, b := range bs {
			live.Bundles = append(live.Bundles, b.Name)
		}
	}
	s.keepLive(ctx, in, live)
	return true
}

// keepLiveApps writes apps, read live from workspace in from at on, into
// its stored read, so the bell and the team's pages agree with the page
// that read them. Only the apps change, and only when they are newer than
// those stored.
func (s *Server) keepLiveApps(ctx context.Context, in *Install, apps []gateway.App, at time.Time) {
	s.keepLive(ctx, in, overviewLive{Apps: s.snapAppsOf(apps), At: at})
}

// keepLive stores a live read (PutOverviewApps) and moves the team's bell
// on when the apps changed.
func (s *Server) keepLive(ctx context.Context, in *Install, live overviewLive) {
	changed, err := s.store.PutOverviewApps(in.ID, live)
	if err != nil {
		s.log.ErrorContext(ctx, "the console could not keep the apps it read", "install_id", in.ID, "err", err)
		return
	}
	if changed {
		s.bell.forget(in.TeamID)
	}
}
