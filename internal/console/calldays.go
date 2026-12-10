package console

import (
	"context"
	"net/http"
	"sync"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The servers the console ordered keep keptCallDays of MCP tool call
// records and show their team plan's days (plan.go). A server set up
// before visibleDaysSince keeps only the plan's days; once it runs that
// release, syncCallDaysOnce sends it one policy request to keep
// keptCallDays and show the plan's. Raising the days kept deletes nothing.

// callDaysRequestedBy is who the policy requests are from, as the
// gateway's request list shows them.
const callDaysRequestedBy = "console:plan"

// callDaysState is what syncCallDaysOnce remembers between sweeps: the
// settings already sent to each install (by console install id), so a
// request waiting for the installer agent, or one that failed, is not
// sent again. It lives in memory: a restart may send one more.
type callDaysState struct {
	mu   sync.Mutex
	sent map[string]client.PolicySettings
}

// syncCallDaysOnce asks the gateway of each server the console ordered
// how many days of tool call records it keeps and shows, and sends a
// policy request to any that runs visibleDaysSince or later and does not
// match its team's plan. A server someone connected themselves is theirs
// to set, and is left alone.
func (s *Server) syncCallDaysOnce(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, s.sweepDeadline)
	defer cancel()
	orders, err := s.store.AllOrders()
	if err != nil {
		s.log.ErrorContext(ctx, "call days: the orders could not be read", "err", err)
		return
	}
	ordered := map[string]bool{}
	for _, ao := range orders {
		o := ao.Order
		if o.InstallRow != "" && o.State != orderDeleting && o.State != orderDeleted && o.DeletedAt.IsZero() {
			ordered[o.InstallRow] = true
		}
	}
	installs, err := s.store.AllInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "call days: the installs could not be read", "err", err)
		return
	}
	sem := make(chan struct{}, healthGatewayParallel)
	var wg sync.WaitGroup
	for _, ai := range installs {
		if !ordered[ai.ID] {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			s.syncCallDays(ctx, &ai.Install)
		}()
	}
	wg.Wait()
}

// syncCallDays sends install in the policy request its plan needs, if it
// needs one and was not sent the same one already.
func (s *Server) syncCallDays(ctx context.Context, in *Install) {
	plan, err := s.store.TeamPlan(in.TeamID)
	if err != nil {
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, s.healthTimeout)
	defer cancel()
	info, err := c.Install(ctx)
	if err != nil || info.VisibleDays == 0 {
		// Not reached now, or a gateway from before visibleDaysSince,
		// which does not say how many days it shows.
		return
	}
	// The days shown are always sent: a server that was never told them
	// shows all it keeps, so raising the days kept alone would show more.
	// Days kept above keptCallDays are left as they are.
	want := client.PolicySettings{VisibleDays: visibleDaysFor(plan)}
	if info.RetainDays < keptCallDays {
		want.RetainDays = keptCallDays
	}
	s.callDays.mu.Lock()
	if want.RetainDays == 0 && info.VisibleDays == want.VisibleDays {
		delete(s.callDays.sent, in.ID)
		s.callDays.mu.Unlock()
		return
	}
	if s.callDays.sent[in.ID] == want {
		s.callDays.mu.Unlock()
		return
	}
	s.callDays.mu.Unlock()

	_, err = c.QueuePolicySettings(ctx, want, callDaysRequestedBy)
	code := client.StatusCode(err)
	switch {
	case err == nil:
		s.log.InfoContext(ctx, "call days: policy request sent", "install_id", in.InstallID,
			"retain_days", want.RetainDays, "visible_days", want.VisibleDays)
	case code == 0 || code == http.StatusConflict:
		// Not reached, or another policy request is open: the next
		// sweep tries again.
		return
	default:
		// Refused: logged once, not sent again until the console
		// restarts.
		s.log.ErrorContext(ctx, "call days: the gateway refused the policy request", "install_id", in.InstallID, "status", code, "err", err)
	}
	s.callDays.mu.Lock()
	if s.callDays.sent == nil {
		s.callDays.sent = map[string]client.PolicySettings{}
	}
	s.callDays.sent[in.ID] = want
	s.callDays.mu.Unlock()
}
