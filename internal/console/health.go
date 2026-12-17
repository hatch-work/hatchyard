package console

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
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
	// Servers is each install's own problems, as its gateway's health
	// check reports them, in the order of the installs.
	Servers []serverProblems
	// NoBackups are hosted workspaces whose backups are still not set up
	// backupsDue after their server was ready; backupsUnknown the console
	// install ids whose backups could not be asked.
	NoBackups      []noBackupRow
	backupsUnknown []string
	// BackupsUnknown is how many hosted workspaces due a check could not be
	// asked about their backups.
	BackupsUnknown int
	Errors         []obs.Record
	// Console are the problems the console raised itself (problems.go),
	// oldest first; ConsoleUnread is true when they could not be read.
	Console       []consoleProblemRow
	ConsoleUnread bool
	// IssuesURL is HATCHYARD_SENTRY_ISSUES_URL: when set, each error links
	// to the Sentry issues with its trace ID.
	IssuesURL string
	// NamesOff is why workspace names are off though they were set up;
	// NamesDomain is the domain when they are on. Both empty: not set up.
	NamesOff    string
	NamesDomain string
	// Warn is true when each server's log list includes warnings.
	Warn bool
	// Find is the reference search, when a valid reference was asked;
	// FindError the plain words when the one asked was not valid.
	Find      *refSearch
	FindError string
	// View is the page's layout (arrange), set by healthPage.
	View healthView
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
	// LastCheckin says when its server last checked in (checkin.go), or
	// is empty when it never has.
	LastCheckin string
}

// backupsDue is how long after its server is ready a hosted workspace may
// go without backups set up: customers are told "Backups start within a
// day of setup".
const backupsDue = 24 * time.Hour

// noBackupRow is a hosted workspace with no backups set up.
type noBackupRow struct {
	id        string // the console install id, for the sweep
	installID string // the gateway's own install id, for the alert
	Name      string
	Email     string
	Ready     string // when its server was ready
}

// serverProblems is one install's problems from its gateway's health check
// (GET /api/health/problems).
type serverProblems struct {
	id        string // the console install id, for the sweep and links
	installID string // the gateway's own install id, for the alert
	teamID    int64  // the install's team: only its members may follow app links
	Name      string
	Email     string
	// Open are the problems now, oldest first; Cleared those that went away
	// in the last day, newest first.
	Open    []problemRow
	Cleared []problemRow
	// Reported is true when the gateway answered with its problems. When
	// false, Note says why there is no list.
	Reported bool
	Note     string
	// Logs are the gateway's recent errors (and warnings with ?warn=1),
	// newest first, when LogsRead; LogsNote says why not otherwise.
	Logs     []logRow
	LogsRead bool
	LogsNote string
	// Quiet: nothing open, cleared or logged; the page folds it into
	// Checks (arrange).
	Quiet bool
}

// problemRow is one problem as the Health page draws it.
type problemRow struct {
	id, kind, app, recipe string // for the sweep's alert
	Label                 string // the kind in plain words
	What                  string // the app's recipe or id, or "Whole server"
	Link                  string // the app's page, or empty; healthPage keeps it only for the viewer's own team
	Since                 string // "2 hours ago"
	Cleared               string // "1 hour ago", for a cleared problem
	Detail                string
}

const (
	// problemsNotYet is a gateway older than GET /api/health/problems.
	problemsNotYet = "This server doesn't report problems yet."
	// problemsUnreachable is a gateway the console could not reach.
	problemsUnreachable = "Could not read the problems: the console cannot reach this server's gateway (see above)."
)

// problemLabels are the plain words for each problem kind.
var problemLabels = map[string]string{
	model.ProblemAppFailed:       "App not running",
	model.ProblemAppNotReady:     "App not answering",
	model.ProblemWakeTimeout:     "App slow to start",
	model.ProblemBackupFailed:    "Backup failing",
	model.ProblemNodeMemory:      "Server memory low",
	model.ProblemNodeDisk:        "Server disk low",
	model.ProblemDataDiskMissing: "Data disk missing",
	model.ProblemDataDiskFull:    "Data disk nearly full",
	model.ProblemEgressRules:     "Apps stopped: network rules missing",
	model.ProblemNodeNotReady:    "Part of the server not ready",
	model.ProblemDataNotReady:    "Database server not ready",
	model.ProblemDataConnections: "Database connections running out",
	model.ProblemBuildPlatform:   "Build system problem",
	model.ProblemArchiveSize:     "Tool call record archive is over 1 GiB",
	model.ProblemArchiveFailed:   "Old tool call records could not be archived and stay in the database",
	model.ProblemImageCleanup:    "Old app images not cleaned up",
	problemCookieFilter:          "Cookie filter could not be turned on",
	problemUpgrade:               "Hatchyard upgrade could not finish",
	// Raised by the console itself (problems.go).
	problemPaidOrderRetrying: "Paid server not created yet, retrying",
	problemPaidOrderSlow:     "Paid server slow to set up",
	problemPaidUnplaced:      "Payment with no server ordered",
	problemExtraServer:       "Second server for one order",
	problemDiskKept:          "Data disk kept without a server",
	problemDiskNoAccess:      "New servers get no data disk: the DigitalOcean token cannot use block storage",
	problemStripeVersion:     "Stripe sends a different API version",
	problemPlanUnknown:       "Subscription to a plan this console does not know",
	problemPriceMismatch:     "Stripe price does not match the plan",
	problemCheckoutMismatch:  "Payment does not match its checkout",
	problemPaidTwice:         "Team paid twice; refund one in Stripe",
	problemPlanUnpaid:        "Plan unpaid; workspace still running",
	problemPlanEnded:         "Plan ended; workspace still running",
	problemHoldIncomplete:    "Held workspace not fully stopped",
	problemDeleteBlocked:     "Data deletion held back",
	problemMailOff:           "Email waiting: mail is not set up",
	problemMailStuck:         "Some emails could not be sent",
	// Domain buying (domains_buy_store.go).
	problemDomainAmount:             "Domain payment had the wrong amount, refunded",
	problemDomainNotOurs:            "Domain was already registered, refunded",
	problemDomainGaveUp:             "Domain could not be registered after retries, refunded",
	problemDomainRefundStuck:        "Domain refund not made yet, retrying",
	problemDomainRefundedByHand:     "A registered domain's payment was refunded in Stripe",
	problemDomainOvercharged:        "Registrar charged more than the customer paid",
	problemDomainPointStuck:         "Bought domain not pointed at its app yet",
	problemDomainRenewalDue:         "Bought domain's renewal keeps failing",
	problemDomainRenewChargeUnknown: "Domain renewal charge not confirmed, check Stripe",
	problemDomainPaidWhileOff:       "Domain paid for while domain buying is off, refunded",
	problemDomainSweep:              "Domain sweep could not finish",
	problemDomainOffRegistering:     "Domain order needs a check by hand: domain buying was turned off mid-registration",
	// Template removes (templates_run.go).
	problemTemplateAppNotOurs: "Template remove left an ArgoCD application in place: it is not the install's",
	// Platform upgrades (upgrade_blocks.go).
	problemBlockUpgrade: "Building block upgrade did not finish",
	// The network watch (netwatch.go).
	problemServerDown:    "Server not answering",
	problemServerPorts:   "Internal ports open to the internet",
	problemServerCert:    "Certificate close to expiring or not valid",
	problemServerAddress: "Address does not point at the server",
	// The private network (netproblems.go).
	problemNetConnectorOffline:  "Office connector not connected",
	problemNetTunnelDown:        "Private network on, but the server's tunnel does not answer",
	problemNetVPNNeverConnected: "VPN setup never connected",
	problemCanary:               "Hourly test customer stopped",
	// Stopping and starting servers (stopstart.go).
	problemStopUnconfirmed: "Park not confirmed: a server asked to stop sent no report",
	problemStopFailed:      "Server stop did not finish",
	problemStartFailed:     "Server start did not finish",
	// Stopped servers' disks kept as snapshots (disksnapshot.go).
	problemDiskArchive:      "Stopped server's data disk not archived yet",
	problemSnapshotNoAccess: "Stopped servers keep whole data disks: the DigitalOcean token cannot make snapshots",
}

// problemLabel is a problem kind in plain words; a kind newer than this
// console is named as it is.
func problemLabel(kind string) string {
	if l, ok := problemLabels[kind]; ok {
		return l
	}
	return "Other problem (" + shorten(kind) + ")"
}

// problemRowOf is a gateway's problem as the page draws it for install id.
func problemRowOf(p model.Problem, id string, now time.Time) problemRow {
	row := problemRow{id: p.ID, kind: p.Kind, app: p.App, recipe: p.Recipe, Label: problemLabel(p.Kind),
		Since: agoText(now, p.Since), Detail: shorten(obs.HidePII(p.Detail))}
	switch {
	case p.Recipe != "":
		row.What = shorten(p.Recipe)
	case p.App != "":
		row.What = shorten(p.App)
	default:
		row.What = "Whole server"
	}
	if p.App != "" && linkableRequestID(p.App) != "" {
		row.Link = "/installs/" + id + "/apps/" + p.App
	}
	if p.ClearedAt != nil {
		row.Cleared = agoText(now, *p.ClearedAt)
	}
	return row
}

// agoText is how long before now t was, such as "20 minutes ago".
func agoText(now, t time.Time) string {
	d := now.Sub(t)
	plural := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit + " ago"
		}
		return fmt.Sprintf("%d %ss ago", n, unit)
	}
	switch {
	case d < time.Minute:
		return "under a minute ago"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute")
	case d < 48*time.Hour:
		return plural(int(d/time.Hour), "hour")
	default:
		return plural(int(d/(24*time.Hour)), "day")
	}
}

// serverProblemKey is the sweep's key for problem pid of console install id.
func serverProblemKey(id, pid string) string { return "problem:" + id + ":" + pid }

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
	lq, findErr := healthLogQueryOf(r)
	rep := s.healthReportLogs(r.Context(), s.now(), s.healthDeadline, lq)
	rep.FindError = findErr
	// An app's page is limited to its team: a site admin of another team
	// would get "Page not found", so their rows name the app as text.
	for i := range rep.Servers {
		sp := &rep.Servers[i]
		if st.member != nil && st.member.TeamID == sp.teamID {
			continue
		}
		for j := range sp.Open {
			sp.Open[j].Link = ""
		}
		for j := range sp.Cleared {
			sp.Cleared[j].Link = ""
		}
		for j := range sp.Logs {
			sp.Logs[j].Link = ""
		}
	}
	if rep.Find != nil {
		for j := range rep.Find.Lines {
			if st.member == nil || st.member.TeamID != rep.Find.Lines[j].teamID {
				rep.Find.Lines[j].Link = ""
			}
		}
	}
	rep.View = rep.arrange()
	status := http.StatusOK
	if findErr != "" {
		status = http.StatusBadRequest
	}
	s.render(w, status, "health", page{Title: "Health", Account: st.account, CSRF: st.session.CSRF, Health: &rep})
}

// healthReport gathers the page: orders from the database, failed install
// requests and reachability from every gateway the console knows (asked at
// once, each for at most healthTimeout, all within deadline), and the recent
// errors.
func (s *Server) healthReport(ctx context.Context, now time.Time, deadline time.Duration) healthReport {
	return s.healthReportLogs(ctx, now, deadline, healthLogQuery{})
}

// healthReportLogs is healthReport that also reads each gateway's recent
// log as lq asks; the zero healthLogQuery reads none.
func (s *Server) healthReportLogs(ctx context.Context, now time.Time, deadline time.Duration, lq healthLogQuery) healthReport {
	ctx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	rep := healthReport{IssuesURL: s.sentryIssuesURL, NamesOff: s.namesOffText(), NamesDomain: s.workspaceDomain(), Warn: lq.warn}
	var read bool
	rep.Console, read = s.consoleProblemRows(now)
	rep.ConsoleUnread = !read
	// ordered are the console install ids of hosted workspaces: those
	// with an order that is not deleted.
	ordered := map[string]bool{}
	orders, err := s.store.AllOrders()
	if err != nil {
		s.log.ErrorContext(ctx, "health: the orders could not be read", "err", err)
	}
	for _, ao := range orders {
		o := ao.Order
		row := orderRowOf(o)
		row.Email = ao.Email
		row.Reason = obs.HidePII(row.Reason)
		if o.InstallRow != "" && o.State != orderDeleting && o.State != orderDeleted && o.DeletedAt.IsZero() {
			ordered[o.InstallRow] = true
		}
		switch {
		// A paid order is reported by its own console problems
		// (SweepBilling), not as stuck.
		case o.waiting() && o.PaidRef == "" && now.Sub(o.CreatedAt) > stuckAfter:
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
	// A server stopped on purpose is not unreachable; its order shows on
	// All servers.
	installs = s.withoutParked(ctx, installs)
	answers := make([]gatewayAnswer, len(installs))
	due := make([]bool, len(installs))
	for i, ai := range installs {
		due[i] = ordered[ai.ID] && now.Sub(ai.CreatedAt) >= backupsDue
	}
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
			answers[i] = s.healthGateway(ctx, &ai.Install, now, due[i], lq)
		}()
	}
	wg.Wait()

	s.health.mu.Lock()
	for i, ai := range installs {
		a := answers[i]
		sp := serverProblems{id: ai.ID, installID: ai.InstallID, teamID: ai.TeamID, Name: ai.Name, Email: ai.Email, Reported: a.reported, Note: a.problemsNote,
			LogsRead: a.logsRead, LogsNote: a.logsNote}
		if a.problem != "" {
			sp.Note = problemsUnreachable
			sp.LogsNote = logsUnreachable
		}
		sp.Logs = serverLogRows(a.logs, &ai.Install, lq.warn, now)
		for _, p := range a.problems {
			row := problemRowOf(p, ai.ID, now)
			if p.ClearedAt == nil {
				sp.Open = append(sp.Open, row)
			} else {
				sp.Cleared = append(sp.Cleared, row)
			}
		}
		// The console's own problem. While the gateway's list cannot be
		// read the page shows only the Note, and the sweep leaves it as it
		// was; the console cannot reach that gateway to retry either.
		if row, ok := s.cookieProblemRow(ai.ID, now); ok {
			sp.Open = append(sp.Open, row)
		}
		if row, ok := s.upgradeProblemRow(ai.ID, now); ok {
			sp.Open = append(sp.Open, row)
		}
		rep.Servers = append(rep.Servers, sp)
		switch {
		case a.noBackups:
			rep.NoBackups = append(rep.NoBackups, noBackupRow{id: ai.ID, installID: ai.InstallID, Name: ai.Name, Email: ai.Email, Ready: day(ai.CreatedAt)})
		case due[i] && !a.backupsChecked:
			rep.backupsUnknown = append(rep.backupsUnknown, ai.ID)
			rep.BackupsUnknown++
		}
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
		g.LastCheckin = s.checkinNote(ai.ID)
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

	if lq.ref != "" {
		rep.Find = findRef(lq.ref, installs, answers, now)
	}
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
	// problems is its health check's list when reported is true;
	// problemsNote says why not otherwise.
	problems     []model.Problem
	reported     bool
	problemsNote string
	// backupsChecked is true when its backups were asked and answered;
	// noBackups when they were not set up.
	backupsChecked bool
	noBackups      bool
	// logs are its recent log lines when logsRead is true; logsNote says
	// why not otherwise. Empty when the report asked for no log.
	logs     []model.LogEntry
	logsRead bool
	logsNote string
}

// problemNotInTime is a gateway the report's deadline ran out on.
const problemNotInTime = "Did not answer in time."

// healthGateway reads one gateway's recent install requests and returns its
// failures of the last day, or a plain reason it could not be read, and its
// health check's problems. With checkBackups it also asks whether its
// backups are set up.
func (s *Server) healthGateway(report context.Context, in *Install, now time.Time, checkBackups bool, lq healthLogQuery) (out gatewayAnswer) {
	c, ok := s.installClient(in)
	if !ok {
		out.problem = "The stored operator key could not be opened."
		return out
	}
	// The gateway's calls share one bound of twice healthTimeout; the first,
	// which tells whether it answers at all, has healthTimeout of it.
	all, cancelAll := context.WithTimeout(report, 2*s.healthTimeout)
	defer cancelAll()
	ctx, cancel := context.WithTimeout(all, s.healthTimeout)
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

	ps, err := c.Problems(all)
	switch code := client.StatusCode(err); {
	case err == nil:
		out.problems, out.reported = ps, true
	case code == http.StatusForbidden || code == http.StatusNotFound:
		out.problemsNote = problemsNotYet
	default:
		out.problemsNote = "Could not read the problems: " + shorten(obs.HidePII(err.Error()))
	}

	if checkBackups {
		if st, err := c.BackupStatus(all); err == nil {
			out.backupsChecked, out.noBackups = true, !st.Configured
		}
	}
	if lq.level != "" {
		out.logs, out.logsRead, out.logsNote = readGatewayLog(all, c, lq)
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
		s.syncCallDaysOnce(ctx)
		s.syncCookieZoneOnce(ctx)
		s.syncUpgradesOnce(ctx)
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
	// now alerts at once: the gateway reports a problem only once it
	// has lasted.
	now bool
}

// sweepHealthOnce notes which problems are present at now. A problem seen
// continuously for alertAfter raises one alert; it can alert again only
// after it has cleared and come back. A gateway the sweep's deadline ran out
// on is unknown: it neither starts nor clears its episode.
func (s *Server) sweepHealthOnce(ctx context.Context, now time.Time) {
	rep := s.healthReport(ctx, now, s.sweepDeadline)
	if s.afterHealthReport != nil {
		s.afterHealthReport()
	}
	current := map[string]healthProblem{}
	unknown := map[string]bool{}
	// A server the network watch has found down (server_down) was alerted
	// at once; its gateway being unreachable is the same outage, so it is
	// not alerted again as unreachable while that problem is open.
	downOpen := map[string]bool{}
	for _, p := range rep.Console {
		if p.kind == problemServerDown {
			downOpen[p.key] = true
		}
	}
	for _, o := range rep.StuckOrders {
		current["stuck-order:"+o.ID] = healthProblem{
			"health: an ordered server is stuck while being set up",
			o.ID,
			[]slog.Attr{slog.String("order_id", o.ID), slog.String("state", o.State)},
			false,
		}
	}
	for _, g := range rep.Unreachable {
		if g.Problem == problemNotInTime {
			unknown["unreachable:"+g.id] = true
			continue
		}
		if downOpen[netProblemKey(problemServerDown, g.id)] {
			continue
		}
		current["unreachable:"+g.id] = healthProblem{
			"health: the console has not reached a gateway for 15 minutes",
			g.installID,
			[]slog.Attr{slog.String("install_id", g.installID)},
			false,
		}
	}
	for _, b := range rep.NoBackups {
		current["no-backups:"+b.id] = healthProblem{
			"health: a hosted workspace has no backups a day after its server was ready",
			b.installID,
			[]slog.Attr{slog.String("install_id", b.installID)},
			true,
		}
	}
	for _, id := range rep.backupsUnknown {
		unknown["no-backups:"+id] = true
	}
	// Each open problem the console raised alerts at once. When they could
	// not be read, they are left as they were.
	for _, p := range rep.Console {
		current[consoleProblemKey(p.key)] = consoleHealthProblem(p)
	}
	// Each open problem a gateway reports is alerted once, keyed by its id.
	// A gateway whose list was not read leaves its problems as they were.
	unknownServer := map[string]bool{}
	for _, sp := range rep.Servers {
		if !sp.Reported {
			unknownServer[serverProblemKey(sp.id, "")] = true
			continue
		}
		for _, p := range sp.Open {
			if p.kind == problemCookieFilter {
				// Raised by the console, not reported by the server: the
				// one Sentry issue for it (the attempts log at Warn).
				current[serverProblemKey(sp.id, p.id)] = healthProblem{
					"health: the console could not turn on a server's cookie filter",
					sp.installID + ":" + p.id,
					[]slog.Attr{slog.String("install_id", sp.installID), slog.String("kind", p.kind), slog.String("message", p.Detail)},
					true,
				}
				continue
			}
			if p.kind == problemUpgrade {
				// Raised by the console too: the attempts log at Warn.
				current[serverProblemKey(sp.id, p.id)] = healthProblem{
					"health: the console could not upgrade a server's Hatchyard",
					sp.installID + ":" + p.id,
					[]slog.Attr{slog.String("install_id", sp.installID), slog.String("kind", p.kind), slog.String("message", p.Detail)},
					true,
				}
				continue
			}
			current[serverProblemKey(sp.id, p.id)] = healthProblem{
				"health: a server reports a lasting problem",
				sp.installID + ":" + p.id,
				[]slog.Attr{slog.String("install_id", sp.installID), slog.String("problem_id", p.id), slog.String("kind", p.kind),
					slog.String("app_id", p.app), slog.String("recipe", p.recipe)},
				true,
			}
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
		if (p.now || now.Sub(first) >= alertAfter) && !s.health.alerted[key] {
			s.health.alerted[key] = true
			due = append(due, p)
		}
	}
	for key := range s.health.since {
		if rep.ConsoleUnread && strings.HasPrefix(key, consoleProblemKey("")) {
			continue
		}
		// A console problem whose episode started at or after now was
		// opened after this sweep read the problems (the network watch
		// alerts server_down itself, while the sweep asks the gateways):
		// it is not this sweep's to forget.
		if strings.HasPrefix(key, consoleProblemKey("")) && !s.health.since[key].Before(now) {
			continue
		}
		if _, still := current[key]; !still && !unknown[key] && !unknownServer[problemServer(key)] {
			delete(s.health.since, key)
			delete(s.health.alerted, key)
		}
	}
	s.health.mu.Unlock()
	for _, p := range due {
		s.capture(ctx, p.msg, p.key, p.attrs...)
	}
}

// problemServer is the serverProblemKey prefix of a problem's key, or "" for any
// other key.
func problemServer(key string) string {
	if !strings.HasPrefix(key, "problem:") {
		return ""
	}
	rest := strings.TrimPrefix(key, "problem:")
	id, _, _ := strings.Cut(rest, ":")
	return serverProblemKey(id, "")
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

// The Health page's order (healthReport.arrange): a summary line, then the
// problems that wait on a customer, never folded, then every section with
// something open in its full card, then Find a reference, then one Checks
// card with a row for each section that has nothing open.
const (
	healthAllPass     = "All checks pass"
	healthNoneOpen    = "No open problems"
	healthLookBelow   = "Some checks could not be read, or logged errors: see below."
	healthChecksTitle = "Checks"
	healthChecksSub   = "Each of these looked and found nothing open."

	healthCustomerTitle = "Waiting on the customer"
	healthCustomerSub   = "Problems only the customer can fix, such as an office connector, a VPN setup or an unpaid plan. Contact them; these are never folded away."
	healthCustomerQuiet = "Nothing waits on a customer."

	healthConsoleTitle  = "Problems the console found"
	healthConsoleQuiet  = "The console has no open problems."
	healthConsoleOthers = "None besides those waiting on a customer."
	healthStuckTitle    = "Servers stuck while being set up"
	healthStuckQuiet    = "No server is stuck."
	healthOrdersTitle   = "Servers that failed today"
	healthOrdersQuiet   = "No server failed in the last 24 hours."
	healthInstallsTitle = "Installs that failed today"
	healthInstallsQuiet = "No install failed in the last 24 hours."
	healthUnreachTitle  = "Servers the console cannot reach"
	healthUnreachQuiet  = "The console reached every server."
	healthBackupsTitle  = "Backups not set up"
	healthBackupsQuiet  = "Every hosted workspace a day old has backups set up."
	healthErrorsTitle   = "Recent errors"
	healthErrorsQuiet   = "No errors since the console started."
	healthServerPrefix  = "Problems on "
	healthServerQuiet   = "No problems on this server."
	healthServerNoErr   = "No errors in the server's recent log."
	healthServerNoWarn  = "No errors or warnings in the server's recent log."
)

// customerKinds are the console problem kinds only the customer can fix:
// their office connector or VPN device (netproblems.go), or their plan's
// payment (billing_webhook.go). Health shows them first, in full.
var customerKinds = map[string]bool{
	problemNetConnectorOffline:  true,
	problemNetVPNNeverConnected: true,
	problemPlanUnpaid:           true,
	problemPlanEnded:            true,
}

// healthCheck is one row of the Checks card: a section with nothing open.
type healthCheck struct{ Title, Line string }

// healthView is how the Health page lays the report out (arrange).
type healthView struct {
	// Open counts the open problems in every section; Unsure is true when
	// a section could not be read or a log holds errors, so the summary
	// does not say all pass.
	Open   int
	Unsure bool
	// Customer are the console's problems that wait on a customer; Others
	// the rest of the console's.
	Customer, Others []consoleProblemRow
	// Show* says a section has something open and is drawn in full;
	// otherwise it is a row in Checks.
	ShowConsole, ShowStuck, ShowOrders, ShowInstalls, ShowUnreach, ShowBackups, ShowErrors bool
	// OpenLine is the summary's count, such as "3 open problems".
	OpenLine string
	Checks   []healthCheck
	// QuietServers: a server is folded into Checks, so the Checks card
	// carries the Include warnings link its card would.
	QuietServers bool
	// The words of the summary and of the Customer and Checks cards.
	AllPass, NoneOpen, LookBelow, ChecksTitle, ChecksSub, CustomerTitle, CustomerSub string
}

// arrange works out the page's layout from the report.
func (r *healthReport) arrange() healthView {
	v := healthView{AllPass: healthAllPass, NoneOpen: healthNoneOpen, LookBelow: healthLookBelow,
		ChecksTitle: healthChecksTitle, ChecksSub: healthChecksSub, CustomerTitle: healthCustomerTitle, CustomerSub: healthCustomerSub}
	for _, p := range r.Console {
		if customerKinds[p.kind] {
			v.Customer = append(v.Customer, p)
		} else {
			v.Others = append(v.Others, p)
		}
	}
	quiet := func(title, line string) { v.Checks = append(v.Checks, healthCheck{title, line}) }
	v.Open = len(r.Console) + len(r.StuckOrders) + len(r.FailedOrders) + len(r.FailedRequests) + len(r.Unreachable) + len(r.NoBackups)
	if len(v.Customer) == 0 && !r.ConsoleUnread {
		quiet(healthCustomerTitle, healthCustomerQuiet)
	}
	if v.ShowConsole = r.ConsoleUnread || len(v.Others) > 0; !v.ShowConsole {
		if len(v.Customer) > 0 {
			quiet(healthConsoleTitle, healthConsoleOthers)
		} else {
			quiet(healthConsoleTitle, healthConsoleQuiet)
		}
	}
	if v.ShowStuck = len(r.StuckOrders) > 0; !v.ShowStuck {
		quiet(healthStuckTitle, healthStuckQuiet)
	}
	if v.ShowOrders = len(r.FailedOrders) > 0; !v.ShowOrders {
		quiet(healthOrdersTitle, healthOrdersQuiet)
	}
	if v.ShowInstalls = len(r.FailedRequests) > 0; !v.ShowInstalls {
		quiet(healthInstallsTitle, healthInstallsQuiet)
	}
	if v.ShowUnreach = len(r.Unreachable) > 0; !v.ShowUnreach {
		quiet(healthUnreachTitle, healthUnreachQuiet)
	}
	if v.ShowBackups = len(r.NoBackups) > 0 || r.BackupsUnknown > 0; !v.ShowBackups {
		quiet(healthBackupsTitle, healthBackupsQuiet)
	}
	for i := range r.Servers {
		sp := &r.Servers[i]
		v.Open += len(sp.Open)
		if sp.Reported && len(sp.Open) == 0 && len(sp.Cleared) == 0 && sp.LogsRead && len(sp.Logs) == 0 {
			sp.Quiet, v.QuietServers = true, true
			logs := healthServerNoErr
			if r.Warn {
				logs = healthServerNoWarn
			}
			quiet(healthServerPrefix+sp.Name, healthServerQuiet+" "+logs)
			continue
		}
		if !sp.Reported || !sp.LogsRead || len(sp.Logs) > 0 {
			v.Unsure = true
		}
	}
	if v.ShowErrors = len(r.Errors) > 0; !v.ShowErrors {
		quiet(healthErrorsTitle, healthErrorsQuiet)
	}
	if r.ConsoleUnread || r.BackupsUnknown > 0 || v.ShowErrors {
		v.Unsure = true
	}
	v.OpenLine = healthOpenLine(v.Open)
	return v
}

// healthOpenLine is the summary's count, such as "3 open problems".
func healthOpenLine(n int) string {
	if n == 1 {
		return "1 open problem"
	}
	return fmt.Sprintf("%d open problems", n)
}
