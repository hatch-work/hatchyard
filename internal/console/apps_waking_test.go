package console

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// A waking app (starting after a visit) is treated like a sleeping one: a
// neutral "Waking up" label, up for the template runner, healthy on the
// Overview ring, and "waking" on the map, with its shared database running.
func TestWakingIsLikeSleeping(t *testing.T) {
	if got := stateLabel("waking"); got != "Waking up" {
		t.Errorf("stateLabel(waking) = %q", got)
	}
	if appTone("waking") != "neutral" {
		t.Errorf("appTone(waking) = %q", appTone("waking"))
	}
	if !appUp("waking") {
		t.Error("appUp(waking) is false")
	}
	src := gateway.App{ID: strings.Repeat("1", 32), Name: "listmonk", State: "waking", Outputs: []string{"api_token"}}
	a := gateway.App{ID: strings.Repeat("2", 32), Name: "postiz", Wires: []gateway.AppWire{{To: "listmonk.token", From: src.ID, Value: "api_token"}}}
	if res, wait := wiresReady(stackRef{app: a.ID}, a, []gateway.App{src, a}); wait {
		t.Errorf("a waking source holds the app back: %+v", res)
	}
	segs := appHealth(map[string]int{"running": 1, "sleeping": 1, "waking": 2})
	if len(segs) != 5 || segs[1].Count != 0 || segs[4].Count != 3 {
		t.Errorf("ring %+v", segs)
	}
	if out := string(donut(segs)); !strings.Contains(out, ">100%</text>") {
		t.Errorf("waking apps are not healthy on the ring: %s", out)
	}
	in := mapFixture()
	in.Apps[0].App.State = "waking"
	in.Apps[0].Deps = []mapDepIn{{As: "db", Title: "PostgreSQL", Shared: true, Words: "Shared database on this server"}}
	m := buildStackMap(in)
	if app := nodeNamed(m, "chat"); app == nil || app.State != "waking" || app.Tone != "neutral" {
		t.Errorf("waking app node %+v", app)
	}
	if db := nodeNamed(m, "PostgreSQL"); db == nil || db.State != "running" {
		t.Errorf("shared database of a waking app: %+v", db)
	}
}
