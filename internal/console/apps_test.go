package console

import (
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/vault"
)

// openAIKey is a well-formed OpenAI key, different per letter.
func openAIKey(c string) url.Values {
	return url.Values{"f_key": {"sk-test" + strings.Repeat(c, 30)}}
}

// appTeam is a team of three, each signed in, with one workspace of the
// fake gateway that the admin added. devIn and conIn are that same
// workspace, as the developer and the contributor open it.
type appTeam struct {
	e                     *testEnv
	g                     *fakeGateway
	admin, dev, con       *browser
	adminID, devID        int64
	adminIn, devIn, conIn string
}

func newAppTeam(t *testing.T) *appTeam {
	t.Helper()
	e := newInstallEnv(t)
	f := &appTeam{e: e, g: newFakeGateway(t, gwKeyA, gwInstallID)}
	f.adminID = e.addAccount("boss@example.test", "a long test password", false)
	f.admin = e.browser("192.0.2.110")
	f.admin.mustSignIn("boss@example.test", "a long test password")
	f.dev, f.devID = joinTeam(t, f.admin, "dev@example.test", "developer", "", "192.0.2.111")
	f.con, _ = joinTeam(t, f.admin, "con@example.test", "contributor", "30", "192.0.2.112")
	f.adminIn = f.admin.mustAddInstall("Boss box", f.g.URL(), gwKeyA)
	f.devIn, f.conIn = f.adminIn, f.adminIn
	return f
}

var appLocation = regexp.MustCompile(`^/installs/[0-9a-f]{32}/apps/([0-9a-f]{32})$`)

// installApp posts the app install form.
func installApp(b *browser, installID string, form url.Values) (int, string) {
	b.e.t.Helper()
	tok := b.csrf("/installs/" + installID + "/apps")
	f := url.Values{"csrf": {tok}}
	for k, v := range form {
		f[k] = v
	}
	rec := b.do("POST", "/installs/"+installID+"/apps", f)
	if m := appLocation.FindStringSubmatch(rec.Header().Get("Location")); rec.Code == http.StatusSeeOther && m != nil {
		return rec.Code, m[1]
	}
	return rec.Code, rec.Body.String()
}

func TestMarketplaceShowsRecipesThenPlatform(t *testing.T) {
	_, a, _, id := marketSetup(t)
	body := a.do("GET", "/installs/"+id+"/market", nil).Body.String()
	apps, platform := strings.Index(body, ">Building blocks</h2>"), strings.Index(body, ">Platform</h2>")
	if apps < 0 || platform < 0 || apps > platform {
		t.Fatalf("want the Building blocks section before the Platform section (%d, %d)", apps, platform)
	}
	for _, want := range []string{`data-app="open-webui"`, `data-app="uptime-kuma"`, "Open WebUI", "OpenAI API key", "Also installs PostgreSQL",
		"/installs/" + id + "/market/open-webui", `data-tool="gitea"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the marketplace lacks %q", want)
		}
	}
	// The install form is one click from the app's own page.
	if page := a.do("GET", "/installs/"+id+"/market/open-webui", nil).Body.String(); !strings.Contains(page, "/installs/"+id+"/apps/new?recipe=open-webui") {
		t.Error("the app page has no install link")
	}
	if strings.Index(body, `data-app="open-webui"`) > platform {
		t.Error("a recipe is drawn in the platform section")
	}
}

func TestInstallAppBindsPushesAndQueues(t *testing.T) {
	f := newAppTeam(t)
	// Enterprise, so the form has its size picker (sizes_test.go).
	setTeamPlan(t, f.e, planEnterprise)
	key := openAIKey("K")
	credID := f.admin.mustAddCredential("openai.api_key", "Team OpenAI", "team", key)

	form := f.admin.do("GET", "/installs/"+f.adminIn+"/apps/new?recipe=open-webui", nil)
	body := form.Body.String()
	if form.Code != http.StatusOK {
		t.Fatalf("form: %d %s", form.Code, body)
	}
	for _, want := range []string{`name="name" value="open-webui"`, `value="small" checked`, "2 GB memory", `name="config.openai_base_url"`,
		`name="config.enable_signup" value="true"`, `name="cred.openai"`, `value="` + credID + `"`, "Team OpenAI (team)",
		"Also installs PostgreSQL for this app", `/credentials/new?type=openai.api_key`} {
		if !strings.Contains(body, want) {
			t.Errorf("the form lacks %q", want)
		}
	}
	if strings.Contains(body, " disabled>") {
		t.Error("the install button is off though a credential exists")
	}

	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"medium"},
		"config.default_models": {"gpt-5-mini"}, "config.enable_signup": {"true"}, "cred.openai": {credID}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	g := f.g
	if len(g.appInputs) != 1 {
		t.Fatalf("%d apps created", len(g.appInputs))
	}
	in := g.appInputs[0]
	if in.Name != "chat" || in.Recipe != "open-webui" || in.Size != "medium" || in.Config["default_models"] != "gpt-5-mini" ||
		in.Config["enable_signup"] != "true" || in.CreatedBy != "console:boss@example.test" {
		t.Fatalf("created %+v", in)
	}
	if _, ok := in.Config["openai_base_url"]; ok {
		t.Error("an untouched default was sent")
	}
	// The value went to the gateway in the PUT body, once, under need.field.
	if len(g.secretPuts) != 1 || g.secretPuts[0] != (secretPut{App: appID, Name: "openai.key", Value: key.Get("f_key")}) {
		t.Fatalf("secret puts %+v", g.secretPuts)
	}
	q := g.queued[len(g.queued)-1]
	if q.Kind != "recipe" || q.Action != "add" || q.App != appID || q.Bundle != "" || q.Purge || q.RequestedBy != "console:boss@example.test" {
		t.Fatalf("queued %+v", q)
	}
	// The vault binding is active for this app, and the console records the need.
	m, _ := f.e.store.MembershipOf(f.adminID)
	b, err := f.e.srv.vault.BindingOf(t.Context(), m.TeamID, credID, appRef(gwInstallID, appID))
	if err != nil || b.State != vault.BindingActive {
		t.Fatalf("binding %+v %v", b, err)
	}
	rows, _ := f.e.store.AppCreds(m.TeamID, gwInstallID, appID)
	if len(rows) != 1 || rows[0].Need != "openai" || rows[0].CredentialID != credID {
		t.Fatalf("app creds %+v", rows)
	}

	// The app page: status, size in plain words, settings, the credential
	// by label only, and the freshness line (no meta refresh).
	page := f.admin.do("GET", "/installs/"+f.adminIn+"/apps/"+appID, nil)
	body = page.Body.String()
	if page.Code != http.StatusOK {
		t.Fatalf("app page: %d", page.Code)
	}
	for _, want := range []string{"chat", "Open WebUI", "Medium", "For a team of up to about 20", "gpt-5-mini", "Team OpenAI", "openai",
		"refreshes every 5s", "Update credentials", "Delete its data now too"} {
		if !strings.Contains(body, want) {
			t.Errorf("the app page lacks %q", want)
		}
	}
	if strings.Contains(body, key.Get("f_key")) {
		t.Fatal("the app page shows the credential value")
	}

	// Running: the address is a link and the page stops refreshing once the
	// request is done.
	g.apps[0].State, g.apps[0].Hosts = "running", []string{"chat.box.example.test", "bad host\"><x"}
	for i := range g.requests {
		g.requests[i].State = "done"
	}
	body = f.admin.do("GET", "/installs/"+f.adminIn+"/apps/"+appID, nil).Body.String()
	if !strings.Contains(body, `href="https://chat.box.example.test"`) || strings.Contains(body, "bad host") || strings.Contains(body, `http-equiv="refresh"`) {
		t.Fatalf("running app page: %s", body)
	}
	// The list and the overview link the app.
	list := f.admin.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String()
	over := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
	for _, b := range []string{list, over} {
		if !strings.Contains(b, "/installs/"+f.adminIn+"/apps/"+appID) || !strings.Contains(b, ">Running<") {
			t.Errorf("the app is not linked: %s", b)
		}
	}
	if !regexp.MustCompile(`<text class="donut-value"[^>]*>1</text>`).MatchString(over) {
		t.Error("the overview does not count the app")
	}

	// A name in use is the gateway's 409, said plainly; nothing more is pushed.
	puts := len(g.secretPuts)
	code, msg := installApp(f.admin, f.adminIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {credID}})
	if code != http.StatusConflict || !strings.Contains(msg, "already exists") || len(g.secretPuts) != puts {
		t.Fatalf("taken name: %d %s", code, msg)
	}
}

func TestInstallFormChecksLikeTheEngine(t *testing.T) {
	f := newAppTeam(t)
	// Enterprise, so the posted size is checked (sizes_test.go).
	setTeamPlan(t, f.e, planEnterprise)
	credID := f.admin.mustAddCredential("openai.api_key", "Team OpenAI", "team", openAIKey("C"))
	base := url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {credID}}
	with := func(k, v string) url.Values {
		f := url.Values{}
		for kk, vv := range base {
			f[kk] = vv
		}
		if v == "" {
			f.Del(k)
		} else {
			f.Set(k, v)
		}
		return f
	}
	for _, c := range []struct {
		name string
		form url.Values
		want string
	}{
		{"reserved name", with("name", "gitea"), "keeps for itself"},
		{"hatchyard prefix", with("name", "hatchyard-x"), "keeps for itself"},
		{"bad name", with("name", "Chat!"), "lower-case letters"},
		{"long name", with("name", strings.Repeat("a", gateway.MaxAppName+1)), "lower-case letters"},
		{"unknown size", with("size", "huge"), "has no size"},
		{"bad bool", with("config.enable_signup", "x"), ""},
		{"unknown setting", with("config.nope", "1"), "no setting called nope"},
		{"secret field for a plain setting", with("secret.default_models", "x"), "no setting called default_models"},
		{"missing credential", with("cred.openai", ""), "Choose which OpenAI API key"},
		{"someone else's credential id", with("cred.openai", "0123456789abcdef0123456789abcdef"), "not one you can use"},
	} {
		code, body := installApp(f.admin, f.adminIn, c.form)
		if c.name == "bad bool" {
			// A checkbox is on whatever its value: not an error.
			if code != http.StatusSeeOther {
				t.Errorf("%s: %d", c.name, code)
			}
			// Free the name for the next cases.
			f.g.apps = nil
			continue
		}
		if code != http.StatusBadRequest || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d, want 400 with %q: %s", c.name, code, c.want, body)
		}
	}
	if n := len(f.g.appInputs); n != 1 {
		t.Fatalf("%d apps created, want only the good one", n)
	}

	// No credential at all: the form says so and links to adding one.
	f2 := newAppTeam(t)
	body := f2.admin.do("GET", "/installs/"+f2.adminIn+"/apps/new?recipe=open-webui", nil).Body.String()
	if !strings.Contains(body, "has no OpenAI API key you can use") || !strings.Contains(body, `href="/credentials/new?type=openai.api_key"`) || !strings.Contains(body, " disabled>") {
		t.Fatalf("blocked form: %s", body)
	}
	if code, _ := installApp(f2.admin, f2.adminIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}}); code != http.StatusBadRequest || len(f2.g.appInputs) != 0 {
		t.Fatalf("install without a credential: %d", code)
	}
	// An app with no needs installs at once.
	if code, _ := installApp(f2.admin, f2.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}}); code != http.StatusSeeOther {
		t.Fatalf("uptime-kuma: %d", code)
	}
	if q := f2.g.queued[len(f2.g.queued)-1]; q.Kind != "recipe" || q.Action != "add" || len(f2.g.secretPuts) != 0 {
		t.Fatalf("queued %+v puts %+v", q, f2.g.secretPuts)
	}
}

func TestContributorCannotInstallOrChangeApps(t *testing.T) {
	f := newAppTeam(t)
	f.admin.mustAddCredential("openai.api_key", "Team OpenAI", "team", openAIKey("Q"))
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("admin install: %d", code)
	}
	// The contributor's own install of the same gateway shows the app, read only.
	page := f.con.do("GET", "/installs/"+f.conIn+"/apps/"+appID, nil)
	if page.Code != http.StatusOK || strings.Contains(page.Body.String(), "Update credentials") || strings.Contains(page.Body.String(), `value="remove"`) {
		t.Fatalf("contributor app page: %d", page.Code)
	}
	market := f.con.do("GET", "/installs/"+f.conIn+"/market", nil).Body.String()
	if strings.Contains(market, "/apps/new?recipe=") {
		t.Error("the contributor is offered an install button")
	}
	if rec := f.con.do("GET", "/installs/"+f.conIn+"/apps/new?recipe=uptime-kuma", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("contributor form: %d", rec.Code)
	}
	tok := f.con.csrf("/installs/" + f.conIn + "/apps")
	created, queued := len(f.g.appInputs), len(f.g.queued)
	for _, p := range []struct {
		path string
		form url.Values
	}{
		{"/installs/" + f.conIn + "/apps", url.Values{"recipe": {"uptime-kuma"}, "name": {"mine"}, "size": {"small"}}},
		{"/installs/" + f.conIn + "/apps/" + appID + "/requests", url.Values{"action": {"upgrade"}}},
		{"/installs/" + f.conIn + "/apps/" + appID + "/requests", url.Values{"action": {"remove"}}},
		{"/installs/" + f.conIn + "/apps/" + appID + "/credentials", url.Values{}},
		{"/installs/" + f.conIn + "/apps/" + appID + "/forget", url.Values{"confirm": {"status"}}},
	} {
		p.form.Set("csrf", tok)
		if rec := f.con.do("POST", p.path, p.form); rec.Code != http.StatusForbidden {
			t.Errorf("contributor POST %s: %d", p.path, rec.Code)
		}
	}
	if len(f.g.appInputs) != created || len(f.g.queued) != queued || len(f.g.appDeletes) != 0 {
		t.Fatal("a contributor changed the stack")
	}
	// Without the csrf field nothing happens either, for anyone.
	if rec := f.admin.do("POST", "/installs/"+f.adminIn+"/apps/"+appID+"/requests", url.Values{"action": {"upgrade"}}); rec.Code != http.StatusForbidden || len(f.g.queued) != queued {
		t.Fatalf("no csrf: %d", rec.Code)
	}
}

// Ruling E5: only the owner binds a personal credential. A developer asks
// the owner, nothing is pushed or queued until the owner approves, and
// Update credentials then finishes the install.
func TestPersonalCredentialNeedsItsOwner(t *testing.T) {
	f := newAppTeam(t)
	bossKey := openAIKey("B")
	bossCred := f.admin.mustAddCredential("openai.api_key", "Boss OpenAI", "me", bossKey)
	devCred := f.dev.mustAddCredential("openai.api_key", "Dev OpenAI", "me", openAIKey("D"))

	// The developer sees their own and may only ask for the admin's, by owner,
	// without its label.
	body := f.dev.do("GET", "/installs/"+f.devIn+"/apps/new?recipe=open-webui", nil).Body.String()
	if !strings.Contains(body, "Dev OpenAI (yours)") || !strings.Contains(body, `value="ask:`+bossCred+`"`) ||
		!strings.Contains(body, "Ask boss@example.test to approve theirs") || strings.Contains(body, "Boss OpenAI") {
		t.Fatalf("developer form: %s", body)
	}
	// The admin may not bind the developer's personal credential directly.
	code, msg := installApp(f.admin, f.adminIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {devCred}})
	if code != http.StatusBadRequest || !strings.Contains(msg, "not one you can use") || len(f.g.appInputs) != 0 {
		t.Fatalf("admin binding a developer's credential: %d %s", code, msg)
	}

	// The developer asks: the app is recorded, nothing is pushed or queued.
	queued := len(f.g.queued)
	code, appID := installApp(f.dev, f.devIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {"ask:" + bossCred}})
	if code != http.StatusSeeOther {
		t.Fatalf("ask: %d %s", code, appID)
	}
	if len(f.g.secretPuts) != 0 || len(f.g.queued) != queued {
		t.Fatalf("pushed %v or queued before approval", f.g.secretPuts)
	}
	m, _ := f.e.store.MembershipOf(f.devID)
	ref := appRef(gwInstallID, appID)
	if b, err := f.e.srv.vault.BindingOf(t.Context(), m.TeamID, bossCred, ref); err != nil || b.State != vault.BindingRequested {
		t.Fatalf("binding %+v %v", b, err)
	}
	if _, err := f.e.srv.vault.Resolve(t.Context(), m.TeamID, ref, vault.Ref{CredentialID: bossCred}); err == nil {
		t.Fatal("a requested binding resolved")
	}
	page := f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+appID, nil).Body.String()
	if !strings.Contains(page, "waits for the owner") || !strings.Contains(page, "the one boss@example.test owns") || strings.Contains(page, "Boss OpenAI") {
		t.Fatalf("waiting app page: %s", page)
	}
	// Queuing an upgrade by hand is refused while it waits.
	tok := f.dev.csrf("/installs/" + f.devIn + "/apps/" + appID)
	if rec := f.dev.do("POST", "/installs/"+f.devIn+"/apps/"+appID+"/requests", url.Values{"csrf": {tok}, "action": {"add"}}); rec.Code != http.StatusConflict || len(f.g.queued) != queued {
		t.Fatalf("queue while waiting: %d", rec.Code)
	}

	// The developer cannot approve; the owner sees the request and does.
	creds := f.admin.do("GET", "/credentials", nil).Body.String()
	if !strings.Contains(creds, "Waiting for your approval") || !strings.Contains(creds, "dev@example.test") || !strings.Contains(creds, "chat") {
		t.Fatalf("owner's credentials page: %s", creds)
	}
	if rec := f.dev.do("POST", "/credentials/"+bossCred+"/approve", url.Values{"csrf": {f.dev.csrf("/credentials")}, "app": {ref}}); rec.Code != http.StatusNotFound && rec.Code != http.StatusForbidden {
		t.Fatalf("developer approving: %d", rec.Code)
	}
	if rec := f.admin.do("POST", "/credentials/"+bossCred+"/approve", url.Values{"csrf": {f.admin.csrf("/credentials")}, "app": {ref}}); rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}

	// Update credentials keeps the approved one, pushes it and installs.
	page = f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+appID, nil).Body.String()
	if !strings.Contains(page, `value="ask:`+bossCred+`" selected>Use boss@example.test&#39;s (approved)`) {
		t.Fatalf("update form: %s", page)
	}
	tok = f.dev.csrf("/installs/" + f.devIn + "/apps/" + appID)
	rec := f.dev.do("POST", "/installs/"+f.devIn+"/apps/"+appID+"/credentials", url.Values{"csrf": {tok}, "cred.openai": {"ask:" + bossCred}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("update credentials: %d %s", rec.Code, rec.Body.String())
	}
	if len(f.g.secretPuts) != 1 || f.g.secretPuts[0] != (secretPut{App: appID, Name: "openai.key", Value: bossKey.Get("f_key")}) {
		t.Fatalf("puts %+v", f.g.secretPuts)
	}
	if q := f.g.queued[len(f.g.queued)-1]; q.Action != "add" || q.App != appID || q.Kind != "recipe" {
		t.Fatalf("queued %+v", q)
	}

	// Switching to the developer's own credential binds it, unbinds the
	// admin's (the developer may withdraw a request-made binding) and
	// redeploys with an upgrade once the app is on the box.
	f.g.apps[0].State, f.g.apps[0].Placed = "running", true
	for i := range f.g.requests {
		f.g.requests[i].State = "done"
	}
	tok = f.dev.csrf("/installs/" + f.devIn + "/apps/" + appID)
	rec = f.dev.do("POST", "/installs/"+f.devIn+"/apps/"+appID+"/credentials", url.Values{"csrf": {tok}, "cred.openai": {devCred}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("switch: %d %s", rec.Code, rec.Body.String())
	}
	if last := f.g.secretPuts[len(f.g.secretPuts)-1]; last.Value != openAIKey("D").Get("f_key") {
		t.Fatal("the new credential was not pushed")
	}
	if q := f.g.queued[len(f.g.queued)-1]; q.Action != "upgrade" {
		t.Fatalf("queued %+v", q)
	}
	if _, err := f.e.srv.vault.BindingOf(t.Context(), m.TeamID, bossCred, ref); err == nil {
		t.Error("the admin's credential is still bound")
	}
}

func TestAppRemoveUpgradeAndForget(t *testing.T) {
	f := newAppTeam(t)
	credID := f.admin.mustAddCredential("openai.api_key", "Team OpenAI", "team", openAIKey("R"))
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {credID}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d", code)
	}
	g := f.g
	g.apps[0].State, g.apps[0].Placed = "running", true
	for i := range g.requests {
		g.requests[i].State = "done"
	}
	path := "/installs/" + f.adminIn + "/apps/" + appID
	post := func(sub string, form url.Values) int {
		form.Set("csrf", f.admin.csrf(path))
		return f.admin.do("POST", path+sub, form).Code
	}
	// Upgrade pushes the credential again, then queues.
	puts := len(g.secretPuts)
	if c := post("/requests", url.Values{"action": {"upgrade"}}); c != http.StatusSeeOther || len(g.secretPuts) != puts+1 || g.queued[len(g.queued)-1].Action != "upgrade" {
		t.Fatalf("upgrade: %d", c)
	}
	g.requests[len(g.requests)-1].State = "done"
	// Purge needs the name typed exactly.
	queued := len(g.queued)
	if c := post("/requests", url.Values{"action": {"remove"}, "purge": {"1"}, "confirm": {"cha"}}); c != http.StatusBadRequest || len(g.queued) != queued {
		t.Fatalf("purge without the name: %d", c)
	}
	if c := post("/requests", url.Values{"action": {"upgrade"}, "purge": {"1"}, "confirm": {"chat"}}); c != http.StatusBadRequest || len(g.queued) != queued {
		t.Fatalf("purge with upgrade: %d", c)
	}
	if c := post("/requests", url.Values{"action": {"explode"}}); c != http.StatusBadRequest {
		t.Fatalf("unknown action: %d", c)
	}
	if c := post("/requests", url.Values{"action": {"remove"}}); c != http.StatusSeeOther || !reflect.DeepEqual(g.queued[len(g.queued)-1], appInput("remove", appID, false, "boss@example.test")) {
		t.Fatalf("remove: %d %+v", c, g.queued[len(g.queued)-1])
	}
	g.requests[len(g.requests)-1].State = "done"
	if c := post("/requests", url.Values{"action": {"remove"}, "purge": {"1"}, "confirm": {"chat"}}); c != http.StatusSeeOther || !g.queued[len(g.queued)-1].Purge {
		t.Fatalf("remove with purge: %d", c)
	}
	// Removed without data: the record may go, with its bindings.
	g.apps[0].State, g.apps[0].Placed, g.apps[0].DataKept = "removed", false, false
	if c := post("/forget", url.Values{"confirm": {"nope"}}); c != http.StatusBadRequest || len(g.appDeletes) != 0 {
		t.Fatalf("forget without the name: %d", c)
	}
	if c := post("/forget", url.Values{"confirm": {"chat"}}); c != http.StatusSeeOther || len(g.appDeletes) != 1 {
		t.Fatalf("forget: %d", c)
	}
	m, _ := f.e.store.MembershipOf(f.adminID)
	if _, err := f.e.srv.vault.BindingOf(t.Context(), m.TeamID, credID, appRef(gwInstallID, appID)); err == nil {
		t.Error("the binding outlived the app")
	}
	if rows, _ := f.e.store.AppCreds(m.TeamID, gwInstallID, appID); len(rows) != 0 {
		t.Error("the console still records the app's credentials")
	}
	if rec := f.admin.do("GET", path, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("forgotten app page: %d", rec.Code)
	}
}

func TestAppPagesIsolation(t *testing.T) {
	f := newAppTeam(t)
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d", code)
	}
	// Another team's install id is a 404, whatever the app id.
	outsider, _ := f.e.signedInBrowser("outsider@example.test", "192.0.2.119")
	for _, p := range []string{"/installs/" + f.adminIn + "/apps", "/installs/" + f.adminIn + "/apps/" + appID, "/installs/" + f.adminIn + "/apps/new?recipe=uptime-kuma"} {
		if rec := outsider.do("GET", p, nil); rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "Boss box") {
			t.Errorf("another team's member GET %s: %d", p, rec.Code)
		}
	}
	// Unknown and malformed app ids on one's own install are 404 too.
	for _, id := range []string{"ffffffffffffffffffffffffffffffff", "../../keys", "ABCDEF"} {
		if rec := f.admin.do("GET", "/installs/"+f.adminIn+"/apps/"+url.PathEscape(id), nil); rec.Code != http.StatusNotFound {
			t.Errorf("app %q: %d", id, rec.Code)
		}
	}
	// An unknown recipe is refused.
	if rec := f.admin.do("GET", "/installs/"+f.adminIn+"/apps/new?recipe=nope", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown recipe: %d", rec.Code)
	}
}

// A secret setting is a password field, goes to the gateway in the app
// record and never comes back in a page (the response scanner learns every
// secret.<name> posted).
func TestSecretSettingsAreNeverShown(t *testing.T) {
	f := newAppTeam(t)
	const recipe = `recipe: 1
name: wiki
version: "1.0.0"
revision: 1
title: Wiki
summary: A test wiki.
category: documents
homepage: https://example.org/wiki
license: MIT
maintainers: [hatch-work]
source:
  image: docker.io/library/nginx:1.27.3@sha256:0a399eb16751829e1af26fea27b20c3ec28d7ab1fb72182879dcae1cca21206a
run:
  user: 101
  ports:
    - { name: http, port: 8080, public: true }
config:
  site_name:      { type: string, default: "Wiki", env: SITE_NAME, describe: "The site's name." }
  admin_password: { type: string, secret: true, env: ADMIN_PASSWORD, describe: "The first admin's password." }
sizes:
  small:  { cpu: 250m, memory: 256Mi }
  medium: { cpu: 500m, memory: 512Mi }
  large:  { cpu: "1",  memory: 1Gi }
health:
  http: { port: http, path: / }
  start: 60s
upgrade:
  strategy: recreate
tools: none
`
	all, err := recipes.LoadAll(fstest.MapFS{"wiki/recipe.yaml": {Data: []byte(recipe)}}, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	f.e.srv.recipes, f.e.srv.recipeNames = all, []string{"wiki"}

	body := f.admin.do("GET", "/installs/"+f.adminIn+"/apps/new?recipe=wiki", nil).Body.String()
	if !strings.Contains(body, `type="password" name="secret.admin_password"`) || !strings.Contains(body, `name="config.site_name" value="Wiki"`) {
		t.Fatalf("form: %s", body)
	}
	const pw = "a-very-secret-admin-password"
	// Drawn again after an error, the secret field comes back empty.
	code, body := installApp(f.admin, f.adminIn, url.Values{"recipe": {"wiki"}, "name": {"Bad!"}, "size": {"small"}, "secret.admin_password": {pw}})
	if code != http.StatusBadRequest || strings.Contains(body, pw) {
		t.Fatalf("redrawn form: %d", code)
	}
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"wiki"}, "name": {"wiki"}, "size": {"small"}, "secret.admin_password": {pw}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	if _, inConfig := f.g.appInputs[0].Config["admin_password"]; inConfig || len(f.g.secretPuts) != 1 || f.g.secretPuts[0] != (secretPut{App: appID, Name: "settings.admin_password", Value: pw}) {
		t.Fatalf("the gateway got config %v and puts %d", f.g.appInputs[0].Config, len(f.g.secretPuts))
	}
	page := f.admin.do("GET", "/installs/"+f.adminIn+"/apps/"+appID, nil).Body.String()
	if strings.Contains(page, pw) || !strings.Contains(page, "<dt>admin_password</dt><dd>set</dd>") {
		t.Fatalf("app page: %s", page)
	}
}

func TestSidebarAppsGoesToTheStacksApps(t *testing.T) {
	_, a, _, id := marketSetup(t)
	body := a.do("GET", "/installs/"+id+"/keys", nil).Body.String()
	if !strings.Contains(between(body, `<aside class="sidebar"`, `</aside>`), `href="/installs/`+id+`/apps"`) {
		t.Fatalf("no apps link: %s", body)
	}
	hub := a.do("GET", "/apps", nil).Body.String()
	if !strings.Contains(hub, "/installs/"+id+"/apps") {
		t.Fatalf("the hub does not open the apps list")
	}
	// The app pages draw from the templates the UTF-8 test reads.
	names := []string{}
	for n := range e2eTemplates() {
		names = append(names, n)
	}
	sort.Strings(names)
	if !slices.Contains(names, "app.html") || !slices.Contains(names, "apps.html") || !slices.Contains(names, "app_new.html") {
		t.Fatalf("templates %v", names)
	}
}

// e2eTemplates are the embedded template files by name.
func e2eTemplates() map[string]bool {
	out := map[string]bool{}
	entries, _ := templateFS.ReadDir("templates")
	for _, en := range entries {
		out[en.Name()] = true
	}
	return out
}

// The open route sends a member only to an app a page would offer Open
// for: anything else is a plain 404.
func TestAppOpenRefusesWhatCannotBeOpened(t *testing.T) {
	f := newAppTeam(t)
	noHosts, removed := strings.Repeat("4", 32), strings.Repeat("5", 32)
	f.g.mu.Lock()
	f.g.apps = append(f.g.apps,
		gateway.App{ID: noHosts, Name: "quiet", Recipe: "uptime-kuma", State: "running"},
		gateway.App{ID: removed, Name: "gone", Recipe: "uptime-kuma", State: "removed", Hosts: []string{"gone.example.org"}})
	f.g.mu.Unlock()
	stack := "/installs/" + f.adminIn + "/apps/"
	for name, id := range map[string]string{"no hosts": noHosts, "unknown app": strings.Repeat("6", 32), "removed": removed} {
		if rec := f.admin.do("GET", stack+id+"/open", nil); rec.Code != http.StatusNotFound || rec.Header().Get("Location") != "" {
			t.Errorf("%s: %d %q", name, rec.Code, rec.Header().Get("Location"))
		}
	}
}

func TestAppOpenable(t *testing.T) {
	hosts := []string{"web.example.org"}
	for _, tc := range []struct {
		a    gateway.App
		want bool
	}{
		{gateway.App{State: "running", Hosts: hosts}, true},
		{gateway.App{State: "running"}, false},
		{gateway.App{State: "running", Hosts: []string{"not a host"}}, false},
		{gateway.App{State: "needs-setup", Hosts: hosts}, false},
		{gateway.App{State: "removed", Hosts: hosts}, false},
		{gateway.App{State: "removing", Hosts: hosts}, false},
		{gateway.App{State: "failed", Hosts: hosts}, false},
	} {
		if got := appOpenable(tc.a); got != tc.want {
			t.Errorf("%s %v: %v, want %v", tc.a.State, tc.a.Hosts, got, tc.want)
		}
	}
}
