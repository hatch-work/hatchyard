package console

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// sweepSetup is a workspace with one running app whose address answers.
func sweepSetup(t *testing.T) (*testEnv, *browser, *fakeGateway, string) {
	t.Helper()
	e, a, g, id := marketSetup(t)
	checked := e.clock.Now()
	g.mu.Lock()
	g.apps = []gateway.App{{ID: hex32("1"), Name: "shop", Recipe: "ghost", State: "running", Hosts: []string{"shop.example.com"},
		Health: &gateway.AppHealth{State: model.HealthUp, CheckedAt: &checked}}}
	g.mu.Unlock()
	return e, a, g, id
}

func setAnswering(e *testEnv, g *fakeGateway, answering bool) {
	checked := e.clock.Now()
	h := &gateway.AppHealth{State: model.HealthUp, CheckedAt: &checked}
	if !answering {
		h = &gateway.AppHealth{State: model.HealthDown, Cause: model.ProbeCauseNoDeploy, Status: 404, CheckedAt: &checked}
	}
	g.changeApp(hex32("1"), func(a *gateway.App) { a.Health = h })
}

func bellLit(b *browser, path string) bool {
	return strings.Contains(b.do("GET", path, nil).Body.String(), `class="bell-dot"`)
}

// The sweep keeps every team's stored read fresh without anyone opening
// the team overview, so the bell, the team overview and search follow an
// address that stops and starts answering within overviewSweepEvery.
func TestOverviewSweepRefreshes(t *testing.T) {
	e, a, g, id := sweepSetup(t)
	ctx := context.Background()
	e.srv.SweepOverview(ctx)
	c, err := e.store.OverviewCache(id)
	if err != nil || decodeSnap(c.Body) == nil || len(decodeSnap(c.Body).Apps) != 1 {
		t.Fatalf("the sweep stored no read: %+v %v", c, err)
	}
	keys := "/installs/" + id + "/keys"
	if bellLit(a, keys) || bellLit(a, "/account") {
		t.Fatal("the bell is lit for an app whose address answers")
	}

	setAnswering(e, g, false)
	e.clock.Advance(overviewSweepEvery)
	e.srv.SweepOverview(ctx)
	if !bellLit(a, keys) || !bellLit(a, "/account") {
		t.Error("after the sweep, the bell is dark for an app whose address is not answering")
	}
	if body := a.do("GET", "/search?q=shop", nil).Body.String(); !strings.Contains(body, "Needs your input") {
		t.Error("search does not say shop needs input")
	}

	setAnswering(e, g, true)
	e.clock.Advance(overviewSweepEvery)
	e.srv.SweepOverview(ctx)
	if bellLit(a, keys) || bellLit(a, "/account") {
		t.Error("after the sweep, the bell stays lit for an app that answers again")
	}

	// A read still fresh is not read again.
	hits := g.hits.Load()
	e.srv.SweepOverview(ctx)
	if g.hits.Load() != hits {
		t.Error("the sweep read a stack whose read is fresh")
	}
}

// A page that reads the apps live writes them into the stored read, so
// the bell agrees with it at once, sweep or not.
func TestLiveAppsLightTheBell(t *testing.T) {
	e, a, g, id := sweepSetup(t)
	e.srv.SweepOverview(context.Background())
	keys := "/installs/" + id + "/keys"
	if bellLit(a, keys) || bellLit(a, "/account") {
		t.Fatal("the bell is lit for an app whose address answers")
	}
	setAnswering(e, g, false)
	a.do("GET", "/installs/"+id, nil)
	if !bellLit(a, keys) || !bellLit(a, "/account") {
		t.Error("the Overview shows Needs your input and the bell stays dark")
	}
	setAnswering(e, g, true)
	a.do("GET", "/installs/"+id+"/apps", nil)
	if bellLit(a, keys) || bellLit(a, "/account") {
		t.Error("the Apps page shows Running and the bell stays lit")
	}
}

// Each sweep reads at most overviewSweepStacks stacks, those read longest
// ago first (never read before all), grouped by team.
func TestOverviewSweepPick(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var ins []Install
	tried := map[string]time.Time{}
	for i := range overviewSweepStacks + 5 {
		in := Install{ID: fmt.Sprintf("s%02d", i), TeamID: int64(i % 3)}
		ins = append(ins, in)
		tried[in.ID] = now.Add(-time.Duration(i) * time.Minute)
	}
	fresh := Install{ID: "fresh", TeamID: 9}
	ins = append(ins, fresh)
	tried[fresh.ID] = now.Add(-time.Second)
	never := Install{ID: "never", TeamID: 7}
	ins = append(ins, never)

	got := overviewSweepPick(ins, tried, now)
	n := 0
	for _, team := range got {
		n += len(team)
	}
	if n != overviewSweepStacks {
		t.Fatalf("%d stacks picked, want %d", n, overviewSweepStacks)
	}
	if len(got[7]) != 1 || got[9] != nil {
		t.Errorf("the never-read stack is left out or the fresh one is read: %v", got)
	}
	// The longest ago go first: the newest stale ones wait.
	for _, team := range got {
		for _, in := range team {
			if in.ID == ins[1].ID {
				t.Error("the stack read most recently of the stale ones was picked over older ones")
			}
		}
	}
}
