package console

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// addTemplateInstallRow records a finished template install for the
// account's stack straight in the database, for the route sweep.
func addTemplateInstallRow(t *testing.T, e *testEnv, accountID int64, installRow, appID string) string {
	t.Helper()
	in, err := e.store.Install(accountID, installRow)
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.store.MembershipOf(accountID)
	if err != nil {
		t.Fatal(err)
	}
	ti := templateInstall{ID: newTemplateID(), TeamID: m.TeamID, StackID: in.InstallID, InstallRow: installRow, AccountID: accountID,
		Template: "website", Name: "acme", AppID: appID, PlanJSON: `{}`, State: "done", CreatedAt: e.clock.Now(), UpdatedAt: e.clock.Now()}
	if err := e.store.InsertTemplateInstall(ti, []templateStep{{Kind: runRepo, Title: "Create the repository", State: "done"}}); err != nil {
		t.Fatal(err)
	}
	return ti.ID
}

// fakeTools is the stack's tools for the runner: the fake gateway for the
// queue and keys, and answers of Gitea, ArgoCD and Jenkins made here.
type fakeTools struct {
	templateOps
	mu       sync.Mutex
	calls    []string
	keys     []string
	buildRes string
	buildErr error
}

func (f *fakeTools) CallTool(ctx context.Context, key, name string, args map[string]any) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
	f.keys = append(f.keys, key)
	switch name {
	case "gitea.create_org_repo":
		return map[string]any{"name": args["body"].(map[string]any)["name"]}, nil
	case "gitea.repo_change_files":
		return map[string]any{"commit": map[string]any{"sha": strings.Repeat("c", 40)}}, nil
	case "argocd.app_create":
		if args["project"] != "app-guests" {
			return nil, errors.New("wrong project")
		}
		return map[string]any{"created": true}, nil
	case "jenkins.build_start":
		if args["SHA"] != strings.Repeat("c", 40) {
			return nil, errors.New("wrong commit")
		}
		return map[string]any{"queue_id": float64(7)}, nil
	case "jenkins.build_wait":
		if f.buildErr != nil {
			return nil, f.buildErr
		}
		return map[string]any{"state": "finished", "result": f.buildRes}, nil
	case "argocd.deploy_and_wait":
		return map[string]any{"state": "healthy"}, nil
	case "argocd.app_delete":
		return map[string]any{}, nil
	}
	return nil, errors.New("no tool " + name)
}

func templateSetup(t *testing.T) (*testEnv, *browser, *fakeGateway, *fakeTools, string) {
	t.Helper()
	e, a, g, id := marketSetup(t)
	g.bundles = []gateway.Bundle{
		{Name: "gitea", Revision: 1, Scopes: map[string][]string{"read": {"repo_get"}, "write": {"create_org_repo"}}},
		{Name: "jenkins", Revision: 1, Scopes: map[string][]string{"read": {"build_status"}, "build": {"build_start"}}},
		{Name: "argocd", Revision: 1, Scopes: map[string][]string{"read": {"app_get"}, "deploy": {"app_create"}, "admin": {"app_delete"}}},
		{Name: "rollouts", Revision: 1},
	}
	e.srv.stackDomain = func(*Install) string { return "example.com" }
	f := &fakeTools{buildRes: "SUCCESS"}
	e.srv.templateOpsFor = func(in *Install) (templateOps, bool) {
		c, ok := e.srv.installClient(in)
		if !ok {
			return nil, false
		}
		f.templateOps = liveOps{Client: c}
		return f, true
	}
	return e, a, g, f, id
}

func (g *fakeGateway) finishRequests(state, msg string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.requests {
		if g.requests[i].State == "pending" {
			g.requests[i].State, g.requests[i].Message = state, msg
		}
	}
}

func installGuests(t *testing.T, e *testEnv, a *browser, id string) string {
	t.Helper()
	path := "/installs/" + id + "/market/templates/web-app-postgres/install"
	rec := a.do("POST", path, url.Values{"csrf": {a.csrf(path)}, "name": {"guests"}, "input.site_title": {"Our guest book"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/installs/"+id+"/templates/") {
		t.Fatalf("redirect to %s", loc)
	}
	return loc
}

func TestTemplateInstallRunsToTheEnd(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	// The marketplace lists the shipped templates, and the form shows the
	// plan in plain words.
	if body := a.do("GET", "/installs/"+id+"/market", nil).Body.String(); !strings.Contains(body, `data-template="web-app-postgres"`) {
		t.Fatal("the shipped template is not in the marketplace")
	}
	form := a.do("GET", "/installs/"+id+"/market/templates/web-app-postgres/install", nil)
	if form.Code != 200 || !strings.Contains(form.Body.String(), "What installing does") || !strings.Contains(form.Body.String(), "Site title") {
		t.Fatalf("form: %d %s", form.Code, form.Body.String())
	}
	loc := installGuests(t, e, a, id)
	if len(g.appInputs) != 1 || g.appInputs[0].Template != "web-app-postgres" || g.appInputs[0].Recipe != "" {
		t.Fatalf("app inputs %+v", g.appInputs)
	}
	if len(g.secretPuts) != 1 || g.secretPuts[0].Name != "input.site_title" || g.secretPuts[0].Value != "Our guest book" {
		t.Fatalf("puts %+v", g.secretPuts)
	}

	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	if len(g.queued) != 1 || g.queued[0].Kind != "template" || g.queued[0].Template == nil || g.queued[0].Template.Namespace != "app-guests" {
		t.Fatalf("queued %+v", g.queued)
	}
	page := a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "running") || !strings.Contains(page, `http-equiv="refresh"`) {
		t.Fatalf("progress page: %s", page)
	}
	// Nothing more happens until the agent finished; the state is in the
	// database, so the next turn (or a console started anew) carries on.
	e.srv.AdvanceTemplates(ctx)
	if len(g.queued) != 1 || len(f.calls) != 0 {
		t.Fatalf("ran ahead: %v %v", g.queued, f.calls)
	}
	g.finishRequests("done", "")
	e.srv.AdvanceTemplates(ctx)
	want := []string{"gitea.create_org_repo", "gitea.repo_change_files", "argocd.app_create", "jenkins.build_start"}
	if strings.Join(f.calls, ",") != strings.Join(want, ",") {
		t.Fatalf("calls %v", f.calls)
	}
	// The install's own key, never the operator key.
	if len(g.keyReqs) != 1 || !strings.HasPrefix(g.keyReqs[0].Name, "tmpl-") || strings.Contains(strings.Join(g.keyReqs[0].Grants, ","), "operator") {
		t.Fatalf("keys %+v", g.keyReqs)
	}
	for _, k := range f.keys {
		if k == gwKeyA || k == "" {
			t.Fatal("a tool was called with the operator key")
		}
	}
	e.srv.AdvanceTemplates(ctx)
	e.srv.AdvanceTemplates(ctx)
	page = a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "live at https://guests.example.com") || !strings.Contains(page, "Ask your AI") {
		t.Fatalf("done page: %s", page)
	}
	if len(g.revoked) != 1 || g.revoked[0] != g.keyReqs[0].Name {
		t.Fatalf("revoked %v", g.revoked)
	}
	// No id or address of the server on the page.
	for _, hidden := range []string{gwInstallID, g.apps[0].ID, "127.0.0.1"} {
		if strings.Contains(page, hidden) {
			t.Fatalf("the page shows %s", hidden)
		}
	}
	list := a.do("GET", "/installs/"+id+"/templates", nil).Body.String()
	if !strings.Contains(list, "guests") || !strings.Contains(list, "done") {
		t.Fatalf("list: %s", list)
	}

	// Remove: ArgoCD first, then the server's part, then the record.
	rec := a.do("POST", loc+"/remove", url.Values{"csrf": {a.csrf(loc)}, "confirm": {"guests"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	e.srv.AdvanceTemplates(ctx)
	if last := g.queued[len(g.queued)-1]; last.Kind != "template" || last.Action != "remove" || last.Template != nil {
		t.Fatalf("remove request %+v", last)
	}
	g.finishRequests("done", "")
	e.srv.AdvanceTemplates(ctx)
	if !strings.Contains(a.do("GET", loc, nil).Body.String(), "removed") || len(g.appDeletes) != 1 {
		t.Fatalf("not removed; deletes %v", g.appDeletes)
	}
}

func TestTemplateInstallStopsWithAPlainReasonAndRetries(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	f.buildRes = "FAILURE"
	e.srv.AdvanceTemplates(ctx)
	e.srv.AdvanceTemplates(ctx)
	page := a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "did not pass") || !strings.Contains(page, "Try again from the failed step") || strings.Contains(page, `http-equiv="refresh"`) {
		t.Fatalf("failed page: %s", page)
	}
	if len(g.revoked) != 1 {
		t.Fatalf("the key of a stopped install was not revoked: %v", g.revoked)
	}
	f.buildRes = "SUCCESS"
	if rec := a.do("POST", loc+"/retry", url.Values{"csrf": {a.csrf(loc)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("retry: %d", rec.Code)
	}
	e.srv.AdvanceTemplates(ctx)
	e.srv.AdvanceTemplates(ctx)
	e.srv.AdvanceTemplates(ctx)
	if page := a.do("GET", loc, nil).Body.String(); !strings.Contains(page, "live at https://guests.example.com") {
		t.Fatalf("after retry: %s", page)
	}
	// The repository was made once and the starter pushed once.
	n := 0
	for _, c := range f.calls {
		if c == "gitea.create_org_repo" || c == "gitea.repo_change_files" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("calls %v", f.calls)
	}

	// The cluster part failing says why, in the agent's words.
	loc2 := ""
	{
		path := "/installs/" + id + "/market/templates/website/install"
		rec := a.do("POST", path, url.Values{"csrf": {a.csrf(path)}, "name": {"acme"}})
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("install website: %d %s", rec.Code, rec.Body.String())
		}
		loc2 = rec.Header().Get("Location")
	}
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("failed", "Applying…\nhatchyard: acme.example.com is already served by another app or tool")
	e.srv.AdvanceTemplates(ctx)
	if page := a.do("GET", loc2, nil).Body.String(); !strings.Contains(page, "already served by another app") {
		t.Fatalf("cluster failure: %s", page)
	}
}

func TestTemplateInstallRefusals(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	path := "/installs/" + id + "/market/templates/web-app-postgres/install"
	// A name the stack has already.
	installGuests(t, e, a, id)
	rec := a.do("POST", path, url.Values{"csrf": {a.csrf(path)}, "name": {"guests"}})
	if rec.Code == http.StatusSeeOther || !strings.Contains(rec.Body.String(), "Nothing was installed") {
		t.Fatalf("same name: %d", rec.Code)
	}
	// A missing platform piece says what to install first.
	g.bundles = g.bundles[:1]
	rec = a.do("POST", path, url.Values{"csrf": {a.csrf("/installs/" + id + "/market")}, "name": {"shop"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Install them from the Platform section") {
		t.Fatalf("missing platform: %d %s", rec.Code, rec.Body.String())
	}
	// A contributor cannot install.
	m, _ := e.store.MembershipOf(acctOf(t, e, "alice@example.test"))
	if _, err := e.store.db.Exec(`UPDATE memberships SET role = ? WHERE account_id = ?`, string(RoleContributor), m.AccountID); err != nil {
		t.Fatal(err)
	}
	rec = a.do("POST", path, url.Values{"csrf": {a.csrf("/installs/" + id + "/market")}, "name": {"shop"}})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("contributor: %d", rec.Code)
	}
	if n := len(g.appInputs); n != 1 {
		t.Fatalf("%d apps made", n)
	}
	var plan string
	e.store.db.QueryRow(`SELECT plan_json FROM template_installs`).Scan(&plan)
	var anyJSON map[string]any
	if json.Unmarshal([]byte(plan), &anyJSON) != nil || strings.Contains(plan, "Our guest book") {
		t.Fatal("the stored plan holds a value")
	}
}

func acctOf(t *testing.T, e *testEnv, email string) int64 {
	t.Helper()
	var id int64
	if err := e.store.db.QueryRow(`SELECT id FROM accounts WHERE email = ?`, email).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
