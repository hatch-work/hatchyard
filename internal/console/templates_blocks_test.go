package console

import (
	"context"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// blockBundles are the bundles the fake registers when the agent finished
// a block's install: its tools and scopes, as the installer registers them.
var blockBundles = map[string]gateway.Bundle{
	"gitea":    {Name: "gitea", Revision: 1, Scopes: map[string][]string{"read": {"repo_get"}, "write": {"create_org_repo"}}},
	"jenkins":  {Name: "jenkins", Revision: 1, Scopes: map[string][]string{"read": {"build_status"}, "build": {"build_start"}}},
	"argocd":   {Name: "argocd", Revision: 1, Scopes: map[string][]string{"read": {"app_get"}, "deploy": {"app_create"}, "admin": {"app_delete"}}},
	"rollouts": {Name: "rollouts", Revision: 1},
	"registry": {Name: "registry", Revision: 1},
}

// finishBlock is the agent finishing the pending request for bundle b: done
// and registered, or failed with msg.
func (g *fakeGateway) finishBlock(t *testing.T, b, state, msg string) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.requests {
		q := &g.requests[i]
		if q.Kind == "bundle" && q.Bundle == b && q.State == "pending" {
			q.State, q.Message = state, msg
			if state == "done" {
				g.bundles = append(g.bundles, blockBundles[b])
			}
			return
		}
	}
	t.Fatalf("no pending request for %s in %+v", b, g.requests)
}

func stepsOf(t *testing.T, e *testEnv, loc string) []templateStep {
	t.Helper()
	steps, err := e.store.TemplateSteps(path.Base(loc))
	if err != nil {
		t.Fatal(err)
	}
	return steps
}

func queuedBlocks(g *fakeGateway) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for _, q := range g.queued {
		if q.Kind == "bundle" {
			out = append(out, q.Action+" "+q.Bundle)
		}
	}
	return out
}

// Deploy on a workspace with Gitea only: the form says which building
// blocks come first, the run installs each in an order the installer
// takes, waits until the workspace lists it with its tools, then goes on
// with the template's own steps.
func TestTemplateDeployInstallsMissingBlocks(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	g.bundles = []gateway.Bundle{blockBundles["gitea"]}
	form := a.do("GET", "/installs/"+id+"/market/templates/web-app-postgres/install", nil).Body.String()
	for _, want := range []string{"does not have Registry, Argo Rollouts and ArgoCD yet", "about 8 minutes", "Install the image registry"} {
		if !strings.Contains(form, want) {
			t.Fatalf("the form lacks %q: %s", want, form)
		}
	}
	if strings.Contains(form, "callout-warn") || strings.Contains(form, "Platform section") {
		t.Fatalf("the form refuses: %s", form)
	}
	loc := installGuests(t, e, a, id)
	var kinds []string
	for _, sp := range stepsOf(t, e, loc) {
		kinds = append(kinds, sp.Kind+":"+sp.Title)
	}
	want := []string{"block:Install Registry", "block:Install Argo Rollouts", "block:Install ArgoCD"}
	if len(kinds) < 4 || !slices.Equal(kinds[:3], want) || !strings.HasPrefix(kinds[3], "cluster:") {
		t.Fatalf("steps %v", kinds)
	}

	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	if got := queuedBlocks(g); !slices.Equal(got, []string{"add registry"}) {
		t.Fatalf("queued %v", got)
	}
	if g.queued[0].RequestedBy != "console:template" {
		t.Fatalf("requested by %q", g.queued[0].RequestedBy)
	}
	// Waiting: nothing more is queued and no tool key is made.
	e.srv.AdvanceTemplates(ctx)
	if len(g.queued) != 1 || len(runKeys(g)) != 0 {
		t.Fatalf("ran ahead: %+v keys %+v", g.queued, runKeys(g))
	}
	// The request is done but the block is not listed yet: still waiting.
	g.mu.Lock()
	g.requests[0].State = "done"
	g.mu.Unlock()
	e.srv.AdvanceTemplates(ctx)
	if sp := stepsOf(t, e, loc)[0]; sp.State != "running" || !strings.Contains(sp.Detail, "waiting for its tools") {
		t.Fatalf("step %+v", sp)
	}
	g.bundles = append(g.bundles, blockBundles["registry"])
	e.srv.AdvanceTemplates(ctx)
	for _, b := range []string{"rollouts", "argocd"} {
		if got := queuedBlocks(g); got[len(got)-1] != "add "+b {
			t.Fatalf("queued %v, want %s next", got, b)
		}
		g.finishBlock(t, b, "done", "")
		e.srv.AdvanceTemplates(ctx)
	}
	steps := stepsOf(t, e, loc)
	for _, sp := range steps[:3] {
		if sp.State != "done" || !strings.Contains(sp.Detail, "is installed and its tools are ready") {
			t.Fatalf("block step %+v", sp)
		}
	}
	// Then the template's own steps, as without blocks.
	if last := g.queued[len(g.queued)-1]; last.Kind != "template" {
		t.Fatalf("the cluster part was not queued after the blocks: %+v", last)
	}
	g.finishRequests("done", "")
	for range 4 {
		e.srv.AdvanceTemplates(ctx)
	}
	if page := a.do("GET", loc, nil).Body.String(); !strings.Contains(page, "live at https://guests.example.com") {
		t.Fatalf("page: %s", page)
	}
	if len(queuedBlocks(g)) != 3 {
		t.Fatalf("blocks queued %v", queuedBlocks(g))
	}
}

// A block that fails stops the run with the installer's reason; the blocks
// before it stay, and Try again queues the failed one again and carries on.
func TestTemplateBlockFailureAndRetry(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	g.bundles = []gateway.Bundle{blockBundles["gitea"], blockBundles["registry"]}
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishBlock(t, "rollouts", "done", "")
	e.srv.AdvanceTemplates(ctx)
	g.finishBlock(t, "argocd", "failed", "Applying…\nhatchyard: argocd did not answer at https://argocd.example.com within 15m")
	e.srv.AdvanceTemplates(ctx)
	page := a.do("GET", loc, nil).Body.String()
	// A building block is ours to fix: the customer reads what to do, not
	// what the workspace said; site admins read it.
	for _, want := range []string{"Needs your input", "Press Try again to go on", "Try again from the failed step"} {
		if !strings.Contains(page, want) {
			t.Fatalf("the failed page lacks %q: %s", want, page)
		}
	}
	for _, bad := range []string{"did not answer", "argocd.example.com", "pill-bad", ">failed<"} {
		if strings.Contains(page, bad) {
			t.Errorf("the customer's failed page shows %q", bad)
		}
	}
	makeSiteAdmin(t, e, "alice@example.test")
	page = a.do("GET", loc, nil).Body.String()
	for _, want := range []string{"For site admins: ArgoCD could not be installed", "did not answer", "stay installed"} {
		if !strings.Contains(page, want) {
			t.Fatalf("the site admin's failed page lacks %q: %s", want, page)
		}
	}
	if strings.Contains(page, `http-equiv="refresh"`) {
		t.Fatal("a stopped install still refreshes")
	}
	for _, q := range g.queued {
		if q.Action == "remove" {
			t.Fatalf("something was taken away: %+v", q)
		}
	}
	if rec := a.do("POST", loc+"/retry", url.Values{"csrf": {a.csrf(loc)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("retry: %d", rec.Code)
	}
	e.srv.AdvanceTemplates(ctx)
	if got := queuedBlocks(g); !slices.Equal(got, []string{"add rollouts", "add argocd", "add argocd"}) {
		t.Fatalf("queued %v", got)
	}
	g.finishBlock(t, "argocd", "done", "")
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	for range 4 {
		e.srv.AdvanceTemplates(ctx)
	}
	if page := a.do("GET", loc, nil).Body.String(); !strings.Contains(page, "live at https://guests.example.com") {
		t.Fatalf("after retry: %s", page)
	}
}

// A block installed meanwhile (from the Platform section, say) is not
// queued again, and another request for it already open is waited for.
func TestTemplateBlockInstalledElsewhere(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	g.bundles = slices.DeleteFunc(g.bundles, func(b gateway.Bundle) bool { return b.Name == "argocd" })
	loc := installGuests(t, e, a, id)
	g.mu.Lock()
	g.refuse, g.refuseMsg = http.StatusConflict, "a request for argocd is already waiting or running"
	g.mu.Unlock()
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	if sp := stepsOf(t, e, loc)[0]; sp.State != "running" || !strings.Contains(sp.Detail, "another request for ArgoCD") {
		t.Fatalf("step %+v", sp)
	}
	g.mu.Lock()
	g.refuse = 0
	g.mu.Unlock()
	g.bundles = append(g.bundles, blockBundles["argocd"])
	e.srv.AdvanceTemplates(ctx)
	if got := queuedBlocks(g); len(got) != 0 {
		t.Fatalf("queued %v", got)
	}
	if steps := stepsOf(t, e, loc); steps[0].State != "done" || steps[1].Kind != runCluster || steps[1].Ref == "" {
		t.Fatalf("steps %+v", steps)
	}
}

// Removing an install that stopped on a block takes nothing from the
// workspace but the install's record; the blocks stay.
func TestTemplateRemoveBeforeTheClusterPart(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	g.bundles = []gateway.Bundle{blockBundles["gitea"], blockBundles["registry"], blockBundles["rollouts"]}
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishBlock(t, "argocd", "failed", "hatchyard: the cluster has no room")
	e.srv.AdvanceTemplates(ctx)
	if rec := a.do("POST", loc+"/remove", url.Values{"csrf": {a.csrf(loc)}, "confirm": {"guests"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d", rec.Code)
	}
	queued := len(g.queued)
	// Forgetting fails once; Try again goes on removing, not installing.
	g.appDeleteRefuse = http.StatusBadGateway
	e.srv.AdvanceTemplates(ctx)
	makeSiteAdmin(t, e, "alice@example.test")
	if page := a.do("GET", loc, nil).Body.String(); !strings.Contains(page, "did not forget the install") {
		t.Fatalf("page %s", page)
	}
	g.appDeleteRefuse = 0
	if rec := a.do("POST", loc+"/retry", url.Values{"csrf": {a.csrf(loc)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("retry: %d", rec.Code)
	}
	e.srv.AdvanceTemplates(ctx)
	var state string
	e.store.db.QueryRow(`SELECT state FROM template_installs WHERE id = ?`, path.Base(loc)).Scan(&state)
	if state != "removed" {
		t.Fatalf("state %q", state)
	}
	page := a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "Removed") || len(g.queued) != queued || len(g.appDeletes) != 1 {
		t.Fatalf("queued %+v deletes %v page %s", g.queued[queued:], g.appDeletes, page)
	}
}

// A server the console ordered that is too small for a block is refused up
// front, naming the size needed; nothing is made.
func TestTemplateBlocksRefuseASmallServer(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	g.bundles = []gateway.Bundle{blockBundles["gitea"], blockBundles["registry"], blockBundles["rollouts"]}
	acct := acctOf(t, e, "alice@example.test")
	now := ts(e.clock.Now())
	if _, err := e.store.db.Exec(`INSERT INTO orders (id, account_id, team_id, name, state, token_expires_at, region, size, image, install_row, created_at, updated_at)
		VALUES (?, ?, ?, 'Home box', 'ready', ?, 'nyc3', 's-1vcpu-2gb', 'ubuntu-24-04-x64', ?, ?, ?)`,
		strings.Repeat("e", 32), acct, teamOf(t, e, acct), now, id, now, now); err != nil {
		t.Fatal(err)
	}
	form := a.do("GET", "/installs/"+id+"/market/templates/web-app-postgres/install", nil).Body.String()
	if !strings.Contains(form, "needs more room than this workspace has") || strings.Contains(form, "CPUs and") {
		t.Fatalf("standard form: %s", form)
	}
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, teamOf(t, e, acct)); err != nil {
		t.Fatal(err)
	}
	form = a.do("GET", "/installs/"+id+"/market/templates/web-app-postgres/install", nil).Body.String()
	if !strings.Contains(form, "at least 2 CPUs and 4 GB of memory") || !strings.Contains(form, "has 1 CPU and 2 GB") {
		t.Fatalf("form: %s", form)
	}
	path := "/installs/" + id + "/market/templates/web-app-postgres/install"
	rec := a.do("POST", path, url.Values{"csrf": {a.csrf(path)}, "name": {"guests"}, "input.site_title": {"Our guest book"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "ArgoCD, which needs a server with at least 2 CPUs") {
		t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
	}
	if len(g.appInputs) != 0 || len(g.queued) != 0 {
		t.Fatalf("made %+v queued %+v", g.appInputs, g.queued)
	}
	// With every block there, the size is not the template's business.
	g.bundles = append(g.bundles, blockBundles["argocd"])
	installGuests(t, e, a, id)
}

// No missing block: the form says nothing about blocks and the run starts
// with the cluster part, as before.
func TestTemplateWithoutMissingBlocksIsUnchanged(t *testing.T) {
	e, a, _, _, id := templateSetup(t)
	form := a.do("GET", "/installs/"+id+"/market/templates/web-app-postgres/install", nil).Body.String()
	if strings.Contains(form, "comes first") {
		t.Fatalf("form: %s", form)
	}
	loc := installGuests(t, e, a, id)
	if steps := stepsOf(t, e, loc); steps[0].Kind != runCluster || steps[0].Idx != 0 {
		t.Fatalf("steps %+v", steps)
	}
}

// templates.Platform lists each building block after every block its
// bundle requires, and the plan reads the requires from the catalog.
func TestPlatformOrderMatchesTheCatalog(t *testing.T) {
	e, _, _, _, _ := templateSetup(t)
	req := e.srv.blockRequires()
	for i, b := range templates.Platform {
		for _, r := range req[b] {
			if j := slices.Index(templates.Platform, r); j < 0 || j > i {
				t.Errorf("%s requires %s, which templates.Platform lists after it", b, r)
			}
		}
	}
	if !slices.Contains(req["jenkins"], "registry") {
		t.Fatalf("requires %v", req)
	}
}

func TestSizeSlugs(t *testing.T) {
	for slug, want := range map[string]serverSize{"s-4vcpu-8gb": {4, 8}, "s-2vcpu-4gb-amd": {2, 4}, "g-2vcpu-8gb": {2, 8}} {
		if got, ok := parseSizeSlug(slug); !ok || got != want {
			t.Errorf("%s: %v %v", slug, got, ok)
		}
	}
	for _, slug := range []string{"", "s-1vcpu-512mb-10gb", "c-4", "big"} {
		if _, ok := parseSizeSlug(slug); ok {
			t.Errorf("%s read as a size", slug)
		}
	}
}
