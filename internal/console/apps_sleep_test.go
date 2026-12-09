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

const sleepLine = "Sleeping since it had no visits for 30 minutes. The next visit wakes it in a few seconds."

// A sleeping app says so plainly, in a neutral tone, on its page and in
// the apps list, to every member. Waking is automatic: there is no button
// and no route for it, and no setting to change when it sleeps.
func TestSleepingAppPage(t *testing.T) {
	f := newAppTeam(t)
	appID, path := sleepyApp(t, f, "stats")
	for who, b := range map[string]*browser{"admin": f.admin, "contributor": f.con} {
		body := b.do("GET", path, nil).Body.String()
		for _, want := range []string{
			`<span class="pill pill-neutral">Sleeping</span>`, "<strong>Sleeping</strong>", sleepLine,
			"<dt>Sleep</dt><dd>Sleeps after 30 minutes without visits</dd>",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: the app page lacks %q", who, want)
			}
		}
		for _, bad := range []string{"Wake", "/wake", "/sleep", "recipe&#39;s setting", "set for this app"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s: the app page shows %q", who, bad)
			}
		}
	}
	list := f.admin.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String()
	if !strings.Contains(list, `<span class="pill pill-neutral">Sleeping</span>`) {
		t.Error("the apps list does not say Sleeping in a neutral tone")
	}
	// No route wakes an app or sets its sleep.
	tok := f.admin.csrf(path)
	for _, p := range []string{path + "/wake", path + "/sleep"} {
		if rec := f.admin.do("POST", p, url.Values{"csrf": {tok}, "sleep": {"never"}}); rec.Code < 400 {
			t.Errorf("POST %s: %d", p, rec.Code)
		}
	}
	// Other values, read only.
	f.g.changeApp(appID, func(a *gateway.App) { a.Sleep, a.SleepSource = "4h", "app" })
	if body := f.admin.do("GET", path, nil).Body.String(); !strings.Contains(body, "Sleeping since it had no visits for 4 hours.") ||
		!strings.Contains(body, "Sleeps after 4 hours without visits") {
		t.Error("an app's 4 hours are not shown")
	}
	f.g.changeApp(appID, func(a *gateway.App) { a.State, a.Sleep = "running", "never" })
	body := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, "<dt>Sleep</dt><dd>Always on</dd>") || strings.Contains(body, "Sleeping") {
		t.Error("an app that never sleeps is not shown as always on")
	}
}

// A gateway that does not report sleep (an older one): the console says
// nothing about sleep.
func TestOldGatewayShowsNothingAboutSleep(t *testing.T) {
	f := newAppTeam(t)
	appID, path := sleepyApp(t, f, "stats")
	f.g.changeApp(appID, func(a *gateway.App) { a.State, a.Sleep, a.SleepSource = "running", "", "" })
	body := f.admin.do("GET", path, nil).Body.String()
	for _, bad := range []string{"Sleep", "sleep", "without visits", "Always on"} {
		if strings.Contains(body, bad) {
			t.Errorf("an older gateway's app page shows %q", bad)
		}
	}
}

// The app page says whether each database the app's recipe brings is a
// database on the server's shared one or its own.
func TestAppPageDatabaseLine(t *testing.T) {
	f := newAppTeam(t)
	_, path := sleepyApp(t, f, "stats")
	body := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, "<dt>PostgreSQL</dt><dd>Shared database on this server</dd>") {
		t.Errorf("no shared database line: %s", body)
	}
	rec := *f.e.srv.recipes["umami"]
	rec.Requires = append(rec.Requires[:0:0], rec.Requires...)
	rec.Requires[0].Dedicated = true
	f.e.srv.recipes["umami"] = &rec
	body = f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, "<dt>PostgreSQL</dt><dd>Its own database</dd>") || strings.Contains(body, "Shared database") {
		t.Error("no own database line for a dedicated one")
	}
}

func TestDepWords(t *testing.T) {
	e := newInstallEnv(t)
	for _, c := range []struct {
		recipe    string
		dedicated bool
		shared    bool
		words     string
	}{
		{"postgres", false, true, "Shared database on this server"},
		{"mysql", false, true, "Shared database on this server"},
		{"postgres", true, false, "Its own database"},
		{"immich-postgres", false, false, "Its own database"},
		{"valkey", false, false, "Its own database"},
		{"ghost", false, false, "Its own Ghost"},
	} {
		shared, words := e.srv.depWords(c.recipe, c.dedicated)
		if shared != c.shared || words != c.words {
			t.Errorf("%s dedicated=%v: %v %q", c.recipe, c.dedicated, shared, words)
		}
	}
}

func TestSleepWords(t *testing.T) {
	for in, want := range map[string]string{"30m": "30 minutes", "1h": "1 hour", "4h": "4 hours", "1h30m": "1 hour 30 minutes",
		"15m": "15 minutes", "24h": "24 hours", "never": "", "bogus": ""} {
		if got := sleepWords(in); got != want {
			t.Errorf("sleepWords(%q) = %q, want %q", in, got, want)
		}
	}
}

// The Overview ring counts sleeping apps as healthy, in a part of their
// own, and appTone keeps them neutral.
func TestSleepingIsCalm(t *testing.T) {
	if appTone("sleeping") != "neutral" {
		t.Errorf("appTone(sleeping) = %q", appTone("sleeping"))
	}
	segs := appHealth(map[string]int{"running": 1, "sleeping": 1, "installing": 2})
	html := string(donut(segs))
	for _, want := range []string{"<title>Sleeping: 1 app</title>", "1 sleeping", ">50%</text>", `<use href="#i-moon"/>`} {
		if !strings.Contains(html, want) {
			t.Errorf("the ring lacks %q: %s", want, html)
		}
	}
	// No sleeping apps: no part of its own, as before.
	if html := string(donut(appHealth(map[string]int{"running": 1}))); strings.Contains(html, "Sleeping") {
		t.Error("an empty Sleeping part is listed")
	}
}

// The stack map marks each dependency as shared on the server or the
// app's own, on the box and in its hover, and a sleeping app is calm.
func TestStackMapSharedDeps(t *testing.T) {
	in := mapFixture()
	in.Apps[0].Deps = []mapDepIn{{As: "db", Title: "PostgreSQL", Shared: true, Words: "Shared database on this server"},
		{As: "cache", Title: "Valkey", Words: "Its own Valkey"}}
	in.Apps[0].App.State, in.Apps[0].App.Sleep = "sleeping", "30m"
	m := buildStackMap(in)
	db, cache := nodeNamed(m, "PostgreSQL"), nodeNamed(m, "Valkey")
	if db == nil || cache == nil {
		t.Fatal("no dependency boxes")
	}
	if db.Note != "shared on this server" || !strings.Contains(db.TitleText, "\nShared database on this server") {
		t.Errorf("shared database: note %q, hover %q", db.Note, db.TitleText)
	}
	if cache.Note != "its own" || !strings.Contains(cache.TitleText, "\nIts own Valkey") {
		t.Errorf("own cache: note %q, hover %q", cache.Note, cache.TitleText)
	}
	if !strings.Contains(db.Role, "shared") || strings.Contains(db.Role, "for it alone") {
		t.Errorf("shared database role %q", db.Role)
	}
	app := nodeNamed(m, "chat")
	if app == nil || app.State != "sleeping" || app.Tone != "neutral" {
		t.Fatalf("sleeping app node %+v", app)
	}
	for _, bad := range []string{"droplet", "bundle"} {
		for _, n := range m.Nodes {
			if strings.Contains(strings.ToLower(n.Role+n.TitleText+strings.Join(n.Links, " ")), bad) {
				t.Errorf("%s says %q", n.Name, bad)
			}
		}
	}
}

// The map page reads shared or own from the app's recipe.
func TestStackMapPageSharedDep(t *testing.T) {
	f := newAppTeam(t)
	sleepyApp(t, f, "stats")
	body := f.admin.do("GET", "/installs/"+f.adminIn+"/map", nil).Body.String()
	if !strings.Contains(body, "shared on this server") || !strings.Contains(body, "Shared database on this server") {
		t.Error("the map does not say the database is shared")
	}
}

// The Marketing kit's preview shows its apps' databases as shared ones.
func TestTemplatePreviewSharedDeps(t *testing.T) {
	e := newInstallEnv(t)
	m := templatePreview(e.srv.tmpls["marketing-kit"], e.srv.recipes, map[string]bool{}, true, previewCounts)
	shared := 0
	for _, n := range m.Nodes {
		if n.Kind == "dep" && n.Name == "PostgreSQL" {
			shared++
			if n.Note != "shared on this server" || !strings.Contains(n.TitleText, "Shared database on this server") {
				t.Errorf("%s: note %q, hover %q", n.Key, n.Note, n.TitleText)
			}
		}
	}
	if shared == 0 {
		t.Fatal("no PostgreSQL in the Marketing kit preview")
	}
}

// While an app sleeps, its own database sleeps with it, but the shared
// one keeps running for the server's other apps.
func TestStackMapSharedDepNeverSleeps(t *testing.T) {
	in := mapFixture()
	in.Apps[0].App.State, in.Apps[0].App.Sleep = "sleeping", "30m"
	in.Apps[0].Deps = []mapDepIn{{As: "db", Title: "PostgreSQL", Shared: true, Words: "Shared database on this server"},
		{As: "search", Title: "MySQL", Words: "Its own database"}}
	m := buildStackMap(in)
	shared, own := nodeNamed(m, "PostgreSQL"), nodeNamed(m, "MySQL")
	if shared == nil || own == nil {
		t.Fatal("no dependency boxes")
	}
	if shared.State == "sleeping" || strings.Contains(shared.TitleText, "sleeping") {
		t.Errorf("the shared database sleeps with its app: %q %q", shared.State, shared.TitleText)
	}
	if shared.State != "running" || shared.Tone != "ok" {
		t.Errorf("shared database state %q %q, want running ok", shared.State, shared.Tone)
	}
	if own.State != "sleeping" || own.Tone != "neutral" {
		t.Errorf("own database state %q %q, want it to sleep with its app", own.State, own.Tone)
	}
}
