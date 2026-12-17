package console

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// addTemplateInstallRow records a finished template install for the
// account's stack straight in the database, for the route sweep.
func addTemplateInstallRow(t *testing.T, e *testEnv, accountID int64, installRow, appID string) string {
	t.Helper()
	in, err := e.store.Install(teamOf(t, e, accountID), installRow)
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
// queue and keys, and a Gitea, ArgoCD and pipeline made here. A push to
// main runs the pipeline at once: buildRes decides its outcome, and a
// passing build deploys the commit to every application.
type fakeTools struct {
	templateOps
	mu       sync.Mutex
	calls    []string
	keys     []string
	buildRes string // SUCCESS, FAILURE or "" (still running)
	// deployActing is who the last deploy's change was asked for as.
	deployActing *gateway.ChangeActing
	// deployRequest is the cluster request the last deploy named.
	deployRequest string
	repos         map[string]string // name -> description
	// waiting are the changes that wait for approval.
	waiting map[int64]bool
	head    string // main's head commit
	headMsg string
	apps    map[string]map[string]any // ArgoCD applications by name
	pushes  int
	// pushed are the files of the last push, path -> content.
	pushed map[string]string
	// pushDuring: someone pushes once the starter's build passed, so the
	// pipeline deploys a newer commit. history is main's commits, oldest first.
	pushDuring bool
	history    []string
	// queue: the gateway's build queue reports instead of Jenkins: no
	// hatchyard/audit status, a failure on hatchyard/build-web only, and a
	// pass on hatchyard/build only.
	queue bool
}

func (f *fakeTools) CallTool(ctx context.Context, key, name string, args map[string]any) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, name)
	f.keys = append(f.keys, key)
	if f.repos == nil {
		f.repos, f.apps = map[string]string{}, map[string]map[string]any{}
	}
	switch name {
	case "gitea.org_list_repos":
		var items []any
		for n := range f.repos {
			items = append(items, map[string]any{"name": n})
		}
		return map[string]any{"items": items}, nil
	case "gitea.create_org_repo":
		body := args["body"].(map[string]any)
		n := body["name"].(string)
		if _, ok := f.repos[n]; ok {
			return nil, errors.New("The repository with the same name already exists.")
		}
		f.repos[n], _ = body["description"].(string)
		f.head, f.headMsg = strings.Repeat("a", 40), "Initial commit"
		f.history = append(f.history, f.head)
		return map[string]any{"name": n}, nil
	case "gitea.repo_get":
		d, ok := f.repos[args["repo"].(string)]
		if !ok {
			return nil, errors.New("not found")
		}
		return map[string]any{"description": d}, nil
	case "gitea.repo_get_branch":
		return map[string]any{"commit": map[string]any{"id": f.head, "message": f.headMsg + "\n"}}, nil
	case "gitea.repo_get_contents":
		return nil, errors.New("not found")
	case "gitea.repo_change_files":
		f.pushes++
		f.pushed = map[string]string{}
		for _, x := range args["body"].(map[string]any)["files"].([]map[string]any) {
			b, _ := base64.StdEncoding.DecodeString(x["content"].(string))
			f.pushed[x["path"].(string)] = string(b)
		}
		f.head = strings.Repeat("c", 39) + string(rune('0'+f.pushes))
		f.history = append(f.history, f.head)
		f.headMsg = args["body"].(map[string]any)["message"].(string)
		return map[string]any{"commit": map[string]any{"sha": f.head}}, nil
	case "gitea.repo_get_combined_status_by_ref":
		var st []any
		if args["ref"] == f.head && f.queue {
			switch f.buildRes {
			case "FAILURE":
				st = append(st, map[string]any{"context": "hatchyard/build-web", "status": "failure", "description": "the build failed (kaniko exited 1); read the log with builds.log"})
			case "SUCCESS":
				st = append(st, map[string]any{"context": "hatchyard/build", "status": "success"})
			}
		} else if args["ref"] == f.head && f.buildRes != "" {
			st = append(st, map[string]any{"context": "hatchyard/audit", "status": "success"})
			res := map[string]string{"SUCCESS": "success", "FAILURE": "failure"}[f.buildRes]
			st = append(st, map[string]any{"context": "hatchyard/build", "status": res, "description": "Not built: the Dockerfile has no FROM line"})
			if f.pushDuring && res == "success" {
				f.pushDuring = false
				f.head = strings.Repeat("d", 40)
				f.history = append(f.history, f.head)
			}
		}
		return map[string]any{"statuses": st}, nil
	case "gitea.repo_get_all_commits":
		var items []any
		for i := len(f.history) - 1; i >= 0; i-- {
			if len(items) > 0 || f.history[i] == args["sha"] {
				items = append(items, map[string]any{"sha": f.history[i]})
			}
		}
		return map[string]any{"items": items}, nil
	case "argocd.app_create":
		if args["project"] != "app-guests" || args["source_repo"] != "yard/guests" || args["name"] != "yard-guests" {
			return nil, errors.New("wrong application")
		}
		f.apps[args["name"].(string)] = map[string]any{"metadata": map[string]any{"name": args["name"], "annotations": map[string]any{"hatchyard.dev/source-repo": args["source_repo"]}},
			"spec": map[string]any{"project": args["project"], "destination": map[string]any{"namespace": args["namespace"]}, "source": map[string]any{"repoURL": args["repo_url"]}}}
		return map[string]any{"created": true}, nil
	case "argocd.app_list":
		var items []any
		for _, a := range f.apps {
			items = append(items, a)
		}
		return map[string]any{"items": items}, nil
	case "argocd.app_get":
		a, ok := f.apps[args["name"].(string)]
		if !ok {
			return nil, errors.New(`the tool answered with status 404: {"error":"application not found"}`)
		}
		if f.buildRes == "SUCCESS" {
			// The pipeline deployed main's head.
			a["metadata"].(map[string]any)["annotations"].(map[string]any)["hatchyard.dev/deployed-sha"] = f.head
		}
		return map[string]any{"metadata": a["metadata"], "spec": a["spec"], "status": map[string]any{"health": map[string]any{"status": "Healthy"}, "sync": map[string]any{"status": "Synced"}}}, nil
	case "argocd.app_delete":
		if args["cascade"] != true {
			return nil, errors.New("not with cascade")
		}
		delete(f.apps, args["name"].(string))
		return map[string]any{}, nil
	}
	return nil, errors.New("no tool " + name)
}

// RequestDeploy plays the workspace's change queue: the change goes live at
// once (an admin's) and its release makes the application.
func (f *fakeTools) RequestDeploy(ctx context.Context, in gateway.ConsoleDeployRequest) (model.ChangeAnswer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "changes.deploy")
	f.deployActing = in.Acting
	f.deployRequest = in.Request
	d := in.Deploy
	if d.Project != "app-guests" || d.SourceRepo != "yard/guests" || d.App != "yard-guests" || len(in.Commit) != 40 {
		return model.ChangeAnswer{}, errors.New("wrong application")
	}
	if f.apps == nil {
		f.apps = map[string]map[string]any{}
	}
	f.apps[d.App] = map[string]any{"metadata": map[string]any{"name": d.App, "annotations": map[string]any{"hatchyard.dev/source-repo": d.SourceRepo}},
		"spec": map[string]any{"project": d.Project, "destination": map[string]any{"namespace": d.Namespace}, "source": map[string]any{"repoURL": d.RepoURL}}}
	return model.ChangeAnswer{Change: 1, State: model.ChangeLive, Words: "Live."}, nil
}

func (f *fakeTools) GetChange(ctx context.Context, n int64) (gateway.ChangeView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.waiting[n] {
		return gateway.ChangeView{Change: model.Change{Number: n, State: model.ChangeWaitingApproval, ApprovalNeeded: true}}, nil
	}
	return gateway.ChangeView{Change: model.Change{Number: n, State: model.ChangeLive}}, nil
}

// A developer's install is held by the workspace under a change: the run
// says so and waits, and nothing of the install (repository, build,
// application) starts until the change goes live. The deploy then names
// the cluster request, so the install's one approval covers it.
func TestTemplateClusterWaitsForItsChange(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	g.mu.Lock()
	g.holdChange = 9
	g.mu.Unlock()
	f.mu.Lock()
	f.waiting = map[int64]bool{9: true}
	f.mu.Unlock()
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	for range 3 {
		e.srv.AdvanceTemplates(ctx)
	}
	if steps := stepsOf(t, e, loc); steps[0].Kind != runCluster || !strings.Contains(steps[0].Detail, "Waiting for a person to approve change #9 before it goes live.") {
		t.Fatalf("the run doesn't say what it waits for: %+v", steps[0])
	}
	if n := f.called("gitea.create_org_repo") + f.called("changes.deploy"); n != 0 {
		t.Fatalf("the install went on before its change: %v", f.calls)
	}
	if w := g.queuedActing[len(g.queuedActing)-1]; w == nil || w.Member == "" {
		t.Fatalf("the cluster request went without the person: %+v", w)
	}
	// Approved and handed on: the installer runs it, and the run goes on.
	f.mu.Lock()
	f.waiting = nil
	f.mu.Unlock()
	g.mu.Lock()
	for i := range g.requests {
		if g.requests[i].State == "held" {
			g.requests[i].State = "done"
		}
	}
	g.mu.Unlock()
	for range 6 {
		e.srv.AdvanceTemplates(ctx)
	}
	f.mu.Lock()
	req := f.deployRequest
	f.mu.Unlock()
	if req == "" || req != g.requests[len(g.requests)-1].ID {
		t.Fatalf("the deploy named cluster request %q, want %q (calls %v)", req, g.requests[len(g.requests)-1].ID, f.calls)
	}
}

// QueueInstallActing is the workspace's.
func (f *fakeTools) QueueInstallActing(ctx context.Context, in gateway.InstallInput, acting gateway.ChangeActing) (gateway.InstallRequest, error) {
	return f.templateOps.(actingInstallOps).QueueInstallActing(ctx, in, acting)
}

// DeleteAppActing is the workspace's.
func (f *fakeTools) DeleteAppActing(ctx context.Context, id string, acting gateway.ChangeActing) (int64, error) {
	return f.templateOps.(actingDeleteOps).DeleteAppActing(ctx, id, acting)
}

// CreateKeyFor is the workspace's: the run's key is made there.
func (f *fakeTools) CreateKeyFor(ctx context.Context, name string, grants []string, ttl time.Duration, owner, mode string) (string, gateway.Key, error) {
	return f.templateOps.(ownedKeyOps).CreateKeyFor(ctx, name, grants, ttl, owner, mode)
}

func (f *fakeTools) called(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == name {
			n++
		}
	}
	return n
}

// runKeys are the keys the runner made (not the plan's read keys).
func runKeys(g *fakeGateway) []gateway.Key {
	var out []gateway.Key
	for _, k := range g.keyReqs {
		if !strings.HasPrefix(k.Name, "tmpl-plan-") {
			out = append(out, k)
		}
	}
	return out
}

func runRevoked(g *fakeGateway) []string {
	var out []string
	for _, k := range g.revoked {
		if !strings.HasPrefix(k, "tmpl-plan-") {
			out = append(out, k)
		}
	}
	return out
}

func templateSetup(t *testing.T) (*testEnv, *browser, *fakeGateway, *fakeTools, string) {
	t.Helper()
	e, a, g, id := marketSetup(t)
	g.bundles = []gateway.Bundle{
		{Name: "gitea", Revision: 1, Scopes: map[string][]string{"read": {"repo_get"}, "write": {"create_org_repo"}}},
		{Name: "jenkins", Revision: 1, Scopes: map[string][]string{"read": {"build_status"}, "build": {"build_start"}}},
		{Name: "argocd", Revision: 1, Scopes: map[string][]string{"read": {"app_get"}, "deploy": {"app_create"}, "admin": {"app_delete"}}},
		{Name: "rollouts", Revision: 1},
		{Name: "registry", Revision: 1},
	}
	e.srv.stackDomain = func(*Install) string { return "example.com" }
	f := &fakeTools{buildRes: "SUCCESS", repos: map[string]string{}, apps: map[string]map[string]any{}}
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

// Hosts are planned and claimed under the domain the gateway says it
// serves (the test gateway's address is an IP, so it gives none).
func TestTemplateHostsUnderTheGatewaysDomain(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	e.srv.stackDomain = nil
	g.mu.Lock()
	g.info.Domain = "example.test"
	g.mu.Unlock()
	installGuests(t, e, a, id)
	g.mu.Lock()
	ins := slices.Clone(g.appInputs)
	g.mu.Unlock()
	if len(ins) == 0 || len(ins[0].Hosts) == 0 {
		t.Fatalf("no hosts claimed: %+v", ins)
	}
	for _, h := range ins[0].Hosts {
		if !strings.HasSuffix(h, ".example.test") {
			t.Errorf("host %s is not under the gateway's domain", h)
		}
	}
}

// When the person who started an install no longer has access (here, a
// contributor whose access ended), its next step stops in plain words and
// nothing goes out for them.
func TestTemplateStepStopsWhenItsPersonsAccessEnded(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	loc := installGuests(t, e, a, id)
	f.calls = nil
	if _, err := e.store.db.Exec(`UPDATE memberships SET expires_at = ?`, ts(e.clock.Now().Add(-time.Second))); err != nil {
		t.Fatal(err)
	}
	e.srv.AdvanceTemplates(context.Background())
	if len(g.queued) != 0 || len(f.calls) != 0 {
		t.Fatalf("a call went out: queued %v calls %v", g.queued, f.calls)
	}
	steps := stepsOf(t, e, loc)
	if len(steps) == 0 || steps[0].State != "failed" || steps[0].Detail != "The person who started this install no longer has access; ask an admin to retry it." {
		t.Fatalf("steps %+v", steps)
	}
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

	// The plan read what the stack has, with a read-only key it revoked.
	for _, k := range g.keyReqs {
		if strings.HasPrefix(k.Name, "tmpl-plan-") && strings.Join(k.Grants, ",") != "gitea:read,argocd:read" {
			t.Fatalf("plan key %+v", k)
		}
	}
	if len(g.keyReqs) == 0 || len(g.revoked) != len(g.keyReqs) || f.called("gitea.org_list_repos") == 0 || f.called("argocd.app_list") == 0 {
		t.Fatalf("plan keys %+v revoked %v calls %v", g.keyReqs, g.revoked, f.calls)
	}
	f.calls = nil

	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	if len(g.queued) != 1 || g.queued[0].Kind != "template" || g.queued[0].Template == nil || g.queued[0].Template.Namespace != "app-guests" {
		t.Fatalf("queued %+v", g.queued)
	}
	page := a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "Setting up") || !strings.Contains(page, `http-equiv="refresh"`) {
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
	// The repository and the push, which runs the pipeline; nothing starts
	// a build by hand, and nothing makes the application before its change.
	calls := strings.Join(f.calls, ",")
	if !strings.HasPrefix(calls, "gitea.create_org_repo,") || !strings.Contains(calls, "gitea.repo_change_files") || strings.Contains(calls, "jenkins.") || strings.Contains(calls, "argocd.app_create") {
		t.Fatalf("calls %v", f.calls)
	}
	// The install's own key, never the operator key, and no more than it needs.
	keys := runKeys(g)
	if len(keys) != 1 || !strings.HasPrefix(keys[0].Name, "tmpl-") || strings.Join(keys[0].Grants, ",") != "argocd:deploy,argocd:read,gitea:read,gitea:write" ||
		keys[0].ChangeMode != model.ChangeModeRequest || keys[0].Owner == "" {
		t.Fatalf("keys %+v", keys)
	}
	for _, k := range f.keys {
		if k == gwKeyA || k == "" {
			t.Fatal("a tool was called with the operator key")
		}
	}
	for range 3 {
		e.srv.AdvanceTemplates(ctx)
	}
	page = a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "live at https://guests.example.com") || !strings.Contains(page, "Ask your AI") {
		t.Fatalf("done page: %s", page)
	}
	if r := runRevoked(g); len(r) != 1 || r[0] != keys[0].Name {
		t.Fatalf("revoked %v", r)
	}
	// No id or address of the server on the page.
	for _, hidden := range []string{gwInstallID, g.apps[0].ID, "127.0.0.1"} {
		if strings.Contains(page, hidden) {
			t.Fatalf("the page shows %s", hidden)
		}
	}
	list := a.do("GET", "/installs/"+id+"/templates", nil).Body.String()
	if !strings.Contains(list, "guests") || !strings.Contains(list, `<span class="pill pill-ok">Running</span>`) {
		t.Fatalf("list: %s", list)
	}

	// Remove: the console deletes nothing itself. It asks the workspace
	// for the removal as the person, so it waits for approval by the
	// team's rules; the workspace's removal stops ArgoCD's applications
	// before it takes the namespace away.
	rec := a.do("POST", loc+"/remove", url.Values{"csrf": {a.csrf(loc)}, "confirm": {"guests"}, "purge": {"1"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	for range 2 {
		e.srv.AdvanceTemplates(ctx)
	}
	if f.called("argocd.app_delete") != 0 {
		t.Fatalf("the console deleted an application itself: %v", f.calls)
	}
	// A removing install's key only reads.
	keys = runKeys(g)
	if len(keys) != 2 || !strings.Contains(keys[1].Name, "-rm-") || strings.Join(keys[1].Grants, ",") != "argocd:read" ||
		keys[1].ChangeMode != model.ChangeModeRequest {
		t.Fatalf("remove key %+v", keys)
	}
	if last := g.queued[len(g.queued)-1]; last.Kind != "template" || last.Action != "remove" || last.Template != nil || !last.Purge {
		t.Fatalf("remove request %+v", last)
	}
	// Every request of the run went as the person.
	for i, w := range g.queuedActing {
		if g.queued[i].Kind != "bundle" && (w == nil || w.Member == "" || w.Operator) {
			t.Fatalf("request %d (%+v) went without the person: %+v", i, g.queued[i], w)
		}
	}
	// The workspace's removal stops ArgoCD's application.
	f.mu.Lock()
	delete(f.apps, "yard-guests")
	f.mu.Unlock()
	g.finishRequests("done", "")
	e.srv.AdvanceTemplates(ctx)
	if page := a.do("GET", loc, nil).Body.String(); !strings.Contains(page, "Removed") || len(g.appDeletes) != 1 {
		t.Fatalf("not removed; deletes %v", g.appDeletes)
	}
	// A removed install frees its name.
	f.repos = map[string]string{}
	installGuests(t, e, a, id)
}

// A remove that keeps the data finishes, and says what was kept.
func TestTemplateRemoveKeepsTheData(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	for range 4 {
		e.srv.AdvanceTemplates(ctx)
	}
	if rec := a.do("POST", loc+"/remove", url.Values{"csrf": {a.csrf(loc)}, "confirm": {"guests"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d", rec.Code)
	}
	g.appDeleteRefuse = http.StatusConflict
	for range 2 {
		e.srv.AdvanceTemplates(ctx)
	}
	g.finishRequests("done", "")
	e.srv.AdvanceTemplates(ctx)
	page := a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "Removed") || !strings.Contains(page, "Kept: its data in the workspace until you delete it") {
		t.Fatalf("page: %s", page)
	}
}

// A forget the workspace holds under a change keeps the console's record
// until the change goes live, and the run says what it waits for.
func TestTemplateForgetWaitsForItsChange(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	for range 4 {
		e.srv.AdvanceTemplates(ctx)
	}
	if rec := a.do("POST", loc+"/remove", url.Values{"csrf": {a.csrf(loc)}, "confirm": {"guests"}, "purge": {"1"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d", rec.Code)
	}
	g.mu.Lock()
	g.appDeleteHold = 12
	g.mu.Unlock()
	f.mu.Lock()
	f.waiting = map[int64]bool{12: true}
	f.mu.Unlock()
	for range 2 {
		e.srv.AdvanceTemplates(ctx)
	}
	g.finishRequests("done", "")
	for range 2 {
		e.srv.AdvanceTemplates(ctx)
	}
	steps := stepsOf(t, e, loc)
	last := steps[len(steps)-1]
	if last.Kind != runForget || last.State != "running" || !strings.Contains(last.Detail, "change #12") {
		t.Fatalf("the forget step: %+v", last)
	}
	f.mu.Lock()
	f.waiting = nil
	f.mu.Unlock()
	e.srv.AdvanceTemplates(ctx)
	if page := a.do("GET", loc, nil).Body.String(); !strings.Contains(page, "Removed") {
		t.Fatalf("after the change went live: %+v", stepsOf(t, e, loc))
	}
}

// A step that runs too long stops the install with a plain reason, and
// one install that is stuck does not stop the others.
func TestTemplateStepDeadline(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	f.buildRes = "" // the pipeline never reports
	e.srv.AdvanceTemplates(ctx)
	e.srv.AdvanceTemplates(ctx)
	e.clock.Advance(31 * time.Minute)
	e.srv.AdvanceTemplates(ctx)
	page := a.do("GET", loc, nil).Body.String()
	if !strings.Contains(page, "did not finish within 30 minutes") || !strings.Contains(page, "Try again") {
		t.Fatalf("page: %s", page)
	}
	if len(runRevoked(g)) != 1 {
		t.Fatalf("revoked %v", g.revoked)
	}
}

// A key the stack would not revoke is tried again on every tick.
func TestTemplateKeyRevokeIsRetried(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	f.buildRes = "FAILURE"
	g.revokeFail = true
	for range 3 {
		e.srv.AdvanceTemplates(ctx)
	}
	var keyName string
	e.store.db.QueryRow(`SELECT key_name FROM template_installs`).Scan(&keyName)
	if keyName == "" {
		t.Fatal("the key was forgotten without being revoked")
	}
	g.revokeFail = false
	e.srv.AdvanceTemplates(ctx)
	e.store.db.QueryRow(`SELECT key_name FROM template_installs`).Scan(&keyName)
	if keyName != "" || !slices.Contains(g.revoked, runKeys(g)[0].Name) {
		t.Fatalf("not revoked: %q %v", keyName, g.revoked)
	}
	for _, k := range g.keyTTLs {
		if k <= 0 || k > 7200 {
			t.Fatalf("a key without a short expiry: %v", g.keyTTLs)
		}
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
	if len(runRevoked(g)) != 1 {
		t.Fatalf("the key of a stopped install was not revoked: %v", g.revoked)
	}
	f.buildRes = "SUCCESS"
	if rec := a.do("POST", loc+"/retry", url.Values{"csrf": {a.csrf(loc)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("retry: %d", rec.Code)
	}
	e.srv.AdvanceTemplates(ctx)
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
	// A contributor cannot install, nor have the missing building blocks
	// installed: the Platform section would not let them either.
	g.bundles = g.bundles[:1]
	m, _ := e.store.MembershipOf(acctOf(t, e, "alice@example.test"))
	if _, err := e.store.db.Exec(`UPDATE memberships SET role = ? WHERE account_id = ?`, string(RoleContributor), m.AccountID); err != nil {
		t.Fatal(err)
	}
	rec = a.do("POST", path, url.Values{"csrf": {a.csrf("/installs/" + id + "/market")}, "name": {"shop"}})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "Only admins and developers") {
		t.Fatalf("contributor: %d", rec.Code)
	}
	for _, q := range g.queued {
		if q.Kind == "bundle" {
			t.Fatalf("a building block was queued for a contributor: %+v", q)
		}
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

// A push on top of the starter while the install waits: the pipeline
// deploys the newer commit, and the install accepts it.
func TestTemplateBuildAcceptsANewerCommit(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	f.pushDuring = true
	for range 5 {
		e.srv.AdvanceTemplates(ctx)
	}
	if page := a.do("GET", loc, nil).Body.String(); !strings.Contains(page, "live at https://guests.example.com") {
		t.Fatalf("page: %s", page)
	}
	if f.called("gitea.repo_get_all_commits") == 0 || f.pushDuring {
		t.Fatal("the newer commit was not checked against the starter")
	}
}

// Try again after a revoke that did not get through: the old key is near
// its expiry on the stack, so a new one is made rather than used.
func TestTemplateStaleKeyIsMadeAgain(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	loc := installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	f.buildRes = "FAILURE"
	g.revokeFail = true
	for range 3 {
		e.srv.AdvanceTemplates(ctx)
	}
	if len(runKeys(g)) != 1 {
		t.Fatalf("keys %+v", runKeys(g))
	}
	e.clock.Advance(2 * time.Hour)
	f.buildRes = "SUCCESS"
	if rec := a.do("POST", loc+"/retry", url.Values{"csrf": {a.csrf(loc)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("retry: %d", rec.Code)
	}
	for range 4 {
		e.srv.AdvanceTemplates(ctx)
	}
	if keys := runKeys(g); len(keys) != 2 {
		t.Fatalf("the expired key was used again: %+v", keys)
	}
	if page := a.do("GET", loc, nil).Body.String(); !strings.Contains(page, "live at https://guests.example.com") {
		t.Fatalf("page: %s", page)
	}
}

// The stack's own pinned address is used, whichever row reaches it.
func TestTemplateUsesTheStacksOwnPin(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	var pins []string
	inner := e.srv.templateOpsFor
	e.srv.templateOpsFor = func(in *Install) (templateOps, bool) {
		pins = append(pins, in.PinIP)
		plain := *in // the test gateway listens on 127.0.0.1, not at the pin
		plain.PinIP = ""
		return inner(&plain)
	}
	installGuests(t, e, a, id)
	pins = nil // the plan's read key went through the person's own row
	// The pin recorded when it started, and a row that now says otherwise.
	if _, err := e.store.db.Exec(`UPDATE template_installs SET stack_pin = '203.0.113.5'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`UPDATE installs SET pin_ip = '198.51.100.9'`); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	e.srv.AdvanceTemplates(ctx)
	if len(pins) == 0 {
		t.Fatal("no tool calls")
	}
	for _, p := range pins {
		if p != "203.0.113.5" {
			t.Fatalf("requests went to %q", p)
		}
	}
}

// The console pushes the same starter as an AI's install over MCP:
// templates.StarterFiles, file for file.
func TestTemplateStarterIsTheSharedOne(t *testing.T) {
	e, a, g, f, id := templateSetup(t)
	installGuests(t, e, a, id)
	ctx := context.Background()
	e.srv.AdvanceTemplates(ctx)
	g.finishRequests("done", "")
	e.srv.AdvanceTemplates(ctx)
	if f.pushes != 1 {
		t.Fatalf("pushes %d, calls %v", f.pushes, f.calls)
	}
	var planJSON string
	if err := e.store.db.QueryRow(`SELECT plan_json FROM template_installs`).Scan(&planJSON); err != nil {
		t.Fatal(err)
	}
	var plan templates.Plan
	if err := json.Unmarshal([]byte(planJSON), &plan); err != nil {
		t.Fatal(err)
	}
	rs := stepOf(&plan, templates.StepRepo, 0, func(st templates.Step) *templates.RepoStep { return st.Repo })
	want, err := templates.StarterFiles(templatesfs.FS, "web-app-postgres", rs)
	if err != nil {
		t.Fatal(err)
	}
	if len(want) == 0 || len(f.pushed) != len(want) {
		t.Fatalf("pushed %d files, want %d", len(f.pushed), len(want))
	}
	for _, w := range want {
		if got, ok := f.pushed[w.Path]; !ok || got != string(w.Data) {
			t.Fatalf("%s differs from templates.StarterFiles", w.Path)
		}
	}
}
