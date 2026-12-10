package console

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// setApp sets an app's state on the fake stack, as the agent reports it.
func (g *fakeGateway) setApp(name, state, msg string, hosts ...string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.apps {
		if g.apps[i].Name == name {
			g.apps[i].State, g.apps[i].Message = state, msg
			if hosts != nil {
				g.apps[i].Hosts = hosts
			}
			g.apps[i].Placed = state != "removed" && state != "new"
			return g.apps[i].ID
		}
	}
	g.t.Fatalf("no app %s", name)
	return ""
}

func (g *fakeGateway) queuedFor(id string) []gateway.InstallInput {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []gateway.InstallInput
	for _, q := range g.queued {
		if q.App == id {
			out = append(out, q)
		}
	}
	return out
}

func installMarketingKit(t *testing.T, a *browser, id string, form url.Values) *httpResult {
	t.Helper()
	path := "/installs/" + id + "/market/templates/marketing-kit/install"
	form.Set("csrf", a.csrf(path))
	rec := a.do("POST", path, form)
	return &httpResult{code: rec.Code, body: rec.Body.String(), loc: rec.Header().Get("Location")}
}

type httpResult struct {
	code      int
	body, loc string
}

func TestAppStackMaxAppNameMatchesGateway(t *testing.T) {
	if templates.MaxAppName != gateway.MaxAppName {
		t.Fatalf("templates.MaxAppName %d, gateway.MaxAppName %d", templates.MaxAppName, gateway.MaxAppName)
	}
}

func TestStackRefRoundTrip(t *testing.T) {
	r := stackRef{app: strings.Repeat("a", 32), req: "req1", state: "needs-setup", purge: true}
	if got := parseStackRef(r.String()); got != r {
		t.Fatalf("%+v -> %q -> %+v", r, r.String(), got)
	}
}

// An app stack installs app by app through the app path, stops at the app
// that fails without taking the others back, carries on with Try again,
// and is removed app by app, newest first.
func TestAppStackInstallsAppByApp(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	ctx := context.Background()

	form := a.do("GET", "/installs/"+id+"/market/templates/marketing-kit/install", nil)
	body := form.Body.String()
	for _, want := range []string{"listmonk (mail): Admin password", "Ghost (blog): ", "Install listmonk as marketing-kit-mail"} {
		if !strings.Contains(body, want) {
			t.Fatalf("form lacks %q: %s", want, body)
		}
	}
	if strings.Contains(body, "repository") {
		t.Errorf("an app stack's form speaks of a repository")
	}

	// The secret setting is required; nothing is made without it.
	res := installMarketingKit(t, a, id, url.Values{"name": {"promo"}})
	if res.code != http.StatusBadRequest || !strings.Contains(res.body, "Fill in") || len(g.appInputs) != 0 {
		t.Fatalf("no password: %d %v %s", res.code, g.appInputs, res.body)
	}
	res = installMarketingKit(t, a, id, url.Values{"name": {"promo"}, "secret.mail.admin_password": {"correct-horse-battery"}})
	if res.code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", res.code, res.body)
	}
	loc := res.loc
	// Every app recorded the way the app order page records one; nothing
	// queued yet, and no template record or key on the stack.
	if len(g.appInputs) != 3 || g.appInputs[0].Name != "promo-mail" || g.appInputs[0].Recipe != "listmonk" || g.appInputs[1].Name != "promo-stats" ||
		g.appInputs[2].Name != "promo-blog" || g.appInputs[2].Recipe != "ghost" || g.appInputs[0].Template != "" {
		t.Fatalf("apps %+v", g.appInputs)
	}
	// A standard team's stack asks for small for every app, and its form
	// has no size picker (sizes_test.go).
	for _, in := range g.appInputs {
		if in.Size != standardSize {
			t.Errorf("%s asked for size %q", in.Name, in.Size)
		}
	}
	if strings.Contains(body, `name="size"`) {
		t.Error("the stack's form has a size picker")
	}
	if len(g.secretPuts) != 1 || g.secretPuts[0].Name != recipes.SettingsNeed+".admin_password" || g.secretPuts[0].Value != "correct-horse-battery" {
		t.Fatalf("puts %+v", g.secretPuts)
	}
	if len(g.queued) != 0 {
		t.Fatalf("queued before the runner: %+v", g.queued)
	}
	mailID := g.apps[0].ID
	if sa, err := e.store.StackApp(teamOf(t, e, acctOf(t, e, "alice@example.test")), gwInstallID, mailID); err != nil || sa.AppName != "promo-mail" {
		t.Fatalf("the team's record of the app: %+v %v", sa, err)
	}

	e.srv.AdvanceTemplates(ctx)
	if q := g.queuedFor(mailID); len(q) != 1 || q[0].Kind != "recipe" || q[0].Action != "add" || q[0].RequestedBy != "console:template" {
		t.Fatalf("mail queued %+v", g.queued)
	}
	e.srv.AdvanceTemplates(ctx)
	if len(g.queued) != 1 {
		t.Fatalf("ran ahead of the first app: %+v", g.queued)
	}
	if len(runKeys(g)) != 0 {
		t.Fatalf("an app stack made a tool key: %+v", runKeys(g))
	}
	g.finishRequests("done", "")
	g.setApp("promo-mail", "running", "", "lists.example.com")
	e.srv.AdvanceTemplates(ctx)
	statsID := g.apps[1].ID
	if len(g.queuedFor(statsID)) != 1 {
		t.Fatalf("stats not queued: %+v", g.queued)
	}
	page := a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "promo-mail runs at https://lists.example.com") || !strings.Contains(page, "/installs/"+id+"/apps/"+mailID) {
		t.Fatalf("progress page: %s", page)
	}

	// The second app fails: the run stops there, says which and why, and
	// leaves the first in place.
	g.finishRequests("failed", "line one\nhatchyard: the image could not be pulled")
	g.setApp("promo-stats", "failed", "")
	e.srv.AdvanceTemplates(ctx)
	// An app is ours to fix: the customer reads what to do, never the
	// workspace's message; a site admin reads it.
	page = a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, `<span class="pill pill-warn">Needs your input</span>`) || !strings.Contains(page, "Press Try again to go on") {
		t.Fatalf("failed page: %s", page)
	}
	for _, bad := range []string{"image could not be pulled", "did not install", "pill-bad"} {
		if strings.Contains(page, bad) {
			t.Errorf("the customer's failed page shows %q", bad)
		}
	}
	makeSiteAdmin(t, e, "alice@example.test")
	page = a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "For site admins: promo-stats did not install: The image could not be pulled") || !strings.Contains(page, "nothing was rolled back") {
		t.Fatalf("the site admin's failed page: %s", page)
	}
	if _, err := e.store.db.Exec(`UPDATE accounts SET admin = 0 WHERE email = ?`, "alice@example.test"); err != nil {
		t.Fatal(err)
	}
	if len(g.appDeletes) != 0 || len(g.queuedFor(g.apps[2].ID)) != 0 {
		t.Fatalf("deleted %v; queued %+v", g.appDeletes, g.queued)
	}

	// Try again queues the failed app again: placed, so as an upgrade, as
	// its own page would.
	if rec := a.do("POST", loc+"/retry", url.Values{"csrf": {a.csrf(loc)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("retry: %d", rec.Code)
	}
	e.srv.AdvanceTemplates(ctx)
	if q := g.queuedFor(statsID); len(q) != 2 || q[1].Action != "upgrade" {
		t.Fatalf("stats again: %+v", q)
	}
	g.finishRequests("done", "")
	g.setApp("promo-stats", "running", "", "stats.example.com")
	e.srv.AdvanceTemplates(ctx)
	blogID := g.apps[2].ID
	g.finishRequests("done", "")
	g.setApp("promo-blog", "needs-setup", "")
	e.srv.AdvanceTemplates(ctx)
	page = a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "Your marketing kit is installed: promo-mail, promo-stats and promo-blog") || !strings.Contains(page, "promo-blog is installed and waits for you to finish its setup") {
		t.Fatalf("done page: %s", page)
	}
	for _, hidden := range []string{gwInstallID, "127.0.0.1"} {
		if strings.Contains(page, hidden) {
			t.Fatalf("the page shows %s", hidden)
		}
	}

	// Remove: each app, newest first, then their records.
	if rec := a.do("POST", loc+"/remove", url.Values{"csrf": {a.csrf(loc)}, "confirm": {"promo"}, "purge": {"1"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	order := []struct{ name, id string }{{"promo-blog", blogID}, {"promo-stats", statsID}, {"promo-mail", mailID}}
	for _, o := range order {
		e.srv.AdvanceTemplates(ctx)
		q := g.queuedFor(o.id)
		if last := q[len(q)-1]; last.Action != "remove" || !last.Purge || last.Kind != "recipe" {
			t.Fatalf("%s: %+v", o.name, q)
		}
		g.finishRequests("done", "")
		g.setApp(o.name, "removed", "")
	}
	e.srv.AdvanceTemplates(ctx)
	e.srv.AdvanceTemplates(ctx)
	page = a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "Removed") || len(g.appDeletes) != 3 {
		t.Fatalf("not removed; deletes %v: %s", g.appDeletes, page)
	}
}

// When one app cannot be recorded, the apps recorded before it are taken
// back and nothing is installed.
func TestAppStackRecordFailureTakesBack(t *testing.T) {
	_, a, g, _, id := templateSetup(t)
	g.appRefuseName = "promo-stats"
	res := installMarketingKit(t, a, id, url.Values{"name": {"promo"}, "secret.mail.admin_password": {"correct-horse-battery"}})
	if res.code != http.StatusConflict || !strings.Contains(res.body, "promo-stats:") || !strings.Contains(res.body, "taken back") {
		t.Fatalf("install: %d %s", res.code, res.body)
	}
	if len(g.appInputs) != 1 || len(g.appDeletes) != 1 || len(g.apps) != 0 || len(g.queued) != 0 {
		t.Fatalf("apps %+v deletes %v queued %+v", g.appInputs, g.appDeletes, g.queued)
	}
}

// The gateway checks room for the stack's apps together before any is
// recorded; a refusal is shown to the admin as the gateway said it, and
// nothing is recorded. A gateway from before room checks is not asked.
func TestAppStackChecksRoomFirst(t *testing.T) {
	_, a, g, _, id := templateSetup(t)
	msg := "This server doesn't have room for Marketing kit (it needs about 0.2 CPU and 1.2 GB of memory; 300 MB of memory is free). Remove an app you no longer use, or move to a bigger server."
	g.roomRefuse = msg
	res := installMarketingKit(t, a, id, url.Values{"name": {"promo"}, "secret.mail.admin_password": {"correct-horse-battery"}})
	if res.code != http.StatusConflict || !strings.Contains(res.body, html.EscapeString(msg)+" Nothing was installed.") || strings.Contains(res.body, "The gateway refused") {
		t.Fatalf("install: %d %s", res.code, res.body)
	}
	if len(g.rooms) != 1 || len(g.rooms[0].Apps) != 3 || g.rooms[0].Apps[0].Recipe != "listmonk" || g.rooms[0].What == "" {
		t.Fatalf("room checks %+v", g.rooms)
	}
	if len(g.appInputs) != 0 || len(g.queued) != 0 {
		t.Fatalf("recorded %+v queued %+v", g.appInputs, g.queued)
	}
	g.roomRefuse, g.noRoomRoute = "", true
	res = installMarketingKit(t, a, id, url.Values{"name": {"promo"}, "secret.mail.admin_password": {"correct-horse-battery"}})
	if res.code != http.StatusSeeOther || len(g.appInputs) != 3 {
		t.Fatalf("old gateway: %d %+v %s", res.code, g.appInputs, res.body)
	}
}

// A stack whose app needs a credential the team does not have cannot be
// installed yet, and says why.
func TestAppStackNeedsItsCredentials(t *testing.T) {
	_, a, _, _, id := templateSetup(t)
	body := a.do("GET", "/installs/"+id+"/market/templates/private-ai-workspace/install", nil).Body.String()
	if !strings.Contains(body, "Open WebUI (chat): ") || !strings.Contains(body, "chat needs one") {
		t.Fatalf("form: %s", body)
	}
}

// On a fresh workspace with no building blocks, the marketing kit's Umami
// upgrades blue/green, which runs on Argo Rollouts: the run installs Argo
// Rollouts first and waits until the workspace lists it, ready, before it
// queues any app, so Umami's first try works.
func TestAppStackInstallsRolloutsFirst(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	g.bundles = nil
	ctx := context.Background()

	form := a.do("GET", "/installs/"+id+"/market/templates/marketing-kit/install", nil).Body.String()
	if !strings.Contains(form, "Argo Rollouts") {
		t.Fatalf("the form does not say Argo Rollouts comes first: %s", form)
	}
	res := installMarketingKit(t, a, id, url.Values{"name": {"promo"}, "secret.mail.admin_password": {"correct-horse-battery"}})
	if res.code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", res.code, res.body)
	}
	steps := stepsOf(t, e, res.loc)
	var kinds []string
	for _, sp := range steps {
		kinds = append(kinds, sp.Kind)
	}
	if want := []string{runBlock, runApp, runApp, runApp}; !slices.Equal(kinds, want) || steps[0].Title != "Install Argo Rollouts" {
		t.Fatalf("steps %v (%q), want Argo Rollouts first, then the apps", kinds, steps[0].Title)
	}

	e.srv.AdvanceTemplates(ctx)
	if got := queuedBlocks(g); !slices.Equal(got, []string{"add rollouts"}) || len(g.queued) != 1 {
		t.Fatalf("queued %+v, want only Argo Rollouts", g.queued)
	}
	// Installed but not listed yet: no app goes ahead.
	g.mu.Lock()
	g.requests[0].State = "done"
	g.mu.Unlock()
	e.srv.AdvanceTemplates(ctx)
	if len(g.queued) != 1 {
		t.Fatalf("an app was queued before Argo Rollouts was ready: %+v", g.queued)
	}
	g.bundles = append(g.bundles, blockBundles["rollouts"])
	e.srv.AdvanceTemplates(ctx)
	mailID := g.apps[0].ID
	if q := g.queuedFor(mailID); len(q) != 1 || q[0].Kind != "recipe" {
		t.Fatalf("mail not queued after Argo Rollouts: %+v", g.queued)
	}
	g.finishRequests("done", "")
	g.setApp("promo-mail", "running", "", "lists.example.com")
	e.srv.AdvanceTemplates(ctx)
	if statsID := g.apps[1].ID; len(g.queuedFor(statsID)) != 1 {
		t.Fatalf("stats not queued: %+v", g.queued)
	}
	if got := queuedBlocks(g); len(got) != 1 {
		t.Fatalf("building blocks queued again: %v", got)
	}
}
