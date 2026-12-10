package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// setTeamPlan puts every team of the console on plan.
func setTeamPlan(t *testing.T, e *testEnv, plan string) {
	t.Helper()
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = ?`, plan); err != nil {
		t.Fatal(err)
	}
}

func TestSizesShownOnlyOnEnterprise(t *testing.T) {
	for plan, want := range map[string]bool{planEnterprise: true, planStandard: false, "": false, "Enterprise": false, "gold": false} {
		if got := sizesShown(plan); got != want {
			t.Errorf("sizesShown(%q) = %v, want %v", plan, got, want)
		}
	}
	for plan, want := range map[string]string{planEnterprise: "", planStandard: "small", "": "small", "gold": "small"} {
		if got := maxSizeFor(plan); got != want {
			t.Errorf("maxSizeFor(%q) = %q, want %q", plan, got, want)
		}
	}
}

// sizePages are the pages that would show an app's size: the install form,
// the app page, the Apps list, the fit view and the marketplace item, in a
// workspace and on the public marketplace.
func sizePages(f *appTeam) []string {
	stack := "/installs/" + f.devIn
	return []string{
		stack + "/apps/new?recipe=uptime-kuma",
		stack + "/apps/new?recipe=open-webui",
		stack + "/apps/" + hex32("1"),
		stack + "/apps",
		stack + "/apps?view=fit",
		stack + "/market/uptime-kuma",
		"/marketplace/apps/uptime-kuma",
	}
}

// A team not on Enterprise sees no size picker, no size words and no CPU,
// memory or disk numbers on any page that would show them; an Enterprise
// team sees them as before.
func TestStandardTeamSeesNoSizes(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	ownApp(t, f, f.g.URL(), hex32("1"), "crm", "twenty")
	for _, p := range sizePages(f) {
		rec := f.dev.do("GET", p, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d", p, rec.Code)
			continue
		}
		body := rec.Body.String()
		assertStandardPage(t, p, body)
		if strings.Contains(body, `name="size"`) {
			t.Errorf("%s: a standard team gets a size picker", p)
		}
	}
	// Signed out, the public marketplace item says nothing of sizes either.
	anon := f.e.browser("192.0.2.119")
	if rec := anon.do("GET", "/marketplace/apps/uptime-kuma", nil); rec.Code != http.StatusOK {
		t.Fatalf("public item: %d", rec.Code)
	} else {
		assertStandardPage(t, "public item", rec.Body.String())
	}

	setTeamPlan(t, f.e, planEnterprise)
	stack := "/installs/" + f.devIn
	form := f.dev.do("GET", stack+"/apps/new?recipe=uptime-kuma", nil).Body.String()
	for _, want := range []string{`name="size"`, "<legend>Size</legend>", "CPU", "memory"} {
		if !strings.Contains(form, want) {
			t.Errorf("enterprise install form lacks %q", want)
		}
	}
	app := visibleText(f.dev.do("GET", stack+"/apps/"+hex32("1"), nil).Body.String())
	for _, want := range []string{"Size", "Medium", "For a team of up to about 20"} {
		if !strings.Contains(app, want) {
			t.Errorf("enterprise app page lacks %q", want)
		}
	}
	for _, p := range []string{stack + "/market/uptime-kuma", "/marketplace/apps/uptime-kuma"} {
		if body := visibleText(f.dev.do("GET", p, nil).Body.String()); !strings.Contains(body, "At install it asks for a name and a size") {
			t.Errorf("enterprise %s does not say install asks for a size", p)
		}
	}
}

// A site admin keeps the admin-only Technical details on a standard team's
// app page; the members of that team do not see them.
func TestSiteAdminKeepsSizeDetails(t *testing.T) {
	f := newAppTeam(t)
	appPageApps(f)
	ownApp(t, f, f.g.URL(), hex32("1"), "crm", "twenty")
	if _, err := f.e.store.db.Exec(`UPDATE accounts SET admin = 1 WHERE id = ?`, f.adminID); err != nil {
		t.Fatal(err)
	}
	path := "/installs/" + f.adminIn + "/apps/" + hex32("1")
	body := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, "Technical details (site admins)") || !strings.Contains(body, "medium: ") {
		t.Fatalf("a site admin lost the size details:\n%s", between(body, `class="rail"`, `</aside>`))
	}
	if strings.Contains(f.dev.do("GET", path, nil).Body.String(), "Technical details (site admins)") {
		t.Fatal("a developer sees the site admin's details")
	}
}

// Every install from a standard team's console asks for small, whatever
// the form posts; an Enterprise team gets the size it picked.
func TestStandardInstallsAreSmall(t *testing.T) {
	f := newAppTeam(t)
	for i, form := range []url.Values{
		{"recipe": {"uptime-kuma"}, "name": {"one"}},
		{"recipe": {"uptime-kuma"}, "name": {"two"}, "size": {"large"}},
		{"recipe": {"uptime-kuma"}, "name": {"three"}, "size": {"huge"}},
	} {
		if code, msg := installApp(f.dev, f.devIn, form); code != http.StatusSeeOther {
			t.Fatalf("install %d: %d %s", i, code, msg)
		}
		if got := f.g.appInputs[len(f.g.appInputs)-1].Size; got != "small" {
			t.Errorf("install %d asked for %q, want small", i, got)
		}
	}
	setTeamPlan(t, f.e, planEnterprise)
	if code, msg := installApp(f.dev, f.devIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"four"}, "size": {"medium"}}); code != http.StatusSeeOther {
		t.Fatalf("enterprise install: %d %s", code, msg)
	}
	if got := f.g.appInputs[len(f.g.appInputs)-1].Size; got != "medium" {
		t.Errorf("enterprise install asked for %q, want medium", got)
	}
}

// The console has no way to resize an app: a resize from a standard team
// finds no route, and a size posted with an app request is not passed on.
func TestStandardResizeIsRefused(t *testing.T) {
	f := newAppTeam(t)
	code, appID := installApp(f.dev, f.devIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	created := len(f.g.appInputs)
	queued := len(f.g.queued)
	base := "/installs/" + f.devIn + "/apps/" + appID
	tok := f.dev.csrf(base)
	for _, p := range []string{base + "/resize", base + "/size"} {
		if rec := f.dev.do("POST", p, url.Values{"csrf": {tok}, "size": {"large"}}); rec.Code != http.StatusNotFound {
			t.Errorf("POST %s: %d, want 404", p, rec.Code)
		}
	}
	if rec := f.dev.do("POST", base+"/requests", url.Values{"csrf": {tok}, "action": {"resize"}, "size": {"large"}}); rec.Code < 400 {
		t.Errorf("a resize request was taken: %d", rec.Code)
	}
	if len(f.g.appInputs) != created || len(f.g.queued) != queued {
		t.Fatal("a resize reached the workspace")
	}
}

// A new server for a standard team is capped at small, on a release that
// takes --max-size; an Enterprise team's is not.
func TestOrderedServerCapsSizeForTheTeamPlan(t *testing.T) {
	e := newOrderEnv(t)
	e.srv.provision.Version = "v0.3.9"
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.72")
	b.mustOrder("Standard server")
	if ud := e.do.created[0].UserData; !strings.Contains(ud, "--max-size small ") {
		t.Fatal("a standard team's server is not capped at small")
	}
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, teamOf(t, e.testEnv, acct)); err != nil {
		t.Fatal(err)
	}
	b.mustOrder("Enterprise server")
	if ud := e.do.created[1].UserData; strings.Contains(ud, "--max-size") {
		t.Fatal("an enterprise team's server is capped")
	}
}

func TestUserDataPassesMaxSizeToNewReleases(t *testing.T) {
	const flag = `--max-size small || fail`
	for v, want := range map[string]bool{"v0.3.9": true, "v0.4.0": true, "v0.3.10": true, "": false, "v0.3.8": false, "v0.3.9-rc.1": false} {
		in := goldenInput
		in.Version = v
		in.MaxSize = "small"
		got, err := renderUserData(in)
		if err != nil {
			t.Fatalf("%q: %v", v, err)
		}
		if strings.Contains(got, flag) != want {
			t.Errorf("version %q: passes --max-size = %v, want %v", v, !want, want)
		}
		if !want && strings.Contains(got, "--max-size") {
			t.Errorf("version %q: an older release is given --max-size", v)
		}
	}
	// Enterprise: no cap, so no flag.
	in := goldenInput
	in.Version = "v0.3.9"
	if got, err := renderUserData(in); err != nil || strings.Contains(got, "--max-size") {
		t.Fatalf("no cap given: %v", err)
	}
	// Both flags, on a release that takes both.
	in.RetainDays, in.MaxSize = 7, "small"
	if got, err := renderUserData(in); err != nil || !strings.Contains(got, `--retain-days 7 --max-size small || fail`) {
		t.Fatalf("both flags: %v", err)
	}
	for _, bad := range []string{"huge", "Small", "small;", "medium large"} {
		in := goldenInput
		in.MaxSize = bad
		if _, err := renderUserData(in); err == nil {
			t.Errorf("max size %q was accepted", bad)
		}
	}
}
