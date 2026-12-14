package console

// The overview sweep keeps every team's stored read (overview_cache) fresh
// without anyone opening the team overview: the bell, the team overview,
// search and How it fits together read it, and an app's address can stop
// or start answering with nobody acting. Pages that read the apps live
// write them into it as well (keepLiveApps), so the bell follows a page at
// once.

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

const (
	// overviewSweepEvery is how often the sweep looks for stale reads.
	overviewSweepEvery = 3 * time.Minute
	// overviewSweepStacks is how many stacks one sweep reads at most, the
	// ones read longest ago first. Each read is a handful of gateway
	// calls, and the overview's own limit (overviewGlobal) still applies.
	overviewSweepStacks = 50
)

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

// SweepOverview reads the stale stacks of every team, at most
// overviewSweepStacks, one refresh per team at a time (refreshTeam), and
// waits for them. A team with no installs has nothing to read.
func (s *Server) SweepOverview(ctx context.Context) {
	ins, err := s.store.allInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "the overview sweep could not list the workspaces", "err", err)
		return
	}
	tried, err := s.store.overviewTried()
	if err != nil {
		s.log.ErrorContext(ctx, "the overview sweep could not read when each workspace was read", "err", err)
		return
	}
	picked := overviewSweepPick(ins, tried, s.now())
	teams := make([]int64, 0, len(picked))
	for team := range picked {
		teams = append(teams, team)
	}
	slices.Sort(teams)
	for _, team := range teams {
		if ctx.Err() != nil {
			return
		}
		s.refreshTeam(ctx, team, picked[team])
	}
}

// overviewSweepPick is the stacks a sweep reads, by team: those never
// read, then those read longest ago, whose read is older than
// overviewFresh, at most overviewSweepStacks.
func overviewSweepPick(ins []Install, tried map[string]time.Time, now time.Time) map[int64][]Install {
	var stale []Install
	for _, in := range ins {
		at, ok := tried[in.ID]
		if age := now.Sub(at); ok && age < overviewFresh && age >= 0 {
			continue
		}
		stale = append(stale, in)
	}
	slices.SortStableFunc(stale, func(a, b Install) int { return tried[a.ID].Compare(tried[b.ID]) })
	out := map[int64][]Install{}
	for _, in := range stale[:min(len(stale), overviewSweepStacks)] {
		out[in.TeamID] = append(out[in.TeamID], in)
	}
	return out
}

// keepLiveApps writes apps, just read live from workspace in, into its
// stored read, so the bell and the team's pages agree with the page that
// read them. Only the apps change; a workspace never read yet is left to
// the sweep.
func (s *Server) keepLiveApps(ctx context.Context, in *Install, apps []gateway.App) {
	body, err := json.Marshal(s.snapAppsOf(apps))
	if err != nil {
		return
	}
	changed, err := s.store.PutOverviewApps(in.ID, string(body))
	if err != nil {
		s.log.ErrorContext(ctx, "the console could not keep the apps it read", "install_id", in.ID, "err", err)
		return
	}
	if changed {
		s.bell.forget(in.TeamID)
	}
}
