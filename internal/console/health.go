package console

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// The site admin's Health page (/admin/health) and the sweep that raises one
// Sentry alert per problem that lasts.
const (
	// HealthEvery is how often the console runs SweepHealth.
	HealthEvery = 5 * time.Minute
	// stuckAfter is how long an order may stay creating, booting or
	// installing before it counts as stuck.
	stuckAfter = 30 * time.Minute
	// alertAfter is how long a problem must last before the sweep alerts.
	alertAfter = 15 * time.Minute
	// healthWindow is how far back "today" reaches: failed orders and
	// failed install requests.
	healthWindow = 24 * time.Hour
	// healthGatewayTimeout bounds each gateway's answer, so a dead gateway
	// cannot hold up the page or the sweep.
	healthGatewayTimeout = 5 * time.Second
	// healthReportDeadline bounds asking all the gateways for the page,
	// however many there are; those not asked or not done by then did not
	// answer in time.
	healthReportDeadline = 20 * time.Second
	// healthSweepDeadline is the same bound for the sweep: longer, so slow
	// but healthy gateways are asked, and under HealthEvery.
	healthSweepDeadline = 4 * time.Minute
	// healthGatewayParallel is how many gateways are asked at once.
	healthGatewayParallel = 8
	// healthRequestLimit is how many recent install requests are read from
	// each gateway.
	healthRequestLimit = 100
)

// healthReport is what the Health page shows.
type healthReport struct {
	StuckOrders    []orderRow
	FailedOrders   []orderRow
	FailedRequests []requestRow
	Unreachable    []gatewayRow
	Errors         []obs.Record
	// IssuesURL is HATCHYARD_SENTRY_ISSUES_URL: when set, each error links
	// to the Sentry issues with its trace ID.
	IssuesURL string
	// NamesOff is why workspace names are off though they were set up;
	// NamesDomain is the domain when they are on. Both empty: not set up.
	NamesOff    string
	NamesDomain string
}

// gatewayRow is an install whose gateway the console could not read.
type gatewayRow struct {
	id        string // the console install id, for the sweep
	installID string // the gateway's own install id, for the alert
	Name      string
	Email     string
	Problem   string
	// LastReached is when the console last read it, or empty when it has
	// not since the console started.
	LastReached string
}

// healthState is what the Health page and its sweep remember between runs.
// It lives in memory: a restart starts it afresh.
type healthState struct {
	mu sync.Mutex
	// lastOK is when each install's gateway (by console install id) last
	// answered.
	lastOK map[string]time.Time
	// since is when each current problem was first seen; alerted marks the
	// problems already sent to Sentry in this episode.
	since   map[string]time.Time
	alerted map[string]bool
}

func newHealthState() *healthState {
	return &healthState{lastOK: map[string]time.Time{}, since: map[string]time.Time{}, alerted: map[string]bool{}}
}

// CheckSentryIssuesURL reports whether u can be HATCHYARD_SENTRY_ISSUES_URL:
// empty, or an https address with no query, such as
// https://sentry.example.com/organizations/example/issues/. The error never
// quotes u: a mistyped value may hold a token.
func CheckSentryIssuesURL(u string) error {
	if u == "" {
		return nil
	}
	p, err := url.Parse(u)
	if err != nil || p.Scheme != "https" || p.Host == "" || p.User != nil || p.RawQuery != "" || p.Fragment != "" {
		return fmt.Errorf("HATCHYARD_SENTRY_ISSUES_URL must be the https address of your Sentry project's issues, such as https://sentry.example.com/organizations/example/issues/, with nothing after a ?")
	}
	return nil
}

// requireSiteAdmin serves h to a signed-in site admin. Anyone else, signed
// in or not, gets the plain "Page not found", so the page's existence is not
// shown.
func (s *Server) requireSiteAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		st := stateOf(r)
		if st.session == nil || st.account == nil || !st.account.Admin {
			s.message(w, http.StatusNotFound, "Page not found", "There is no page at this address. Go to the start page.")
			return
		}
		h(w, r)
	}
}

func (s *Server) healthPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	rep := s.healthReport(r.Context(), s.now(), s.healthDeadline)
	s.render(w, http.StatusOK, "health", page{Title: "Health", Account: st.account, CSRF: st.session.CSRF, Health: &rep})
}

// healthReport gathers the page: orders from the database, failed install
// requests and reachability from every gateway the console knows (asked at
// once, each for at most healthTimeout, all within deadline), and the recent
// errors.
func (s *Server) healthReport(ctx context.Context, now time.Time, deadline time.Duration) healthReport {
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	rep := healthReport{IssuesURL: s.sentryIssuesURL, NamesOff: s.namesOffText(), NamesDomain: s.workspaceDomain()}
	orders, err := s.store.AllOrders()
	if err != nil {
		s.log.ErrorContext(ctx, "health: the orders could not be read", "err", err)
	}
	for _, ao := range orders {
		o := ao.Order
		row := orderRowOf(o)
		row.Email = ao.Email
		row.Reason = obs.HidePII(row.Reason)
		switch {
		case o.waiting() && now.Sub(o.CreatedAt) > stuckAfter:
			row.Created = day(o.CreatedAt)
			rep.StuckOrders = append(rep.StuckOrders, row)
		case o.State == orderFailed && !o.FailedAt.IsZero() && now.Sub(o.FailedAt) <= healthWindow:
			row.Created = day(o.FailedAt)
			rep.FailedOrders = append(rep.FailedOrders, row)
		}
	}

	installs, err := s.store.AllInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "health: the installs could not be read", "err", err)
	}
	answers := make([]gatewayAnswer, len(installs))
	sem := make(chan struct{}, healthGatewayParallel)
	var wg sync.WaitGroup
	for i, ai := range installs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				answers[i].problem = problemNotInTime
				return
			}
			defer func() { <-sem }()
			answers[i] = s.healthGateway(ctx, &ai.Install, now)
		}()
	}
	wg.Wait()

	s.health.mu.Lock()
	for i, ai := range installs {
		a := answers[i]
		if a.problem == "" {
			s.health.lastOK[ai.ID] = now
			for _, q := range a.reqs {
				q.Stack = ai.Name
				rep.FailedRequests = append(rep.FailedRequests, q)
			}
			continue
		}
		g := gatewayRow{id: ai.ID, installID: ai.InstallID, Name: ai.Name, Email: ai.Email, Problem: a.problem}
		if t, ok := s.health.lastOK[ai.ID]; ok {
			g.LastReached = day(t)
		}
		rep.Unreachable = append(rep.Unreachable, g)
	}
	// Forget installs that were removed.
	known := map[string]bool{}
	for _, ai := range installs {
		known[ai.ID] = true
	}
	for id := range s.health.lastOK {
		if !known[id] {
			delete(s.health.lastOK, id)
		}
	}
	s.health.mu.Unlock()

	for _, rec := range obs.Recent() {
		rec.Message = obs.HidePII(rec.Message)
		rec.Attrs = nil // attrs may hold error text; the page shows the message and trace ID only
		rep.Errors = append(rep.Errors, rec)
	}
	return rep
}

// gatewayAnswer is what one gateway told the Health page.
type gatewayAnswer struct {
	reqs    []requestRow
	problem string // empty when the gateway answered
}

// problemNotInTime is a gateway the report's deadline ran out on.
const problemNotInTime = "Did not answer in time."

// healthGateway reads one gateway's recent install requests and returns its
// failures of the last day, or a plain reason it could not be read.
func (s *Server) healthGateway(report context.Context, in *Install, now time.Time) (out gatewayAnswer) {
	c, ok := s.installClient(in)
	if !ok {
		out.problem = "The stored operator key could not be opened."
		return out
	}
	ctx, cancel := context.WithTimeout(report, s.healthTimeout)
	defer cancel()
	reqs, err := c.ListInstalls(ctx, healthRequestLimit)
	if err != nil {
		switch client.StatusCode(err) {
		case 0:
			switch {
			case report.Err() != nil:
				out.problem = problemNotInTime
			case ctx.Err() != nil:
				out.problem = fmt.Sprintf("Did not answer within %d seconds.", int(s.healthTimeout.Seconds()+0.5))
			default:
				out.problem = "Could not be reached."
			}
		case http.StatusUnauthorized, http.StatusForbidden:
			out.problem = "Refused the stored operator key."
		default:
			out.problem = "Answered, but not like a Hatchyard gateway."
		}
		return out
	}
	for _, q := range reqs {
		if q.State != "failed" || now.Sub(q.UpdatedAt) > healthWindow {
			continue
		}
		row := requestRowOf(q)
		row.Message = obs.HidePII(row.Message)
		row.Updated = day(q.UpdatedAt)
		row.TraceID = q.TraceID
		out.reqs = append(out.reqs, row)
	}
	return out
}

// SweepHealth runs the health sweep at start and every HealthEvery until ctx
// ends.
func (s *Server) SweepHealth(ctx context.Context) {
	t := time.NewTicker(HealthEvery)
	defer t.Stop()
	for {
		s.sweepHealthOnce(ctx, s.now())
		s.countInstallsOnce(s.now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// healthProblem is one condition the sweep watches. key (an order or
// install ID) makes each its own Sentry issue.
type healthProblem struct {
	msg   string
	key   string
	attrs []slog.Attr
}

// sweepHealthOnce notes which problems are present at now. A problem seen
// continuously for alertAfter raises one alert; it can alert again only
// after it has cleared and come back. A gateway the sweep's deadline ran out
// on is unknown: it neither starts nor clears its episode.
func (s *Server) sweepHealthOnce(ctx context.Context, now time.Time) {
	rep := s.healthReport(ctx, now, s.sweepDeadline)
	current := map[string]healthProblem{}
	unknown := map[string]bool{}
	for _, o := range rep.StuckOrders {
		current["stuck-order:"+o.ID] = healthProblem{
			"health: an ordered server is stuck while being set up",
			o.ID,
			[]slog.Attr{slog.String("order_id", o.ID), slog.String("state", o.State)},
		}
	}
	for _, g := range rep.Unreachable {
		if g.Problem == problemNotInTime {
			unknown["unreachable:"+g.id] = true
			continue
		}
		current["unreachable:"+g.id] = healthProblem{
			"health: the console has not reached a gateway for 15 minutes",
			g.installID,
			[]slog.Attr{slog.String("install_id", g.installID)},
		}
	}

	var due []healthProblem
	s.health.mu.Lock()
	for key, p := range current {
		first, seen := s.health.since[key]
		if !seen {
			s.health.since[key] = now
			first = now
		}
		if now.Sub(first) >= alertAfter && !s.health.alerted[key] {
			s.health.alerted[key] = true
			due = append(due, p)
		}
	}
	for key := range s.health.since {
		if _, still := current[key]; !still && !unknown[key] {
			delete(s.health.since, key)
			delete(s.health.alerted, key)
		}
	}
	s.health.mu.Unlock()
	for _, p := range due {
		s.capture(ctx, p.msg, p.key, p.attrs...)
	}
}

// healthStatus is a section's status: a count and the word for it, drawn
// as an icon and a label such as "None" or "2 stuck".
type healthStatus struct {
	N    int
	Word string
}

func healthStat(n int, word string) healthStatus { return healthStatus{n, word} }

// healthCount is a section's status label: "None" or the count and word.
func healthCount(n int, word string) string {
	if n == 0 {
		return "None"
	}
	return fmt.Sprintf("%d %s", n, word)
}

// issueLink is the Sentry issues search for a trace ID, or empty.
func issueLink(base, traceID string) string {
	if base == "" || traceID == "" {
		return ""
	}
	return base + "?query=" + url.QueryEscape("trace_id:"+traceID)
}
