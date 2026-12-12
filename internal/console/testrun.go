package console

// Test runs: on a schedule the console makes a throwaway server through the
// same path a paying team's server takes (the first-boot script from
// userdata.go, a data disk, a recovery key, registration), installs every
// app of the embedded catalog on it one at a time, checks each one, records
// the results for the admin Test runs pages, and deletes the server again.
// It is a health signal for the images and for new server setups, never a
// gate for a pipeline or a deploy.
//
// A run never touches anything else: its server and data disk carry the
// testRunPrefix tag and name (testrun_do.go), which no order and no
// customer disk has, and it has no order row and no install row, so no
// customer page, bill, fleet check or sweep ever sees it. Its DNS records
// and address are its own (testrun_records, a "testrun-" slug).
//
// One goroutine (RunTestRuns) moves runs on, one tick at a time; the HTTP
// handlers the test server calls (register, progress, recovery key,
// check-in) only write to the run's row. Everything is in the database, so
// a console that restarts mid-run finds the run, ends it as interrupted and
// deletes its server.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/setuprecord"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

// TestRunConfig sets the test runs. They are on whenever ordering servers
// is set up, unless Off.
type TestRunConfig struct {
	// Off turns test runs off (HATCHYARD_CONSOLE_TESTRUNS=off). A run
	// already going still has its server deleted.
	Off bool
	// Hour is the UTC hour nightly runs start in
	// (HATCHYARD_CONSOLE_TESTRUN_HOUR, default defaultTestRunHour, which
	// the CLI fills in); outside 0 to 23 means defaultTestRunHour.
	Hour int
	// Size is the server size (HATCHYARD_CONSOLE_TESTRUN_SIZE); "" means
	// defaultTestRunSize.
	Size string
}

const (
	defaultTestRunHour = 4
	defaultTestRunSize = "s-4vcpu-8gb"
	// testRunLimit is the most a run may take from its start: after it,
	// the server is deleted whatever is going on.
	testRunLimit = 2 * time.Hour
	// testRunSetupLimit is how long the server has to register.
	testRunSetupLimit = 45 * time.Minute
	// testRunAutoPerDay caps the runs the schedule starts in any 24 hours;
	// testRunManualPerDay the ones started with Run now.
	testRunAutoPerDay   = 2
	testRunManualPerDay = 3
	// testRunNightlyWindow is how long after the nightly hour a nightly run
	// may still start, for a console that was down at the hour itself.
	testRunNightlyWindow = 3 * time.Hour
	// testRunTickEvery is how often RunTestRuns looks at the runs.
	testRunTickEvery = time.Minute
	// testRunDiskGB is the test server's data disk size.
	testRunDiskGB = 10
	// testRunKeptRuns is how many runs the list page shows.
	testRunKeptRuns = 50
)

// testRunGateway is what a run asks of its server's gateway; the gateway
// client has it. Tests use a fake.
type testRunGateway interface {
	Health(ctx context.Context) error
	CreateApp(ctx context.Context, in gateway.AppInput) (gateway.App, error)
	PutAppCredential(ctx context.Context, id, name string, value []byte) error
	QueueInstall(ctx context.Context, in gateway.InstallInput) (gateway.InstallRequest, error)
	App(ctx context.Context, id string) (gateway.App, error)
	AppResources(ctx context.Context, id string) (gateway.AppResources, error)
	AppLogs(ctx context.Context, id string, q gateway.AppLogQuery) (gateway.AppLogs, error)
	DeleteApp(ctx context.Context, id string) error
	SetConsoleLink(ctx context.Context, l gateway.ConsoleLink) error
}

// testRunState is the runner's memory: its settings, this process's id
// (a run another process owned when it stopped is interrupted), the tick
// lock, and the outside calls tests replace.
type testRunState struct {
	cfg         TestRunConfig
	owner       string
	catalogHash string
	mu          sync.Mutex // one tick at a time
	wake        chan struct{}

	gatewayFor func(url, key string, ip netip.Addr) testRunGateway
	// probe GETs url at ip and returns the status; portOpen reports
	// whether a TCP connect to ip:port works; sleep waits d (tests advance
	// their clock instead).
	probe    func(ctx context.Context, ip netip.Addr, url string) (int, error)
	portOpen func(ctx context.Context, ip netip.Addr, port string) bool
	sleep    func(ctx context.Context, d time.Duration) error
}

func newTestRunState(cfg TestRunConfig) *testRunState {
	if cfg.Hour < 0 || cfg.Hour > 23 {
		cfg.Hour = defaultTestRunHour
	}
	if cfg.Size == "" {
		cfg.Size = defaultTestRunSize
	}
	b := make([]byte, 8)
	rand.Read(b)
	return &testRunState{cfg: cfg, owner: hex.EncodeToString(b), catalogHash: catalogHash(recipesfs.FS), wake: make(chan struct{}, 1),
		sleep: sleepCtx, portOpen: tcpPortOpen}
}

// setupTestRuns finishes the state once the server's gateway client exists.
func (s *Server) setupTestRuns(cfg TestRunConfig) {
	s.testRuns = newTestRunState(cfg)
	s.testRuns.gatewayFor = func(url, key string, ip netip.Addr) testRunGateway { return s.pinnedGatewayClient(url, key, ip) }
	s.testRuns.probe = s.probeTestURL
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func tcpPortOpen(ctx context.Context, ip netip.Addr, port string) bool {
	d := net.Dialer{Timeout: 5 * time.Second}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// catalogHash is a hash of every recipe file in fsys, so a run knows which
// catalog it tested.
func catalogHash(fsys fs.FS) string {
	var names []string
	fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, "/recipe.yaml") {
			names = append(names, p)
		}
		return nil
	})
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		b, _ := fs.ReadFile(fsys, n)
		fmt.Fprintf(h, "%s\x00%d\x00", n, len(b))
		h.Write(b)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func testRunKeyAAD(id string) string      { return "testrun-operator-key/" + id }
func testRunRecoveryAAD(id string) string { return "testrun-recovery-key/" + id }

// testRunDOClient is the DigitalOcean client as a test run uses it, when
// the console has one that can make test servers.
func (s *Server) testRunDOClient() (testRunDO, bool) {
	if s.provision == nil || s.testRuns == nil {
		return nil, false
	}
	do, ok := s.provision.DO.(testRunDO)
	return do, ok
}

// testRunsOff is why no new test run starts, or "" when they do.
func (s *Server) testRunsOff() string {
	_, ok := s.testRunDOClient()
	switch {
	case s.testRuns == nil || s.testRuns.cfg.Off:
		return "Test runs are turned off on this console (HATCHYARD_CONSOLE_TESTRUNS=off)."
	case s.provision == nil:
		return "Test runs need ordering servers to be set up, and this console has no DigitalOcean token."
	case !ok:
		return "This console's DigitalOcean client cannot make test servers."
	case s.workspaceDomain() == "":
		return "Test runs need workspace names, which are off or not set up. See Health."
	}
	return ""
}

// upgradesWaitForTestRun says ordered servers are not yet upgraded to pin:
// test runs can run on this console and none on pin has passed. With test
// runs off, upgrades go as they did before them.
func (s *Server) upgradesWaitForTestRun(ctx context.Context, pin string) bool {
	if s.testRunsOff() != "" {
		return false
	}
	ok, err := s.store.TestRunPassedOn(pin)
	if err != nil {
		s.log.ErrorContext(ctx, "test run: could not read whether a run passed", "release", pin, "err", err)
		return true
	}
	return !ok
}

// testRunRelease is the release a test server installs, as recorded.
func (s *Server) testRunRelease() string {
	if v := pinnedVersion(s.provision.Version); v != "" {
		return v
	}
	return "latest"
}

// RunTestRuns moves test runs on at start and every minute, and at once
// after Run now or a registration, until ctx ends. It runs whenever
// ordering is set up, so a run already going is cleaned up even after test
// runs were turned off.
func (s *Server) RunTestRuns(ctx context.Context) {
	if s.testRuns == nil {
		return
	}
	t := time.NewTicker(testRunTickEvery)
	defer t.Stop()
	for {
		s.testRunTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.testRuns.wake:
		}
	}
}

func (s *Server) wakeTestRuns() {
	if s.testRuns == nil {
		return
	}
	select {
	case s.testRuns.wake <- struct{}{}:
	default:
	}
}

// testRunTick is one look at the runs: the run that is going moves on as
// far as it can, a new one starts when one is due, and leftovers go.
func (s *Server) testRunTick(ctx context.Context) {
	do, ok := s.testRunDOClient()
	if !ok {
		return
	}
	st := s.testRuns
	st.mu.Lock()
	defer st.mu.Unlock()
	run, err := s.store.ActiveTestRun()
	if errors.Is(err, ErrNotFound) && s.testRunsOff() == "" {
		if trigger := s.testRunDue(); trigger != "" {
			if _, err := s.queueTestRun(trigger, 0); err != nil && !errors.Is(err, errRunBusy) {
				s.log.ErrorContext(ctx, "test run: a run could not be queued", "err", err)
			}
		}
		run, err = s.store.ActiveTestRun()
	}
	switch {
	case err == nil:
		s.advanceTestRun(ctx, do, run.ID)
	case !errors.Is(err, ErrNotFound):
		s.log.ErrorContext(ctx, "test run: the runs could not be read", "err", err)
	}
	s.sweepTestRuns(ctx, do)
}

// testRunDue is the trigger of a run that should start now, or "".
func (s *Server) testRunDue() string {
	now := s.now().UTC()
	auto, err := s.store.CountTestRunsSince(now.Add(-24*time.Hour), false)
	if err != nil || auto >= testRunAutoPerDay {
		return ""
	}
	if seen, err := s.store.TestRunWithBuild(s.testRunRelease(), s.testRuns.catalogHash); err == nil && !seen {
		return triggerRelease
	}
	at := time.Date(now.Year(), now.Month(), now.Day(), s.testRuns.cfg.Hour, 0, 0, 0, time.UTC)
	if now.Before(at) || !now.Before(at.Add(testRunNightlyWindow)) {
		return ""
	}
	if ran, err := s.store.NightlyRunSince(at); err == nil && !ran {
		return triggerNightly
	}
	return ""
}

// queueTestRun stores a new queued run. errRunBusy when one is going.
func (s *Server) queueTestRun(trigger string, by int64) (string, error) {
	id, err := newRowID()
	if err != nil {
		return "", err
	}
	r := TestRun{ID: id, Trigger: trigger, RequestedBy: by, State: runQueued, Release: s.testRunRelease(), CatalogHash: s.testRuns.catalogHash,
		Size: s.testRuns.cfg.Size, Region: s.provision.Region, Owner: s.testRuns.owner, QueuedAt: s.now()}
	if err := s.store.InsertTestRun(r); err != nil {
		return "", err
	}
	s.audit(by, "testrun_queued", "run "+id+" "+trigger)
	return id, nil
}

// advanceTestRun moves run id on until it waits for something or is done.
func (s *Server) advanceTestRun(ctx context.Context, do testRunDO, id string) {
	for i := 0; i < 8 && ctx.Err() == nil; i++ {
		run, err := s.store.TestRunByID(id)
		if err != nil {
			s.log.ErrorContext(ctx, "test run: the run could not be read", "run", id, "err", err)
			return
		}
		before := run.State
		s.stepTestRun(ctx, do, &run)
		after, err := s.store.TestRunByID(id)
		if err != nil || after.State == before || after.State == runDone {
			return
		}
	}
}

// stepTestRun does what run's state calls for.
func (s *Server) stepTestRun(ctx context.Context, do testRunDO, run *TestRun) {
	now := s.now()
	mine := run.Owner == s.testRuns.owner
	switch run.State {
	case runQueued:
		if why := s.testRunsOff(); why != "" {
			s.finishTestRun(ctx, run.ID, runInterrupted, "The run did not start: "+why)
			return
		}
		s.startTestRun(ctx, do, run)
	case runCreating:
		// Only a console that stopped while its server was being made
		// leaves a run here.
		s.finishTestRun(ctx, run.ID, runInterrupted, "The console restarted while the test server was being made.")
	case runWaiting:
		if !mine {
			if err := s.store.SetTestRunOwner(run.ID, s.testRuns.owner); err != nil {
				s.log.ErrorContext(ctx, "test run: the run could not be taken over", "run", run.ID, "err", err)
			}
		}
		switch {
		case now.Sub(run.StartedAt) >= testRunLimit:
			s.finishTestRun(ctx, run.ID, runTimedOut, "The run reached its 2 hour limit before its server registered.")
		case !run.RegisteredAt.IsZero():
			s.testCatalog(ctx, run)
		case now.Sub(run.StartedAt) >= testRunSetupLimit:
			s.finishTestRun(ctx, run.ID, runServerFail, fmt.Sprintf("The test server did not finish setting up within %d minutes (last step: %s).", int(testRunSetupLimit.Minutes()), stepWords(run.Step)))
		}
	case runTesting:
		// The catalog is tested inside one tick; a run still testing at
		// the start of a tick belongs to a console that stopped.
		s.finishTestRun(ctx, run.ID, runInterrupted, "The console restarted while apps were being tested.")
	case runCleaning:
		s.cleanTestRun(ctx, do, run)
	}
}

// stepWords is the plain label of a first-boot step, or "none" when the
// server reported none.
func stepWords(step string) string {
	if l, ok := stepLabel(step); ok {
		return strings.ToLower(l[:1]) + l[1:]
	}
	return "none reported"
}

// finishTestRun ends a run with outcome and moves it to cleaning.
func (s *Server) finishTestRun(ctx context.Context, id, outcome, reason string) {
	err := s.store.FinishTestRun(id, outcome, reason, s.now())
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(ctx, "test run: the run could not be ended", "run", id, "err", err)
		return
	}
	// ended: this call ended it, so its apps are logged once.
	ended := err == nil
	run, rerr := s.store.TestRunByID(id)
	if rerr == nil {
		// The stored outcome and reason: a run that had one keeps it.
		outcome, reason = run.Outcome, run.Reason
	}
	level := s.log.InfoContext
	if outcome != runPassed {
		level = s.log.WarnContext
	}
	if rerr != nil {
		level(ctx, "test run: ended, its server is being deleted", "run", id, "outcome", outcome, "reason", reason)
		return
	}
	level(ctx, "test run: ended, its server is being deleted", "run", id, "trigger", run.Trigger, "release", run.Release,
		"outcome", outcome, "reason", reason, "passed", run.Passed, "failed", run.Failed, "skipped", run.Skipped)
	if ended {
		s.logTestRunApps(ctx, id)
	}
}

// logTestRunApps writes one line for each app of the run that did not
// pass: a failed one at WARN, a skipped one with its reason at INFO. So the
// console's own log says which app failed and why, without the admin page.
// It never writes the log excerpt; the note is a sentence the run wrote,
// with any address hidden again.
func (s *Server) logTestRunApps(ctx context.Context, id string) {
	apps, err := s.store.TestRunApps(id)
	if err != nil {
		s.log.ErrorContext(ctx, "test run: the apps' results could not be read for the log", "run", id, "err", err)
		return
	}
	for _, a := range apps {
		note := obs.HidePII(a.Note)
		switch a.Outcome {
		case appPassed:
		case appSkipped:
			s.log.InfoContext(ctx, "test run: app skipped", "run", id, "recipe", a.Recipe, "version", a.Version, "reason", note)
		default:
			s.log.WarnContext(ctx, "test run: app failed", "run", id, "recipe", a.Recipe, "version", a.Version, "outcome", a.Outcome,
				"note", note, "running_ms", a.RunningMS, "url_status", a.URLStatus)
		}
	}
}

// testRunEmail is the Let's Encrypt address of test servers: the console's
// admin's, or hostmaster at the workspace domain.
func (s *Server) testRunEmail(domain string) string {
	if safeEmail.MatchString(s.adminEmail) {
		return s.adminEmail
	}
	return "hostmaster@" + domain
}

// startTestRun makes a queued run's server: the normal first-boot script,
// a data disk and a recovery key, tagged with the run's own tag.
func (s *Server) startTestRun(ctx context.Context, do testRunDO, run *TestRun) {
	domain := s.workspaceDomain()
	version := pinnedVersion(s.provision.Version)
	tok, err := randomToken()
	if err != nil {
		s.log.ErrorContext(ctx, "test run: no token could be made", "err", err)
		return
	}
	slug := ""
	for try := 0; try < slugTries && slug == ""; try++ {
		made, err := randomSlug()
		if err != nil {
			break
		}
		if err := s.store.HoldTestRunSlug("testrun-"+made, run.ID); err == nil {
			slug = "testrun-" + made
		} else if !errors.Is(err, errSlugTaken) {
			s.log.ErrorContext(ctx, "test run: the address could not be held", "err", err)
			break
		}
	}
	if slug == "" {
		s.finishTestRun(ctx, run.ID, runServerFail, "No free address could be made for the test server.")
		return
	}
	if err := s.store.StartTestRun(run.ID, s.testRuns.owner, slug, hashToken(tok), s.now()); err != nil {
		s.log.ErrorContext(ctx, "test run: the run could not be started", "run", run.ID, "err", err)
		return
	}
	fail := func(reason string, err error) {
		s.log.ErrorContext(ctx, "test run: "+reason, "run", run.ID, "err", err)
		s.finishTestRun(ctx, run.ID, runServerFail, reason)
	}
	disk, diskErr := s.orderDataDisk(ctx, version)
	disk = disk && diskErr == nil
	userData, err := renderUserData(userDataInput{OrderID: run.ID, ConsoleURL: s.publicURL, Token: tok, Email: s.testRunEmail(domain),
		Version: version, Domain: slug + "." + domain, DataDisk: disk})
	if err != nil {
		fail("The test server's first-boot script could not be made.", err)
		return
	}
	if recoveryKeyOn(disk, version) {
		k, err := setuprecord.NewKey()
		var sealed []byte
		if err == nil {
			sealed, err = s.sealer.Seal(testRunRecoveryAAD(run.ID), []byte(k.String()))
		}
		if err == nil {
			err = s.store.SetTestRunRecoveryKey(run.ID, sealed)
		}
		if err != nil {
			fail("The test server's recovery key could not be stored.", err)
			return
		}
	}
	var volumes []string
	if disk {
		cctx, cancel := context.WithTimeout(ctx, doTimeout)
		v, err := do.CreateTestRunVolume(cctx, VolumeRequest{Name: testRunVolumeName(run.ID), Region: run.Region, SizeGB: testRunDiskGB, Tags: []string{testRunTag(run.ID)}})
		cancel()
		if err == nil {
			err = s.store.SetTestRunVolume(run.ID, v.ID)
		}
		if err != nil {
			fail("DigitalOcean did not make the test server's data disk.", err)
			return
		}
		volumes = []string{v.ID}
	}
	cctx, cancel := context.WithTimeout(ctx, doTimeout)
	dropletID, err := do.CreateDroplet(cctx, DropletRequest{Name: "hatchyard-testrun-" + run.ID[:12], Region: run.Region, Size: run.Size,
		Image: s.provision.Image, UserData: userData, Tags: []string{testRunTag(run.ID)}, Volumes: volumes})
	cancel()
	if err != nil {
		// Anything made anyway carries the run's tag: the cleanup deletes
		// it by that tag.
		fail("DigitalOcean did not make the test server.", err)
		return
	}
	if err := s.store.TestRunCreated(run.ID, dropletID, s.now()); err != nil {
		s.log.ErrorContext(ctx, "test run: the server could not be recorded; it is deleted by its tag", "run", run.ID, "err", err)
		s.finishTestRun(ctx, run.ID, runInterrupted, "The test server could not be recorded.")
		return
	}
	s.audit(run.RequestedBy, "testrun_started", "run "+run.ID)
	s.log.InfoContext(ctx, "test run: the test server is being made", "run", run.ID, "trigger", run.Trigger)
}

// cleanTestRun deletes a run's DNS records, then its server, then its data
// disk, frees its address and marks it done. What fails is tried again at
// the next tick; a data disk still attached is left for the sweep.
func (s *Server) cleanTestRun(ctx context.Context, do testRunDO, run *TestRun) {
	s.noteTestRunProblems(ctx, run.ID)
	cctx, cancel := context.WithTimeout(ctx, 3*doTimeout)
	defer cancel()
	if err := s.dropTestRunRecords(cctx, run.ID); err != nil {
		s.log.WarnContext(ctx, "test run: the server is kept until its DNS records are deleted", "run", run.ID, "err", err)
		return
	}
	if err := do.DeleteTestRunDroplets(cctx, testRunTag(run.ID)); err != nil {
		s.log.ErrorContext(ctx, "test run: DigitalOcean did not delete the test server; it is tried again", "run", run.ID, "err", err)
		return
	}
	if run.VolumeID != "" {
		// Usually still attached for a moment: the sweep deletes it then.
		_ = do.DeleteTestRunVolume(cctx, run.VolumeID)
	}
	if err := s.store.FreeTestRunSlug(run.ID); err != nil {
		s.log.ErrorContext(ctx, "test run: its address could not be freed", "run", run.ID, "err", err)
	}
	if err := s.store.TestRunCleaned(run.ID, s.now()); err != nil && !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(ctx, "test run: the run could not be marked done", "run", run.ID, "err", err)
		return
	}
	s.audit(0, "testrun_server_deleted", "run "+run.ID)
}

// dropTestRunRecords deletes the run's stored DNS records by their ids.
func (s *Server) dropTestRunRecords(ctx context.Context, runID string) error {
	s.namesMu.Lock()
	defer s.namesMu.Unlock()
	recs, err := s.store.TestRunRecords(runID)
	if err != nil || len(recs) == 0 {
		return err
	}
	n := s.liveNames()
	if n == nil {
		return errNamesOff
	}
	for _, r := range recs {
		if r.Domain != n.Domain {
			return fmt.Errorf("record %d is under %s: %w", r.ID, r.Domain, errDomainChanged)
		}
		if err := n.DNS.DeleteRecord(ctx, r.Domain, r.ID); err != nil {
			return err
		}
		if err := s.store.RemoveTestRunRecord(r.ID); err != nil {
			return err
		}
	}
	return nil
}

// sweepTestRuns deletes test servers and data disks that belong to no run
// going now: what a crash, a lost answer or a disk still attached at
// cleanup leaves. It only ever looks at testRunPrefix tags and names.
func (s *Server) sweepTestRuns(ctx context.Context, do testRunDO) {
	active := ""
	if run, err := s.store.ActiveTestRun(); err == nil {
		active = run.ID
	} else if !errors.Is(err, ErrNotFound) {
		return
	}
	leftover := func(runID string) bool {
		if runID == active {
			return false
		}
		run, err := s.store.TestRunByID(runID)
		if errors.Is(err, ErrNotFound) {
			return true
		}
		return err == nil && run.State == runDone
	}
	lctx, cancel := context.WithTimeout(ctx, doTimeout)
	droplets, err := do.TestRunDroplets(lctx)
	cancel()
	if err != nil {
		s.log.WarnContext(ctx, "test run sweep: the test servers could not be listed", "err", err)
	}
	for _, d := range droplets {
		tag, _ := d.testRunTag()
		runID := strings.TrimPrefix(tag, testRunPrefix)
		if !leftover(runID) {
			continue
		}
		if recs, err := s.store.TestRunRecords(runID); err != nil || len(recs) > 0 {
			continue // records go first: the run's cleanup does them
		}
		dctx, cancel := context.WithTimeout(ctx, doTimeout)
		err := do.DeleteTestRunDroplets(dctx, tag)
		cancel()
		if err != nil {
			s.log.WarnContext(ctx, "test run sweep: a leftover test server was not deleted", "err", err)
			continue
		}
		s.audit(0, "testrun_leftover_deleted", fmt.Sprintf("server %d of run %s", d.ID, runID))
	}
	lctx, cancel = context.WithTimeout(ctx, doTimeout)
	vols, err := do.TestRunVolumes(lctx)
	cancel()
	if err != nil {
		s.log.WarnContext(ctx, "test run sweep: the test data disks could not be listed", "err", err)
		return
	}
	for _, v := range vols {
		runID := strings.TrimPrefix(v.Name, testRunPrefix)
		if !leftover(runID) || len(v.DropletIDs) > 0 {
			continue
		}
		dctx, cancel := context.WithTimeout(ctx, doTimeout)
		err := do.DeleteTestRunVolume(dctx, v.ID)
		cancel()
		if err != nil {
			s.log.WarnContext(ctx, "test run sweep: a leftover test data disk was not deleted", "err", err)
			continue
		}
		s.audit(0, "testrun_disk_deleted", "run "+runID)
	}
}

// --- the calls the test server makes ---

// testRunForToken is the waiting run a registration token belongs to.
func (s *Server) testRunForToken(tok string) (TestRun, bool) {
	if s.testRuns == nil || !safeToken.MatchString(tok) {
		return TestRun{}, false
	}
	run, err := s.store.TestRunByTokenHash(hashToken(tok))
	return run, err == nil && run.RegisteredAt.IsZero() && s.now().Sub(run.StartedAt) < testRunLimit
}

// testRunIP is the public IPv4 address DigitalOcean reports for the run's
// own server, which must carry the run's tag.
func (s *Server) testRunIP(ctx context.Context, run *TestRun) (netip.Addr, error) {
	if run.DropletID == 0 {
		return netip.Addr{}, errAddressRefused
	}
	d, err := s.provision.DO.Droplet(ctx, run.DropletID)
	if err != nil {
		return netip.Addr{}, err
	}
	ip, err := netip.ParseAddr(d.PublicIPv4)
	if err != nil || !ip.Is4() || !d.HasTag(testRunTag(run.ID)) {
		return netip.Addr{}, errAddressRefused
	}
	if err := s.dialCheck(net.JoinHostPort(ip.String(), "443")); err != nil {
		return netip.Addr{}, errAddressRefused
	}
	return ip, nil
}

// testRunProgress takes a step report from a run's server.
func (s *Server) testRunProgress(w http.ResponseWriter, r *http.Request, run *TestRun, body progressBody) {
	label, ok := stepLabel(body.Step)
	if !ok {
		apiError(w, http.StatusBadRequest, "that is not a step this console knows")
		return
	}
	if body.Failed {
		s.finishTestRun(r.Context(), run.ID, runServerFail, "Setting up the test server stopped at this step: "+label+".")
		s.wakeTestRuns()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if body.Step == "naming" {
		s.nameTestRun(w, r, run)
		return
	}
	if err := s.store.TestRunStep(run.ID, body.Step, s.now()); err != nil {
		panic(err)
	}
	w.WriteHeader(http.StatusNoContent)
}

// nameTestRun makes the run's two DNS records, <slug> and *.<slug>,
// pointing at its server.
func (s *Server) nameTestRun(w http.ResponseWriter, r *http.Request, run *TestRun) {
	n := s.liveNames()
	if n == nil {
		apiError(w, http.StatusServiceUnavailable, "try again")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), doTimeout)
	defer cancel()
	ip, err := s.testRunIP(ctx, run)
	if errors.Is(err, errAddressRefused) {
		apiError(w, http.StatusForbidden, "this server's address cannot be given a name")
		return
	}
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "try again")
		return
	}
	s.namesMu.Lock()
	defer s.namesMu.Unlock()
	cur, err := s.store.TestRunByID(run.ID)
	if err != nil || cur.State != runWaiting {
		apiError(w, http.StatusConflict, "that order is not waiting for a server")
		return
	}
	have, err := s.store.TestRunRecords(run.ID)
	if err != nil {
		panic(err)
	}
	stored := map[string]bool{}
	for _, rec := range have {
		stored[rec.Domain+" "+rec.Name] = true
	}
	for _, name := range []string{run.Slug, "*." + run.Slug} {
		if stored[n.Domain+" "+name] {
			continue
		}
		rec := DNSRecord{Type: "A", Name: name, Data: ip.String(), TTL: workspaceTTL}
		id, err := n.DNS.CreateRecord(ctx, n.Domain, rec)
		if err != nil {
			s.log.ErrorContext(ctx, fmt.Sprintf("test run: a DNS record may have been made without its ID being kept; check %s.%s in the zone by hand", name, n.Domain), "run", run.ID, "err", err)
			apiError(w, http.StatusServiceUnavailable, "try again")
			return
		}
		rec.ID, rec.Domain = id, n.Domain
		if err := s.store.AddTestRunRecord(run.ID, rec); err != nil {
			if derr := n.DNS.DeleteRecord(ctx, n.Domain, id); derr != nil {
				s.log.ErrorContext(ctx, fmt.Sprintf("test run: record %d could not be kept or deleted; delete it by hand", id), "run", run.ID, "err", derr)
			}
			panic(err)
		}
	}
	if err := s.store.TestRunStep(run.ID, "naming", s.now()); err != nil {
		panic(err)
	}
	w.WriteHeader(http.StatusOK)
}

// testRunRecoveryKey hands a run's server its recovery key.
func (s *Server) testRunRecoveryKey(w http.ResponseWriter, r *http.Request, run *TestRun) {
	sealed, err := s.store.TestRunRecoveryKey(run.ID)
	if errors.Is(err, ErrNotFound) {
		apiError(w, http.StatusNotFound, "that order has no recovery key")
		return
	}
	if err != nil {
		panic(err)
	}
	plain, err := s.sealer.Open(testRunRecoveryAAD(run.ID), sealed)
	var k setuprecord.Key
	if err == nil {
		k, err = setuprecord.ParseKey(string(plain))
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "test run: the server's recovery key could not be opened", "run", run.ID, "err", err)
		apiError(w, http.StatusInternalServerError, "the console could not read this server's recovery key")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]string{"recovery_key": k.String()})
}

// testRunRegister takes a run's server's registration: the same checks as
// an order's (the gateway is at the run's own name, on the server
// DigitalOcean made with the run's tag, and takes the key), but it makes
// no install: the key is kept sealed on the run.
func (s *Server) testRunRegister(w http.ResponseWriter, r *http.Request, run *TestRun, body registerBody) {
	gwURL, ok := s.gatewayURL(body.GatewayURL)
	key := strings.TrimSpace(body.OperatorKey)
	if !ok || !operatorKeyOK(key) {
		apiError(w, http.StatusBadRequest, "send the gateway's https address and its operator key")
		return
	}
	domain := s.workspaceDomain()
	if domain == "" {
		apiError(w, http.StatusServiceUnavailable, "workspace names are off on this console")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), doTimeout+3*gatewayTimeout)
	defer cancel()
	ip, err := s.testRunIP(ctx, run)
	if err != nil || gwURL != s.orderGatewayURL(&Order{ID: run.ID, Slug: run.Slug}, ip.String(), domain) {
		s.audit(0, "testrun_register_refused", "run "+run.ID)
		apiError(w, http.StatusForbidden, "that gateway address is not this order's server")
		return
	}
	gwID, problem := s.checkOrderGateway(ctx, gwURL, key, ip)
	if problem != nil {
		apiError(w, http.StatusBadGateway, problem.msg)
		return
	}
	sealed, err := s.sealer.Seal(testRunKeyAAD(run.ID), []byte(key))
	if err != nil {
		panic(err)
	}
	if err := s.store.TestRunRegistered(run.ID, run.TokenHash, gwURL, gwID, ip.String(), sealed, s.now()); errors.Is(err, ErrNotFound) {
		apiError(w, http.StatusConflict, "that order is not waiting for a server")
		return
	} else if err != nil {
		panic(err)
	}
	s.audit(0, "testrun_registered", "run "+run.ID)
	// Its agent checks in here, as an ordered server's does (checkin.go),
	// so a run also checks that check-ins arrive.
	link := gateway.ConsoleLink{CheckinURL: s.publicURL + gateway.CheckinPath, ConsoleInstall: run.ID}
	if gateway.CheckConsoleLink(link) == nil {
		lctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
		if err := s.testRuns.gatewayFor(gwURL, key, ip).SetConsoleLink(lctx, link); err != nil {
			s.log.WarnContext(r.Context(), "test run: the test server could not be told where to check in", "run", run.ID, "err", err)
		}
		cancel()
	}
	s.wakeTestRuns()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "registered"})
}

// testRunCheckin takes a check-in from a run's server's agent: c names the
// run as its console install. It reports whether the check-in was a good
// one from a run that is going; anything else is refused by the caller
// like an unknown install.
func (s *Server) testRunCheckin(c gateway.Checkin, body []byte, sig string) bool {
	if s.testRuns == nil {
		return false
	}
	run, err := s.store.TestRunByID(c.ConsoleInstall)
	if err != nil || run.State == runDone || len(run.SealedKey) == 0 {
		return false
	}
	key, err := s.sealer.Open(testRunKeyAAD(run.ID), run.SealedKey)
	if err != nil || !gateway.VerifyCheckin(string(key), body, sig) || c.InstallID == "" || c.InstallID != run.GatewayID {
		return false
	}
	now := s.now()
	if c.At.IsZero() || c.At.Sub(now) > checkinSkew || now.Sub(c.At) > checkinSkew {
		return false
	}
	return s.store.TestRunCheckin(run.ID, now) == nil
}

// --- health problems ---

// Console problem kinds a test run raises.
const (
	problemTestRunApp    = "testrun_app_failed"
	problemTestRunServer = "testrun_server_failed"
)

func init() {
	problemLabels[problemTestRunApp] = "App failed its test run after passing the one before"
	problemLabels[problemTestRunServer] = "Test server did not set up after the one before did"
}

func testRunAppProblemKey(recipe string) string { return "testrun:app:" + recipe }

const testRunServerProblemKey = "testrun:server"

// noteTestRunProblems raises a Health problem for each app that passed the
// run before and failed this one, and for a server that did not set up
// when the one before did; it clears them when they pass again. It may run
// more than once for a run.
func (s *Server) noteTestRunProblems(ctx context.Context, id string) {
	run, err := s.store.TestRunByID(id)
	if err != nil || run.Outcome == runInterrupted {
		return
	}
	if run.Outcome == runServerFail {
		if prev, err := s.store.PreviousServerRun(run); err == nil && prev.Outcome != runServerFail {
			s.raiseProblem(ctx, testRunServerProblemKey, problemTestRunServer, 0,
				fmt.Sprintf("The test server of the run of %s set up; the one of %s did not: %s See Admin, Test runs.", day(prev.QueuedAt), day(run.QueuedAt), run.Reason))
		}
	} else if !run.RegisteredAt.IsZero() {
		s.clearProblem(ctx, testRunServerProblemKey)
	}
	apps, err := s.store.TestRunApps(id)
	if err != nil || len(apps) == 0 {
		return
	}
	before := map[string]string{}
	var prev TestRun
	if prev, err = s.store.PreviousTestRun(run); err == nil {
		if pa, err := s.store.TestRunApps(prev.ID); err == nil {
			for _, a := range pa {
				before[a.Recipe] = a.Outcome
			}
		}
	}
	for _, a := range apps {
		switch {
		case a.Outcome == appPassed:
			s.clearProblem(ctx, testRunAppProblemKey(a.Recipe))
		case a.Outcome != appSkipped && before[a.Recipe] == appPassed:
			s.raiseProblem(ctx, testRunAppProblemKey(a.Recipe), problemTestRunApp, 0,
				fmt.Sprintf("%s passed the test run of %s and failed the one of %s (%s). See Admin, Test runs.",
					s.recipeTitle(a.Recipe), day(prev.QueuedAt), day(run.QueuedAt), strings.ToLower(appOutcomeWords(a.Outcome))))
		}
	}
}
