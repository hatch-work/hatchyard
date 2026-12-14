package console

import (
	"context"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// gatewayAt records a check-in of f's server saying it runs version; the
// fake is an older gateway (no guard) when version is older than
// minActingGatewayVersion.
func gatewayAt(t *testing.T, f *appTeam, version string) {
	t.Helper()
	if err := f.e.store.recordCheckin(installOf(t, f).ID, version, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	old := !versionAtLeast(version, minActingGatewayVersion)
	f.g.setActing(old, !old)
}

// actingOn is the acting of the write calls f's fake saw to path (a
// prefix), from the n-th call on.
func actingOn(f *appTeam, from int, method, path string) []*gateway.ChangeActing {
	var out []*gateway.ChangeActing
	for _, c := range f.g.actingSeen()[from:] {
		if c.Method == method && strings.HasPrefix(c.Path, path) {
			out = append(out, c.Acting)
		}
	}
	return out
}

// Every route that changes what runs gets acting for the signed-in
// member: their account id, email and team role (an admin as admin),
// never anything the form sends.
func TestActingSentAsTheSignedInPerson(t *testing.T) {
	f := newAppTeam(t)
	gatewayAt(t, f, minActingGatewayVersion)
	id, path := envApp(t, f)
	// The form says someone else: ignored.
	if res := envPost(f.admin, path, url.Values{"value.0": {"Shop"}, "acting": {`{"member":"1","role":"admin"}`}, "member": {"1"}, "role": {"admin"}}); res.code != http.StatusSeeOther {
		t.Fatalf("env save: %d %s", res.code, res.body)
	}
	got := actingOn(f, 0, "PATCH", "/api/apps/"+id+"/env")
	if len(got) != 1 || got[0] == nil || got[0].Member != subjectOf(f.adminID) || got[0].Email != "boss@example.test" || got[0].Role != string(RoleAdmin) || got[0].Operator {
		t.Fatalf("env acting %+v", got)
	}
	// A developer adds an app: the install is theirs.
	n := len(f.g.actingSeen())
	code, appID := installApp(f.dev, f.devIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"kuma"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	got = actingOn(f, n, "POST", "/api/installs")
	if len(got) != 1 || got[0] == nil || got[0].Member != subjectOf(f.devID) || got[0].Role != string(RoleDeveloper) {
		t.Fatalf("install acting %+v", got)
	}
	// Who can reach it: PATCH /api/apps/{id}.
	f.g.changeApp(appID, func(a *gateway.App) {
		a.State, a.AllowMode, a.AllowFrom = "running", gateway.AllowAnyone, []gateway.AllowEntry{}
	})
	n = len(f.g.actingSeen())
	if res := reachPost(f.admin, "/installs/"+f.adminIn+"/apps/"+appID, url.Values{"action": {"mode"}, "mode": {"networks"}}); res.code != http.StatusSeeOther {
		t.Fatalf("reach: %d %s", res.code, res.body)
	}
	if got = actingOn(f, n, "PATCH", "/api/apps/"+appID); len(got) != 1 || got[0] == nil || got[0].Role != string(RoleAdmin) {
		t.Fatalf("reach acting %+v", got)
	}
	// The console's own calls send none: the sweeps and pushes.
	n = len(f.g.actingSeen())
	f.e.srv.syncChangePolicies(context.Background())
	f.e.srv.SweepProposals(context.Background())
	f.e.srv.SweepIssuers(context.Background())
	for _, c := range f.g.actingSeen()[n:] {
		if c.Acting != nil {
			t.Errorf("a sweep sent acting on %s %s", c.Method, c.Path)
		}
	}
}

// acting goes to a gateway at minActingGatewayVersion or later; never to
// an older one, not even the console's own {"operator":true}; and to one
// whose release is not known only when it asks (428 acting_required),
// once.
func TestActingFollowsTheGatewayVersion(t *testing.T) {
	for _, tc := range []struct {
		name     string
		version  string // "" not known
		requires bool   // the fake answers 428 without acting
		want     []bool // acting on each env and install call, in order
	}{
		{"older", "v0.3.22", false, []bool{false, false}},
		{"minimum", minActingGatewayVersion, false, []bool{true, true}},
		{"unknown, older gateway", "", false, []bool{false, false}},
		{"unknown, gateway asks", "", true, []bool{false, true, false, true}},
	} {
		f := newAppTeam(t)
		if tc.version != "" {
			gatewayAt(t, f, tc.version)
		} else {
			f.e.srv.uncheckedGatewayVersion = ""
			f.g.setActing(!tc.requires, tc.requires)
		}
		id, path := envApp(t, f)
		if res := envPost(f.admin, path, url.Values{"value.0": {"Shop"}}); res.code != http.StatusSeeOther {
			t.Fatalf("%s: %d %s", tc.name, res.code, res.body)
		}
		code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"kuma"}, "size": {"small"}})
		if code != http.StatusSeeOther {
			t.Fatalf("%s install: %d %s", tc.name, code, appID)
		}
		var got []bool
		for _, c := range f.g.actingSeen() {
			if c.Path == "/api/apps/"+id+"/env" || c.Path == "/api/installs" {
				got = append(got, c.Acting != nil)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: acting on each call %v, want %v", tc.name, got, tc.want)
		}
		// The console's own work: {"operator":true}, except to an older
		// gateway.
		n := len(f.g.actingSeen())
		path = "/installs/" + f.adminIn + "/backups"
		if rec := f.admin.do("POST", path+"/now", url.Values{"csrf": {f.admin.csrf(path)}, "item": {"app:" + appID}}); rec.Code >= 400 {
			t.Fatalf("%s backup: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		own := actingOn(f, n, "POST", "/api/installs")
		if wantOwn := tc.version != "v0.3.22"; len(own) != 1 || (own[0] != nil) != wantOwn || (wantOwn && !own[0].Operator) {
			t.Errorf("%s: backup acting %+v", tc.name, own)
		}
	}
}

// A held save says the change waits (or when it goes live) with a link
// to it, in place of "Saved"; a gateway that holds nothing still says
// "Saved".
func TestActingHeldNotice(t *testing.T) {
	f := newAppTeam(t)
	gatewayAt(t, f, minActingGatewayVersion)
	_, path := envApp(t, f)
	// Not held: as before.
	res := envPost(f.admin, path, url.Values{"value.0": {"Shop"}})
	if res.code != http.StatusSeeOther || !strings.Contains(res.loc, "done=saved") {
		t.Fatalf("not held: %d %q", res.code, res.loc)
	}
	if page := f.admin.do("GET", res.loc, nil).Body.String(); !strings.Contains(page, envSavedText) || strings.Contains(page, "data-held") {
		t.Fatal("a save that was not held does not say Saved")
	}
	// Held: waits for approval.
	f.g.addChange(model.Change{Number: 5, Kind: model.ChangeKindSettings, State: model.ChangeWaitingApproval, AppName: "shop", Summary: "x",
		RequestedBy: model.ChangeActor{Member: subjectOf(f.adminID)}, ApproverSet: model.ChangeApproversAny})
	f.g.holdCalls(5, "")
	res = envPost(f.admin, path, url.Values{"base": {"4"}, "value.0": {"Shop 2"}})
	if res.code != http.StatusSeeOther || !strings.Contains(res.loc, "held=5") || strings.Contains(res.loc, "done=") {
		t.Fatalf("held: %d %q", res.code, res.loc)
	}
	page := f.admin.do("GET", res.loc, nil).Body.String()
	assertChangePage(t, "held", page, changeWaitsText)
	assertHas(t, "held", page, `href="/installs/`+f.adminIn+`/changes/5"`)
	if strings.Contains(page, envSavedText) {
		t.Error("a held save says Saved")
	}
	// Scheduled: goes live at a time in the team's zone.
	at := time.Date(2027, 1, 4, 9, 0, 0, 0, time.UTC)
	f.g.addChange(model.Change{Number: 6, Kind: model.ChangeKindSettings, State: model.ChangeScheduled, AppName: "shop", Summary: "y", GoesLiveAt: at,
		RequestedBy: model.ChangeActor{Member: subjectOf(f.adminID)}, ApproverSet: model.ChangeApproversAny})
	f.g.holdCalls(6, at.Format(time.RFC3339))
	res = envPost(f.admin, path, url.Values{"base": {"5"}, "value.0": {"Shop 3"}})
	page = html.UnescapeString(f.admin.do("GET", res.loc, nil).Body.String())
	assertChangePage(t, "scheduled", page, changeGoesLiveText+"Mon 4 Jan 09:00.")
	// ?held= naming a change that does not wait, or no number, shows
	// nothing.
	for _, q := range []string{"held=4", "held=x", "held=999"} {
		if page := f.admin.do("GET", path+"?"+q, nil).Body.String(); strings.Contains(page, "data-held") {
			t.Errorf("%s shows a held line", q)
		}
	}
}

// A secret's new value that waits says the app keeps the current one:
// the redirect names it, and the page says so.
func TestActingHeldSecret(t *testing.T) {
	f := newAppTeam(t)
	in := installOf(t, f)
	f.g.addChange(model.Change{Number: 8, Kind: model.ChangeKindSettings, State: model.ChangeWaitingApproval, AppName: "shop", Summary: "x",
		RequestedBy: model.ChangeActor{Member: subjectOf(f.adminID)}, ApproverSet: model.ChangeApproversAny})
	a := &client.Acting{}
	ctx := client.WithActing(context.Background(), a)
	c, _ := f.e.srv.installClient(in)
	f.g.holdCalls(8, "")
	a.Who = gateway.ChangeActing{Member: subjectOf(f.adminID), Role: string(RoleAdmin)}
	if err := c.PutAppCredential(ctx, hex32("1"), "settings.admin_password", []byte("pw")); err != nil {
		t.Fatal(err)
	}
	if h := a.Held(); !h.Waiting() || h.Change != 8 || !isSecretRoute(h.Path) {
		t.Fatalf("held %+v", h)
	}
	rec := httptest.NewRecorder()
	lw := &logWriter{ResponseWriter: rec, acting: a}
	lw.Header().Set("Location", "/installs/"+in.ID+"/apps/x?done=saved")
	lw.WriteHeader(http.StatusSeeOther)
	loc := rec.Header().Get("Location")
	if !strings.Contains(loc, "held=8") || !strings.Contains(loc, "what=secret") || strings.Contains(loc, "done=") {
		t.Fatalf("location %q", loc)
	}
	page := html.UnescapeString(f.admin.do("GET", "/installs/"+in.ID+"/changes?held=8&what=secret", nil).Body.String())
	if !strings.Contains(page, changeSecretWaitsText) {
		t.Fatalf("no secret line: %s", between(page, "<main", "</main>"))
	}
}

// Upgrade and removal requests, and a building block from the
// marketplace, carry acting for the person; a backup, the console's own
// work, carries {"operator":true}.
func TestActingOnRequests(t *testing.T) {
	f := newAppTeam(t)
	gatewayAt(t, f, minActingGatewayVersion)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	n := len(f.g.actingSeen())
	for _, form := range []url.Values{{"action": {"upgrade"}}, {"action": {"remove"}, "purge": {"1"}, "confirm": {"crm"}}} {
		form.Set("csrf", f.dev.csrf(path))
		if rec := f.dev.do("POST", path+"/requests", form); rec.Code != http.StatusSeeOther {
			t.Fatalf("%s: %d %s", form.Get("action"), rec.Code, rec.Body.String())
		}
	}
	got := actingOn(f, n, "POST", "/api/installs")
	if len(got) != 2 || got[0] == nil || got[1] == nil || got[0].Member != subjectOf(f.devID) || got[1].Role != string(RoleDeveloper) {
		t.Fatalf("requests acting %+v", got)
	}
	n = len(f.g.actingSeen())
	tok := f.admin.csrf("/installs/" + f.adminIn + "/market")
	if rec := f.admin.do("POST", "/installs/"+f.adminIn+"/requests", url.Values{"csrf": {tok}, "action": {"upgrade"}, "bundle": {"gitea"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("market: %d %s", rec.Code, rec.Body.String())
	}
	if got = actingOn(f, n, "POST", "/api/installs"); len(got) != 1 || got[0] == nil || got[0].Role != string(RoleAdmin) {
		t.Fatalf("market acting %+v", got)
	}
	n = len(f.g.actingSeen())
	tok = f.admin.csrf(path)
	if rec := f.admin.do("POST", "/installs/"+f.adminIn+"/backups/now", url.Values{"csrf": {tok}, "item": {"app:" + appID}}); rec.Code >= 400 {
		t.Fatalf("backup: %d %s", rec.Code, rec.Body.String())
	}
	got = actingOn(f, n, "POST", "/api/installs")
	if len(got) != 1 || got[0] == nil || !got[0].Operator || got[0].Member != "" {
		t.Fatalf("backup acting %+v", got)
	}
}

// Who may change an app's environment (the owner's ruling): admins and
// developers as before; a contributor too, sent as role contributor so
// the change waits for approval, but only to a gateway that takes acting
// (an older one would take it as the operator's: refused); any other
// role (an observer) is refused in plain words.
func TestActingEnvRoles(t *testing.T) {
	f := newAppTeam(t)
	id, path := envApp(t, f)
	// An older gateway: the contributor is refused, nothing is sent.
	gatewayAt(t, f, "v0.3.22")
	res := envPost(f.con, path, url.Values{"value.0": {"Shop"}})
	if res.code != http.StatusForbidden || !strings.Contains(html.UnescapeString(res.body), envContributorWaitText) || len(f.g.envPatches()) != 0 {
		t.Fatalf("contributor on an older gateway: %d %d", res.code, len(f.g.envPatches()))
	}
	gatewayAt(t, f, minActingGatewayVersion)
	page := f.con.do("GET", path, nil).Body.String()
	if !strings.Contains(page, `class="form env-form"`) || strings.Contains(page, "/env/wire") || strings.Contains(page, "Restart now") {
		t.Error("the contributor's page has no save form, or offers Add it back or Restart now")
	}
	// A gateway whose release is not known: refused, as on an older one.
	f.e.srv.uncheckedGatewayVersion = ""
	if _, err := f.e.store.db.Exec(`UPDATE installs SET checkin_version = '', last_checkin_at = NULL`); err != nil {
		t.Fatal(err)
	}
	if res := envPost(f.con, path, url.Values{"value.0": {"Shop"}}); res.code != http.StatusForbidden {
		t.Fatalf("contributor on an unknown gateway: %d", res.code)
	}
	gatewayAt(t, f, minActingGatewayVersion)
	base := 3
	for _, tc := range []struct {
		b    *browser
		role Role
	}{{f.admin, RoleAdmin}, {f.dev, RoleDeveloper}, {f.con, RoleContributor}} {
		n := len(f.g.actingSeen())
		res := envPost(tc.b, path, url.Values{"base": {itoa(int64(base))}, "value.0": {"Shop " + string(tc.role)}})
		if res.code != http.StatusSeeOther {
			t.Fatalf("%s: %d %s", tc.role, res.code, res.body)
		}
		base++
		got := actingOn(f, n, "PATCH", "/api/apps/"+id+"/env")
		if len(got) != 1 || got[0] == nil || got[0].Role != string(tc.role) {
			t.Fatalf("%s acting %+v", tc.role, got)
		}
	}
	// Use this version, as a contributor, goes as theirs too.
	f.g.setEnvVersions(id, "web", []gateway.EnvVersion{{Version: 6}, {Version: 2}})
	n := len(f.g.actingSeen())
	rec := f.con.do("POST", path+"/use", url.Values{"csrf": {f.con.csrf(path)}, "component": {"web"}, "version": {"2"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("use: %d %s", rec.Code, rec.Body.String())
	}
	if got := actingOn(f, n, "POST", "/api/apps/"+id+"/env/use"); len(got) != 1 || got[0] == nil || got[0].Role != string(RoleContributor) {
		t.Fatalf("use acting %+v", got)
	}
	// Add it back stays admins' and developers'.
	if rec := f.con.do("POST", path+"/wire", url.Values{"csrf": {f.con.csrf(path)}, "component": {"web"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("contributor wire: %d", rec.Code)
	}
	// Any other role, such as an observer: refused.
	in := installOf(t, f)
	r := httptest.NewRequest("POST", path, strings.NewReader("component=web"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.ParseForm()
	r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, &reqState{account: &Account{ID: f.devID}, member: &Membership{TeamID: in.TeamID, AccountID: f.devID, Role: "observer"}}))
	r = r.WithContext(client.WithActing(r.Context(), &client.Acting{}))
	w := httptest.NewRecorder()
	if _, _, _, ok := f.e.srv.loadEnvChange(w, r, in, true); ok || w.Code != http.StatusForbidden || !strings.Contains(html.UnescapeString(w.Body.String()), "Only admins and developers") {
		t.Fatalf("observer: %v %d", ok, w.Code)
	}
}

// The site pages: a template install from a repository (JSON) and from
// uploaded files (multipart, in the header) carry acting.
func TestActingOnSiteInstalls(t *testing.T) {
	f, sg := newSiteTeam(t)
	gatewayAt(t, f, minActingGatewayVersion)
	sg.answer = `{"install_id":"run1","app":"` + siteApp + `"}`
	path := websiteForm(f.adminIn)
	rec := f.admin.do("POST", path, url.Values{"csrf": {f.admin.csrf(path)}, "name": {"acme"}, "start_from": {"repo"},
		"source_repo": {"https://example.com/acme/site"}, "source_ref": {"dev"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("from repo: %d %s", rec.Code, rec.Body.String())
	}
	if got := actingOn(f, 0, "POST", "/api/templates/install"); len(got) != 1 || got[0] == nil || got[0].Member != subjectOf(f.adminID) {
		t.Fatalf("from repo acting %+v", got)
	}
	n := len(f.g.actingSeen())
	tok := f.admin.csrf(websiteForm(f.adminIn))
	body, ct := uploadBody(tok, [][2]string{{"name", "acme2"}, {"start_from", "upload"}}, []upFile{{"site/index.html", []byte("<h1>hi</h1>")}})
	if rec := f.admin.postUpload(websiteUpload(f.adminIn), ct, body); rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	if got := actingOn(f, n, "POST", "/api/templates/install-files"); len(got) != 1 || got[0] == nil || got[0].Role != string(RoleAdmin) {
		t.Fatalf("upload acting %+v", got)
	}
}

// App roles carry acting.
func TestActingOnRoles(t *testing.T) {
	f := newAppTeam(t)
	gatewayAt(t, f, minActingGatewayVersion)
	appID, path := signinApp(t, f, gateway.SigninOff)
	f.g.setSignIn(appID, &fakeSignIn{PS: &gateway.AppPersonalSignin{Available: true, State: gateway.SigninOff}, Roles: map[string]string{}})
	n := len(f.g.actingSeen())
	res := rolesPost(f.admin, path, url.Values{"role." + itoa(f.devID): {"admin"}, "rolewas." + itoa(f.devID): {""}})
	if res.code >= 400 {
		t.Fatalf("roles: %d %s", res.code, res.body)
	}
	if got := actingOn(f, n, "PATCH", "/api/apps/"+appID); len(got) != 1 || got[0] == nil || got[0].Role != string(RoleAdmin) {
		t.Fatalf("roles acting %+v", got)
	}
}

// The guard itself: on a gateway that takes acting, a call to an acting
// route without it fails the test; other routes, and an older gateway's
// calls, do not.
func TestActingGuard(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{"POST", "/api/installs", true}, {"PATCH", "/api/apps/a1", true}, {"DELETE", "/api/apps/a1", true},
		{"POST", "/api/apps/a1/upgrade", true}, {"PATCH", "/api/apps/a1/env", true}, {"POST", "/api/apps/a1/env/use", true},
		{"PUT", "/api/apps/a1/secrets/K", true}, {"POST", "/api/apps/a1/env/wire", true}, {"POST", "/api/templates/install", true}, {"POST", "/api/templates/install-files", true},
		{"POST", "/api/apps/a1/restart", false}, {"PUT", "/api/admin/door-client", false}, {"GET", "/api/apps/a1", false},
	} {
		if got := isActingRoute(tc.method, tc.path); got != tc.want {
			t.Errorf("%s %s: %v", tc.method, tc.path, got)
		}
	}
	g := &fakeGateway{}
	g.act.seen = []fakeActingCall{{Method: "POST", Path: "/api/installs"}}
	ft := &guardT{}
	g.checkActing(ft)
	if !ft.failed {
		t.Fatal("a call without acting passed the guard")
	}
	g.act.seen = []fakeActingCall{{Method: "POST", Path: "/api/installs", Acting: &gateway.ChangeActing{Operator: true}}, {Method: "POST", Path: "/api/apps/a1/restart"}}
	ft = &guardT{}
	g.checkActing(ft)
	if ft.failed {
		t.Fatal("the console's own call, or another route, failed the guard")
	}
}

// guardT records whether the guard failed.
type guardT struct{ failed bool }

func (g *guardT) Errorf(string, ...any) { g.failed = true }
