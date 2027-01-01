package console

import (
	"context"
	"encoding/json"
	"runtime/debug"
	"strconv"
	"sync"
	"time"
)

// How the overview reads the team's stacks. Page views never read a stack
// themselves: they start a refresh of their team in the background and
// draw what the cache holds. The page's freshness poll (GET
// /workspaces/fresh) starts one too, and swaps in what it brought.
//
//   - One refresh per team at a time (singleflight): page views that come
//     while it runs share it.
//   - At most one refresh per team every overviewRefreshGap; in between,
//     page views get the cache.
//   - The refresh runs on a context of its own, never the viewer's request,
//     with its own deadline: a viewer who leaves does not stop it, and no
//     stack is ever noted unreachable because a viewer left.
//   - At most overviewGlobal stack reads run at once across all teams, and
//     each stack read has overviewTimeout. A stack still waiting for its
//     turn when the refresh's deadline passes keeps its cache as it is.
const (
	overviewRefreshGap = 15 * time.Second
	overviewGlobal     = 16
	// overviewQueueWait is how long a stack may wait for its turn.
	overviewQueueWait = 4 * time.Second
	// overviewFirstWait is how long a page view waits for a stack that
	// was never tried before it draws without it.
	overviewFirstWait = 2 * time.Second
)

// stackRead is one stack as the overview has it this time.
type stackRead struct {
	In      Install
	Snap    *stackSnap
	ReadAt  time.Time // when Snap was read; zero when never
	Problem string    // why the newest try failed, "" when it did not
}

// staleStacks is the team's stacks whose newest try is older than
// overviewFresh (or never happened), and whether any of them was never
// tried at all.
func (s *Server) staleStacks(ins []Install) (stale []Install, untried bool) {
	for _, in := range ins {
		c, err := s.store.OverviewCache(in.ID)
		if err == nil {
			if age := s.now().Sub(c.TriedAt); age < overviewFresh && age >= 0 {
				continue
			}
		}
		if err != nil || c.TriedAt.IsZero() {
			untried = true
		}
		stale = append(stale, in)
	}
	return stale, untried
}

// refreshTeam starts reading the team's stale stacks in the background,
// unless a refresh of the team is running (it returns that one) or the
// team refreshed less than overviewRefreshGap ago (it returns nil). With
// nothing stale it starts nothing and returns nil. The channel closes when
// the refresh ends. A page never waits for it, except briefly for a stack
// never tried (gatherOverview).
//
// Whether to start a refresh and the refresh itself are noted under one
// hold of overviewMu, so a view that comes a moment after another started
// one always finds it.
func (s *Server) refreshTeam(teamID int64, stale []Install) <-chan struct{} {
	key := strconv.FormatInt(teamID, 10)
	s.overviewMu.Lock()
	if ch, running := s.overviewFlights[key]; running {
		s.overviewMu.Unlock()
		return ch
	}
	if last, ok := s.overviewLast[teamID]; ok && s.now().Sub(last) < overviewRefreshGap && s.now().Sub(last) >= 0 {
		s.overviewMu.Unlock()
		return nil
	}
	if s.overviewLast == nil {
		s.overviewLast = map[int64]time.Time{}
	}
	s.overviewLast[teamID] = s.now()
	if len(stale) == 0 {
		s.overviewMu.Unlock()
		// Nothing to read, but the stored reads may have changed since
		// the bell last looked (the sweep): it looks again.
		s.bell.forget(teamID)
		return nil
	}
	if s.overviewFlights == nil {
		s.overviewFlights = map[string]<-chan struct{}{}
	}
	done := make(chan struct{})
	s.overviewFlights[key] = done
	s.overviewMu.Unlock()
	go func() {
		defer func() {
			s.overviewMu.Lock()
			delete(s.overviewFlights, key)
			s.overviewMu.Unlock()
			close(done)
		}()
		s.readTeam(stale)
		s.bell.forget(teamID)
	}()
	return done
}

// readTeam reads the given stacks, at most overviewGlobal at once across
// all teams. A stack still waiting for its turn after overviewQueueWait
// keeps its cache as it is.
func (s *Server) readTeam(ins []Install) {
	ctx, cancel := context.WithTimeout(context.Background(), overviewQueueWait)
	defer cancel()
	var wg sync.WaitGroup
	for i := range ins {
		in := ins[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case s.overviewSem <- struct{}{}:
			case <-ctx.Done():
				return // no turn in time: the cache stays as it is
			}
			defer func() { <-s.overviewSem }()
			s.readOne(&in)
		}()
	}
	wg.Wait()
}

// readOne reads one stack on a context of its own and keeps the result.
func (s *Server) readOne(in *Install) {
	snap, problem := s.readStackSafely(in)
	now := s.now()
	if problem != nil {
		if err := s.store.PutOverviewProblem(in.ID, problem.msg, now); err != nil {
			s.log.ErrorContext(context.Background(), "the overview could not note a stack it could not read", "install_id", in.ID, "err", err)
		}
		return
	}
	body, _ := json.Marshal(snap)
	if err := s.store.PutOverviewRead(in.ID, string(body), now); err != nil {
		s.log.ErrorContext(context.Background(), "the overview could not keep what it read", "install_id", in.ID, "err", err)
	}
}

// readStackSafely reads one stack within overviewTimeout. A panic in the
// read is a failed read, not a crashed console.
func (s *Server) readStackSafely(in *Install) (snap *stackSnap, problem *overviewProblem) {
	ctx, cancel := context.WithTimeout(context.Background(), s.overviewTimeout)
	defer cancel()
	defer func() {
		if v := recover(); v != nil {
			// The panic's value is not logged: it may hold anything.
			s.log.ErrorContext(ctx, "reading a stack for the overview failed unexpectedly", "install_id", in.ID, "stack", string(debug.Stack()))
			snap, problem = nil, problemOdd
		}
	}()
	snap, err := s.readStack(ctx, in)
	if err != nil {
		if ctx.Err() != nil {
			return nil, problemNoAnswer
		}
		return nil, overviewProblemOf(err)
	}
	return snap, nil
}

// gatherOverview starts a refresh of the team's stale stacks and returns
// them as the cache holds them now, with their freshness line. It waits
// for the refresh only when a stack was never tried, and then at most
// overviewFirstWait: the page draws what it has, and its freshness poll
// brings the rest when it comes.
func (s *Server) gatherOverview(ctx context.Context, teamID int64, ins []Install) ([]stackRead, *freshLine) {
	stale, untried := s.staleStacks(ins)
	if ch := s.refreshTeam(teamID, stale); ch != nil && untried {
		t := time.NewTimer(overviewFirstWait)
		select {
		case <-ch:
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
	}
	return s.storedReads(ins)
}
