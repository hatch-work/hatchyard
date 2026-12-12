package console

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"time"
)

// The admin Test runs pages: the list of runs, one run's results, and Run
// now. Site admins only; to anyone else they are not there.

// testRunHourly is DigitalOcean's list price per hour of the server sizes a
// run may use, in US dollars, for the cost estimate. An unknown size gets
// no estimate.
var testRunHourly = map[string]float64{
	"s-2vcpu-4gb":  0.03571,
	"s-2vcpu-8gb":  0.06548,
	"s-4vcpu-8gb":  0.07143,
	"s-8vcpu-16gb": 0.14286,
}

// testRunDiskHourly is the data disk's price per hour ($0.10 a GB a month).
const testRunDiskHourly = 0.10 * testRunDiskGB / 730

// testRunsView is what the Test runs pages draw.
type testRunsView struct {
	// Off says why no new run starts, or "".
	Off      string
	Schedule string
	Server   string
	// Upgrades says whether ordered servers wait for a passed run.
	Upgrades string
	// CanRun shows Run now; RunWhy says why it is not shown.
	CanRun bool
	RunWhy string
	Runs   []testRunRow
	// Run, Apps and Checks are one run's page.
	Run    *testRunRow
	Apps   []testAppRow
	Checks []testCheckRow
}

type testRunRow struct {
	ID, Short     string
	When          string
	Trigger       string
	Release       string
	Catalog       string
	Status        string
	Tone          string // ok, bad, warn or plain
	Reason        string
	Passed        int
	Failed        int
	Skipped       int
	Duration      string
	Cost          string
	Size          string
	Active        bool
	Created       string // server made, after the start
	FirstBoot     string
	Registered    string
	Healthy       string
	FirstBootStep string
}

type testAppRow struct {
	Title, Recipe, Version string
	Outcome, Tone          string
	Note                   string
	Running                string
	URL                    string
	Memory                 string
	CPU                    string
	Log                    string
}

type testCheckRow struct {
	Name, Result, Tone, Detail string
}

func triggerWords(t string) string {
	switch t {
	case triggerNightly:
		return "Nightly"
	case triggerRelease:
		return "New release or catalog"
	case triggerManual:
		return "Run now"
	}
	return t
}

// runStatus is a run's state, or its outcome once it has one, in words,
// with its tone.
func runStatus(r *TestRun) (string, string) {
	switch r.Outcome {
	case runPassed:
		return "Passed", "ok"
	case runFailed:
		return "Failed", "bad"
	case runServerFail:
		return "Server did not set up", "bad"
	case runTimedOut:
		return "Stopped at the time limit", "bad"
	case runInterrupted:
		return "Interrupted", "warn"
	}
	switch r.State {
	case runQueued:
		return "Waiting to start", "plain"
	case runCreating:
		return "Making the server", "plain"
	case runWaiting:
		return "Server setting up", "plain"
	case runTesting:
		return "Testing apps", "plain"
	case runCleaning:
		return "Deleting the server", "plain"
	}
	return r.State, "plain"
}

func appOutcomeWords(o string) string {
	switch o {
	case appPassed:
		return "Passed"
	case appInstallFailed:
		return "Install failed"
	case appNotRunning:
		return "Stopped running"
	case appURLFailed:
		return "Address failed"
	case appTimedOut:
		return "Timed out"
	case appSkipped:
		return "Skipped"
	}
	return o
}

func testAppTone(o string) string {
	switch o {
	case appPassed:
		return "ok"
	case appSkipped:
		return "plain"
	}
	return "bad"
}

// spanText is d as "1 h 5 min", "4 min" or "40 s".
func spanText(d time.Duration) string {
	switch {
	case d < 0:
		return ""
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
}

// after is how long after from at came, or "" when it has not.
func after(from, at time.Time) string {
	if from.IsZero() || at.IsZero() {
		return ""
	}
	return spanText(at.Sub(from))
}

// testRunCost is the estimated cost of a server of size kept for d: whole
// hours, rounded up, so it is never below what is billed.
func testRunCost(size string, d time.Duration) string {
	price, ok := testRunHourly[size]
	if !ok || d <= 0 {
		return ""
	}
	hours := math.Ceil(d.Hours())
	return fmt.Sprintf("$%.2f", hours*(price+testRunDiskHourly))
}

func (s *Server) testRunRowOf(r *TestRun) testRunRow {
	status, tone := runStatus(r)
	row := testRunRow{ID: r.ID, Short: r.ID[:8], When: day(r.QueuedAt), Trigger: triggerWords(r.Trigger), Release: r.Release,
		Status: status, Tone: tone, Reason: r.Reason, Passed: r.Passed, Failed: r.Failed, Skipped: r.Skipped, Size: r.Size, Active: r.active()}
	if len(r.CatalogHash) >= 12 {
		row.Catalog = r.CatalogHash[:12]
	}
	if !r.StartedAt.IsZero() {
		end := r.CleanedAt
		if end.IsZero() {
			end = r.EndedAt
		}
		if end.IsZero() {
			end = s.now()
		}
		row.Duration = spanText(end.Sub(r.StartedAt))
		if !r.ServerCreatedAt.IsZero() {
			row.Cost = testRunCost(r.Size, end.Sub(r.ServerCreatedAt))
		}
	}
	row.Created = after(r.StartedAt, r.ServerCreatedAt)
	row.FirstBoot = after(r.ServerCreatedAt, r.FirstBootAt)
	row.Registered = after(r.ServerCreatedAt, r.RegisteredAt)
	row.Healthy = after(r.ServerCreatedAt, r.HealthyAt)
	return row
}

// testRunsBase is the parts both pages share: whether runs are on, the
// schedule, and whether Run now is offered.
func (s *Server) testRunsBase() *testRunsView {
	v := &testRunsView{Off: s.testRunsOff()}
	if s.testRuns != nil {
		cfg := s.testRuns.cfg
		v.Schedule = fmt.Sprintf("Every night at %02d:00 UTC, and once for each new release or catalog the console runs. At most %d a day start on their own, and %d with Run now.",
			cfg.Hour, testRunAutoPerDay, testRunManualPerDay)
		v.Server = fmt.Sprintf("One %s server with a %d GB data disk, made the way a team's server is, and deleted after at most %d hours.",
			cfg.Size, testRunDiskGB, int(testRunLimit.Hours()))
		if pin := s.upgradePin(); pin != "" && v.Off == "" {
			if s.upgradesWaitForTestRun(context.Background(), pin) {
				v.Upgrades = "Ordered servers stay on their release until a run on " + pin + " passes; then they are upgraded one at a time."
			} else {
				v.Upgrades = "A run on " + pin + " passed, so ordered servers are being kept on it."
			}
		}
		if p, ok := testRunHourly[cfg.Size]; ok {
			v.Server += fmt.Sprintf(" A run costs about $%.2f an hour it runs.", p+testRunDiskHourly)
		}
	}
	switch {
	case v.Off != "":
		v.RunWhy = v.Off
	default:
		if _, err := s.store.ActiveTestRun(); err == nil {
			v.RunWhy = "A run is going. Run now comes back once it is done."
		} else if n, err := s.store.CountTestRunsSince(s.now().Add(-24*time.Hour), true); err == nil && n >= testRunManualPerDay {
			v.RunWhy = fmt.Sprintf("Run now was used %d times in the last 24 hours, the most it may be.", testRunManualPerDay)
		} else {
			v.CanRun = true
		}
	}
	return v
}

func (s *Server) testRunsPage(w http.ResponseWriter, r *http.Request) {
	s.renderTestRuns(w, r, http.StatusOK, "")
}

func (s *Server) renderTestRuns(w http.ResponseWriter, r *http.Request, status int, errMsg string) {
	st := stateOf(r)
	v := s.testRunsBase()
	runs, err := s.store.ListTestRuns(testRunKeptRuns)
	if err != nil {
		panic(err)
	}
	for i := range runs {
		v.Runs = append(v.Runs, s.testRunRowOf(&runs[i]))
	}
	s.render(w, status, "admin_testruns", page{Title: "Test runs", Account: st.account, CSRF: st.session.CSRF, Error: errMsg, TestRuns: v})
}

func (s *Server) testRunPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	id := r.PathValue("id")
	run, err := s.store.TestRunByID(id)
	if !isInstallID(id) || errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusNotFound, "Test run not found", "There is no test run at this address. Go to Test runs to see them all.")
		return
	}
	if err != nil {
		panic(err)
	}
	v := s.testRunsBase()
	row := s.testRunRowOf(&run)
	v.Run = &row
	apps, err := s.store.TestRunApps(id)
	if err != nil {
		panic(err)
	}
	for _, a := range apps {
		ar := testAppRow{Title: s.recipeTitle(a.Recipe), Recipe: a.Recipe, Version: a.Version, Outcome: appOutcomeWords(a.Outcome), Tone: testAppTone(a.Outcome),
			Note: a.Note, Log: a.LogExcerpt}
		if a.RunningMS > 0 {
			ar.Running = spanText(time.Duration(a.RunningMS) * time.Millisecond)
		}
		if a.URLStatus > 0 {
			ar.URL = fmt.Sprintf("%d", a.URLStatus)
			if a.URLStatus < 500 && a.URLMS >= 0 {
				ar.URL += " after " + spanText(time.Duration(a.URLMS)*time.Millisecond)
			}
		}
		if a.MemoryBytes > 0 {
			ar.Memory = fmt.Sprintf("%d MiB", a.MemoryBytes>>20)
		}
		if a.CPUMilli > 0 {
			ar.CPU = fmt.Sprintf("%dm", a.CPUMilli)
		}
		v.Apps = append(v.Apps, ar)
	}
	switch {
	case run.PortsClosed == nil:
		v.Checks = append(v.Checks, testCheckRow{Name: "Internal ports closed", Result: "Not checked", Tone: "plain", Detail: "Checked after the apps: ports 6443 and 10250 must not answer from the internet."})
	case *run.PortsClosed:
		v.Checks = append(v.Checks, testCheckRow{Name: "Internal ports closed", Result: "Closed", Tone: "ok", Detail: "Ports 6443 and 10250 did not answer from the console."})
	default:
		v.Checks = append(v.Checks, testCheckRow{Name: "Internal ports closed", Result: "Open", Tone: "bad", Detail: "Port 6443 or 10250 answered from the console: the server's firewall is not doing its job."})
	}
	switch {
	case !run.CheckinAt.IsZero():
		v.Checks = append(v.Checks, testCheckRow{Name: "Check-in", Result: "Received", Tone: "ok", Detail: "The server's agent checked in " + after(run.RegisteredAt, run.CheckinAt) + " after it registered."})
	case run.RegisteredAt.IsZero():
		v.Checks = append(v.Checks, testCheckRow{Name: "Check-in", Result: "Not checked", Tone: "plain", Detail: "The server never registered."})
	default:
		v.Checks = append(v.Checks, testCheckRow{Name: "Check-in", Result: "None", Tone: bad(run.active()), Detail: "No check-in from the server's agent yet."})
	}
	row.FirstBootStep = stepWords(run.Step)
	s.render(w, http.StatusOK, "admin_testrun", page{Title: "Test run " + row.Short, Account: st.account, CSRF: st.session.CSRF, TestRuns: v})
}

// bad is "plain" while a run is going and "bad" once it is done.
func bad(going bool) string {
	if going {
		return "plain"
	}
	return "bad"
}

// testRunNow queues a run started by a site admin.
func (s *Server) testRunNow(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	v := s.testRunsBase()
	if !v.CanRun {
		s.renderTestRuns(w, r, http.StatusConflict, "Nothing was started. "+v.RunWhy)
		return
	}
	// No tick lock: the insert itself refuses a second run going.
	id, err := s.queueTestRun(triggerManual, st.account.ID)
	if errors.Is(err, errRunBusy) {
		s.renderTestRuns(w, r, http.StatusConflict, "Nothing was started. A run is going; Run now comes back once it is done.")
		return
	}
	if err != nil {
		panic(err)
	}
	s.wakeTestRuns()
	http.Redirect(w, r, "/admin/testruns/"+id, http.StatusSeeOther)
}
