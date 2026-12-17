package console

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

const canaryTestToken = "0123456789abcdef0123456789abcdef"

// fakeCanaryGateway is a server the canary drives: apps move as the agent
// would move them, at once. The knobs make one step go wrong.
type fakeCanaryGateway struct {
	mu       sync.Mutex
	next     int
	apps     map[string]*gateway.App
	reqs     []gateway.InstallRequest
	deleted  []string
	backups  gateway.BackupStatus
	calls    int
	now      func() time.Time
	doorLeak bool // members only still shows the page
	doorLate int  // visits that still show the page after members only, as a roll-out does
	noSleep  bool // the app never sleeps
	failBack bool // a backup request fails
}

func newFakeCanaryGateway(now func() time.Time) *fakeCanaryGateway {
	return &fakeCanaryGateway{apps: map[string]*gateway.App{}, backups: gateway.BackupStatus{Configured: true}, now: now}
}

func (g *fakeCanaryGateway) CreateApp(_ context.Context, in gateway.AppInput) (gateway.App, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	g.next++
	a := &gateway.App{ID: fmt.Sprintf("%032x", g.next), Name: in.Name, Recipe: in.Recipe, State: "new", Access: model.AccessAnyone,
		Hosts: []string{in.Name + ".box.example.com"}}
	g.apps[a.ID] = a
	return *a, nil
}

func (g *fakeCanaryGateway) QueueInstall(_ context.Context, in gateway.InstallInput) (gateway.InstallRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	q := gateway.InstallRequest{ID: fmt.Sprintf("q%d", len(g.reqs)+1), State: "done"}
	switch {
	case in.Kind == "recipe":
		a, ok := g.apps[in.App]
		if !ok {
			return gateway.InstallRequest{}, client.ErrNotFound
		}
		if in.Action == "add" {
			a.State = "running"
		} else if in.Action == "remove" && in.Purge {
			a.State = "removed"
		}
	case in.Kind == "backup" && in.Action == "now":
		if g.failBack {
			q.State, q.Message = "failed", "the backup place did not answer"
			break
		}
		g.backups.Items = []gateway.BackupItem{{ID: in.Set["item"], LastTry: g.now(), LastSnapshot: strings.Repeat("a", 64), Restorable: true}}
	}
	g.reqs = append(g.reqs, q)
	return q, nil
}

func (g *fakeCanaryGateway) ListInstalls(context.Context, int) ([]gateway.InstallRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]gateway.InstallRequest(nil), g.reqs...), nil
}

func (g *fakeCanaryGateway) App(_ context.Context, id string) (gateway.App, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	a, ok := g.apps[id]
	if !ok {
		return gateway.App{}, client.ErrNotFound
	}
	return *a, nil
}

func (g *fakeCanaryGateway) DeleteApp(_ context.Context, id string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	delete(g.apps, id)
	g.deleted = append(g.deleted, id)
	return nil
}

func (g *fakeCanaryGateway) SetAppAccess(_ context.Context, id string, access *string, _ *[]int64) (gateway.AppPatched, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.apps[id].Access = *access
	return gateway.AppPatched{}, nil
}

func (g *fakeCanaryGateway) SetAppSleep(_ context.Context, id, _ string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.noSleep {
		g.apps[id].State = "sleeping"
	}
	return nil
}

func (g *fakeCanaryGateway) BackupStatus(context.Context) (gateway.BackupStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.backups, nil
}

// visit answers as the app's address would: the door for members only, a
// wait page that wakes a sleeping app, the test page when it runs.
func (g *fakeCanaryGateway) visit(_ context.Context, _ netip.Addr, u string) (canaryAnswer, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, _ := url.Parse(u)
	for _, a := range g.apps {
		if a.Hosts[0] != p.Host {
			continue
		}
		late := a.Access == model.AccessMembers && g.doorLate > 0
		if late {
			g.doorLate--
		}
		switch {
		case a.Access == model.AccessMembers && !g.doorLeak && !late:
			return canaryAnswer{Status: http.StatusFound, Location: "https://" + p.Host + model.DoorPrefix + "start?to=%2F"}, nil
		case a.State == "sleeping":
			a.State = "running"
			return canaryAnswer{Status: http.StatusServiceUnavailable, Body: "Starting"}, nil
		case a.State == "running":
			return canaryAnswer{Status: http.StatusOK, Body: canaryTestToken + "\n"}, nil
		}
	}
	return canaryAnswer{}, fmt.Errorf("no such host %s", p.Host)
}

// canaryEnv is a console with one canary server whose gateway is g.
func canaryEnv(t *testing.T) (*testEnv, *fakeCanaryGateway, string) {
	t.Helper()
	e := newEnv(t, "")
	acct := e.addAccount("owner@example.test", "owner-password-1", true)
	seedInstall(t, e, acct, "in-canary", "Our box", nil, "k", "203.0.113.7")
	if _, err := e.store.db.Exec(`INSERT INTO canary_installs (install_row) VALUES ('in-canary')`); err != nil {
		t.Fatal(err)
	}
	g := newFakeCanaryGateway(e.clock.Now)
	e.srv.canary.gatewayFor = func(*Install) (canaryGateway, bool) { return g, true }
	e.srv.canary.visit = g.visit
	e.srv.canary.sleep = func(_ context.Context, d time.Duration) error { e.clock.Advance(d); return nil }
	return e, g, "in-canary"
}

func canaryProblemOf(t *testing.T, e *testEnv, row string) (consoleProblem, bool) {
	t.Helper()
	ps, err := e.store.OpenProblems()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.Key == canaryProblemKey(row) {
			return p, true
		}
	}
	return consoleProblem{}, false
}

func TestCanaryRunGoesThrough(t *testing.T) {
	e, g, row := canaryEnv(t)
	e.srv.raiseProblem(context.Background(), canaryProblemKey(row), problemCanary, 0, "an earlier run stopped")
	e.srv.canaryRound(context.Background())
	failed, detail, steps, err := e.store.lastCanaryRun(row)
	if err != nil || failed != "" {
		t.Fatalf("failed %q: %s (%v)", failed, detail, err)
	}
	var names []string
	for _, s := range steps {
		if s.Outcome != canaryPassed {
			t.Errorf("step %s: %s %s", s.Name, s.Outcome, s.Note)
		}
		names = append(names, s.Name)
	}
	want := []string{canaryStepInstall, canaryStepOpen, canaryStepDoor, canaryStepSleep, canaryStepWake, canaryStepBackup, canaryStepRestore, canaryStepRemove}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("steps %v", names)
	}
	if len(g.apps) != 0 || len(g.deleted) != 1 {
		t.Fatalf("apps left %v, deleted %v", g.apps, g.deleted)
	}
	if left, _ := e.store.canaryLeftovers(row); len(left) != 0 {
		t.Fatalf("leftovers %v", left)
	}
	if _, open := canaryProblemOf(t, e, row); open {
		t.Fatal("a run that went through left the problem open")
	}
}

// A stranger who sees the page of a members-only app stops the run there:
// one problem for the server, and the app is still removed.
func TestCanaryDoorLeakRaisesAProblem(t *testing.T) {
	e, g, row := canaryEnv(t)
	g.doorLeak = true
	e.srv.canaryRound(context.Background())
	failed, _, _, _ := e.store.lastCanaryRun(row)
	if failed != canaryStepDoor {
		t.Fatalf("failed at %q", failed)
	}
	p, open := canaryProblemOf(t, e, row)
	if !open || p.Kind != problemCanary || !strings.Contains(p.Detail, "still saw the app's page") || !strings.Contains(p.Detail, "Our box") {
		t.Fatalf("problem %+v (open %v)", p, open)
	}
	if len(g.apps) != 0 {
		t.Fatalf("the app was left: %v", g.apps)
	}
}

// The server applies members only by rolling the app out again, so the
// first visits still get the page: that is no leak while the wait lasts.
func TestCanaryDoorTakesAWhile(t *testing.T) {
	e, g, row := canaryEnv(t)
	g.doorLate = 3
	e.srv.canaryRound(context.Background())
	if failed, _, _, _ := e.store.lastCanaryRun(row); failed != "" {
		t.Fatalf("stopped at %q", failed)
	}
	if _, open := canaryProblemOf(t, e, row); open {
		t.Fatal("a roll-out still under way raised a problem")
	}
}

func TestCanaryStepsThatStop(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*fakeCanaryGateway)
		step string
	}{
		{"never sleeps", func(g *fakeCanaryGateway) { g.noSleep = true }, canaryStepSleep},
		{"backup fails", func(g *fakeCanaryGateway) { g.failBack = true }, canaryStepBackup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, g, row := canaryEnv(t)
			tc.set(g)
			e.srv.canaryRound(context.Background())
			if failed, _, _, _ := e.store.lastCanaryRun(row); failed != tc.step {
				t.Fatalf("failed at %q, want %q", failed, tc.step)
			}
			if _, open := canaryProblemOf(t, e, row); !open || len(g.apps) != 0 {
				t.Fatalf("problem open %v, apps %v", open, g.apps)
			}
		})
	}
}

// A server with no backup place set skips the backup and the restore and
// still goes through.
func TestCanaryWithoutBackupPlace(t *testing.T) {
	e, g, row := canaryEnv(t)
	g.backups.Configured = false
	e.srv.canaryRound(context.Background())
	failed, _, steps, _ := e.store.lastCanaryRun(row)
	if failed != "" {
		t.Fatalf("failed at %q", failed)
	}
	skipped := 0
	for _, s := range steps {
		if s.Outcome == canarySkipped {
			skipped++
		}
	}
	if skipped != 2 {
		t.Fatalf("%d steps skipped: %+v", skipped, steps)
	}
}

// The canary removes the apps its own earlier runs left, and nothing else:
// not a customer's app named canary-…, not an app a record names that is
// not the canary's.
func TestCanaryRemovesOnlyItsOwnApps(t *testing.T) {
	e, g, row := canaryEnv(t)
	ctx := context.Background()
	customer, _ := g.CreateApp(ctx, gateway.AppInput{Name: "canary-x", Recipe: canaryRecipe})
	other, _ := g.CreateApp(ctx, gateway.AppInput{Name: "orders", Recipe: "uptime-kuma"})
	left, _ := g.CreateApp(ctx, gateway.AppInput{Name: "canary-1", Recipe: canaryRecipe})
	for _, id := range []string{left.ID, other.ID} {
		run, err := e.store.startCanaryRun(row, e.clock.Now().Add(-2*canaryEvery))
		if err != nil {
			t.Fatal(err)
		}
		if err := e.store.setCanaryApp(run, id, "canary-1"); err != nil {
			t.Fatal(err)
		}
	}
	e.srv.canaryRound(ctx)
	if _, ok := g.apps[left.ID]; ok {
		t.Fatal("the earlier run's app was not removed")
	}
	for _, id := range []string{customer.ID, other.ID} {
		if _, ok := g.apps[id]; !ok {
			t.Fatalf("app %s was removed", id)
		}
	}
	if rest, _ := e.store.canaryLeftovers(row); len(rest) != 0 {
		t.Fatalf("records still open: %v", rest)
	}
}

// With no canary_installs row nothing runs; a server runs once an hour.
func TestCanaryRunsOnlyWhereListedAndDaily(t *testing.T) {
	e, g, row := canaryEnv(t)
	if _, err := e.store.db.Exec(`DELETE FROM canary_installs`); err != nil {
		t.Fatal(err)
	}
	e.srv.canaryRound(context.Background())
	if g.calls != 0 {
		t.Fatalf("%d gateway calls with no canary server", g.calls)
	}
	if _, err := e.store.db.Exec(`INSERT INTO canary_installs (install_row) VALUES (?)`, row); err != nil {
		t.Fatal(err)
	}
	e.srv.canaryRound(context.Background())
	n := g.calls
	e.clock.Advance(canaryTick)
	e.srv.canaryRound(context.Background())
	if g.calls != n {
		t.Fatal("a second run within the hour")
	}
	e.clock.Advance(canaryEvery)
	e.srv.canaryRound(context.Background())
	if g.calls == n {
		t.Fatal("no run after an hour")
	}
}
