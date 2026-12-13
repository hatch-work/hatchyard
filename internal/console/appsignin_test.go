package console

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// fakeSignIn is the fake gateway's personal sign-in and roles of one app
// or building block, as the shapes doc has them.
type fakeSignIn struct {
	Roles map[string]string
	PS    *client.PersonalSignIn
	URL   string
	// rolesRefuse, when set, refuses role changes with 400 and this;
	// postRefuse refuses turning it on or off with 409 and this.
	rolesRefuse, postRefuse string
	// roleSets are the role changes got; posts the on values posted.
	roleSets []map[string]string
	posts    []bool
	// readsOK, when set, lets that many reads of the app through and
	// fails the rest with 500; noWrite answers the building block's PATCH
	// and POST with 404, as a gateway with only the read.
	readsOK int
	reads   int
	noWrite bool
}

// readFails counts a read of s and says whether it fails.
func (s *fakeSignIn) readFails() bool {
	s.reads++
	return s.readsOK > 0 && s.reads > s.readsOK
}

// withSignIn is v (an app or a building block) as JSON with s's fields
// added, as a gateway with personal sign-in answers it.
func (g *fakeGateway) withSignIn(v any, s *fakeSignIn) any {
	if s == nil {
		return v
	}
	b, _ := json.Marshal(v)
	m := map[string]any{}
	json.Unmarshal(b, &m)
	if s.Roles != nil {
		m["roles"] = s.Roles
	}
	if s.PS != nil {
		m["personal_signin"] = s.PS
	}
	if s.URL != "" {
		m["signin_url"] = s.URL
	}
	return m
}

// setSignIn sets the fake's personal sign-in of key (an app id or
// "bundle:<name>").
func (g *fakeGateway) setSignIn(key string, s *fakeSignIn) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.signIn == nil {
		g.signIn = map[string]*fakeSignIn{}
	}
	g.signIn[key] = s
}

// signInOf is a copy of key's personal sign-in.
func (g *fakeGateway) signInOf(key string) fakeSignIn {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := *g.signIn[key]
	s.Roles = maps.Clone(s.Roles)
	s.roleSets = slices.Clone(s.roleSets)
	s.posts = slices.Clone(s.posts)
	return s
}

// changeRoles applies a role change to s, as the gateway merges it.
func (s *fakeSignIn) changeRoles(in map[string]string) {
	s.roleSets = append(s.roleSets, maps.Clone(in))
	if s.Roles == nil {
		s.Roles = map[string]string{}
	}
	for k, v := range in {
		if v == client.AppRoleTeam {
			delete(s.Roles, k)
		} else {
			s.Roles[k] = v
		}
	}
}

// patchRoles answers PATCH /api/apps/{id} when its body has roles, and
// says whether it did.
func (g *fakeGateway) patchRoles(w http.ResponseWriter, id string, body []byte) bool {
	var in struct {
		Roles *map[string]string `json:"roles"`
	}
	if json.Unmarshal(body, &in) != nil || in.Roles == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.signIn[id]
	for _, a := range g.apps {
		if a.ID != id {
			continue
		}
		switch {
		case s == nil:
			w.WriteHeader(http.StatusBadRequest)
			fakeJSON(w, map[string]string{"error": "nothing to change"})
		case s.rolesRefuse != "":
			w.WriteHeader(http.StatusBadRequest)
			fakeJSON(w, map[string]string{"error": s.rolesRefuse})
		default:
			s.changeRoles(*in.Roles)
			fakeJSON(w, g.withSignIn(gateway.AppPatched{App: a}, s))
		}
		return true
	}
	w.WriteHeader(http.StatusNotFound)
	fakeJSON(w, map[string]string{"error": "there is no app"})
	return true
}

// postSignIn answers turning personal sign-in on or off for s.
func (g *fakeGateway) postSignIn(w http.ResponseWriter, r *http.Request, s *fakeSignIn, answer any) {
	var in struct {
		On *bool `json:"on"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.On == nil {
		w.WriteHeader(http.StatusBadRequest)
		fakeJSON(w, map[string]string{"error": "send on"})
		return
	}
	s.posts = append(s.posts, *in.On)
	if s.postRefuse != "" {
		w.WriteHeader(http.StatusConflict)
		fakeJSON(w, map[string]string{"error": s.postRefuse})
		return
	}
	s.PS.State, s.PS.Message, s.URL = client.SignInTurningOn, "", ""
	if !*in.On {
		s.PS.State = client.SignInTurningOff
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(g.withSignIn(answer, s))
}

// signInRoutes adds the routes of personal sign-in the shapes doc names.
// An app or building block without a fakeSignIn answers 404.
func (g *fakeGateway) signInRoutes(mux *http.ServeMux, authed func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("POST /api/apps/{id}/personal-signin", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		s := g.signIn[r.PathValue("id")]
		for _, a := range g.apps {
			if a.ID == r.PathValue("id") && s != nil {
				g.postSignIn(w, r, s, a)
				return
			}
		}
		http.NotFound(w, r)
	}))
	bundle := func(r *http.Request) (*fakeSignIn, map[string]any) {
		s := g.signIn["bundle:"+r.PathValue("name")]
		return s, map[string]any{"name": r.PathValue("name"), "revision": 1}
	}
	mux.HandleFunc("GET /api/bundles/{name}", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		s, b := bundle(r)
		if s == nil {
			http.NotFound(w, r)
			return
		}
		fakeJSON(w, g.withSignIn(b, s))
	}))
	mux.HandleFunc("PATCH /api/bundles/{name}", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		s, b := bundle(r)
		var in struct {
			Roles *map[string]string `json:"roles"`
		}
		switch {
		case s == nil || s.noWrite:
			http.NotFound(w, r)
		case json.NewDecoder(r.Body).Decode(&in) != nil || in.Roles == nil:
			w.WriteHeader(http.StatusBadRequest)
			fakeJSON(w, map[string]string{"error": "send roles"})
		case s.rolesRefuse != "":
			w.WriteHeader(http.StatusBadRequest)
			fakeJSON(w, map[string]string{"error": s.rolesRefuse})
		default:
			s.changeRoles(*in.Roles)
			fakeJSON(w, g.withSignIn(b, s))
		}
	}))
	mux.HandleFunc("POST /api/bundles/{name}/personal-signin", authed(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		s, b := bundle(r)
		if s == nil || s.noWrite {
			http.NotFound(w, r)
			return
		}
		g.postSignIn(w, r, s, b)
	}))
}

// signinApp is a running app with personal sign-in available, in state,
// on a workspace that knows who can reach it.
func signinApp(t *testing.T, f *appTeam, state string) (string, string) {
	t.Helper()
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(appID, func(a *gateway.App) {
		a.AllowMode, a.AllowFrom = gateway.AllowAnyone, []gateway.AllowEntry{}
		a.Access, a.MemberScope = gateway.AccessAnyone, gateway.MemberScopeTeam
	})
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: state}})
	return appID, path
}

// rolesPost posts the roles form of the app at path as b.
func rolesPost(b *browser, path string, form url.Values) *controlResult {
	form.Set("csrf", b.csrf(path))
	rec := b.do("POST", path+"/roles", form)
	return &controlResult{code: rec.Code, loc: rec.Header().Get("Location"), body: rec.Body.String()}
}

// A team admin gets a picker per member, with their team role first; a
// contributor's team role reads as Reader.
func TestRolesAdminSeesThePicker(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOff)
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInOff},
		Roles: map[string]string{"DEV@example.test": "admin"}})
	card := reachCard(t, f.admin.do("GET", path, nil).Body.String())
	for _, want := range []string{"Roles in crm", `action="` + path + `/roles"`, "Save roles",
		`<option value="team" selected>Team role (Admin)</option>`,  // boss
		`<option value="team" selected>Team role (Reader)</option>`, // the contributor
		`<option value="team">Team role (Developer)</option>`,       // dev, an admin here
		`<option value="admin" selected>Admin</option>`,
		`<option value="developer">Developer</option>`, `<option value="reader">Reader</option>`,
		`name="rolewas.` + itoa(f.devID) + `" value="admin"`} {
		if !strings.Contains(card, want) {
			t.Errorf("the card lacks %q: %s", want, card)
		}
	}
	for _, banned := range []string{"OIDC", "OAuth", "oauth", "client", "bundle", "droplet", "contributor", "Contributor"} {
		if strings.Contains(visibleText(card), banned) {
			t.Errorf("the card says %q", banned)
		}
	}
}

// Anyone else reads the roles as text, and cannot post a change.
func TestRolesMemberSeesTextOnly(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOff)
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInOff},
		Roles: map[string]string{"dev@example.test": "reader"}})
	for name, b := range map[string]*browser{"developer": f.dev, "contributor": f.con} {
		card := reachCard(t, b.do("GET", path, nil).Body.String())
		if strings.Contains(card, "<select") || strings.Contains(card, "/roles") || !strings.Contains(card, "Roles in crm") ||
			!strings.Contains(card, "dev@example.test · Reader") || !strings.Contains(card, "con@example.test · Team role (Reader)") ||
			!strings.Contains(card, "boss@example.test · Team role (Admin)") || !strings.Contains(card, "Only team admins can change roles.") {
			t.Errorf("%s's card: %s", name, card)
		}
		res := rolesPost(b, path, url.Values{"role." + itoa(f.devID): {"admin"}, "rolewas." + itoa(f.devID): {"reader"}})
		if res.code != http.StatusForbidden || !strings.Contains(res.body, "Only a team admin can change people") {
			t.Errorf("%s posts: %d %s", name, res.code, res.body)
		}
	}
	if got := f.g.signInOf(appID).roleSets; len(got) != 0 {
		t.Fatalf("a non-admin changed roles: %v", got)
	}
}

// Saving sends only the rows that changed, "team" for Team role, and the
// card drawn after shows what was saved.
func TestRolesSaveSendsOnlyChanges(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOn)
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInOn},
		Roles: map[string]string{"con@example.test": "developer"}})
	dev, con := itoa(f.devID), itoa(f.conID(t))
	res := rolesPost(f.admin, path, url.Values{
		"role." + itoa(f.adminID): {"team"}, "rolewas." + itoa(f.adminID): {"team"},
		"role." + dev: {"reader"}, "rolewas." + dev: {"team"},
		"role." + con: {"team"}, "rolewas." + con: {"developer"},
	})
	if res.code != http.StatusSeeOther || !strings.HasSuffix(res.loc, "?done=roles-saved") {
		t.Fatalf("save: %d %q %s", res.code, res.loc, res.body)
	}
	want := map[string]string{"dev@example.test": "reader", "con@example.test": "team"}
	if got := f.g.signInOf(appID).roleSets; len(got) != 1 || !maps.Equal(got[0], want) {
		t.Fatalf("sent %v, want %v", got, want)
	}
	after := f.admin.do("GET", res.loc, nil).Body.String()
	if !strings.Contains(after, "Saved. A new role applies the next time that person signs in to crm.") {
		t.Errorf("no notice after the save")
	}
	card := reachCard(t, after)
	if !strings.Contains(card, `name="rolewas.`+dev+`" value="reader"`) || !strings.Contains(card, `name="rolewas.`+con+`" value="team"`) {
		t.Fatalf("the card after the save: %s", card)
	}
	if f.auditCount("app_roles", "stack "+gwInstallID+" app "+appID+" 2 roles changed") != 1 {
		t.Error("no app_roles audit row")
	}

	// Nothing changed: nothing sent.
	res = rolesPost(f.admin, path, url.Values{"role." + dev: {"reader"}, "rolewas." + dev: {"reader"}})
	if res.code != http.StatusSeeOther || !strings.Contains(res.loc, "done=reach-same") || len(f.g.signInOf(appID).roleSets) != 1 {
		t.Fatalf("unchanged: %d %q", res.code, res.loc)
	}
	// A role that is not one, or someone not on the team: refused here.
	for _, form := range []url.Values{
		{"role." + dev: {"owner"}, "rolewas." + dev: {"reader"}},
		{"role.99999": {"admin"}},
	} {
		if res := rolesPost(f.admin, path, form); res.code != http.StatusBadRequest || !strings.Contains(res.body, "Nothing was changed.") {
			t.Fatalf("bad form %v: %d %s", form, res.code, res.body)
		}
	}
	if len(f.g.signInOf(appID).roleSets) != 1 {
		t.Fatal("a bad form reached the gateway")
	}
}

// The gateway's 400 shows in its own plain words.
func TestRolesGatewayRefusalInPlainWords(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOff)
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInOff},
		rolesRefuse: "dev@example.test is not on the team"})
	res := rolesPost(f.admin, path, url.Values{"role." + itoa(f.devID): {"admin"}, "rolewas." + itoa(f.devID): {"team"}})
	if res.code != http.StatusBadRequest || !strings.Contains(res.body, "Dev@example.test is not on the team. Nothing was changed.") {
		t.Fatalf("refused: %d %s", res.code, res.body)
	}
}

// A gateway older than the feature, or an app that cannot do it: no roles.
func TestRolesHiddenWithoutPersonalSignIn(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOff)
	f.g.setSignIn(appID, nil)
	if card := reachCard(t, f.admin.do("GET", path, nil).Body.String()); strings.Contains(card, "Roles in") {
		t.Fatalf("roles on an old gateway: %s", card)
	}
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: false, State: client.SignInOff}})
	if card := reachCard(t, f.admin.do("GET", path, nil).Body.String()); strings.Contains(card, "Roles in") {
		t.Fatalf("roles on an app that cannot: %s", card)
	}
	res := rolesPost(f.admin, path, url.Values{"role." + itoa(f.devID): {"admin"}, "rolewas." + itoa(f.devID): {"team"}})
	if res.code != http.StatusConflict || !strings.Contains(res.body, "Personal sign-in is not available for crm.") {
		t.Fatalf("post: %d %s", res.code, res.body)
	}
}

// conID is the contributor's account id.
func (f *appTeam) conID(t *testing.T) int64 {
	t.Helper()
	a, err := f.e.store.AccountByEmail("con@example.test")
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

// fakeJSON writes v as the fake gateway's JSON answer.
func fakeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// signinPart is the card's personal sign-in part.
func signinPart(t *testing.T, page string) string {
	t.Helper()
	card := reachCard(t, page)
	if !strings.Contains(card, `id="signin-app"`) {
		t.Fatalf("no personal sign-in on the card: %s", card)
	}
	return between(card, `id="signin-app"`, "Roles in")
}

// signinPost posts the personal sign-in form of the app at path as b.
func signinPost(b *browser, path string, form url.Values) *controlResult {
	form.Set("csrf", b.csrf(path))
	rec := b.do("POST", path+"/personal-signin", form)
	return &controlResult{code: rec.Code, loc: rec.Header().Get("Location"), body: rec.Body.String()}
}

// Each state reads as its own line, with the button a team admin has.
func TestPersonalSignInStates(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOff)
	for _, c := range []struct {
		state, msg string
		want       []string
		banned     []string
	}{
		{client.SignInOff, "", []string{"Personal sign-in: Off", "Turns on personal sign-in. crm restarts for about a minute.",
			`href="` + path + `?confirm=signin-app-on#signin-app">Turn on personal sign-in</a>`}, []string{"Needs your input", "<form"}},
		// Failed first: nothing seen on its way yet, so both ways.
		{client.SignInFailed, "crm did not start again with personal sign-in", []string{"Needs your input",
			"Crm did not start again with personal sign-in.", "?confirm=signin-app-on#signin-app\">Turn on personal sign-in</a>",
			"?confirm=signin-app-off#signin-app\">Turn off personal sign-in</a>"}, []string{"Personal sign-in: ", "Try again"}},
		{client.SignInTurningOn, "", []string{"Personal sign-in: Turning on…", "crm restarts while it changes."},
			[]string{"confirm=signin", "<form", "Turn on personal sign-in", "Turn off"}},
		{client.SignInOn, "", []string{"Personal sign-in: On", "Turns off personal sign-in. crm restarts for about a minute.",
			">Turn off personal sign-in</a>"}, []string{"Needs your input"}},
		{client.SignInTurningOff, "", []string{"Personal sign-in: Turning off…"}, []string{"confirm=signin", "<form", "Turn on", "Turn off personal"}},
	} {
		f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: c.state, Message: c.msg}})
		part := signinPart(t, f.admin.do("GET", path, nil).Body.String())
		for _, w := range c.want {
			if !strings.Contains(part, w) {
				t.Errorf("%s: lacks %q: %s", c.state, w, part)
			}
		}
		for _, b := range c.banned {
			if strings.Contains(part, b) {
				t.Errorf("%s: says %q: %s", c.state, b, part)
			}
		}
		for _, banned := range []string{"OIDC", "OAuth", "client", "bundle", "droplet", "failed", "turning_on"} {
			if strings.Contains(visibleText(part), banned) {
				t.Errorf("%s: says %q", c.state, banned)
			}
		}
	}
}

// Turning it on asks first, on the page; the confirmed form sends
// {"on": true}, and the card then says it is turning on.
func TestPersonalSignInTurnOnAsksThenSends(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOff)
	part := signinPart(t, f.admin.do("GET", path+"?confirm=signin-app-on", nil).Body.String())
	for _, want := range []string{"Turns on personal sign-in. crm restarts for about a minute. Go ahead?", `action="` + path + `/personal-signin"`,
		`name="on" value="true"`, `name="confirm" value="yes"`, ">Turn on personal sign-in</button>", `href="` + path + `">Cancel</a>`} {
		if !strings.Contains(part, want) {
			t.Errorf("the second step lacks %q: %s", want, part)
		}
	}
	// Without the second step nothing is sent.
	if res := signinPost(f.admin, path, url.Values{"on": {"true"}}); res.code != http.StatusBadRequest || len(f.g.signInOf(appID).posts) != 0 {
		t.Fatalf("unconfirmed: %d %v", res.code, f.g.signInOf(appID).posts)
	}
	res := signinPost(f.admin, path, url.Values{"on": {"true"}, "confirm": {"yes"}})
	if res.code != http.StatusSeeOther || !strings.HasSuffix(res.loc, "?done=signin-on") {
		t.Fatalf("turn on: %d %q %s", res.code, res.loc, res.body)
	}
	if got := f.g.signInOf(appID).posts; !slices.Equal(got, []bool{true}) {
		t.Fatalf("posted %v", got)
	}
	after := f.admin.do("GET", res.loc, nil).Body.String()
	if !strings.Contains(after, "Personal sign-in is turning on. crm restarts for about a minute.") || !strings.Contains(signinPart(t, after), "Personal sign-in: Turning on…") {
		t.Fatalf("after: %s", signinPart(t, after))
	}
	if f.auditCount("app_personal_signin", "stack "+gwInstallID+" app "+appID+" on") != 1 {
		t.Error("no audit row")
	}
	// A second click while it turns on: refused here, nothing sent.
	res = signinPost(f.admin, path, url.Values{"on": {"true"}, "confirm": {"yes"}})
	if res.code != http.StatusConflict || !strings.Contains(res.body, "Personal sign-in for crm is already turning on. Wait until it is done.") {
		t.Fatalf("second click: %d %s", res.code, res.body)
	}
	if got := f.g.signInOf(appID).posts; len(got) != 1 {
		t.Fatalf("a second click was sent: %v", got)
	}
}

// Only a team admin may turn it on or off; everyone sees the state.
func TestPersonalSignInAdminOnly(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOff)
	for name, b := range map[string]*browser{"developer": f.dev, "contributor": f.con} {
		part := signinPart(t, b.do("GET", path+"?confirm=signin-app-on", nil).Body.String())
		if !strings.Contains(part, "Personal sign-in: Off") || !strings.Contains(part, "Only team admins can turn personal sign-in on or off.") ||
			strings.Contains(part, "<form") || strings.Contains(part, "confirm=") || strings.Contains(part, "Turn on") {
			t.Errorf("%s sees: %s", name, part)
		}
		res := signinPost(b, path, url.Values{"on": {"true"}, "confirm": {"yes"}})
		if res.code != http.StatusForbidden || !strings.Contains(res.body, "Only a team admin can turn personal sign-in on or off.") {
			t.Errorf("%s posts: %d %s", name, res.code, res.body)
		}
	}
	if got := f.g.signInOf(appID).posts; len(got) != 0 {
		t.Fatalf("a non-admin's post reached the gateway: %v", got)
	}
}

// The gateway's 409 shows its own reason.
func TestPersonalSignInGatewayRefusal(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOn)
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInOn},
		postRefuse: "crm is stopped; start it first"})
	res := signinPost(f.admin, path, url.Values{"on": {"false"}, "confirm": {"yes"}})
	if res.code != http.StatusConflict || !strings.Contains(res.body, "Crm is stopped; start it first. Nothing was changed.") {
		t.Fatalf("refused: %d %s", res.code, res.body)
	}
	if got := f.g.signInOf(appID).posts; !slices.Equal(got, []bool{false}) {
		t.Fatalf("posted %v", got)
	}
}

// Try again sends the change asked before: here turning it off.
func TestPersonalSignInTryAgainSendsTheSameChange(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOn)
	if res := signinPost(f.admin, path, url.Values{"on": {"false"}, "confirm": {"yes"}}); res.code != http.StatusSeeOther {
		t.Fatalf("turn off: %d %s", res.code, res.body)
	}
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInFailed, Message: "crm did not start"}})
	if part := signinPart(t, f.admin.do("GET", path, nil).Body.String()); strings.Count(part, "Try again") != 1 || strings.Contains(part, "confirm=signin-app-on") {
		t.Fatalf("one Try again, turning it off: %s", part)
	}
	part := signinPart(t, f.admin.do("GET", path+"?confirm=signin-app-off", nil).Body.String())
	if !strings.Contains(part, `name="on" value="false"`) || !strings.Contains(part, ">Try again</button>") || !strings.Contains(part, "Crm did not start.") {
		t.Fatalf("try again: %s", part)
	}
	if res := signinPost(f.admin, path, url.Values{"on": {"false"}, "confirm": {"yes"}}); res.code != http.StatusSeeOther {
		t.Fatalf("again: %d %s", res.code, res.body)
	}
	if got := f.g.signInOf(appID).posts; !slices.Equal(got, []bool{false}) {
		t.Fatalf("posted %v", got)
	}
}

// pageVersion is the freshness version a page was drawn with.
func pageVersion(t *testing.T, page string) string {
	t.Helper()
	m := regexp.MustCompile(`data-fresh="[^"]*" data-v="([^"]*)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no freshness line")
	}
	return m[1]
}

// pollVersion is the workspace's version as the page's poll reads it,
// after the cached one has run out.
func (f *appTeam) pollVersion(t *testing.T, b *browser, ws string) string {
	t.Helper()
	f.e.clock.Advance(freshTTL + time.Second)
	rec := b.do("GET", "/installs/"+ws+"/fresh", nil)
	var v struct{ V string }
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || v.V == "" {
		t.Fatalf("poll: %d %s", rec.Code, rec.Body.String())
	}
	return v.V
}

// appReads counts the gateway's reads of app id.
func (g *fakeGateway) appReads(id string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, p := range g.paths {
		if p == "/api/apps/"+id {
			n++
		}
	}
	return n
}

// While a change is on its way, a page and the poll agree on the version,
// so nothing flips; it moves once when the change is done, and then
// settles again.
func TestPersonalSignInRefreshesWhileBusy(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOff)
	f.admin.do("GET", path, nil)
	if res := signinPost(f.admin, path, url.Values{"on": {"true"}, "confirm": {"yes"}}); res.code != http.StatusSeeOther {
		t.Fatalf("turn on: %d %s", res.code, res.body)
	}
	drawn := pageVersion(t, f.admin.do("GET", path, nil).Body.String())
	for i := range 2 {
		if v := f.pollVersion(t, f.admin, f.adminIn); v != drawn {
			t.Fatalf("poll %d while turning on: %q, the page drew %q", i, v, drawn)
		}
	}
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInOn}, URL: "https://crm.example.com/login"})
	done := f.pollVersion(t, f.admin, f.adminIn)
	if done == drawn {
		t.Fatal("the version did not move when the change was done")
	}
	// The page fetched again draws the same version; it stays.
	if v := pageVersion(t, f.admin.do("GET", path, nil).Body.String()); v != done {
		t.Fatalf("the page after: %q, the poll %q", v, done)
	}
	for i := range 2 {
		if v := f.pollVersion(t, f.admin, f.adminIn); v != done {
			t.Fatalf("poll %d after: %q, want %q", i, v, done)
		}
	}
}

// A change stuck on its way is read for 15 minutes only, even with its
// page open: then the version settles and the poll stops reading it.
func TestPersonalSignInStuckStopsBeingPolled(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInTurningOn)
	drawn := pageVersion(t, f.admin.do("GET", path, nil).Body.String())
	start := f.e.clock.Now()
	var last string
	for f.e.clock.Now().Sub(start) <= signinWatchFor {
		v := f.pollVersion(t, f.admin, f.adminIn)
		if f.e.clock.Now().Sub(start) < signinWatchFor-2*time.Minute && v != drawn {
			t.Fatalf("the version moved while the change was still watched: %q, the page drew %q", v, drawn)
		}
		if v != drawn && v != last {
			// The one move: past the 15 minutes the change is no longer
			// folded. The open page fetches itself and draws it again.
			drawn = pageVersion(t, f.admin.do("GET", path, nil).Body.String())
		}
		last = v
		f.e.clock.Advance(time.Minute)
	}
	settled := pageVersion(t, f.admin.do("GET", path, nil).Body.String())
	reads := f.g.appReads(appID)
	for i := range 3 {
		if v := f.pollVersion(t, f.admin, f.adminIn); v != settled {
			t.Fatalf("poll %d after 15 minutes: %q, the page drew %q", i, v, settled)
		}
	}
	if got := f.g.appReads(appID); got != reads {
		t.Fatalf("the poll still reads the stuck change: %d reads, was %d", got, reads)
	}
	if keys, _ := f.e.srv.signinBusy.live(f.adminIn, f.e.clock.Now()); len(keys) != 0 {
		t.Fatalf("still live: %v", keys)
	}
}

// openHref is the href of the app page's Open button.
func openHref(t *testing.T, page string) string {
	t.Helper()
	head := between(page, `class="go"`, "</div>")
	i := strings.Index(head, `href="`)
	if i < 0 {
		t.Fatalf("no Open: %s", head)
	}
	rest := head[i+len(`href="`):]
	return rest[:strings.Index(rest, `"`)]
}

// While personal sign-in is on, Open goes to the app's own sign-in
// address, but only when it is https on one of the app's own hosts.
func TestOpenUsesTheSignInAddress(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOn)
	f.g.changeApp(appID, func(a *gateway.App) { a.Hosts = []string{"crm.example.com", "crm.team.example.test"} })
	for _, c := range []struct {
		state, url, want string
	}{
		{client.SignInOn, "https://crm.example.com/oauth/oidc/login", "https://crm.example.com/oauth/oidc/login"},
		{client.SignInOn, "https://CRM.team.example.test/login?next=%2F", "https://CRM.team.example.test/login?next=%2F"},
		// Not the app's own host, not https, a user, a port: ignored.
		{client.SignInOn, "https://evil.example.net/oauth/oidc/login", "https://crm.example.com"},
		{client.SignInOn, "https://crm.example.com.evil.example.net/login", "https://crm.example.com"},
		{client.SignInOn, "http://crm.example.com/login", "https://crm.example.com"},
		{client.SignInOn, "https://me@crm.example.com/login", "https://crm.example.com"},
		{client.SignInOn, "https://crm.example.com:8443/login", "https://crm.example.com"},
		{client.SignInOn, "javascript:alert(1)", "https://crm.example.com"},
		// Not on: today's Open.
		{client.SignInTurningOn, "https://crm.example.com/login", "https://crm.example.com"},
		{client.SignInOff, "", "https://crm.example.com"},
	} {
		f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: c.state}, URL: c.url})
		if got := openHref(t, f.dev.do("GET", path, nil).Body.String()); got != c.want {
			t.Errorf("%s %q: Open goes to %q, want %q", c.state, c.url, got, c.want)
		}
	}
	// An older gateway: today's Open.
	f.g.setSignIn(appID, nil)
	if got := openHref(t, f.dev.do("GET", path, nil).Body.String()); got != "https://crm.example.com" {
		t.Errorf("old gateway: %q", got)
	}
}

// While personal sign-in is on, the admin login is the emergency one,
// and only team admins see it; while it is off, nothing changes.
func TestEmergencyLoginOnlyForTeamAdmins(t *testing.T) {
	f := newAppTeam(t)
	code, appID := installApp(f.dev, f.devIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"crm"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	f.g.changeApp(appID, func(a *gateway.App) {
		a.State, a.Placed, a.Hosts, a.Login = "running", true, []string{"crm.example.com"}, "ready"
	})
	path := "/installs/" + f.adminIn + "/apps/" + appID

	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInOff}})
	if page := f.dev.do("GET", path, nil).Body.String(); !strings.Contains(page, ">Admin login</h2>") || !strings.Contains(page, "Show the admin login") ||
		strings.Contains(page, "Emergency admin login") {
		t.Fatalf("off, the installer: %s", between(page, `class="mainc"`, `id="h-ww"`))
	}

	for _, state := range []string{client.SignInOn, client.SignInTurningOff} {
		f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: state}, URL: "https://crm.example.com/login"})
		for name, b := range map[string]*browser{"developer (the installer)": f.dev, "contributor": f.con} {
			if page := b.do("GET", path, nil).Body.String(); strings.Contains(page, "admin login") || strings.Contains(page, "Admin login") {
				t.Errorf("%s, %s sees the login: %s", state, name, between(page, `class="mainc"`, `id="h-ww"`))
			}
		}
		page := f.admin.do("GET", path, nil).Body.String()
		if !strings.Contains(page, ">Emergency admin login</h2>") || !strings.Contains(page, "Use this login only when that does not work.") {
			t.Errorf("%s, the admin: %s", state, between(page, `class="mainc"`, `id="h-ww"`))
		}
	}
	rec := f.dev.do("POST", path+"/login", url.Values{"csrf": {f.dev.csrf(path)}})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "only team admins can see its emergency admin login") || f.g.reveals != 0 {
		t.Fatalf("the installer reveals while on: %d %d", rec.Code, f.g.reveals)
	}
}

// The gateway's message shows in any state; with it, Off keeps its button
// (the gateway's 409 says why if it still cannot).
func TestPersonalSignInMessageInAnyState(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOff)
	for _, state := range []string{client.SignInOff, client.SignInOn, client.SignInTurningOn} {
		f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: state, Message: "upgrade crm first"}})
		part := signinPart(t, f.admin.do("GET", path, nil).Body.String())
		if !strings.Contains(part, "Upgrade crm first.") || strings.Contains(part, "Needs your input") {
			t.Errorf("%s: %s", state, part)
		}
		if state == client.SignInOff && !strings.Contains(part, ">Turn on personal sign-in</a>") {
			t.Errorf("off with a message lost its button: %s", part)
		}
	}
}

// After a failed change, the evidence picks the button: a sign-in
// address means it was on, so Turn off; the gateway's own "turn off and
// on again" offers Turn off, as it says; with nothing to go on, both.
func TestPersonalSignInFailedDirection(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInFailed)
	for _, c := range []struct {
		name string
		s    fakeSignIn
		on   bool // offers Turn on
		off  bool // offers Turn off
	}{
		{"nothing known", fakeSignIn{}, true, true},
		{"a sign-in address", fakeSignIn{URL: "https://crm.example.com/login"}, false, true},
		{"the gateway says turn off", fakeSignIn{PS: &client.PersonalSignIn{Message: "crm's main address moved: turn off and on again"}}, false, true},
	} {
		s := c.s
		if s.PS == nil {
			s.PS = &client.PersonalSignIn{}
		}
		s.PS.Available, s.PS.State = true, client.SignInFailed
		f.g.setSignIn(appID, &s)
		part := signinPart(t, f.admin.do("GET", path, nil).Body.String())
		if strings.Contains(part, "confirm=signin-app-on") != c.on || strings.Contains(part, "confirm=signin-app-off") != c.off {
			t.Errorf("%s: %s", c.name, part)
		}
		if c.name == "the gateway says turn off" && (!strings.Contains(part, ">Turn off personal sign-in</a>") || !strings.Contains(part, "Crm&#39;s main address moved: turn off and on again.")) {
			t.Errorf("%s: %s", c.name, part)
		}
	}
	// What this console saw on its way wins over a guess.
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInTurningOff}})
	f.admin.do("GET", path, nil)
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInFailed}})
	if part := signinPart(t, f.admin.do("GET", path, nil).Body.String()); !strings.Contains(part, "confirm=signin-app-off") || strings.Contains(part, "confirm=signin-app-on") || !strings.Contains(part, ">Try again</a>") {
		t.Errorf("seen turning off: %s", part)
	}
}

// A gateway sentence with words of how the service runs is not shown.
func TestPersonalSignInMessageWithServiceWords(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInFailed)
	for _, msg := range []string{"OIDC discovery failed", "the oauth client a12 was refused", "bundle gitea is not ready", "droplet is busy"} {
		f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInFailed, Message: msg}})
		part := signinPart(t, f.admin.do("GET", path, nil).Body.String())
		if !strings.Contains(part, "Personal sign-in could not be changed. Try again, or contact support.") || strings.Contains(part, msg[:4]) {
			t.Errorf("%q: %s", msg, part)
		}
	}
}

// When the read of personal sign-in fails, the admin login is shown to
// team admins only: it may be the emergency one.
func TestAdminLoginHiddenWhenSignInUnknown(t *testing.T) {
	f := newAppTeam(t)
	appID, path := signinApp(t, f, client.SignInOn)
	f.g.changeApp(appID, func(a *gateway.App) { a.Login = "revealed" })
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInOn}, readsOK: 1})
	if page := f.dev.do("GET", path, nil).Body.String(); strings.Contains(page, "admin login") || strings.Contains(page, "Admin login") {
		t.Fatalf("the developer sees the login while sign-in is unknown")
	}
	f.g.setSignIn(appID, &fakeSignIn{PS: &client.PersonalSignIn{Available: true, State: client.SignInOn}, readsOK: 1})
	if page := f.admin.do("GET", path, nil).Body.String(); !strings.Contains(page, ">Admin login</h2>") {
		t.Fatalf("the admin lost the login while sign-in is unknown")
	}
}
