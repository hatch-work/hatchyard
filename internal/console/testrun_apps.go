package console

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// The catalog part of a test run: every recipe is installed on the run's
// server through its gateway, one at a time, with its defaults, checked,
// and removed with its data before the next one.

const (
	// testRunBy is who the run's requests say asked for them.
	testRunBy = "console:test-run"
	// testRunHealthWait is how long a registered server's gateway has to
	// answer its health check.
	testRunHealthWait = 5 * time.Minute
	// testRunAppTimeout is how long one app has to reach Running.
	testRunAppTimeout = 12 * time.Minute
	// testRunURLWait is how long its public address has to answer with
	// something other than a server error (its certificate is made first).
	testRunURLWait = 4 * time.Minute
	// testRunRemoveWait is how long a remove may take before the run goes
	// on anyway.
	testRunRemoveWait = 5 * time.Minute
	// testRunCheckinWait is how long the run waits, after the apps, for
	// the server's first check-in (an agent checks in every 5 minutes).
	testRunCheckinWait = 7 * time.Minute
	// testRunPoll is the pause between two looks at an app.
	testRunPoll = 10 * time.Second
	// testRunLogLines is how many of a failed app's last log lines are
	// kept, and testRunLogBytes the most they may take.
	testRunLogLines = 20
	testRunLogBytes = 4000
)

// testCatalog tests every recipe on a registered run's server, then the
// server itself, and ends the run.
func (s *Server) testCatalog(ctx context.Context, run *TestRun) {
	st := s.testRuns
	key, err := s.sealer.Open(testRunKeyAAD(run.ID), run.SealedKey)
	ip, perr := netip.ParseAddr(run.PinIP)
	if err != nil || perr != nil {
		s.finishTestRun(ctx, run.ID, runFailed, "The test server's operator key could not be read.")
		return
	}
	gw := st.gatewayFor(run.GatewayURL, string(key), ip)
	clear(key)
	deadline := run.StartedAt.Add(testRunLimit)

	var healthy time.Time
	healthBy := s.now().Add(testRunHealthWait)
	for ctx.Err() == nil {
		hctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
		err := gw.Health(hctx)
		cancel()
		if err == nil {
			healthy = s.now()
			break
		}
		if !s.now().Before(healthBy) || st.sleep(ctx, testRunPoll) != nil {
			break
		}
	}
	if err := s.store.TestRunTesting(run.ID, healthy); err != nil {
		s.log.ErrorContext(ctx, "test run: the run could not be moved to testing", "run", run.ID, "err", err)
		return
	}
	if healthy.IsZero() {
		s.finishTestRun(ctx, run.ID, runFailed, "The test server registered, but its gateway did not answer its health check for 5 minutes.")
		return
	}
	s.log.InfoContext(ctx, "test run: the test server is up; testing the catalog", "run", run.ID, "apps", len(s.recipeNames))

	required := map[string]bool{}
	for _, rec := range s.recipes {
		for _, q := range rec.Requires {
			required[q.Recipe] = true
		}
	}
	for i, name := range s.recipeNames {
		if ctx.Err() != nil {
			return // the console is stopping; the next one ends the run
		}
		if !s.now().Before(deadline) {
			s.finishTestRun(ctx, run.ID, runTimedOut, fmt.Sprintf("The run reached its 2 hour limit after %d of %d apps; the rest were not tried.", i, len(s.recipeNames)))
			return
		}
		res := s.testApp(ctx, gw, ip, run.ID, s.recipes[name], required, deadline)
		if err := s.store.AddTestRunApp(res); err != nil {
			s.log.ErrorContext(ctx, "test run: an app's result could not be stored", "run", run.ID, "recipe", name, "err", err)
		}
	}
	if ctx.Err() != nil {
		return
	}

	closed := true
	for _, port := range []string{"6443", "10250"} {
		if st.portOpen(ctx, ip, port) {
			closed = false
		}
	}
	if err := s.store.TestRunPorts(run.ID, closed); err != nil {
		s.log.ErrorContext(ctx, "test run: the port check could not be stored", "run", run.ID, "err", err)
	}
	checkedIn := s.waitTestRunCheckin(ctx, run.ID, deadline)
	cur, err := s.store.TestRunByID(run.ID)
	if err != nil {
		return
	}
	var bad []string
	if cur.Failed > 0 {
		bad = append(bad, fmt.Sprintf("%d of %d apps tried failed", cur.Failed, cur.Failed+cur.Passed))
	}
	if !closed {
		bad = append(bad, "the server's internal ports 6443 or 10250 answer from the internet")
	}
	if !checkedIn {
		bad = append(bad, "the server's agent never checked in")
	}
	if len(bad) > 0 {
		s.finishTestRun(ctx, run.ID, runFailed, sentence(strings.Join(bad, "; ")))
		return
	}
	s.finishTestRun(ctx, run.ID, runPassed, fmt.Sprintf("All %d apps tried passed, the internal ports are closed and the server checked in.", cur.Passed))
}

// waitTestRunCheckin waits for the run's first check-in, at most
// testRunCheckinWait and never past deadline.
func (s *Server) waitTestRunCheckin(ctx context.Context, id string, deadline time.Time) bool {
	by := s.now().Add(testRunCheckinWait)
	if deadline.Before(by) {
		by = deadline
	}
	for {
		if run, err := s.store.TestRunByID(id); err == nil && !run.CheckinAt.IsZero() {
			return true
		}
		if !s.now().Before(by) || s.testRuns.sleep(ctx, testRunPoll) != nil {
			return false
		}
	}
}

// gatewaySays is a gateway error for a result, addresses hidden.
func gatewaySays(err error) string { return shorten(errText(err)) }

// testApp installs one recipe, checks it and removes it.
func (s *Server) testApp(ctx context.Context, gw testRunGateway, ip netip.Addr, runID string, rec *recipes.Recipe, required map[string]bool, deadline time.Time) TestRunApp {
	// The site admins' test runs are the console's own work.
	ctx = client.WithOperator(ctx)
	st := s.testRuns
	start := s.now()
	res := TestRunApp{RunID: runID, Recipe: rec.Name, Version: fmt.Sprintf("%s (revision %d)", rec.Version, rec.Revision), StartedAt: start}
	end := func(outcome, note string) TestRunApp {
		res.Outcome, res.Note, res.EndedAt = outcome, strings.TrimSpace(note), s.now()
		return res
	}
	if rec.Category == "database" && required[rec.Name] {
		return end(appSkipped, "Tested through the apps that need it.")
	}
	for _, n := range rec.Needs {
		if !n.Optional {
			return end(appSkipped, "Needs a "+n.Type+" credential, which a test server does not have.")
		}
	}
	if gateway.CheckAppName(rec.Name) != nil {
		return end(appSkipped, "Its name cannot be an app's name.")
	}
	settings := map[string]string{}
	defer clear(settings)
	for _, k := range rec.SecretSettings() {
		v, err := randomToken()
		if err != nil || recipes.CheckSetting(rec, k, v) != nil {
			return end(appSkipped, "Needs the setting "+k+", which the test cannot make up.")
		}
		settings[k] = v
	}
	size := standardSize
	if _, ok := rec.Sizes[size]; !ok {
		var sizes []string
		for n := range rec.Sizes {
			sizes = append(sizes, n)
		}
		sort.Strings(sizes)
		if len(sizes) > 0 {
			size = sizes[0]
		}
	}

	cctx, cancel := context.WithTimeout(ctx, 3*gatewayTimeout)
	a, err := gw.CreateApp(cctx, gateway.AppInput{Name: rec.Name, Recipe: rec.Name, Size: size, CreatedBy: testRunBy})
	cancel()
	if err != nil {
		return end(appInstallFailed, "The server refused the app: "+gatewaySays(err))
	}
	appID := a.ID
	// finish removes the app before the result is kept; withLogs keeps its
	// last log lines first.
	finish := func(outcome, note string, withLogs bool) TestRunApp {
		if withLogs {
			res.LogExcerpt = s.testAppLogs(ctx, gw, appID)
		}
		if n := s.removeTestApp(ctx, gw, appID); n != "" {
			note += " " + n
		}
		return end(outcome, note)
	}
	for k, v := range settings {
		cctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
		err := gw.PutAppCredential(cctx, appID, recipes.SettingsNeed+"."+k, []byte(v))
		cancel()
		if err != nil {
			return finish(appInstallFailed, "The server did not take the app's settings: "+gatewaySays(err), false)
		}
	}
	cctx, cancel = context.WithTimeout(ctx, gatewayTimeout)
	_, err = gw.QueueInstall(cctx, gateway.InstallInput{Kind: "recipe", Action: "add", App: appID, RequestedBy: testRunBy})
	cancel()
	if err != nil {
		return finish(appInstallFailed, "The server did not queue the install: "+gatewaySays(err), false)
	}

	by := start.Add(testRunAppTimeout)
	if deadline.Before(by) {
		by = deadline
	}
	for running := false; !running; {
		cctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
		cur, err := gw.App(cctx, appID)
		cancel()
		if err == nil {
			a = cur
			switch a.State {
			case "running", "needs-setup":
				running = true
				continue
			case "failed":
				return finish(appInstallFailed, "The install failed. "+sentence(shorten(a.Message)), true)
			}
		}
		if !s.now().Before(by) {
			return finish(appTimedOut, fmt.Sprintf("Not running after %d minutes (it was %s).", int(s.now().Sub(start).Minutes()), stateWords(a.State)), true)
		}
		if st.sleep(ctx, testRunPoll) != nil {
			return finish(appTimedOut, "The run was stopped.", false)
		}
	}
	res.RunningMS = s.now().Sub(start).Milliseconds()

	note := ""
	urlFailed := false
	if urls := a.URLs(); len(urls) == 0 {
		note = "It has no public address to check."
	} else {
		probeStart := s.now()
		pby := probeStart.Add(testRunURLWait)
		if deadline.Before(pby) {
			pby = deadline
		}
		for {
			pctx, cancel := context.WithTimeout(ctx, 2*gatewayTimeout)
			status, err := st.probe(pctx, ip, urls[0])
			cancel()
			if err == nil {
				res.URLStatus = status
				if status < 500 {
					res.URLMS = s.now().Sub(probeStart).Milliseconds()
					break
				}
			}
			if !s.now().Before(pby) || st.sleep(ctx, testRunPoll) != nil {
				break
			}
		}
		urlFailed = res.URLStatus == 0 || res.URLStatus >= 500
	}
	cctx, cancel = context.WithTimeout(ctx, gatewayTimeout)
	if r, err := gw.AppResources(cctx, appID); err == nil && r.Used != nil {
		res.MemoryBytes, res.CPUMilli = r.Used.MemoryBytes, r.Used.CPUMillicores
	}
	cancel()
	cctx, cancel = context.WithTimeout(ctx, gatewayTimeout)
	cur, err := gw.App(cctx, appID)
	cancel()
	if err == nil && cur.State != "running" && cur.State != "needs-setup" {
		return finish(appNotRunning, "It was running, then it was "+stateWords(cur.State)+".", true)
	}
	if urlFailed {
		if res.URLStatus == 0 {
			return finish(appURLFailed, fmt.Sprintf("Its public address did not answer within %d minutes.", int(testRunURLWait.Minutes())), true)
		}
		return finish(appURLFailed, fmt.Sprintf("Its public address answered with a server error (%d).", res.URLStatus), true)
	}
	return finish(appPassed, note, false)
}

// stateWords is an app state as a result note says it.
func stateWords(state string) string {
	switch state {
	case "":
		return "not reported yet"
	case "new":
		return "not started"
	case "needs-setup":
		return "waiting for its setup"
	}
	return strings.ReplaceAll(state, "-", " ")
}

// removeTestApp removes an app with its data and forgets it. It returns ""
// when it is gone, or a sentence for the result when it is not.
func (s *Server) removeTestApp(ctx context.Context, gw testRunGateway, id string) string {
	if !removeAppWithData(client.WithOperator(ctx), gw, id, testRunBy, testRunRemoveWait, s.now, s.testRuns.sleep, testRunPoll) {
		return "It was not removed within 5 minutes, so the apps after it had less room."
	}
	return ""
}

// appRemover is what removeAppWithData asks of a gateway.
type appRemover interface {
	QueueInstall(ctx context.Context, in gateway.InstallInput) (gateway.InstallRequest, error)
	App(ctx context.Context, id string) (gateway.App, error)
	DeleteApp(ctx context.Context, id string) error
}

// removeAppWithData queues the removal of an app with its data, waits up
// to wait for it, and forgets the app. It reports whether the app is gone.
// The console's own test runs and its test customer use it.
func removeAppWithData(ctx context.Context, gw appRemover, id, by string, wait time.Duration, now func() time.Time, sleep func(context.Context, time.Duration) error, poll time.Duration) bool {
	cctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	_, err := gw.QueueInstall(cctx, gateway.InstallInput{Kind: "recipe", Action: "remove", App: id, Purge: true, RequestedBy: by})
	cancel()
	if err == nil {
		until := now().Add(wait)
		for {
			cctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
			a, err := gw.App(cctx, id)
			cancel()
			if client.StatusCode(err) == http.StatusNotFound {
				return true
			}
			if err == nil && a.State == "removed" {
				break
			}
			if !now().Before(until) || sleep(ctx, poll) != nil {
				return false
			}
		}
	}
	// A removed app, or one never deployed, is forgotten with its values.
	cctx, cancel = context.WithTimeout(ctx, gatewayTimeout)
	err = gw.DeleteApp(cctx, id)
	cancel()
	return err == nil || client.StatusCode(err) == http.StatusNotFound
}

// testAppLogs is the last lines of a failed app's log, scrubbed again: the
// gateway hides credentials and stored values, and this hides anything else
// that looks like a secret or a setting's value.
func (s *Server) testAppLogs(ctx context.Context, gw testRunGateway, id string) string {
	cctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	logs, err := gw.AppLogs(cctx, id, gateway.AppLogQuery{Tail: 50, Since: 30 * time.Minute})
	cancel()
	if err != nil {
		return ""
	}
	lines := logs.Lines
	if len(lines) > testRunLogLines {
		lines = lines[len(lines)-testRunLogLines:]
	}
	var b strings.Builder
	for _, l := range lines {
		t := scrubLogLine(l.Text)
		if b.Len()+len(t)+1 > testRunLogBytes {
			break
		}
		b.WriteString(t)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

var (
	// secretAssign is a secret-looking name followed by its value.
	secretAssign = regexp.MustCompile(`(?i)((?:pass(?:word|wd|phrase)?|secret|token|api[_-]?key|private[_-]?key|credential|auth(?:orization)?|cookie|session|dsn)[A-Za-z0-9_.-]*["']?\s*[:=]\s*)("[^"]*"|'[^']*'|\S+)`)
	// envAssign is a VARIABLE=value, as an environment dump prints it.
	envAssign = regexp.MustCompile(`\b([A-Z][A-Z0-9_]{2,})=("[^"]*"|'[^']*'|\S+)`)
	// longToken is a long run of letters and digits: a key or a token.
	longToken = regexp.MustCompile(`[A-Za-z0-9_+/=-]{32,}`)
	// authScheme is an HTTP credential after its scheme word.
	authScheme = regexp.MustCompile(`(?i)\b(bearer|basic|token)\s+[A-Za-z0-9._~+/=-]+`)
	// urlUser is a URL with a user (and password) in it.
	urlUser = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^\s/@]+@`)
)

// scrubLogLine hides what may be secret in one log line, and its email and
// IP addresses, and keeps it short.
func scrubLogLine(s string) string {
	s = urlUser.ReplaceAllString(s, "${1}[hidden]@")
	s = authScheme.ReplaceAllString(s, "${1} [hidden]")
	s = secretAssign.ReplaceAllString(s, "${1}[hidden]")
	s = envAssign.ReplaceAllString(s, "${1}=[hidden]")
	s = longToken.ReplaceAllString(s, "[hidden]")
	return shortText(obs.HidePII(s), 300)
}

// probeTestURL GETs url, connecting to ip whatever DNS says, with the
// certificate checked for url's host. A redirect is an answer, not
// followed.
func (s *Server) probeTestURL(ctx context.Context, ip netip.Addr, url string) (int, error) {
	c := s.pinnedHTTP(ip)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode, nil
}
