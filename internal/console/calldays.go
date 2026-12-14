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
// request already sent to each install (by console install id), so one
// waiting for the installer agent, or one the gateway refused, is not
// sent again. It lives in memory: a restart may send one more.
type callDaysState struct {
	mu   sync.Mutex
	sent map[string]callDaysSent
}

// callDaysSent is one request sent: its settings and the gateway's id
// for it, "" when the gateway refused it.
type callDaysSent struct {
	want  client.PolicySettings
	reqID string
}

// callDaysRequestLimit is how many of a gateway's recent requests are
// read to find the state of the one sent.
const callDaysRequestLimit = 20

// syncCallDaysOnce asks the gateway of each server the console ordered
// how many days of tool call records it keeps and shows, and sends a
// policy request to any that runs visibleDaysSince or later and does not
// match its team's plan. A server someone connected themselves is theirs
// to set, and is left alone.
func (s *Server) syncCallDaysOnce(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, s.sweepDeadline)
	defer cancel()
	ordered, installs, ok := s.orderedInstalls(ctx, "tool call records")
	if !ok {
		return
	}
	// Forget what was sent to servers that are no longer ordered.
	s.callDays.mu.Lock()
	for id := range s.callDays.sent {
		if _, still := ordered[id]; !still {
			delete(s.callDays.sent, id)
		}
	}
	s.callDays.mu.Unlock()
	s.eachOrderedInstall(ctx, ordered, installs, func(in *Install, _ Order) { s.syncCallDays(ctx, in) })
}

// orderedInstalls reads the orders and the installs for a sweep that
// changes the servers the console ordered: ordered maps the console
// install id of each server with an order that is not being deleted to
// that order. what names the sweep in its log lines. False when either
// could not be read; that is logged.
func (s *Server) orderedInstalls(ctx context.Context, what string) (ordered map[string]Order, installs []adminInstall, ok bool) {
	orders, err := s.store.AllOrders()
	if err != nil {
		s.log.ErrorContext(ctx, what+": the orders could not be read", "err", err)
		return nil, nil, false
	}
	ordered = map[string]Order{}
	for _, ao := range orders {
		o := ao.Order
		// A server stopping, stopped or starting again is left alone: it
		// does not answer, and gets its settings when it is back.
		if o.InstallRow != "" && o.State != orderDeleting && o.State != orderDeleted && o.DeletedAt.IsZero() &&
			o.State != orderStopping && o.State != orderStopped && !o.Restarting {
			ordered[o.InstallRow] = o
		}
	}
	installs, err = s.store.AllInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, what+": the installs could not be read", "err", err)
		return nil, nil, false
	}
	return ordered, installs, true
}

// eachOrderedInstall runs fn for each of installs the console ordered,
// at most healthGatewayParallel at once, and returns when all are done or
// ctx ends. A server someone connected themselves is skipped.
func (s *Server) eachOrderedInstall(ctx context.Context, ordered map[string]Order, installs []adminInstall, fn func(*Install, Order)) {
	sem := make(chan struct{}, healthGatewayParallel)
	var wg sync.WaitGroup
	for _, ai := range installs {
		o, ok := ordered[ai.ID]
		if !ok {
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
			fn(&ai.Install, o)
		}()
	}
	wg.Wait()
}

// syncCallDays sends install in the policy request its plan needs, if it
// needs one and the same one is not already waiting or refused. One the
// installer agent failed is sent again.
func (s *Server) syncCallDays(ctx context.Context, in *Install) {
	plan, err := s.store.TeamPlan(in.TeamID)
	if err != nil {
		s.log.WarnContext(ctx, "tool call records: the team's plan could not be read, so the days its server keeps and shows were not checked",
			"install_id", in.InstallID, "err", err)
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		return
	}
	readCtx, cancelRead := context.WithTimeout(ctx, s.healthTimeout)
	defer cancelRead()
	info, err := c.Install(readCtx)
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
	prev, was := s.callDays.sent[in.ID]
	if want.RetainDays == 0 && info.VisibleDays == want.VisibleDays {
		delete(s.callDays.sent, in.ID)
		s.callDays.mu.Unlock()
		return
	}
	s.callDays.mu.Unlock()
	if was && prev.want == want && !s.callDaysRequestFailed(readCtx, c, prev.reqID) {
		return
	}

	// A push of the team's settings: the console's own work.
	sendCtx, cancelSend := context.WithTimeout(s.asConsoleAt(ctx, *in, info.Version), s.healthTimeout)
	defer cancelSend()
	q, err := c.QueuePolicySettings(sendCtx, want, callDaysRequestedBy)
	code := client.StatusCode(err)
	switch {
	case err == nil:
		s.log.InfoContext(ctx, "tool call records: asked the server to keep and show the plan's days", "install_id", in.InstallID,
			"retain_days", want.RetainDays, "visible_days", want.VisibleDays)
	case code == 0 || code == http.StatusConflict:
		// Not reached, or another policy request is open: the next
		// sweep tries again.
		return
	default:
		// Refused: logged once, not sent again until the console
		// restarts or the plan changes.
		s.log.ErrorContext(ctx, "tool call records: the gateway refused the request to change the days kept and shown", "install_id", in.InstallID, "status", code, "err", err)
	}
	s.callDays.mu.Lock()
	if s.callDays.sent == nil {
		s.callDays.sent = map[string]callDaysSent{}
	}
	s.callDays.sent[in.ID] = callDaysSent{want: want, reqID: q.ID}
	s.callDays.mu.Unlock()
}

// callDaysRequestFailed reports whether the request with id is one the
// installer agent failed, or is no longer among the gateway's recent
// requests while the server still does not match: then it is sent again.
// A refused request (no id), or a list that cannot be read, is not.
func (s *Server) callDaysRequestFailed(ctx context.Context, c *client.Client, id string) bool {
	if id == "" {
		return false
	}
	reqs, err := c.ListInstalls(ctx, callDaysRequestLimit)
	if err != nil {
		return false
	}
	for _, q := range reqs {
		if q.ID == id {
			return q.State == "failed"
		}
	}
	return true
}
