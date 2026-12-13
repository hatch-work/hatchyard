package console

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// toolTeam is a workspace with a domain, Gitea installed, a team admin
// and a developer.
type toolTeam struct {
	e          *testEnv
	g          *fakeGateway
	id         string
	admin, dev *browser
	devID      int64
}

func newToolTeam(t *testing.T) *toolTeam {
	t.Helper()
	e := newInstallEnv(t)
	f := &toolTeam{e: e, g: newFakeGateway(t, gwKeyA, gwInstallID), id: strings.Repeat("d", 32)}
	acct := e.addAccount("boss@example.test", "a long test password", false)
	domainInstall(t, e, acct, f.id, f.g, gwKeyA)
	f.admin = e.browser("192.0.2.170")
	f.admin.mustSignIn("boss@example.test", "a long test password")
	f.dev, f.devID = joinTeam(t, f.admin, "dev@example.test", "developer", "", "192.0.2.171")
	return f
}

// giteaHome is the first public address the console knows for Gitea.
func (f *toolTeam) giteaHome(t *testing.T) string {
	t.Helper()
	urls := f.e.srv.platformURLs(Install{URL: "https://yard.example.com"})["gitea"]
	if len(urls) == 0 {
		t.Fatal("no address for Gitea")
	}
	return urls[0]
}

// A gateway without the building block routes (404): the settings page
// shows nothing new and Open goes where it always did.
func TestToolSignInHiddenOnAnOlderGateway(t *testing.T) {
	f := newToolTeam(t)
	rec := f.admin.do("GET", "/installs/"+f.id+"/edit", nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `id="tool-gitea"`) || strings.Contains(rec.Body.String(), "Personal sign-in") {
		t.Fatalf("settings: %d", rec.Code)
	}
	if rec := f.admin.do("GET", "/installs/"+f.id+"/open/gitea", nil); rec.Code != http.StatusFound || rec.Header().Get("Location") != f.giteaHome(t) {
		t.Fatalf("open: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// Posting anyway: plain words, nothing breaks.
	path := "/installs/" + f.id + "/edit"
	res := f.admin.do("POST", "/installs/"+f.id+"/tools/gitea/personal-signin", url.Values{"csrf": {f.admin.csrf(path)}, "on": {"true"}, "confirm": {"yes"}})
	if res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), "Personal sign-in is not available for Gitea.") {
		t.Fatalf("post: %d %s", res.Code, res.Body.String())
	}
}

// With the routes, Gitea gets roles, the sign-in control and Open.
func TestToolSignInWorks(t *testing.T) {
	f := newToolTeam(t)
	f.g.setSignIn("bundle:gitea", &fakeSignIn{PS: &gateway.AppPersonalSignin{Available: true, State: gateway.SigninOff},
		Roles: map[string]string{"dev@example.test": "reader"}})
	path := "/installs/" + f.id + "/edit"
	page := f.admin.do("GET", path, nil).Body.String()
	sec := between(page, `id="tool-gitea"`, "</section>")
	for _, want := range []string{">Gitea</h2>", "Personal sign-in: Off", "Turns on personal sign-in. Gitea restarts for about a minute.",
		`href="` + path + `?confirm=signin-gitea-on#signin-gitea">Turn on personal sign-in</a>`, "Roles in Gitea",
		`action="/installs/` + f.id + `/tools/gitea/roles"`, `name="rolewas.` + itoa(f.devID) + `" value="reader"`} {
		if !strings.Contains(sec, want) {
			t.Errorf("the section lacks %q: %s", want, sec)
		}
	}
	if strings.Contains(page, `id="tool-jenkins"`) {
		t.Error("Jenkins shows without its routes")
	}
	if sec := between(f.admin.do("GET", path+"?confirm=signin-gitea-on", nil).Body.String(), `id="tool-gitea"`, "</section>"); !strings.Contains(sec, `action="/installs/`+f.id+`/tools/gitea/personal-signin"`) ||
		!strings.Contains(sec, `name="on" value="true"`) {
		t.Fatalf("second step: %s", sec)
	}

	// Roles.
	res := f.admin.do("POST", "/installs/"+f.id+"/tools/gitea/roles", url.Values{"csrf": {f.admin.csrf(path)},
		"role." + itoa(f.devID): {"developer"}, "rolewas." + itoa(f.devID): {"reader"}})
	if res.Code != http.StatusSeeOther || res.Header().Get("Location") != path+"?tool=gitea&done=roles-saved" {
		t.Fatalf("roles: %d %q %s", res.Code, res.Header().Get("Location"), res.Body.String())
	}
	if got := f.g.signInOf("bundle:gitea").roleSets; len(got) != 1 || got[0]["dev@example.test"] != "developer" || len(got[0]) != 1 {
		t.Fatalf("roles sent: %v", got)
	}
	after := f.admin.do("GET", res.Header().Get("Location"), nil).Body.String()
	if !strings.Contains(after, "Saved. A new role applies the next time that person signs in to Gitea.") ||
		!strings.Contains(after, `name="rolewas.`+itoa(f.devID)+`" value="developer"`) {
		t.Fatalf("after the roles: %s", between(after, `id="tool-gitea"`, "</section>"))
	}

	// Turning it on.
	res = f.admin.do("POST", "/installs/"+f.id+"/tools/gitea/personal-signin", url.Values{"csrf": {f.admin.csrf(path)}, "on": {"true"}, "confirm": {"yes"}})
	if res.Code != http.StatusSeeOther || res.Header().Get("Location") != path+"?tool=gitea&done=signin-on" {
		t.Fatalf("turn on: %d %q %s", res.Code, res.Header().Get("Location"), res.Body.String())
	}
	if got := f.g.signInOf("bundle:gitea").posts; !slices.Equal(got, []bool{true}) {
		t.Fatalf("posted %v", got)
	}
	after = f.admin.do("GET", res.Header().Get("Location"), nil).Body.String()
	if !strings.Contains(after, "Personal sign-in is turning on. Gitea restarts for about a minute.") || !strings.Contains(after, "Personal sign-in: Turning on…") {
		t.Fatalf("after turning on: %s", between(after, `id="tool-gitea"`, "</section>"))
	}

	// A developer reads it and cannot change it.
	devPage := f.dev.do("GET", path, nil).Body.String()
	if sec := between(devPage, `id="tool-gitea"`, "</section>"); strings.Contains(sec, "<form") || !strings.Contains(sec, "dev@example.test · Developer") {
		t.Fatalf("the developer's section: %s", sec)
	}
	for _, route := range []string{"roles", "personal-signin"} {
		res := f.dev.do("POST", "/installs/"+f.id+"/tools/gitea/"+route, url.Values{"csrf": {f.dev.csrf(path)}, "on": {"false"}, "confirm": {"yes"},
			"role." + itoa(f.devID): {"admin"}, "rolewas." + itoa(f.devID): {"developer"}})
		if res.Code != http.StatusForbidden {
			t.Fatalf("developer %s: %d", route, res.Code)
		}
	}
	if s := f.g.signInOf("bundle:gitea"); len(s.posts) != 1 || len(s.roleSets) != 1 {
		t.Fatalf("a developer's post reached the gateway: %v %v", s.posts, s.roleSets)
	}
	// Only the tools that can have it.
	if res := f.admin.do("POST", "/installs/"+f.id+"/tools/argocd/personal-signin", url.Values{"csrf": {f.admin.csrf(path)}, "on": {"true"}, "confirm": {"yes"}}); res.Code != http.StatusNotFound {
		t.Fatalf("argocd: %d", res.Code)
	}

	// Open: its own sign-in while on, on its own host only.
	home := f.giteaHome(t)
	for _, c := range []struct{ url, want string }{
		{home + "/user/oauth2/hatchyard", home + "/user/oauth2/hatchyard"},
		{"https://gitea.example.net/user/oauth2/hatchyard", home},
		{strings.Replace(home, "https://", "http://", 1) + "/user/oauth2/hatchyard", home},
	} {
		f.g.setSignIn("bundle:gitea", &fakeSignIn{PS: &gateway.AppPersonalSignin{Available: true, State: gateway.SigninOn}, URL: c.url})
		if rec := f.dev.do("GET", "/installs/"+f.id+"/open/gitea", nil); rec.Code != http.StatusFound || rec.Header().Get("Location") != c.want {
			t.Errorf("open with %q: %d %q, want %q", c.url, rec.Code, rec.Header().Get("Location"), c.want)
		}
	}
}

// A gateway that reads a tool's sign-in but has no route to change it:
// plain words that it is not there yet.
func TestToolSignInNotYetOnThisServer(t *testing.T) {
	f := newToolTeam(t)
	f.g.setSignIn("bundle:gitea", &fakeSignIn{PS: &gateway.AppPersonalSignin{Available: true, State: gateway.SigninOff}, noWrite: true})
	path := "/installs/" + f.id + "/edit"
	for route, form := range map[string]url.Values{
		"personal-signin": {"on": {"true"}, "confirm": {"yes"}},
		"roles":           {"role." + itoa(f.devID): {"admin"}, "rolewas." + itoa(f.devID): {"team"}},
	} {
		form.Set("csrf", f.admin.csrf(path))
		res := f.admin.do("POST", "/installs/"+f.id+"/tools/gitea/"+route, form)
		if res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), "Personal sign-in is not available on this server yet. Nothing was changed.") {
			t.Errorf("%s: %d %s", route, res.Code, res.Body.String())
		}
	}
}

// The settings page refreshes itself while a tool's change is on its way:
// it has the freshness line, and the card is a live region.
func TestToolSignInSettingsRefreshes(t *testing.T) {
	f := newToolTeam(t)
	path := "/installs/" + f.id + "/edit"
	if page := f.admin.do("GET", path, nil).Body.String(); strings.Contains(page, "data-fresh=") {
		t.Fatal("a freshness line without a tool card")
	}
	f.g.setSignIn("bundle:gitea", &fakeSignIn{PS: &gateway.AppPersonalSignin{Available: true, State: gateway.SigninTurningOn}})
	page := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(page, `data-fresh="/installs/`+f.id+`/fresh"`) || !strings.Contains(page, `data-live id="signin-live-gitea"`) ||
		!strings.Contains(page, `class="card card-narrow tool-signin"`) {
		t.Fatalf("settings: %s", between(page, `id="tool-gitea"`, "</section>"))
	}
	if keys, states := f.e.srv.signinBusy.live(f.id, f.e.clock.Now()); !slices.Equal(keys, []string{"bundle:gitea"}) || states["bundle:gitea"] != gateway.SigninTurningOn {
		t.Fatalf("watched %v %v", keys, states)
	}
}
