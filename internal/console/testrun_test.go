package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// fakeRunDO is the fake DigitalOcean with the calls only test runs make.
type fakeRunDO struct {
	*fakeDO
	runDeletes    []string
	volDeletes    []string
	volDeleteErr  error
	runListErr    error
	runVolListErr error
}

func (f *fakeRunDO) TestRunDroplets(context.Context) ([]Droplet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.runListErr != nil {
		return nil, f.runListErr
	}
	var out []Droplet
	for _, d := range f.droplets {
		if _, ok := d.testRunTag(); ok {
			out = append(out, *d)
		}
	}
	return out, nil
}

func (f *fakeRunDO) DeleteTestRunDroplets(_ context.Context, tag string) error {
	if !strings.HasPrefix(tag, testRunPrefix) {
		return errors.New("not a test run tag")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runDeletes = append(f.runDeletes, tag)
	for id, d := range f.droplets {
		if d.HasTag(tag) {
			delete(f.droplets, id)
			for _, v := range f.volumes {
				var keep []int64
				for _, x := range v.DropletIDs {
					if x != id {
						keep = append(keep, x)
					}
				}
				v.DropletIDs = keep
			}
		}
	}
	return nil
}

func (f *fakeRunDO) CreateTestRunVolume(ctx context.Context, r VolumeRequest) (Volume, error) {
	if !strings.HasPrefix(r.Name, testRunPrefix) {
		return Volume{}, errors.New("not a test run volume")
	}
	return f.fakeDO.CreateVolume(ctx, r)
}

func (f *fakeRunDO) TestRunVolumes(context.Context) ([]Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.runVolListErr != nil {
		return nil, f.runVolListErr
	}
	var out []Volume
	for _, v := range f.volumes {
		if strings.HasPrefix(v.Name, testRunPrefix) {
			out = append(out, *v)
		}
	}
	return out, nil
}

func (f *fakeRunDO) DeleteTestRunVolume(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.volDeleteErr != nil {
		return f.volDeleteErr
	}
	v, ok := f.volumes[id]
	if !ok {
		return nil
	}
	if !strings.HasPrefix(v.Name, testRunPrefix) {
		return errors.New("not a test run volume")
	}
	if len(v.DropletIDs) > 0 {
		return &doError{op: "delete volume", status: 409, msg: "attached"}
	}
	delete(f.volumes, id)
	f.volDeletes = append(f.volDeletes, v.Name)
	return nil
}

func (f *fakeRunDO) addVolume(name string, attached ...int64) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextVolume++
	id := fmt.Sprintf("0000000%d-0000-4000-8000-000000000000", f.nextVolume)
	f.volumes[id] = &Volume{ID: id, Name: name, Region: "nyc3", SizeGB: 10, DropletIDs: attached}
	return id
}

func (f *fakeRunDO) hasVolumeNamed(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, v := range f.volumes {
		if strings.HasPrefix(v.Name, prefix) {
			return true
		}
	}
	return false
}

func (f *fakeRunDO) hasDropletTagged(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, d := range f.droplets {
		for _, t := range d.Tags {
			if strings.HasPrefix(t, prefix) {
				return true
			}
		}
	}
	return false
}

// fakeRunGateway is a test server's gateway: every app reaches Running on
// the second look, unless behave says otherwise for its recipe: "failed"
// (the install fails), "stuck" (never runs), "crash" (runs, then fails),
// "url" (its address answers 502).
type fakeRunGateway struct {
	mu        sync.Mutex
	behave    map[string]string
	apps      map[string]*gateway.App
	looks     map[string]int
	next      int
	created   []gateway.AppInput
	queued    []gateway.InstallInput
	credNames []string
	deleted   []string
	link      *gateway.ConsoleLink
	healthErr error
	createErr map[string]error
}

func newFakeRunGateway() *fakeRunGateway {
	return &fakeRunGateway{behave: map[string]string{}, apps: map[string]*gateway.App{}, looks: map[string]int{}, createErr: map[string]error{}}
}

func (g *fakeRunGateway) Health(context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.healthErr
}

func (g *fakeRunGateway) CreateApp(_ context.Context, in gateway.AppInput) (gateway.App, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.createErr[in.Recipe]; err != nil {
		return gateway.App{}, err
	}
	g.next++
	g.created = append(g.created, in)
	a := &gateway.App{ID: fmt.Sprintf("%032x", g.next), Name: in.Name, Recipe: in.Recipe, Size: in.Size, State: "new",
		Hosts: []string{in.Name + ".testrun-abc.example.com"}}
	g.apps[a.ID] = a
	return *a, nil
}

func (g *fakeRunGateway) PutAppCredential(_ context.Context, id, name string, value []byte) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(value) == 0 {
		return errors.New("empty")
	}
	g.credNames = append(g.credNames, name)
	return nil
}

func (g *fakeRunGateway) QueueInstall(_ context.Context, in gateway.InstallInput) (gateway.InstallRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.queued = append(g.queued, in)
	a, ok := g.apps[in.App]
	if !ok {
		return gateway.InstallRequest{}, client.ErrNotFound
	}
	switch in.Action {
	case "add":
		a.State = "installing"
	case "remove":
		a.State = "removed"
	}
	return gateway.InstallRequest{ID: "r1", State: "pending"}, nil
}

func (g *fakeRunGateway) App(_ context.Context, id string) (gateway.App, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	a, ok := g.apps[id]
	if !ok {
		return gateway.App{}, client.ErrNotFound
	}
	g.looks[id]++
	b := g.behave[a.Recipe]
	switch {
	case a.State == "installing" && g.looks[id] >= 2:
		switch b {
		case "failed":
			a.State, a.Message = "failed", "the image could not be pulled"
		case "stuck":
		default:
			a.State = "running"
		}
	case a.State == "running" && b == "crash" && g.looks[id] >= 3:
		a.State = "failed"
	}
	return *a, nil
}

func (g *fakeRunGateway) AppResources(_ context.Context, id string) (gateway.AppResources, error) {
	return gateway.AppResources{App: id, Used: &gateway.Resources{CPUMillicores: 42, MemoryBytes: 300 << 20}}, nil
}

func (g *fakeRunGateway) AppLogs(context.Context, string, gateway.AppLogQuery) (gateway.AppLogs, error) {
	return gateway.AppLogs{Lines: []gateway.AppLogLine{
		{Text: "starting up"},
		{Text: "DB_PASSWORD=hunter2hunter2 DEBUG=1"},
		{Text: "connecting to postgres://admin:s3cretpw@db:5432/app"},
		{Text: `config loaded: {"api_key": "abcd1234efgh"}`},
		{Text: "session token abcdefghijklmnopqrstuvwxyz0123456789ABCD"},
		{Text: "error: could not reach the database"},
	}}, nil
}

func (g *fakeRunGateway) DeleteApp(_ context.Context, id string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.apps, id)
	g.deleted = append(g.deleted, id)
	return nil
}

func (g *fakeRunGateway) SetConsoleLink(_ context.Context, l gateway.ConsoleLink) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.link = &l
	return nil
}

// runEnv is a console with ordering, names and test runs on, a fake
// DigitalOcean, a fake gateway for the test server, and a clock the run's
// waits move.
type runEnv struct {
	*orderEnv
	rdo    *fakeRunDO
	rgw    *fakeRunGateway
	mu     sync.Mutex
	status map[string]int // probe answer by host; 200 when unset
	open   map[string]bool
}

func newRunEnv(t *testing.T) *runEnv {
	oe := newOrderEnv(t)
	e := &runEnv{orderEnv: oe, rdo: &fakeRunDO{fakeDO: oe.do}, rgw: newFakeRunGateway(), status: map[string]int{}, open: map[string]bool{}}
	e.srv.provision.DO = e.rdo
	st := e.srv.testRuns
	st.cfg.Hour = 4
	st.gatewayFor = func(string, string, netip.Addr) testRunGateway { return e.rgw }
	st.probe = func(_ context.Context, _ netip.Addr, raw string) (int, error) {
		u, _ := url.Parse(raw)
		e.mu.Lock()
		defer e.mu.Unlock()
		if s, ok := e.status[u.Hostname()]; ok {
			return s, nil
		}
		return http.StatusOK, nil
	}
	st.portOpen = func(_ context.Context, _ netip.Addr, port string) bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.open[port]
	}
	st.sleep = func(ctx context.Context, d time.Duration) error {
		e.clock.Advance(d)
		return ctx.Err()
	}
	return e
}

func (e *runEnv) tick() { e.srv.testRunTick(context.Background()) }

func (e *runEnv) run(id string) TestRun {
	e.t.Helper()
	r, err := e.store.TestRunByID(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *runEnv) active() TestRun {
	e.t.Helper()
	r, err := e.store.ActiveTestRun()
	if err != nil {
		e.t.Fatalf("no active run: %v", err)
	}
	return r
}

// testRunToken is the registration token in the user data of the newest
// test server.
func (e *runEnv) testRunToken() string {
	e.t.Helper()
	e.do.mu.Lock()
	defer e.do.mu.Unlock()
	for i := len(e.do.created) - 1; i >= 0; i-- {
		if strings.HasPrefix(e.do.created[i].Tags[0], testRunPrefix) {
			m := userDataToken.FindStringSubmatch(e.do.created[i].UserData)
			if m == nil {
				e.t.Fatal("no token in the user data")
			}
			return m[1]
		}
	}
	e.t.Fatal("no test server was made")
	return ""
}

func (e *runEnv) recoveryKey(tok string) *http.Response {
	rec := e.api("198.51.100.7", "/api/orders/recovery-key", "application/json", recoveryKeyBody{Token: tok})
	return rec.Result()
}

// registerTestServer walks the test server through its first boot, as its
// first-boot script would.
func (e *runEnv) registerTestServer() TestRun {
	e.t.Helper()
	tok := e.testRunToken()
	if rec := e.progress(tok, "booting", false); rec.Code != http.StatusNoContent {
		e.t.Fatalf("booting: %d %s", rec.Code, rec.Body.String())
	}
	e.clock.Advance(time.Minute)
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
		e.t.Fatalf("naming: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.progress(tok, "installing_hatchyard", false); rec.Code != http.StatusNoContent {
		e.t.Fatalf("installing: %d %s", rec.Code, rec.Body.String())
	}
	if res := e.recoveryKey(tok); res.StatusCode != http.StatusOK {
		e.t.Fatalf("recovery key: %d", res.StatusCode)
	}
	e.clock.Advance(10 * time.Minute)
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		e.t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	return e.active()
}

func (e *runEnv) checkin(runID string) {
	e.t.Helper()
	if rec := e.sendCheckin(gateway.Checkin{ConsoleInstall: runID, InstallID: gwInstallID, At: e.clock.Now(), Version: "v1.2.3"}, gwKeyA); rec.Code != http.StatusNoContent {
		e.t.Fatalf("check-in: %d %s", rec.Code, rec.Body.String())
	}
}

func appByRecipe(apps []TestRunApp, recipe string) TestRunApp {
	for _, a := range apps {
		if a.Recipe == recipe {
			return a
		}
	}
	return TestRunApp{}
}

func TestTestRunMakesTestsAndDeletesItsServer(t *testing.T) {
	e := newRunEnv(t)
	e.rgw.behave["umami"] = "failed"
	e.rgw.behave["listmonk"] = "stuck"
	e.rgw.behave["ghost"] = "crash"
	e.rgw.behave["vaultwarden"] = "url"
	e.status["vaultwarden.testrun-abc.example.com"] = http.StatusBadGateway

	// The console never ran one: the first tick starts a run for this
	// release and catalog.
	e.tick()
	run := e.active()
	if run.Trigger != triggerRelease || run.State != runWaiting || run.Release != "v1.2.3" || run.Size != defaultTestRunSize || !strings.HasPrefix(run.Slug, "testrun-") {
		t.Fatalf("run after the first tick: %+v", run)
	}
	if e.do.createdCount() != 1 {
		t.Fatalf("%d servers made", e.do.createdCount())
	}
	req := e.do.created[0]
	if len(req.Tags) != 1 || req.Tags[0] != testRunTag(run.ID) {
		t.Fatalf("the test server's tags: %v", req.Tags)
	}
	if req.Size != defaultTestRunSize || len(req.Volumes) != 1 {
		t.Fatalf("the test server: %+v", req)
	}
	for _, want := range []string{"HATCHYARD_VERSION='v1.2.3'", "--data-disk auto", "--recovery-key-file -", "DOMAIN=\"" + run.Slug + ".example.com\""} {
		if !strings.Contains(req.UserData, want) {
			t.Errorf("the first-boot script lacks %s", want)
		}
	}
	if !e.rdo.hasVolumeNamed(testRunPrefix + run.ID) {
		t.Fatal("no data disk named for the run")
	}
	tok := e.testRunToken()
	if strings.Contains(dbSnapshot(t, e.store.db), tok) {
		t.Fatal("the registration token itself is stored")
	}

	run = e.registerTestServer()
	if run.RegisteredAt.IsZero() || run.GatewayID != gwInstallID || run.FirstBootAt.IsZero() {
		t.Fatalf("run after registering: %+v", run)
	}
	if e.rgw.link == nil || e.rgw.link.ConsoleInstall != run.ID {
		t.Fatalf("the test server was not told where to check in: %+v", e.rgw.link)
	}
	// A test server is no workspace, order or install of anybody's.
	if ins, err := e.store.AllInstalls(); err != nil || len(ins) != 0 {
		t.Fatalf("installs: %v %v", ins, err)
	}
	if os, err := e.store.AllOrders(); err != nil || len(os) != 0 {
		t.Fatalf("orders: %v %v", os, err)
	}
	// The token works once.
	if rec := e.register(tok, e.gw.URL(), gwKeyA); rec.Code != http.StatusForbidden {
		t.Fatalf("a used token: %d", rec.Code)
	}
	e.checkin(run.ID)

	e.tick()
	run = e.run(run.ID)
	if run.State != runDone || run.Outcome != runFailed {
		t.Fatalf("run after the catalog: %+v", run)
	}
	if e.rdo.hasDropletTagged(testRunPrefix) || e.rdo.hasVolumeNamed(testRunPrefix) {
		t.Fatal("the test server or its data disk was left")
	}
	if recs, _ := e.store.TestRunRecords(run.ID); len(recs) != 0 {
		t.Fatalf("records left: %v", recs)
	}
	apps, err := e.store.TestRunApps(run.ID)
	if err != nil || len(apps) != len(e.srv.recipeNames) {
		t.Fatalf("%d results for %d recipes: %v", len(apps), len(e.srv.recipeNames), err)
	}
	for recipe, want := range map[string]string{"uptime-kuma": appPassed, "umami": appInstallFailed, "listmonk": appTimedOut,
		"ghost": appNotRunning, "vaultwarden": appURLFailed, "postgres": appSkipped, "open-webui": appSkipped} {
		if got := appByRecipe(apps, recipe); got.Outcome != want {
			t.Errorf("%s: %q (%s), want %q", recipe, got.Outcome, got.Note, want)
		}
	}
	kuma := appByRecipe(apps, "uptime-kuma")
	if kuma.RunningMS <= 0 || kuma.URLStatus != 200 || kuma.MemoryBytes != 300<<20 || kuma.CPUMilli != 42 || kuma.LogExcerpt != "" {
		t.Errorf("a passed app's result: %+v", kuma)
	}
	failed := appByRecipe(apps, "umami")
	for _, secret := range []string{"hunter2", "s3cretpw", "abcd1234efgh", "abcdefghijklmnopqrstuvwxyz0123456789ABCD"} {
		if strings.Contains(failed.LogExcerpt, secret) {
			t.Errorf("the log excerpt keeps %s: %s", secret, failed.LogExcerpt)
		}
	}
	if !strings.Contains(failed.LogExcerpt, "could not reach the database") {
		t.Errorf("the log excerpt lost the error: %s", failed.LogExcerpt)
	}
	// Every app made was removed with its data and forgotten.
	if len(e.rgw.apps) != 0 {
		t.Fatalf("apps left on the test server: %d", len(e.rgw.apps))
	}
	purged := 0
	for _, q := range e.rgw.queued {
		if q.Action == "remove" && q.Purge {
			purged++
		}
		if q.RequestedBy != testRunBy {
			t.Errorf("a request by %q", q.RequestedBy)
		}
	}
	if purged != len(e.rgw.created) {
		t.Fatalf("%d removed with purge, %d made", purged, len(e.rgw.created))
	}
	// Secret settings were made up and sent as credentials, never kept.
	if !strings.Contains(strings.Join(e.rgw.credNames, " "), "settings.admin_password") {
		t.Fatalf("credentials sent: %v", e.rgw.credNames)
	}
	if run.PortsClosed == nil || !*run.PortsClosed || run.CheckinAt.IsZero() {
		t.Fatalf("server checks: %+v", run)
	}
	if len(run.SealedKey) != 0 {
		t.Fatal("the operator key is kept after the server is gone")
	}
	if auditCount(t, e.testEnv, "testrun_server_deleted") != 1 {
		t.Fatal("the delete is not audited")
	}
}

func TestTestRunIsNotTriedOnASecondRunWhileOneGoes(t *testing.T) {
	e := newRunEnv(t)
	e.tick()
	first := e.active()
	if _, err := e.srv.queueTestRun(triggerManual, 0); !errors.Is(err, errRunBusy) {
		t.Fatalf("a second run: %v", err)
	}
	b, _ := e.signedInSiteAdmin("admin@example.test", "192.0.2.80")
	rec := b.do("POST", "/admin/testruns/run", url.Values{"csrf": {b.csrf("/admin/testruns")}})
	if rec.Code != http.StatusConflict {
		t.Fatalf("Run now while a run goes: %d", rec.Code)
	}
	e.tick()
	if e.active().ID != first.ID || e.do.createdCount() != 1 {
		t.Fatal("a second server was made")
	}
}

func TestTestRunSchedule(t *testing.T) {
	e := newRunEnv(t)
	// finish ends the run going, with its server failing at once.
	finish := func() TestRun {
		t.Helper()
		run := e.active()
		if rec := e.progress(e.testRunToken(), "booting", true); rec.Code != http.StatusNoContent {
			t.Fatalf("failed step: %d", rec.Code)
		}
		e.tick()
		run = e.run(run.ID)
		if run.State != runDone || run.Outcome != runServerFail {
			t.Fatalf("run after its server failed: %+v", run)
		}
		return run
	}

	// 09:00 UTC: a new release and catalog start one run, then nothing more.
	e.tick()
	if r := finish(); r.Trigger != triggerRelease {
		t.Fatalf("trigger %s", r.Trigger)
	}
	e.tick()
	if _, err := e.store.ActiveTestRun(); !errors.Is(err, ErrNotFound) {
		t.Fatal("a run started outside the nightly hour")
	}
	// The next day at 04:10, the nightly run starts, once.
	e.clock.Advance(19*time.Hour + 10*time.Minute)
	e.tick()
	if r := finish(); r.Trigger != triggerNightly {
		t.Fatalf("trigger %s", r.Trigger)
	}
	e.tick()
	if _, err := e.store.ActiveTestRun(); !errors.Is(err, ErrNotFound) {
		t.Fatal("a second nightly run started")
	}
	// A new catalog would start one, but two ran on their own in the last
	// 24 hours.
	e.srv.testRuns.catalogHash = "another catalog"
	e.tick()
	if _, err := e.store.ActiveTestRun(); !errors.Is(err, ErrNotFound) {
		t.Fatal("the daily cap let a third run start")
	}
	// A day later it starts.
	e.clock.Advance(20 * time.Hour)
	e.tick()
	if r := e.active(); r.Trigger != triggerRelease || r.CatalogHash != "another catalog" {
		t.Fatalf("run for the new catalog: %+v", r)
	}
	finish()

	// Run now: three a day.
	b, acct := e.signedInSiteAdmin("admin@example.test", "192.0.2.81")
	for i := 0; i < testRunManualPerDay; i++ {
		rec := b.do("POST", "/admin/testruns/run", url.Values{"csrf": {b.csrf("/admin/testruns")}})
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/admin/testruns/") {
			t.Fatalf("Run now %d: %d %s", i, rec.Code, rec.Body.String())
		}
		e.tick()
		if r := e.active(); r.Trigger != triggerManual || r.RequestedBy != acct {
			t.Fatalf("manual run: %+v", r)
		}
		finish()
	}
	rec := b.do("POST", "/admin/testruns/run", url.Values{"csrf": {b.csrf("/admin/testruns")}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Nothing was started") {
		t.Fatalf("a fourth Run now: %d", rec.Code)
	}
	if auditCount(t, e.testEnv, "testrun_queued") != 3+testRunManualPerDay {
		t.Fatalf("queued audits: %d", auditCount(t, e.testEnv, "testrun_queued"))
	}
}

func TestTestRunOffSwitchAndNoKey(t *testing.T) {
	e := newRunEnv(t)
	e.srv.testRuns.cfg.Off = true
	e.tick()
	if _, err := e.store.ActiveTestRun(); !errors.Is(err, ErrNotFound) || e.do.createdCount() != 0 {
		t.Fatal("a run started while test runs are off")
	}
	b, _ := e.signedInSiteAdmin("admin@example.test", "192.0.2.82")
	page := b.do("GET", "/admin/testruns", nil).Body.String()
	if !strings.Contains(page, "HATCHYARD_CONSOLE_TESTRUNS=off") || strings.Contains(page, `action="/admin/testruns/run"`) {
		t.Fatalf("the page while off: %s", page)
	}
	if rec := b.do("POST", "/admin/testruns/run", url.Values{"csrf": {b.csrf("/admin/testruns")}}); rec.Code != http.StatusConflict {
		t.Fatalf("Run now while off: %d", rec.Code)
	}

	// A DigitalOcean client without the test run calls starts nothing.
	e.srv.testRuns.cfg.Off = false
	e.srv.provision.DO = e.do
	e.tick()
	if e.do.createdCount() != 0 {
		t.Fatal("a run started without the test run client")
	}
	// No ordering at all: nothing either.
	e.srv.provision = nil
	e.tick()
	if e.do.createdCount() != 0 {
		t.Fatal("a run started without ordering")
	}
	if !strings.Contains(b.do("GET", "/admin/testruns", nil).Body.String(), "no DigitalOcean token") {
		t.Fatal("the page does not say why runs are off")
	}
}

func TestTestRunTimeLimitsDeleteTheServer(t *testing.T) {
	e := newRunEnv(t)
	e.tick()
	run := e.active()
	// It does not register within 45 minutes.
	e.clock.Advance(testRunSetupLimit)
	e.tick()
	run = e.run(run.ID)
	if run.State != runDone || run.Outcome != runServerFail || !strings.Contains(run.Reason, "45 minutes") {
		t.Fatalf("run past its setup time: %+v", run)
	}
	if e.rdo.hasDropletTagged(testRunPrefix) {
		t.Fatal("the server was left")
	}

	// The 2 hour limit, while apps are tried: every app is stuck.
	e2 := newRunEnv(t)
	for _, n := range e2.srv.recipeNames {
		e2.rgw.behave[n] = "stuck"
	}
	e2.tick()
	run = e2.registerTestServer()
	e2.tick()
	run = e2.run(run.ID)
	if run.State != runDone || run.Outcome != runTimedOut || !strings.Contains(run.Reason, "2 hour limit") {
		t.Fatalf("run past its time limit: %+v", run)
	}
	if !run.CleanedAt.Before(run.StartedAt.Add(testRunLimit + testRunAppTimeout)) {
		t.Fatalf("the server was kept until %v, started %v", run.CleanedAt, run.StartedAt)
	}
	if e2.rdo.hasDropletTagged(testRunPrefix) {
		t.Fatal("the server was left")
	}
}

func TestTestRunSweepDeletesOnlyTestServers(t *testing.T) {
	e := newRunEnv(t)
	e.srv.testRuns.cfg.Off = true
	customer := e.do.addDroplet("hatchyard-order-0123456789abcdef0123456789abcdef")
	other := e.do.addDroplet("something-else")
	leftover := e.do.addDroplet(testRunTag("fedcba9876543210fedcba9876543210"))
	customerDisk := e.rdo.addVolume(volumeNamePrefix + "0123456789abcdef0123456789abcdef")
	leftDisk := e.rdo.addVolume(testRunVolumeName("fedcba9876543210fedcba9876543210"))
	attachedDisk := e.rdo.addVolume(testRunVolumeName("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"), customer)

	e.tick()
	for _, id := range []int64{customer, other} {
		if _, err := e.do.Droplet(context.Background(), id); err != nil {
			t.Fatalf("server %d was deleted: %v", id, err)
		}
	}
	if _, err := e.do.Droplet(context.Background(), leftover); err == nil {
		t.Fatal("the leftover test server was kept")
	}
	vols := map[string]bool{}
	for _, v := range e.do.volumeList() {
		vols[v.ID] = true
	}
	if !vols[customerDisk] || vols[leftDisk] || !vols[attachedDisk] {
		t.Fatalf("volumes after the sweep: %v", vols)
	}
	for _, tag := range e.rdo.runDeletes {
		if !strings.HasPrefix(tag, testRunPrefix) {
			t.Fatalf("deleted by tag %s", tag)
		}
	}
	if len(e.do.deletedTags) != 0 {
		t.Fatalf("an order's delete was used: %v", e.do.deletedTags)
	}

	// The running run's own server is not a leftover.
	e.srv.testRuns.cfg.Off = false
	e.tick()
	run := e.active()
	e.tick()
	if !e.rdo.hasDropletTagged(testRunTag(run.ID)) {
		t.Fatal("the sweep deleted the server of the run going")
	}
}

func TestTestRunDOClientRefusesWhatIsNotATestRuns(t *testing.T) {
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v2/volumes/"):
			w.Write([]byte(`{"volume":{"id":"00000001-0000-4000-8000-000000000000","name":"hatchyard-data-0123"}}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	ctx := context.Background()
	if err := c.DeleteTestRunDroplets(ctx, "hatchyard-order-0123"); !errors.Is(err, errNotSent) {
		t.Fatalf("delete by an order tag: %v", err)
	}
	if err := c.DeleteTestRunDroplets(ctx, testRunPrefix); !errors.Is(err, errNotSent) {
		t.Fatalf("delete by the bare prefix: %v", err)
	}
	if _, err := c.CreateTestRunVolume(ctx, VolumeRequest{Name: "hatchyard-data-0123"}); !errors.Is(err, errNotSent) {
		t.Fatalf("create a customer volume: %v", err)
	}
	if err := c.DeleteTestRunVolume(ctx, "../droplets"); !errors.Is(err, errNotSent) {
		t.Fatalf("delete a bad id: %v", err)
	}
	if err := c.DeleteTestRunVolume(ctx, "00000001-0000-4000-8000-000000000000"); !errors.Is(err, errNotSent) {
		t.Fatalf("delete a customer volume: %v", err)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, r := range d.reqs {
		if r.Method == "DELETE" {
			t.Fatalf("a delete reached DigitalOcean: %s", r.URL)
		}
	}
}

func TestTestRunInterruptedByARestartIsCleanedUp(t *testing.T) {
	e := newRunEnv(t)
	e.tick()
	run := e.registerTestServer()
	// Another console process had it testing when it stopped.
	if _, err := e.store.db.Exec(`UPDATE testruns SET state = ?, owner = 'gone' WHERE id = ?`, runTesting, run.ID); err != nil {
		t.Fatal(err)
	}
	e.tick()
	run = e.run(run.ID)
	if run.State != runDone || run.Outcome != runInterrupted || e.rdo.hasDropletTagged(testRunPrefix) {
		t.Fatalf("interrupted run: %+v", run)
	}
}

func TestTestRunWaitingRunSurvivesARestart(t *testing.T) {
	e := newRunEnv(t)
	e.tick()
	run := e.active()
	if _, err := e.store.db.Exec(`UPDATE testruns SET owner = 'gone' WHERE id = ?`, run.ID); err != nil {
		t.Fatal(err)
	}
	e.tick()
	if r := e.active(); r.ID != run.ID || r.Owner != e.srv.testRuns.owner || r.State != runWaiting {
		t.Fatalf("the waiting run after a restart: %+v", r)
	}
}

func TestTestRunCheckinNeedsTheServersKey(t *testing.T) {
	e := newRunEnv(t)
	e.tick()
	run := e.registerTestServer()
	c := gateway.Checkin{ConsoleInstall: run.ID, InstallID: gwInstallID, At: e.clock.Now(), Version: "v1.2.3"}
	if rec := e.sendCheckin(c, "hy_op_another_key_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"); rec.Code != http.StatusForbidden {
		t.Fatalf("a check-in with another key: %d", rec.Code)
	}
	c.InstallID = "fedcba9876543210fedcba9876543210"
	if rec := e.sendCheckin(c, gwKeyA); rec.Code != http.StatusForbidden {
		t.Fatalf("a check-in for another gateway: %d", rec.Code)
	}
	if r := e.run(run.ID); !r.CheckinAt.IsZero() {
		t.Fatal("a refused check-in was recorded")
	}
	e.checkin(run.ID)
	if r := e.run(run.ID); r.CheckinAt.IsZero() {
		t.Fatal("the check-in was not recorded")
	}
}

// addFinishedRun stores a done run with the given app outcomes, queued at.
func addFinishedRun(t *testing.T, e *testEnv, at time.Time, outcomes map[string]string) TestRun {
	t.Helper()
	id, err := newRowID()
	if err != nil {
		t.Fatal(err)
	}
	r := TestRun{ID: id, Trigger: triggerNightly, State: runQueued, Release: "v1.2.3", QueuedAt: at}
	if err := e.store.InsertTestRun(r); err != nil {
		t.Fatal(err)
	}
	for recipe, o := range outcomes {
		if err := e.store.AddTestRunApp(TestRunApp{RunID: id, Recipe: recipe, Version: "1", Outcome: o, StartedAt: at, EndedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.store.db.Exec(`UPDATE testruns SET state = ?, outcome = ?, registered_at = ? WHERE id = ?`, runDone, runFailed, ts(at), id); err != nil {
		t.Fatal(err)
	}
	return e.run2(id)
}

func (e *testEnv) run2(id string) TestRun {
	r, err := e.store.TestRunByID(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func openProblemKeys(t *testing.T, e *testEnv) map[string]string {
	t.Helper()
	ps, err := e.store.OpenProblems()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, p := range ps {
		out[p.Key] = p.Detail
	}
	return out
}

func TestTestRunRaisesAProblemWhenAPassingAppFails(t *testing.T) {
	e := newRunEnv(t)
	at := e.clock.Now()
	addFinishedRun(t, e.testEnv, at, map[string]string{"umami": appPassed, "ghost": appInstallFailed, "uptime-kuma": appPassed})
	second := addFinishedRun(t, e.testEnv, at.Add(time.Hour), map[string]string{"umami": appURLFailed, "ghost": appInstallFailed, "uptime-kuma": appPassed})
	e.srv.noteTestRunProblems(context.Background(), second.ID)
	open := openProblemKeys(t, e.testEnv)
	if d, ok := open[testRunAppProblemKey("umami")]; !ok || !strings.Contains(d, "Umami") || !strings.Contains(d, "address failed") {
		t.Fatalf("no problem for umami: %v", open)
	}
	if _, ok := open[testRunAppProblemKey("ghost")]; ok {
		t.Fatal("a problem for an app that failed before too")
	}
	if len(open) != 1 {
		t.Fatalf("problems: %v", open)
	}
	b, _ := e.signedInSiteAdmin("admin@example.test", "192.0.2.83")
	if !strings.Contains(b.do("GET", "/admin/health", nil).Body.String(), "App failed its test run after passing the one before") {
		t.Fatal("Health does not name the problem")
	}
	third := addFinishedRun(t, e.testEnv, at.Add(2*time.Hour), map[string]string{"umami": appPassed})
	e.srv.noteTestRunProblems(context.Background(), third.ID)
	if open := openProblemKeys(t, e.testEnv); len(open) != 0 {
		t.Fatalf("problems after umami passed again: %v", open)
	}
}

func TestTestRunServerProblemWhenSetupBreaks(t *testing.T) {
	e := newRunEnv(t)
	at := e.clock.Now()
	addFinishedRun(t, e.testEnv, at, map[string]string{"umami": appPassed})
	id, _ := newRowID()
	if err := e.store.InsertTestRun(TestRun{ID: id, Trigger: triggerNightly, State: runQueued, QueuedAt: at.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`UPDATE testruns SET state = ?, outcome = ?, reason = 'It stopped.' WHERE id = ?`, runDone, runServerFail, id); err != nil {
		t.Fatal(err)
	}
	e.srv.noteTestRunProblems(context.Background(), id)
	if _, ok := openProblemKeys(t, e.testEnv)[testRunServerProblemKey]; !ok {
		t.Fatal("no problem for the server that did not set up")
	}
}

func TestTestRunPagesAreForSiteAdminsOnly(t *testing.T) {
	e := newRunEnv(t)
	e.tick()
	run := e.registerTestServer()
	e.checkin(run.ID)
	e.tick()

	anon := e.browser("192.0.2.90")
	member, _ := e.signedInBrowser("member@example.test", "192.0.2.91")
	for _, b := range []*browser{anon, member} {
		for _, p := range []string{"/admin/testruns", "/admin/testruns/" + run.ID} {
			if rec := b.do("GET", p, nil); rec.Code != http.StatusNotFound {
				t.Fatalf("%s for a non-admin: %d", p, rec.Code)
			}
		}
	}
	if rec := member.do("POST", "/admin/testruns/run", url.Values{"csrf": {member.csrf("/workspaces")}}); rec.Code != http.StatusNotFound {
		t.Fatalf("Run now by a non-admin: %d", rec.Code)
	}
	admin, _ := e.signedInSiteAdmin("admin@example.test", "192.0.2.92")
	// Run now needs the form's CSRF token.
	if rec := admin.do("POST", "/admin/testruns/run", url.Values{}); rec.Code != http.StatusForbidden {
		t.Fatalf("Run now without its token: %d", rec.Code)
	}
	list := admin.do("GET", "/admin/testruns", nil)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "/admin/testruns/"+run.ID) || !strings.Contains(list.Body.String(), "Run now") {
		t.Fatalf("list: %d %s", list.Code, list.Body.String())
	}
	detail := admin.do("GET", "/admin/testruns/"+run.ID, nil)
	body := detail.Body.String()
	if detail.Code != http.StatusOK || !strings.Contains(body, "Uptime Kuma") || !strings.Contains(body, "Connected to the console") {
		t.Fatalf("detail: %d %s", detail.Code, body)
	}
	if ip := regexp.MustCompile(`\b(127\.0\.0\.1|203\.0\.113\.\d+)\b`); ip.MatchString(body) || ip.MatchString(list.Body.String()) {
		t.Fatal("a test run page shows an IP address")
	}
	for _, word := range []string{"droplet", "Droplet", "bundle", "Bundle"} {
		if strings.Contains(body, word) || strings.Contains(list.Body.String(), word) {
			t.Fatalf("a test run page says %q", word)
		}
	}
	if !strings.Contains(admin.do("GET", "/workspaces", nil).Body.String(), `href="/admin/testruns"`) {
		t.Fatal("no Test runs link for site admins")
	}
	if strings.Contains(member.do("GET", "/workspaces", nil).Body.String(), `href="/admin/testruns"`) {
		t.Fatal("a Test runs link for a member")
	}
	if rec := admin.do("GET", "/admin/testruns/0123", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("an unknown run: %d", rec.Code)
	}
}

func TestScrubLogLine(t *testing.T) {
	for in, gone := range map[string]string{
		"PASSWORD=abc123 rest":                     "abc123",
		`"secret_key": "zzz-yyy"`:                  "zzz-yyy",
		"redis://default:pw1234@valkey:6379":       "pw1234",
		"Authorization: Bearer abc.def.ghi":        "abc.def.ghi",
		"key 0123456789abcdef0123456789abcdef0123": "0123456789abcdef0123456789abcdef0123",
		"mail sent to someone@example.com":         "someone@example.com",
	} {
		if out := scrubLogLine(in); strings.Contains(out, gone) {
			t.Errorf("scrubLogLine(%q) = %q keeps %q", in, out, gone)
		}
	}
	if out := scrubLogLine("listening on port 8080"); out != "listening on port 8080" {
		t.Errorf("a plain line changed: %q", out)
	}
}

func TestTestRunCatalogHashFollowsTheRecipes(t *testing.T) {
	e := newRunEnv(t)
	h := e.srv.testRuns.catalogHash
	if len(h) != 64 {
		t.Fatalf("catalog hash %q", h)
	}
	if testRunCost("s-4vcpu-8gb", 90*time.Minute) != "$0.15" || testRunCost("unknown", time.Hour) != "" {
		t.Fatalf("cost: %q", testRunCost("s-4vcpu-8gb", 90*time.Minute))
	}
}

func TestUpgradesWaitForAPassedTestRun(t *testing.T) {
	e := newRunEnv(t)
	ctx := context.Background()
	pin := e.srv.upgradePin()
	if pin != "v1.2.3" || !e.srv.upgradesWaitForTestRun(ctx, pin) {
		t.Fatalf("pin %q: ordered servers do not wait for a test run", pin)
	}
	b, _ := e.signedInSiteAdmin("admin@example.test", "192.0.2.84")
	if !strings.Contains(b.do("GET", "/admin/testruns", nil).Body.String(), "stay on their release until a run on v1.2.3 passes") {
		t.Fatal("the page does not say upgrades wait")
	}
	// A failed run is not enough.
	addFinishedRun(t, e.testEnv, e.clock.Now(), map[string]string{"umami": appInstallFailed})
	if !e.srv.upgradesWaitForTestRun(ctx, pin) {
		t.Fatal("a failed run let upgrades go")
	}
	id, _ := newRowID()
	if err := e.store.InsertTestRun(TestRun{ID: id, Trigger: triggerManual, State: runQueued, Release: pin, QueuedAt: e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`UPDATE testruns SET state = ?, outcome = ? WHERE id = ?`, runDone, runPassed, id); err != nil {
		t.Fatal(err)
	}
	if e.srv.upgradesWaitForTestRun(ctx, pin) {
		t.Fatal("upgrades still wait after a run on the release passed")
	}
	if !e.srv.upgradesWaitForTestRun(ctx, "v9.9.9") {
		t.Fatal("a pass on one release let another go")
	}
	// With test runs off, upgrades go as before.
	e.srv.testRuns.cfg.Off = true
	if e.srv.upgradesWaitForTestRun(ctx, "v9.9.9") {
		t.Fatal("upgrades wait while test runs are off")
	}
}
