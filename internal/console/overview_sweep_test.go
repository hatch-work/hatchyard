package console

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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

// The sweep keeps every team's stored apps fresh without anyone opening
// the team overview, so the bell, the team overview and search follow an
// address that stops and starts answering within overviewSweepEvery. It
// reads only the apps and blocks, never a full read.
func TestOverviewSweepRefreshes(t *testing.T) {
	e, a, g, id := sweepSetup(t)
	ctx := context.Background()
	e.clock.Advance(overviewSweepEvery)
	e.srv.SweepOverview(ctx)
	c, err := e.store.OverviewCache(id)
	if err != nil || decodeSnap(c.Body) == nil || len(decodeSnap(c.Body).Apps) != 1 {
		t.Fatalf("the sweep stored no apps: %+v %v", c, err)
	}
	keys := "/installs/" + id + "/keys"
	if bellLit(a, keys) || bellLit(a, "/account") {
		t.Fatal("the bell is lit for an app whose address answers")
	}

	setAnswering(e, g, false)
	e.clock.Advance(overviewSweepEvery)
	g.mu.Lock()
	g.paths = nil
	g.mu.Unlock()
	tried := c.TriedAt
	e.srv.SweepOverview(ctx)
	g.mu.Lock()
	paths := strings.Join(g.paths, " ")
	g.mu.Unlock()
	if paths != "/api/apps /api/bundles" {
		t.Errorf("the sweep asked the gateway for %q, want only the apps and blocks", paths)
	}
	if c, _ := e.store.OverviewCache(id); !c.TriedAt.Equal(tried) {
		t.Error("the sweep made a full read")
	}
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

	// Apps still fresh are not read again.
	hits := g.hits.Load()
	e.srv.SweepOverview(ctx)
	if g.hits.Load() != hits {
		t.Error("the sweep read a stack whose apps are fresh")
	}
}

// A stack never read gets its apps from the sweep, so its bell works; the
// team overview still reads it in full when someone opens it.
func TestOverviewSweepNeverRead(t *testing.T) {
	e, a, g, id := sweepSetup(t)
	if _, err := e.store.db.Exec(`DELETE FROM overview_cache WHERE install_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	setAnswering(e, g, false)
	e.srv.SweepOverview(context.Background())
	c, err := e.store.OverviewCache(id)
	if err != nil || decodeSnap(c.Body) == nil || len(decodeSnap(c.Body).Apps) != 1 || !c.ReadAt.IsZero() {
		t.Fatalf("the sweep stored no apps for a stack never read: %+v %v", c, err)
	}
	if !bellLit(a, "/installs/"+id+"/keys") {
		t.Error("the bell is dark for a stack never read whose app is not answering")
	}
	a.do("GET", "/workspaces", nil)
	if c, _ := e.store.OverviewCache(id); c.ReadAt.IsZero() {
		t.Error("the team overview did not read the stack in full")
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

// Each sweep reads the apps of every stack whose apps are older than
// overviewFresh (never read ones too); fresh ones wait, and so do parked
// servers.
func TestOverviewSweepPick(t *testing.T) {
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var ins []Install
	at := map[string]time.Time{}
	for i := range 300 {
		in := Install{ID: fmt.Sprintf("s%03d", i), TeamID: int64(i % 3)}
		ins = append(ins, in)
		at[in.ID] = now.Add(-overviewFresh - time.Duration(i)*time.Minute)
	}
	fresh := Install{ID: "fresh", TeamID: 9}
	ins = append(ins, fresh)
	at[fresh.ID] = now.Add(-time.Second)
	never := Install{ID: "never", TeamID: 7}
	ins = append(ins, never)
	parked := Install{ID: "parked", TeamID: 8}
	ins = append(ins, parked)

	got := overviewSweepPick(ins, at, map[string]bool{parked.ID: true}, now)
	if len(got) != 301 {
		t.Fatalf("%d stacks picked, want 301", len(got))
	}
	for _, in := range got {
		if in.ID == fresh.ID || in.ID == parked.ID {
			t.Errorf("%s was picked", in.ID)
		}
	}
}

// A full read that began before a page or the sweep wrote newer apps
// keeps those apps; one that began after replaces them. Older apps never
// replace newer ones.
func TestOverviewAppsNewestWins(t *testing.T) {
	e, _, _, id := sweepSetup(t)
	st := e.store
	t0 := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	snapOf := func(state string, at time.Time) string {
		b, _ := json.Marshal(stackSnap{Apps: []snapApp{{Name: "shop", State: state}}, Repos: []snapRepo{{Name: "r-" + state}}, AppsAt: at.UnixNano()})
		return string(b)
	}
	appsOf := func(state string, at time.Time) overviewLive {
		return overviewLive{Apps: []snapApp{{Name: "shop", State: state}}, At: at}
	}
	stored := func() *stackSnap {
		c, err := st.OverviewCache(id)
		if err != nil {
			t.Fatal(err)
		}
		return decodeSnap(c.Body)
	}
	if err := st.PutOverviewRead(id, snapOf("running", t0), t0); err != nil {
		t.Fatal(err)
	}
	// A page writes newer apps at t2.
	if ok, err := st.PutOverviewApps(id, appsOf("stopped", t0.Add(2*time.Second))); err != nil || !ok {
		t.Fatalf("newer apps not written: %v %v", ok, err)
	}
	// A full read begun at t1 ends after: its apps are older.
	if err := st.PutOverviewRead(id, snapOf("running", t0.Add(time.Second)), t0.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if sn := stored(); sn.Apps[0].State != "stopped" || sn.Repos[0].Name != "r-running" {
		t.Errorf("an older full read replaced newer apps, or its other parts were dropped: %+v", sn)
	}
	// Older apps from a page are refused.
	if ok, _ := st.PutOverviewApps(id, appsOf("running", t0.Add(time.Second))); ok {
		t.Error("older apps replaced newer ones")
	}
	// A full read begun later wins.
	if err := st.PutOverviewRead(id, snapOf("running", t0.Add(4*time.Second)), t0.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if sn := stored(); sn.Apps[0].State != "running" {
		t.Errorf("a newer full read kept older apps: %+v", sn.Apps)
	}

	// Blocks the same way: the sweep's newer blocks outlive an older full
	// read, and a full read that could not read them keeps them.
	live := appsOf("running", t0.Add(7*time.Second))
	live.Bundles, live.BundlesRead = []string{"gitea", "jenkins"}, true
	if _, err := st.PutOverviewApps(id, live); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(stackSnap{Bundles: []string{"gitea"}, BundlesAt: t0.Add(6 * time.Second).UnixNano()})
	if err := st.PutOverviewRead(id, string(b), t0.Add(8*time.Second)); err != nil {
		t.Fatal(err)
	}
	if sn := stored(); strings.Join(sn.Bundles, ",") != "gitea,jenkins" {
		t.Errorf("an older full read replaced newer blocks: %v", sn.Bundles)
	}
}

// A stack that does not answer the sweep is tried again after 1, 2, 4, ...
// sweeps, up to overviewSweepBackoffMax; a good read resets the gap.
func TestOverviewSweepBacksOff(t *testing.T) {
	e, _, g, _ := sweepSetup(t)
	ctx := context.Background()
	round := func() bool {
		e.clock.Advance(overviewSweepEvery)
		before := g.hits.Load()
		e.srv.SweepOverview(ctx)
		return g.hits.Load() != before
	}
	down := func(status int) {
		g.mu.Lock()
		g.down = status
		g.mu.Unlock()
	}
	down(http.StatusBadGateway)
	var got []bool
	for range 8 {
		got = append(got, round())
	}
	if want := []bool{true, true, false, true, false, false, false, true}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("tries over 8 sweeps: %v, want %v", got, want)
	}
	down(0)
	n := 0
	for !round() {
		n++
	}
	if n != overviewSweepGap(4)-1 {
		t.Errorf("waited %d sweeps after the fourth failure, want %d", n, overviewSweepGap(4)-1)
	}
	// The good read reset the gap.
	down(http.StatusBadGateway)
	if first, second := round(), round(); !first || !second {
		t.Error("after a good read, a stack that fails is not tried the next sweep")
	}
	if most := int(overviewSweepBackoffMax / overviewSweepEvery); overviewSweepGap(30) != most || overviewSweepGap(1) != 1 {
		t.Errorf("gaps: %d after 1, %d after 30, want 1 and %d", overviewSweepGap(1), overviewSweepGap(30), most)
	}
}

// The sweep has slots of its own: with all of them taken, the team
// overview still reads its stacks.
func TestOverviewSweepOwnSlots(t *testing.T) {
	e, a, _, id := sweepSetup(t)
	for range overviewSweepParallel {
		e.srv.sweep.slots <- struct{}{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.clock.Advance(overviewSweepEvery)
	go func() {
		defer close(done)
		e.srv.SweepOverview(ctx) // waits for a slot
	}()
	a.do("GET", "/workspaces", nil)
	if c, _ := e.store.OverviewCache(id); !c.ReadAt.Equal(e.clock.Now()) {
		t.Errorf("the team overview did not read the stack while the sweep was full: read %v, now %v", c.ReadAt, e.clock.Now())
	}
	cancel()
	<-done
	for range overviewSweepParallel {
		<-e.srv.sweep.slots
	}
}

// A block installed with nobody opening the team overview reaches the
// go-live strip within one sweep.
func TestOverviewSweepReadsBlocks(t *testing.T) {
	e, a, g, id := sweepSetup(t)
	e.clock.Advance(overviewSweepEvery)
	a.do("GET", "/workspaces", nil) // a full read: gitea and plane
	page := "/installs/" + id
	if !strings.Contains(a.do("GET", page, nil).Body.String(), "/market#tool-jenkins") {
		t.Fatal("the strip does not offer to add Jenkins before it is installed")
	}
	g.mu.Lock()
	g.bundles = append(g.bundles, gateway.Bundle{Name: "jenkins", Revision: 1})
	g.mu.Unlock()
	e.clock.Advance(overviewSweepEvery)
	e.srv.SweepOverview(context.Background())
	if strings.Contains(a.do("GET", page, nil).Body.String(), "/market#tool-jenkins") {
		t.Error("after a sweep, the strip still offers to add Jenkins")
	}
}
