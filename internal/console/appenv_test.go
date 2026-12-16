package console

import (
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// envSecretValue is a secret's value the fake holds: never on a page.
const envSecretValue = "sk_live_NEVER_SHOWN_0123456789"

// envApp puts a running app made from the website template (one built
// component, web) on f's workspace, recorded as the team's, with an
// environment at version 3 that its last restart used at version 2: a
// plain SITE_TITLE, a secret STRIPE_SECRET_KEY with a value, and a secret
// SENTRY_DSN still without one. It returns the app's id and its
// Environment page.
func envApp(t *testing.T, f *appTeam) (string, string) {
	t.Helper()
	id := hex32("e")
	f.g.mu.Lock()
	f.g.apps = append(f.g.apps, gateway.App{ID: id, Name: "shop", Template: "website", State: "running", CreatedBy: "console:boss@example.test",
		Hosts: []string{"shop.example.com"}, Credentials: []string{}})
	f.g.mu.Unlock()
	in := installOf(t, f)
	fp, ok := f.e.srv.keyFingerprint(in)
	if !ok {
		t.Fatal("no key")
	}
	if err := f.e.store.InsertStackApp(stackApp{TeamID: in.TeamID, StackID: in.InstallID, AppID: id, URL: in.URL, KeySHA256: fp,
		AppName: "shop", CreatedBy: f.adminID, CreatedAt: f.e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	set := f.e.clock.Now().Add(-3 * 24 * time.Hour)
	f.g.setEnv(gateway.AppEnv{App: id, Component: "web", SavedVersion: 3, WrittenVersion: 3, RestartedVersion: 2, ReadOK: true, State: gateway.EnvStateOK,
		Reserved: []string{"PATH", "HOME", "HOSTNAME", "DATABASE_URL"},
		Vars: []gateway.EnvVar{
			{Name: "SITE_TITLE", Value: "<b>Hi</b>", HasValue: true, SetAt: set, SetBy: "console:boss@example.test"},
			{Name: "STRIPE_SECRET_KEY", Secret: true, HasValue: true, SetAt: set, SetBy: "console:ana.lopez@example.test"},
			{Name: "SENTRY_DSN", Secret: true},
		}}, map[string]string{"STRIPE_SECRET_KEY": envSecretValue})
	return id, "/installs/" + f.adminIn + "/apps/" + id + "/env"
}

// envPatches is a copy of the PATCHes the fake got.
func (g *fakeGateway) envPatches() []fakeEnvPatch {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.env.patches)
}

// envPost posts the Environment form of path as b: the current rows as
// the page drew them (0 SITE_TITLE, 1 STRIPE_SECRET_KEY, 2 SENTRY_DSN),
// changed by change, plus the new rows in it.
func envPost(b *browser, path string, change url.Values) *httpResult {
	form := url.Values{"csrf": {b.csrf(path)}, "component": {"web"}, "base": {"3"}, "rows": {"6"},
		"was.0": {"SITE_TITLE"}, "value.0": {"<b>Hi</b>"},
		"was.1": {"STRIPE_SECRET_KEY"}, "secret.1": {"on"},
		"was.2": {"SENTRY_DSN"}, "secret.2": {"on"}}
	for k, v := range change {
		if len(v) == 0 {
			form.Del(k)
		} else {
			form[k] = v
		}
	}
	rec := b.do("POST", path, form)
	return &httpResult{code: rec.Code, body: rec.Body.String(), loc: rec.Header().Get("Location")}
}

// The page lists the names, the plain values escaped and the secrets'
// states, never a secret's value; the form carries the model's limits and
// words; the state line offers Restart now.
func TestEnvPageShowsNoSecret(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	rec := f.admin.do("GET", path, nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("page: %d %s", rec.Code, body)
	}
	assertCustomerPage(t, path, body, "SITE_TITLE", "STRIPE_SECRET_KEY", "Secret · set 3 days ago by Ana Lopez",
		"Needs a value", "Saved version 3 · last restart used version 2", "Restart now", envNote)
	if strings.Contains(body, envSecretValue) || strings.Contains(body, "<b>Hi</b>") {
		t.Fatal("the page shows a secret or an unescaped value")
	}
	for _, want := range []string{`value="&lt;b&gt;Hi&lt;/b&gt;"`, `data-env-words="` + strings.Join(gateway.SecretKeyWords, " ") + `"`, `data-env-max-vars="200"`,
		`data-env-max-name="128"`, `data-env-prefixes="KUBERNETES_ HATCHYARD_"`, `data-env-shown-len="40"`,
		`data-env-reserved="` + strings.Join(gateway.EnvReservedNames, " "), ` DATABASE_URL"`,
		`data-env-name-texts="{&#34;bad&#34;:`,
		`action="/installs/` + f.adminIn + `/apps/` + id + `/restart"`, `name="from" value="env"`, `name="base" value="3"`, `name="rows" value="6"`,
		`type="password" autocomplete="new-password"`, `src="/static/env.js?v=`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	// A browser fills a saved console password into a password field
	// unless it is marked new-password; nothing sends a value twice.
	for _, bad := range []string{`type="password" autocomplete="off"`, `name="orig.`} {
		if strings.Contains(body, bad) {
			t.Errorf("the page has %s", bad)
		}
	}
	for _, pw := range regexp.MustCompile(`<input[^>]*type="password"[^>]*>`).FindAllString(body, -1) {
		if strings.Contains(pw, "value=") {
			t.Errorf("a secret input has a value: %s", pw)
		}
	}
	// The app's own page links here.
	if app := f.admin.do("GET", "/installs/"+f.adminIn+"/apps/"+id, nil).Body.String(); !strings.Contains(app, `href="`+path+`"`) {
		t.Error("the app page has no link to its Environment")
	}
}

// An app from no template has no Environment.
func TestEnvNoneForRecipeApps(t *testing.T) {
	f := newAppTeam(t)
	appID, appPath := controlApp(t, f, "uptime-kuma", "crm", "running")
	if page := f.admin.do("GET", appPath, nil).Body.String(); strings.Contains(page, "/env\"") {
		t.Error("a recipe app links to an Environment")
	}
	if rec := f.admin.do("GET", appPath+"/env", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("recipe app env page: %d", rec.Code)
	}
	rec := f.admin.do("POST", appPath+"/env", url.Values{"csrf": {f.admin.csrf(appPath)}, "component": {"web"}, "base": {"0"}, "rows": {"0"}})
	if rec.Code != http.StatusNotFound || len(f.g.envPatches()) != 0 {
		t.Fatalf("recipe app save: %d", rec.Code)
	}
	_ = appID
}

// A save sends only what changed, a secret's value only when typed, and
// the version the page showed; it is audited by names only.
func TestEnvSaveSendsOnlyChanges(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	res := envPost(f.admin, path, url.Values{"value.0": {"Shop"}, "name.3": {"API_TOKEN"}, "value.3": {"tok-123"}, "secret.3": {"on"},
		"name.4": {"PUBLIC_URL"}, "value.4": {"https://shop.example.com"}})
	if res.code != http.StatusSeeOther || res.loc != path+"?done=saved" {
		t.Fatalf("save: %d %q %s", res.code, res.loc, res.body)
	}
	ps := f.g.envPatches()
	if len(ps) != 1 {
		t.Fatalf("%d patches", len(ps))
	}
	p := ps[0].Patch
	if ps[0].App != id || ps[0].Component != "web" || p.BaseVersion != 3 || len(p.Set) != 3 || len(p.Remove) != 0 || p.RequestedBy != "console:boss@example.test" {
		t.Fatalf("patch: %+v", ps[0])
	}
	if c := p.Set["SITE_TITLE"]; c.Value == nil || *c.Value != "Shop" || c.Secret != nil {
		t.Errorf("SITE_TITLE: %+v", c)
	}
	if c := p.Set["API_TOKEN"]; c.Value == nil || *c.Value != "tok-123" || c.Secret == nil || !*c.Secret {
		t.Errorf("API_TOKEN: %+v", c)
	}
	if c := p.Set["PUBLIC_URL"]; c.Value == nil || c.Secret == nil || *c.Secret {
		t.Errorf("PUBLIC_URL: %+v", c)
	}
	after := f.admin.do("GET", res.loc, nil).Body.String()
	assertCustomerPage(t, "after save", after, envSavedText, "API_TOKEN", "Saved version 4")
	if strings.Contains(after, "tok-123") {
		t.Fatal("a new secret's value is on the page")
	}
	var detail string
	if err := f.e.store.db.QueryRow(`SELECT detail FROM audit WHERE action = 'app_env_saved'`).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "API_TOKEN,PUBLIC_URL,SITE_TITLE") || strings.Contains(detail, "tok-123") || strings.Contains(detail, "Shop") {
		t.Fatalf("audit: %q", detail)
	}
	// A new value for a secret, a removal, and nothing else.
	res = envPost(f.admin, path, url.Values{"base": {"4"}, "rows": {"3"}, "value.0": {"Shop"}, "value.1": {"sk_new"}, "remove.2": {"on"}})
	if res.code != http.StatusSeeOther {
		t.Fatalf("second save: %d %s", res.code, res.body)
	}
	p = f.g.envPatches()[1].Patch
	if c := p.Set["STRIPE_SECRET_KEY"]; len(p.Set) != 1 || c.Value == nil || *c.Value != "sk_new" || c.Secret != nil || !slices.Equal(p.Remove, []string{"SENTRY_DSN"}) {
		t.Fatalf("second patch: %+v", p)
	}
	// Nothing changed: nothing sent.
	if res := envPost(f.admin, path, url.Values{"base": {"5"}, "rows": {"2"}, "value.0": {"Shop"}}); res.code != http.StatusSeeOther || len(f.g.envPatches()) != 2 {
		t.Fatalf("no change: %d %d", res.code, len(f.g.envPatches()))
	}
}

// Refused before the gateway is asked: a secret turned plain with no value,
// names the model refuses, a name twice, a value with no name.
func TestEnvSaveRefusedEarly(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	for name, tc := range map[string]struct {
		change url.Values
		want   string
	}{
		"secret to plain":  {url.Values{"secret.1": nil}, "STRIPE_SECRET_KEY is a secret. To make it plain, type its value."},
		"reserved, lower":  {url.Values{"name.3": {"database_url"}}, "database_url is set by Hatchyard for this app"},
		"bad name":         {url.Values{"name.3": {"9lives"}}, "9lives can&#39;t be a name"},
		"reserved by plan": {url.Values{"name.3": {"DATABASE_URL"}}, "DATABASE_URL is set by Hatchyard for this app"},
		"prefix":           {url.Values{"name.3": {"HATCHYARD_X"}}, "HATCHYARD_X starts with HATCHYARD_"},
		"twice":            {url.Values{"name.3": {"NEW_ONE"}, "name.4": {"NEW_ONE"}}, "NEW_ONE is in the list twice"},
		"existing":         {url.Values{"name.3": {"SITE_TITLE"}}, "SITE_TITLE is already in the list"},
		"no name":          {url.Values{"value.3": {"x"}}, "Give each variable a name."},
		"too big":          {url.Values{"name.3": {"BIG"}, "value.3": {strings.Repeat("x", gateway.EnvMaxValueBytes+1)}}, "BIG&#39;s value is larger than 32 KiB."},
	} {
		res := envPost(f.admin, path, tc.change)
		if res.code != http.StatusBadRequest || !strings.Contains(res.body, tc.want) {
			t.Errorf("%s: %d, want %q in the page", name, res.code, tc.want)
		}
	}
	if n := len(f.g.envPatches()); n != 0 {
		t.Fatalf("%d patches reached the gateway", n)
	}
}

// Two people save from the same version and change the same row: the
// second is refused as stale and sees the list as it is now (the first
// person's value), with only its new rows kept and never a secret's value.
func TestEnvSaveStale(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	if res := envPost(f.dev, path, url.Values{"value.0": {"First"}}); res.code != http.StatusSeeOther {
		t.Fatalf("first: %d %s", res.code, res.body)
	}
	res := envPost(f.admin, path, url.Values{"value.0": {"Second"}, "value.1": {"sk_typed"},
		"name.3": {"NEW_ONE"}, "value.3": {"kept"}, "name.4": {"NEW_KEY"}, "value.4": {"sk_new_typed"}, "secret.4": {"on"}})
	if res.code != http.StatusConflict {
		t.Fatalf("second: %d", res.code)
	}
	assertCustomerPage(t, "stale", res.body, envStaleKeptText, "Saved version 4", envRetypeText)
	for _, want := range []string{`value="First"`, `name="base" value="4"`, `value="NEW_ONE"`, `value="kept"`, `value="NEW_KEY"`} {
		if !strings.Contains(res.body, want) {
			t.Errorf("the stale page lacks %s", want)
		}
	}
	for _, bad := range []string{"Second", "sk_typed", "sk_new_typed"} {
		if strings.Contains(res.body, bad) {
			t.Errorf("the stale page keeps %s", bad)
		}
	}
}

// The gateway's refusal (400) shows its sentence; a gateway that does not
// answer, the plain sentence, and nothing is kept to send later.
func TestEnvSaveGatewayRefusesOrIsDown(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	f.g.mu.Lock()
	f.g.env.envDown = http.StatusBadGateway
	f.g.mu.Unlock()
	res := envPost(f.admin, path, url.Values{"value.0": {"Shop"}})
	if res.code != http.StatusBadGateway || !strings.Contains(res.body, "This server can&#39;t take changes right now. Your app keeps running with its current settings.") {
		t.Fatalf("down: %d %s", res.code, res.body)
	}
	if page := f.admin.do("GET", path, nil).Body.String(); !strings.Contains(page, "This server can&#39;t take changes right now.") {
		t.Fatal("the page does not say the server can't take changes")
	}
	f.g.mu.Lock()
	f.g.env.envDown = 0
	f.g.mu.Unlock()
	if n := len(f.g.envPatches()); n != 0 {
		t.Fatalf("%d patches while down", n)
	}
}

// A contributor sees names and plain values, no form; a forged save, Add
// it back or Restart now is refused and reaches nothing.
func TestEnvContributorReadsOnly(t *testing.T) {
	f := newAppTeam(t)
	// On a gateway from before acting; on a newer one a contributor's
	// change waits for approval (TestActingEnvRoles).
	gatewayAt(t, f, "v0.3.22")
	id, path := envApp(t, f)
	page := f.con.do("GET", path, nil).Body.String()
	assertCustomerPage(t, "contributor", page, "SITE_TITLE", "STRIPE_SECRET_KEY", "Developers and admins of the team can change these.")
	if !strings.Contains(page, "&lt;b&gt;Hi&lt;/b&gt;") || strings.Contains(page, "<b>Hi</b>") {
		t.Error("a contributor does not see the plain value, escaped")
	}
	for _, bad := range []string{`method="post" action="` + path + `"`, "env-form", "Restart now", envSecretValue} {
		if strings.Contains(page, bad) {
			t.Errorf("a contributor's page has %q", bad)
		}
	}
	if res := envPost(f.con, path, url.Values{"value.0": {"X"}}); res.code != http.StatusForbidden {
		t.Errorf("save: %d", res.code)
	}
	rec := f.con.do("POST", path+"/wire", url.Values{"csrf": {f.con.csrf(path)}, "component": {"web"}})
	if rec.Code != http.StatusForbidden {
		t.Errorf("wire: %d", rec.Code)
	}
	if n, w := len(f.g.envPatches()), len(f.g.env.wires); n != 0 || w != 0 {
		t.Fatalf("contributor reached the gateway: %d %d", n, w)
	}
	_ = id
}

// A save that is written but not yet read by running pods is not a
// reason to touch the deploy file: only the gateway's not_read is.
func TestEnvNoWireWithoutNotRead(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	env := f.g.envOf(id, "web")
	env.ReadOK, env.State, env.SavedVersion = false, gateway.EnvStateOK, 3
	f.g.setEnv(env, nil)
	if page := f.admin.do("GET", path, nil).Body.String(); strings.Contains(page, "Add it back") {
		t.Fatal("Add it back offered without not_read")
	}
}

// not_read is Needs your input with Add it back, which asks the gateway
// for the commit.
func TestEnvAddItBack(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	env := f.g.envOf(id, "web")
	env.ReadOK, env.State = false, gateway.EnvStateNotRead
	f.g.setEnv(env, nil)
	page := f.admin.do("GET", path, nil).Body.String()
	assertCustomerPage(t, "not read", page, "Needs your input", envNotReadText, "Add it back", envWireNote)
	// The gateway's own sentence wins when it gives one.
	env.Problem = "The deploy file deploy/web.yaml doesn't load web-vars."
	f.g.setEnv(env, nil)
	assertCustomerPage(t, "problem", f.admin.do("GET", path, nil).Body.String(), "deploy/web.yaml", "Add it back")
	rec := f.admin.do("POST", path+"/wire", url.Values{"csrf": {f.admin.csrf(path)}, "component": {"web"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != path+"?done=wired" {
		t.Fatalf("wire: %d %s", rec.Code, rec.Body.String())
	}
	f.g.mu.Lock()
	wires := slices.Clone(f.g.env.wires)
	f.g.mu.Unlock()
	if !slices.Equal(wires, []string{id + " web"}) {
		t.Fatalf("wires %v", wires)
	}
	assertCustomerPage(t, "wired", f.admin.do("GET", path+"?done=wired", nil).Body.String(), envWiredText)
	// A component the plan does not have is not one to wire.
	if rec := f.admin.do("POST", path+"/wire", url.Values{"csrf": {f.admin.csrf(path)}, "component": {"db"}}); rec.Code != http.StatusNotFound {
		t.Fatalf("other component: %d", rec.Code)
	}
}

// Restart now is the app's own Restart, and comes back to the page.
func TestEnvRestartNow(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	rec := f.admin.do("POST", "/installs/"+f.adminIn+"/apps/"+id+"/restart", url.Values{"csrf": {f.admin.csrf(path)}, "from": {"env"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != path+"?done=restarted" {
		t.Fatalf("restart: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if got := f.g.controls(); !slices.Equal(got, []string{"restart " + id}) {
		t.Fatalf("controls %v", got)
	}
	assertCustomerPage(t, "restarted", f.admin.do("GET", rec.Header().Get("Location"), nil).Body.String(), "shop is restarting.")
}

// A stopped app uses its settings when it starts: no Restart now.
func TestEnvStoppedApp(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	f.g.changeApp(id, func(a *gateway.App) { a.State = "stopped" })
	page := f.admin.do("GET", path, nil).Body.String()
	assertCustomerPage(t, "stopped", page, envWhenStarts)
	if strings.Contains(page, "Restart now") {
		t.Fatal("a stopped app offers Restart now")
	}
	if res := envPost(f.admin, path, url.Values{"value.0": {"Shop"}}); res.loc != path+"?done=saved-later" {
		t.Fatalf("save: %d %q", res.code, res.loc)
	}
}

// A setup the console made links to its Environment through its own
// address, which sends the browser to its app's with the query kept.
func TestEnvFromTheSetupPage(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	tid := addTemplateInstallRow(t, f.e, f.adminID, f.adminIn, id)
	setup := "/installs/" + f.adminIn + "/templates/" + tid
	page := f.admin.do("GET", setup, nil).Body.String()
	if !strings.Contains(page, `href="`+setup+`/env"`) {
		t.Fatalf("the setup page has no link to %s/env", setup)
	}
	rec := f.admin.do("GET", setup+"/env?names=API_TOKEN", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != path+"?names=API_TOKEN" {
		t.Fatalf("redirect: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}
