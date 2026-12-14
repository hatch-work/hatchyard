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
// themselves: they ask for a refresh of their team and then draw what the
// cache holds.
//
//   - One refresh per team at a time (singleflight): page views that come
//     while it runs wait for the same refresh.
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
)

// stackRead is one stack as the overview has it this time.
type stackRead struct {
	In      Install
	Snap    *stackSnap
	ReadAt  time.Time // when Snap was read; zero when never
	Problem string    // why the newest try failed, "" when it did not
}

// refreshTeam brings the team's stale stacks up to date, or waits for the
// refresh already running, unless the team refreshed less than
// overviewRefreshGap ago. It returns when the refresh ends or the viewer
// leaves; the refresh goes on either way.
func (s *Server) refreshTeam(viewer context.Context, teamID int64, ins []Install) {
	s.overviewMu.Lock()
	if last, ok := s.overviewLast[teamID]; ok && s.now().Sub(last) < overviewRefreshGap && s.now().Sub(last) >= 0 {
		s.overviewMu.Unlock()
		// A refresh may still be running: wait for it.
		s.waitFlight(viewer, teamID, nil)
		return
	}
	if s.overviewLast == nil {
		s.overviewLast = map[int64]time.Time{}
	}
	s.overviewLast[teamID] = s.now()
	s.overviewMu.Unlock()
	s.waitFlight(viewer, teamID, ins)
}

// waitFlight joins the team's running refresh, starting one with ins when
// ins is not nil and none runs, and waits for it or for the viewer to leave.
func (s *Server) waitFlight(viewer context.Context, teamID int64, ins []Install) {
	key := strconv.FormatInt(teamID, 10)
	var ch <-chan struct{}
	if ins == nil {
		s.overviewMu.Lock()
		ch = s.overviewFlights[key]
		s.overviewMu.Unlock()
		if ch == nil {
			return
		}
	} else {
		res := s.overviewFlight.DoChan(key, func() (any, error) {
			done := make(chan struct{})
			s.overviewMu.Lock()
			if s.overviewFlights == nil {
				s.overviewFlights = map[string]<-chan struct{}{}
			}
			s.overviewFlights[key] = done
			s.overviewMu.Unlock()
			defer func() {
				s.overviewMu.Lock()
				delete(s.overviewFlights, key)
				s.overviewMu.Unlock()
				close(done)
			}()
			s.readTeam(ins)
			s.bell.forget(teamID)
			return nil, nil
		})
		select {
		case <-res:
		case <-viewer.Done():
		}
		return
	}
	select {
	case <-ch:
	case <-viewer.Done():
	}
}

// readTeam reads every stale stack of the team.
func (s *Server) readTeam(ins []Install) {
	ctx, cancel := context.WithTimeout(context.Background(), overviewQueueWait)
	defer cancel()
	var wg sync.WaitGroup
	for i := range ins {
		in := ins[i]
		if c, err := s.store.OverviewCache(in.ID); err == nil {
			if age := s.now().Sub(c.TriedAt); age < overviewFresh && age >= 0 {
				continue
			}
		}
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
	begun := s.now()
	snap, problem := s.readStackSafely(in)
	now := s.now()
	if problem != nil {
		if err := s.store.PutOverviewProblem(in.ID, problem.msg, now); err != nil {
			s.log.ErrorContext(context.Background(), "the overview could not note a stack it could not read", "install_id", in.ID, "err", err)
		}
		return
	}
	// Its apps were read after begun: apps a page or the sweep wrote
	// later than that stay (PutOverviewRead).
	snap.AppsAt = begun.UnixNano()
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

// gatherOverview refreshes the team's stacks as above and returns them as
// the cache now holds them.
func (s *Server) gatherOverview(ctx context.Context, teamID int64, ins []Install) []stackRead {
	s.refreshTeam(ctx, teamID, ins)
	out := make([]stackRead, len(ins))
	for i := range ins {
		out[i] = stackRead{In: ins[i]}
		if c, err := s.store.OverviewCache(ins[i].ID); err == nil {
			out[i].Snap, out[i].ReadAt, out[i].Problem = decodeSnap(c.Body), c.ReadAt, c.Problem
		}
	}
	return out
}
