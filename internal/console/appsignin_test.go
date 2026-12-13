package console

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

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
		case s == nil:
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
		if s == nil {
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
