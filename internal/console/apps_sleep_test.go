package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// sleepyApp installs Umami (which brings PostgreSQL along) as the team's
// admin and leaves it sleeping on a gateway that reports sleep; it returns
// the app's id and page.
func sleepyApp(t *testing.T, f *appTeam, name string) (string, string) {
	t.Helper()
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"umami"}, "name": {name}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	f.g.mu.Lock()
	for i := range f.g.apps {
		if f.g.apps[i].ID == appID {
			a := &f.g.apps[i]
			a.State, a.Placed, a.Sleep, a.SleepSource = "sleeping", true, "30m", "recipe"
		}
	}
	for i := range f.g.requests {
		f.g.requests[i].State = "done"
	}
	f.g.mu.Unlock()
	return appID, "/installs/" + f.adminIn + "/apps/" + appID
}

func (g *fakeGateway) changeApp(id string, change func(a *gateway.App)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.apps {
		if g.apps[i].ID == id {
			change(&g.apps[i])
		}
	}
}

// hiddenWords are how we run the service, which a customer never reads:
// an app sleeping or waking, a database shared with other apps or one of
// its own.
var hiddenWords = []string{"Sleeping", "Waking", "sleeping", "waking", "Sleeps after", "Always on", "wakes it",
	"shared PostgreSQL", "Shared database", "shared on this server", "Its own", "its own PostgreSQL", "login locked"}

// noHiddenWords fails when a page says how we run the service.
func noHiddenWords(t *testing.T, what, body string) {
	t.Helper()
	for _, bad := range hiddenWords {
		if strings.Contains(body, bad) {
			t.Errorf("%s says %q", what, bad)
		}
	}
}

// A sleeping or waking app is, to the customer, a running app: "Running"
// in the good tone on its page, in the apps list, on the server's page and
// on the map, for every member, and nothing says it sleeps. Waking is
// automatic: there is no button and no route for it, and no setting to
// change when it sleeps.
func TestSleepingAndWakingShowAsRunning(t *testing.T) {
	for _, state := range []string{"sleeping", "waking"} {
		t.Run(state, func(t *testing.T) {
			f := newAppTeam(t)
			appID, path := sleepyApp(t, f, "stats")
			f.g.changeApp(appID, func(a *gateway.App) {
				a.State = state
				a.Dependencies = []gateway.AppDependency{{As: "db", Recipe: "postgres", Shared: true, Instance: "postgres"}}
			})
			running := `<span class="st st-run"><span class="dot" aria-hidden="true"></span>Running</span>`
			for who, b := range map[string]*browser{"admin": f.admin, "contributor": f.con} {
				body := b.do("GET", path, nil).Body.String()
				for _, want := range []string{running} {
					if !strings.Contains(body, want) {
						t.Errorf("%s: the app page lacks %q", who, want)
					}
				}
				noHiddenWords(t, who+"'s app page", body)
				for _, bad := range []string{"Wake", "/wake", "/sleep", "<dt>Sleep</dt>"} {
					if strings.Contains(body, bad) {
						t.Errorf("%s: the app page shows %q", who, bad)
					}
				}
			}
			for p, running := range map[string]string{"/installs/" + f.adminIn + "/apps": `<span class="st st-run"><span class="dot" aria-hidden="true"></span>Running</span>`,
				"/installs/" + f.adminIn: `<span class="st st-run"><span class="dot" aria-hidden="true"></span>Running</span>`} {
				body := f.admin.do("GET", p, nil).Body.String()
				if !strings.Contains(body, running) {
					t.Errorf("%s does not say Running in the good tone", p)
				}
				noHiddenWords(t, p, body)
			}
			m := f.admin.do("GET", "/installs/"+f.adminIn+"/apps?view=fit", nil).Body.String()
			if !strings.Contains(m, "stats · Running") {
				t.Error("the map does not show the app running")
			}
			noHiddenWords(t, "the map", m)
			// No route wakes an app or sets its sleep.
			tok := f.admin.csrf(path)
			for _, p := range []string{path + "/wake", path + "/sleep"} {
				if rec := f.admin.do("POST", p, url.Values{"csrf": {tok}, "sleep": {"never"}}); rec.Code < 400 {
					t.Errorf("POST %s: %d", p, rec.Code)
				}
			}
		})
	}
}

// The Overview counts sleeping and waking apps as running, with no part
// of their own, and says nothing of sleep.
func TestOverviewCountsSleepingAsRunning(t *testing.T) {
	f := newAppTeam(t)
	appID, _ := sleepyApp(t, f, "stats")
	_, _ = sleepyApp(t, f, "blog")
	for i := range f.g.apps {
		if f.g.apps[i].ID != appID {
			f.g.changeApp(f.g.apps[i].ID, func(a *gateway.App) { a.State = "waking" })
		}
	}
	body := f.admin.do("GET", "/workspaces", nil).Body.String()
	if !strings.Contains(body, `aria-label="App health: 2 running, 0 setting up, 0 needs your input, of 2 apps."`) {
		t.Errorf("the ring does not count them as running: %s", body)
	}
	noHiddenWords(t, "the overview", body)
	// The ring itself: three parts always, sleeping and waking in Running.
	segs := appHealthShown(shownCounts(map[string]int{"running": 1, "sleeping": 1, "waking": 2, "installing": 1}))
	if len(segs) != 3 || segs[0].Count != 4 || segs[1].Count != 1 {
		t.Errorf("ring %+v", segs)
	}
	if html := string(donut(segs)); strings.Contains(html, "Sleeping") || strings.Contains(html, "moon") || !strings.Contains(html, ">5</text>") {
		t.Errorf("ring %s", html)
	}
}

// shownState is the one place sleeping and waking become running; the
// tone and the label follow it, and the template runner keeps the
// gateway's states.
func TestShownState(t *testing.T) {
	for in, want := range map[string]string{"sleeping": "running", "waking": "running", "running": "running",
		"needs-setup": "needs-input", "failed": "setting-up", "": ""} {
		if got := shownState(in); got != want {
			t.Errorf("shownState(%q) = %q, want %q", in, got, want)
		}
	}
	for _, st := range []string{"sleeping", "waking"} {
		if shownTone(st) != "ok" || stateLabel(st) != "Running" || appWords(st) != "Running" {
			t.Errorf("%s: tone %q, label %q, words %q", st, shownTone(st), stateLabel(st), appWords(st))
		}
		if !appUp(st) {
			t.Errorf("appUp(%q) is false", st)
		}
	}
}

// The stack map shows a dependency as what the app uses, never shared or
// its own, and with a sleeping or waking app every box is running: a
// shared database never shows down because its app sleeps.
func TestStackMapDepsOfASleepingApp(t *testing.T) {
	for _, state := range []string{"sleeping", "waking"} {
		in := mapFixture()
		in.Apps[0].Deps = []mapDepIn{{As: "db", Title: "PostgreSQL"}, {As: "cache", Title: "Valkey"}}
		in.Apps[0].App.State, in.Apps[0].App.Sleep = state, "30m"
		m := buildStackMap(in)
		app := nodeNamed(m, "chat")
		if app == nil || app.State != "Running" || app.Tone != "ok" {
			t.Fatalf("%s app node %+v", state, app)
		}
		if !strings.Contains(strings.Join(app.Links, "\n"), "Uses PostgreSQL (db)") {
			t.Errorf("%s: app links %q", state, app.Links)
		}
		for _, name := range []string{"PostgreSQL", "Valkey"} {
			n := nodeNamed(m, name)
			if n == nil {
				t.Fatalf("no %s box", name)
			}
			if n.State != "Running" || n.Tone != "ok" || n.Note != "" {
				t.Errorf("%s %s: state %q tone %q note %q", state, name, n.State, n.Tone, n.Note)
			}
		}
		for _, n := range m.Nodes {
			noHiddenWords(t, n.Name+" on the map", n.Role+n.TitleText+n.Note+n.State+strings.Join(n.Links, " "))
			for _, bad := range []string{"droplet", "bundle", "shared", "alone"} {
				if strings.Contains(strings.ToLower(n.Role+n.TitleText+strings.Join(n.Links, " ")), bad) {
					t.Errorf("%s says %q", n.Name, bad)
				}
			}
		}
	}
}

// The Marketing kit's preview shows its apps' databases as plain
// PostgreSQL boxes: nothing about shared or its own.
func TestTemplatePreviewDepsArePlain(t *testing.T) {
	e := newInstallEnv(t)
	m := templatePreview(e.srv.tmpls["marketing-kit"], e.srv.recipes, map[string]bool{}, true, previewCounts)
	n := 0
	for _, d := range m.Nodes {
		if d.Kind == "dep" && d.Name == "PostgreSQL" {
			n++
			if d.Note != "" {
				t.Errorf("%s: note %q", d.Key, d.Note)
			}
			noHiddenWords(t, d.Key, d.TitleText+d.Role)
		}
	}
	if n == 0 {
		t.Fatal("no PostgreSQL in the Marketing kit preview")
	}
}
