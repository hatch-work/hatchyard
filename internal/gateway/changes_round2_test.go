package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// A key made for a member's work is made in request mode with the member
// as its owner, at creation: it never has free rein, not even for a
// moment. A bad owner or mode makes no key.
func TestKeyMadeWithOwnerAndMode(t *testing.T) {
	h := newAPIHarness(t)
	code, _, raw := h.do(t, h.operator, "POST", "/api/keys", map[string]any{"name": "tmpl-a", "grants": []string{}, "expires_in_seconds": 600,
		"owner": "3", "change_mode": model.ChangeModeRequest})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	k, err := h.g.store.ActiveKey("tmpl-a")
	if err != nil || k.Owner != "3" || k.ChangeMode != model.ChangeModeRequest {
		t.Fatalf("key %+v %v", k, err)
	}
	for _, bad := range []map[string]any{{"owner": "not-an-id"}, {"change_mode": "free"}} {
		body := map[string]any{"name": "tmpl-b", "grants": []string{}}
		for k, v := range bad {
			body[k] = v
		}
		if code, _, raw := h.do(t, h.operator, "POST", "/api/keys", body); code != http.StatusBadRequest {
			t.Fatalf("%v: %d %s", bad, code, raw)
		}
		if _, err := h.g.store.ActiveKey("tmpl-b"); err == nil {
			t.Fatalf("%v made a key", bad)
		}
	}
}

// A change whose held request finds its app busy stays going live, the
// request held, and is tried again each tick; after ChangeLiveTimeout it
// fails with a plain reason and an event, and its request ends. It is
// never live while its request didn't run.
func TestHeldRequestWaitsForABusyApp(t *testing.T) {
	h := newChangesHarness(t)
	h.g.SetReleaser(gatewayReleaser{g: h.g})
	shop, err := h.g.AppByName(context.Background(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	now := h.clk.Now()
	busy := model.InstallRequest{ID: randomHex(16), Nonce: randomHex(16), Kind: "recipe", Action: "upgrade", App: shop.ID, State: "pending", CreatedAt: now, UpdatedAt: now}
	if err := h.g.store.InsertInstallRequest(busy); err != nil {
		t.Fatal(err)
	}
	held := model.InstallRequest{ID: randomHex(16), Nonce: randomHex(16), Kind: "recipe", Action: "upgrade", App: shop.ID, State: model.InstallHeld, CreatedAt: now, UpdatedAt: now}
	if err := h.g.store.InsertInstallRequest(held); err != nil {
		t.Fatal(err)
	}
	op := model.OperatorActor()
	ch := model.Change{Kind: model.ChangeKindInstall, State: model.ChangeGoingLive, AppID: shop.ID, AppName: shop.Name, Summary: "Upgrade shop.",
		Risk: model.ChangeRiskUnknown, ClientID: model.ChangeOperatorClient, RequestedBy: op, ApproverSet: model.ChangeApproversAny,
		OpenedAt: now, ReadyAt: now, DecidedAt: now, GoingLiveAt: now, Candidates: []model.ChangeCandidate{},
		Release: model.ChangeRelease{InstallRequest: held.ID}.Raw()}
	if err := h.g.store.Changes(func(tx *store.ChangeTx) error { return tx.Insert(&ch) }); err != nil {
		t.Fatal(err)
	}
	if err := h.g.store.SetHeldChange(held.ID, ch.Number); err != nil {
		t.Fatal(err)
	}
	stateOf := func(id string) string {
		reqs, _ := h.g.store.ListInstallRequests(10)
		for _, r := range reqs {
			if r.ID == id {
				return r.State
			}
		}
		return ""
	}
	for range 2 {
		h.tick(t)
		if c := h.get(t, ch.Number).Change; c.State != model.ChangeGoingLive || stateOf(held.ID) != model.InstallHeld {
			t.Fatalf("while the app is busy: %s, request %s", c.State, stateOf(held.ID))
		}
		h.clk.Add(time.Minute)
	}
	h.clk.Add(model.ChangeLiveTimeout)
	h.tick(t)
	v := h.get(t, ch.Number)
	if v.Change.State != model.ChangeFailed || !strings.Contains(v.Change.StateReason, "Another request for this app") {
		t.Fatalf("after the time out: %+v", v.Change)
	}
	failed := false
	for _, e := range v.Events {
		failed = failed || e.What == model.ChangeEventFailed
	}
	if !failed {
		t.Fatalf("no failed event: %+v", v.Events)
	}
	h.tick(t)
	if s := stateOf(held.ID); s != "failed" {
		t.Fatalf("the held request after its change failed: %s", s)
	}
	if s := stateOf(busy.ID); s != "pending" {
		t.Fatalf("the other request: %s", s)
	}
}

// Two components of one install deploy as two changes, one per ArgoCD
// application, each putting only its own image live. A deploy that names
// the install's cluster request, live under the same person's approved
// change for the same namespace, needs no second approval.
func TestConsoleDeployEachComponentItsOwnApp(t *testing.T) {
	h, f := templateHarness(t)
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Members = append(p.Members, model.ChangeMember{Account: "3", Role: model.RoleDeveloper})
	})
	commit := strings.Repeat("6", 40)
	deploy := func(component, app, request string) int64 {
		t.Helper()
		body := map[string]any{"acting": dev3, "install": "inst2", "commit": commit, "request": request, "deploy": map[string]any{"component": component, "app": app,
			"repo_url": "https://gitea.d.example/yard/shop.git", "path": "deploy/" + component, "namespace": "app-shop", "project": "app-shop", "source_repo": "yard/shop"}}
		code, _, raw := h.do(t, h.operator, "POST", ChangesDeployPath, body)
		if code != http.StatusCreated {
			t.Fatalf("deploy %s: %d %s", app, code, raw)
		}
		var ans struct {
			Change int64 `json:"change"`
		}
		_ = json.Unmarshal([]byte(raw), &ans)
		return ans.Change
	}
	web, worker := deploy("web", "yard-shop-web", ""), deploy("worker", "yard-shop-worker", "")
	if web == worker || web == 0 {
		t.Fatalf("one change for two applications: %d %d", web, worker)
	}
	if again := deploy("web", "yard-shop-web", ""); again != web {
		t.Fatalf("asking again: %d, want %d", again, web)
	}
	d := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	if err := h.g.OfferCandidates(context.Background(), "yard/shop", commit, []model.ChangeCandidate{
		{Component: "web", Image: "registry.example.test/yard/shop-web", Digest: d("a"), Scan: model.ChangeScanPassed},
		{Component: "worker", Image: "registry.example.test/yard/shop-worker", Digest: d("b"), Scan: model.ChangeScanPassed}}); err != nil {
		t.Fatal(err)
	}
	tickChanges(t, h.g)
	approveAsOperator(t, h.g, web)
	approveAsOperator(t, h.g, worker)
	tickChanges(t, h.g)
	for n, want := range map[int64][2]string{web: {"yard-shop-web", "web"}, worker: {"yard-shop-worker", "worker"}} {
		c := changeNow(t, h.g, n)
		if c.State != model.ChangeLive {
			t.Fatalf("change %d: %+v", n, c)
		}
		recs, err := h.g.store.Releases(c.AppID, n)
		if err != nil || len(recs) != 1 || recs[0].ArgoApp != want[0] || recs[0].Component != want[1] {
			t.Fatalf("change %d released %+v %v", n, recs, err)
		}
	}
	f.mu.Lock()
	made := f.argo["yard-shop-web"] != nil && f.argo["yard-shop-worker"] != nil
	webApp, _ := json.Marshal(f.argo["yard-shop-web"])
	f.mu.Unlock()
	if !made || strings.Contains(string(webApp), "shop-worker") {
		t.Fatalf("applications: made %v, web %s", made, webApp)
	}
}

// The install's approval covers its first deploy only: the same person,
// install and namespace, an application that never ran, no deploy of the
// install before, and the commit first pushed. A retry after a failed
// build and new code pushed before the first build each need approval;
// the change shows the commit.
func TestInstallApprovalCoversTheFirstDeployOnly(t *testing.T) {
	h, _ := templateHarness(t)
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Members = append(p.Members, model.ChangeMember{Account: "3", Role: model.RoleDeveloper})
	})
	now := time.Now().UTC()
	dev := model.ChangeActor{Member: "3", Role: model.RoleDeveloper}
	request := func(install, ns string) string {
		t.Helper()
		inst := model.Change{Kind: model.ChangeKindInstall, State: model.ChangeLive, AppID: "app-" + install, AppName: install, Summary: "Install " + install + ".",
			Risk: model.ChangeRiskUnknown, ClientID: model.ChangeConsoleClient, RequestedBy: dev, ApproverSet: model.ChangeApproversAny,
			OpenedAt: now, LiveAt: now, Candidates: []model.ChangeCandidate{}}
		if err := h.g.store.Changes(func(tx *store.ChangeTx) error { return tx.Insert(&inst) }); err != nil {
			t.Fatal(err)
		}
		req := model.InstallRequest{ID: randomHex(16), Nonce: randomHex(16), Kind: "template", Action: "add", App: "app-" + install, State: "done",
			ChangeID: inst.Number, Template: &model.TemplateWork{Install: install, Namespace: ns}, CreatedAt: now, UpdatedAt: now}
		if err := h.g.store.InsertInstallRequest(req); err != nil {
			t.Fatal(err)
		}
		return req.ID
	}
	deploy := func(install, repo, commit, request string) model.Change {
		t.Helper()
		body := map[string]any{"acting": dev3, "install": install, "commit": commit, "request": request, "deploy": map[string]any{"component": "web", "app": strings.ReplaceAll(repo, "/", "-") + "-web",
			"repo_url": "https://gitea.d.example/" + repo + ".git", "path": "deploy/web", "namespace": "app-" + install, "project": "app-" + install, "source_repo": repo}}
		code, _, raw := h.do(t, h.operator, "POST", ChangesDeployPath, body)
		if code != http.StatusCreated {
			t.Fatalf("deploy %s: %d %s", repo, code, raw)
		}
		var ans struct {
			Change int64 `json:"change"`
		}
		_ = json.Unmarshal([]byte(raw), &ans)
		return changeNow(t, h.g, ans.Change)
	}
	c1, c2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	// codeChange is the change a push of commit to repo opened.
	codeChange := func(repo, commit string) {
		t.Helper()
		c := model.Change{Kind: model.ChangeKindCode, State: model.ChangeBuilding, AppID: model.ChangeRepoAppPrefix + repo, AppName: repo, Repo: repo,
			Commit: commit, Ref: "refs/heads/main", Summary: "Put commit live.", Risk: model.ChangeRiskUnknown, ClientID: model.ChangePushClient,
			RequestedBy: model.ChangeActor{Role: model.ChangeRequesterUnknown}, ApprovalNeeded: true, ApproverSet: model.ChangeApproversAny, OpenedAt: now,
			Candidates: []model.ChangeCandidate{}}
		if err := h.g.store.Changes(func(tx *store.ChangeTx) error { return tx.Insert(&c) }); err != nil {
			t.Fatal(err)
		}
	}

	// A commit that is not the install's own starter push (a push from
	// the same Gitea account, say) is not covered.
	codeChange("yard/e", c1)
	if c := deploy("inste", "yard/e", c1, request("inste", "app-inste")); !c.ApprovalNeeded {
		t.Fatal("a commit not pushed as the install's starter was covered")
	}

	// The first deploy of the install's starter commit: covered, and the
	// change says which commit. The starter is recorded when the
	// install's own key pushes it.
	codeChange("yard/a", c1)
	// Only a real console install key records one: expiring, owned by
	// the person its name says, in request mode.
	starterKey := Key{Name: "tmpl-insta0000000-m3-abcdef", ExpiresAt: now.Add(time.Hour), Owner: "3", ChangeMode: model.ChangeModeRequest}
	for _, k := range []Key{
		{Name: starterKey.Name, Owner: "3", ChangeMode: model.ChangeModeRequest},
		{Name: starterKey.Name, ExpiresAt: now.Add(time.Hour), Owner: "4", ChangeMode: model.ChangeModeRequest},
		{Name: starterKey.Name, ExpiresAt: now.Add(time.Hour), Owner: "3", ChangeMode: model.ChangeModeAdmin},
		{Name: starterKey.Name, ExpiresAt: now.Add(-time.Hour), Owner: "3", ChangeMode: model.ChangeModeRequest},
	} {
		h.g.noteStarter(t.Context(), k, "gitea.repo_change_files", json.RawMessage(`{"owner":"yard","repo":"a"}`), json.RawMessage(`{"commit":{"sha":"`+c1+`"}}`))
		if of, _ := h.g.store.StarterCommitOf("yard/a", c1); of != "" {
			t.Fatalf("key %+v recorded a starter", k)
		}
	}
	h.g.noteStarter(t.Context(), starterKey, "gitea.repo_change_files",
		json.RawMessage(`{"owner":"yard","repo":"a"}`), json.RawMessage(`{"commit":{"sha":"`+c1+`"}}`))
	first := deploy("insta0000000", "yard/a", c1, request("insta0000000", "app-insta0000000"))
	if first.ApprovalNeeded || first.Commit != c1 || !strings.Contains(first.Summary, shortCommit(c1)) {
		t.Fatalf("first deploy: %+v", first)
	}
	events, err := h.g.store.ChangeEvents(first.Number)
	if err != nil {
		t.Fatal(err)
	}
	covered := false
	for _, e := range events {
		covered = covered || (e.What == model.ChangeEventAutoApproved && strings.Contains(e.Detail, shortCommit(c1)))
	}
	if !covered {
		t.Fatalf("events %+v", events)
	}
	// Its build failed: the retry needs an approval.
	if err := h.g.FailBuild(context.Background(), "yard/a", c1, "the build broke"); err != nil {
		t.Fatal(err)
	}
	if c := changeNow(t, h.g, first.Number); c.State != model.ChangeFailed {
		t.Fatalf("after the failed build: %+v", c)
	}
	if retry := deploy("insta0000000", "yard/a", c1, request("insta0000000", "app-insta0000000")); !retry.ApprovalNeeded {
		t.Fatal("a retry was covered by the install's approval")
	}

	// New code pushed before the first build: its deploy needs approval.
	pushed := model.Change{Kind: model.ChangeKindCode, State: model.ChangeBuilding, AppID: model.ChangeRepoAppPrefix + "yard/b", AppName: "yard/b", Repo: "yard/b",
		Commit: c1, Ref: "refs/heads/main", Summary: "Put commit live.", Risk: model.ChangeRiskUnknown, ClientID: model.ChangePushClient,
		RequestedBy: model.ChangeActor{Role: model.ChangeRequesterUnknown}, ApprovalNeeded: true, ApproverSet: model.ChangeApproversAny, OpenedAt: now,
		Candidates: []model.ChangeCandidate{}}
	if err := h.g.store.Changes(func(tx *store.ChangeTx) error { return tx.Insert(&pushed) }); err != nil {
		t.Fatal(err)
	}
	if c := deploy("instb", "yard/b", c2, request("instb", "app-instb")); !c.ApprovalNeeded {
		t.Fatal("a deploy of newer code was covered by the install's approval")
	}

	// Another install's approval, or an application that already ran,
	// covers nothing.
	if c := deploy("instc", "yard/c", c1, request("other", "app-instc")); !c.ApprovalNeeded {
		t.Fatal("another install's approval covered the deploy")
	}
	if err := h.g.store.PutReleases([]model.ReleaseRecord{{AppID: model.ChangeRepoAppPrefix + "yard/d", Component: "web", Change: first.Number, ArgoApp: "yard-d-web", Commit: c1, At: now}}); err != nil {
		t.Fatal(err)
	}
	if c := deploy("instd", "yard/d", c1, request("instd", "app-instd")); !c.ApprovalNeeded {
		t.Fatal("the approval covered an application that already ran")
	}
}

// A secret setting from a caller who waits for changes is pending in
// every state of the app but never placed (new, or removed with nothing
// placed): a failed app that was placed included.
func TestSetSecretPendingUnlessNeverPlaced(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.RecipeFS = fstest.MapFS{"wiki/recipe.yaml": {Data: []byte(reviewWikiRecipe)}}
	if err := h.g.initRecipes(); err != nil {
		t.Fatal(err)
	}
	id := h.createApp(t, "wiki", "wiki")
	aiSecretValuesOn(t, h.g)
	dev := heldSession(t, h, "apps:deploy")
	set := func(v string) string {
		t.Helper()
		text, isErr := callText(t, dev, "apps.set_secret", map[string]any{"app": "wiki", "name": "admin_password", "value": v})
		if isErr {
			t.Fatalf("set_secret: %s", text)
		}
		return text
	}
	if text := set("first-wiki-password"); strings.Contains(text, `"change":`) {
		t.Fatalf("a new app's secret waited: %s", text)
	}
	h.setApp(t, id, func(a *App) { a.State, a.Placed = "failed", true })
	if text := set("second-wiki-password"); !strings.Contains(text, `"done":false`) || !strings.Contains(text, `"change":`) {
		t.Fatalf("a placed failed app's secret went live at once: %s", text)
	}
	if s, _ := h.g.AppSecretsFor(context.Background(), "agent", id); s.Creds["settings"]["admin_password"] != "first-wiki-password" {
		t.Fatal("the pending value is what a deploy reads")
	}
}

// A save that goes live at once (the operator's, an admin's) is made on
// the released settings: a version that waits for approval is never put
// live under it, and the answer says that change still waits.
func TestEnvSaveOnTheReleasedVersion(t *testing.T) {
	h := newEnvHarness(t)
	dev := heldSession(t, h.appsHarness, "env:write")
	if text, isErr := callText(t, dev, EnvSetTool, map[string]any{"app": "acme", "base_version": 0, "set": map[string]any{"HELD_VAR": map[string]any{"value": "held"}}}); isErr ||
		!strings.Contains(text, `"done":false`) {
		t.Fatalf("env.set: %s", text)
	}
	list, err := h.g.ListChanges(context.Background(), ChangeQuery{})
	if err != nil || len(list.Changes) != 1 {
		t.Fatalf("changes %+v %v", list.Changes, err)
	}
	waiting := list.Changes[0].Number
	env, err := h.c.PatchAppEnv(context.Background(), h.id, "", model.EnvPatch{BaseVersion: 1, Set: map[string]model.EnvChange{"OWN_VAR": {Value: strp("own")}}})
	if err != nil {
		t.Fatal(err)
	}
	if env.Change != nil || env.Waiting != model.EnvWaitingWords(waiting) || env.WaitingChange != waiting || env.ReleasedVersion != 2 {
		t.Fatalf("answer: change %+v waiting %q released %d", env.Change, env.Waiting, env.ReleasedVersion)
	}
	got := h.agentWrites(t, true)
	if got["OWN_VAR"] != "own" || got["HELD_VAR"] != "" {
		t.Fatalf("written: %v", got)
	}
}

// With a console linked, an operator-key call to a route that takes
// acting must say for whom (428 acting_required); {"operator": true} is
// the operator; a developer's call waits for approval. A standalone box
// asks for nothing.
func TestActingRequiredWithAConsole(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "kuma", "uptime-kuma")
	patch := func(acting any) (int, string) {
		body := map[string]any{"sleep": "never"}
		if acting != nil {
			body["acting"] = acting
		}
		code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+id, body)
		return code, raw
	}
	if code, raw := patch(nil); code != http.StatusOK {
		t.Fatalf("standalone, no acting: %d %s", code, raw)
	}
	if err := h.g.SetConsoleLink(&ConsoleLink{CheckinURL: "https://console.example.com/api/servers/checkin", ConsoleInstall: strings.Repeat("a", 32)}); err != nil {
		t.Fatal(err)
	}
	if code, raw := patch(nil); code != http.StatusPreconditionRequired || !strings.Contains(raw, `"error":"acting_required"`) {
		t.Fatalf("linked, no acting: %d %s", code, raw)
	}
	if code, raw := patch(map[string]any{"operator": true}); code != http.StatusOK {
		t.Fatalf("operator: %d %s", code, raw)
	}
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Members = append(p.Members, model.ChangeMember{Account: "3", Role: model.RoleDeveloper})
	})
	if code, raw := patch(dev3); code != http.StatusAccepted || !strings.Contains(raw, `"done":false`) || !strings.Contains(raw, `"state":"waiting_approval"`) {
		t.Fatalf("developer: %d %s", code, raw)
	}
}

// Every route that takes acting: an admin goes by the admin rules (live,
// no approval waited for); a developer and a contributor always open a
// change that waits for approval, and nothing of theirs goes live at
// once.
func TestActingRoutesByRole(t *testing.T) {
	type route struct {
		name   string
		method string
		path   func(h envHarness, app string) string
		body   map[string]any
		// app is the app the route works on: "acme" (built, running) or
		// "wiki" (a recipe app, running).
		app string
	}
	routes := []route{
		{"install", "POST", func(envHarness, string) string { return "/api/installs" }, map[string]any{"kind": "recipe", "action": "add"}, "wiki"},
		{"upgrade", "POST", func(_ envHarness, id string) string { return "/api/apps/" + id + "/upgrade" }, map[string]any{}, "wiki"},
		{"remove", "DELETE", func(_ envHarness, id string) string { return "/api/apps/" + id }, nil, "new"},
		{"patch", "PATCH", func(_ envHarness, id string) string { return "/api/apps/" + id }, map[string]any{"sleep": "never"}, "wiki"},
		{"secret", "PUT", func(_ envHarness, id string) string { return "/api/apps/" + id + "/secrets/settings.admin_password" }, map[string]any{"value": "a-wiki-password"}, "wiki"},
		{"env", "PATCH", func(_ envHarness, id string) string { return "/api/apps/" + id + "/env" }, map[string]any{"base_version": 0, "set": map[string]any{"A": map[string]any{"value": "1"}}}, "acme"},
		{"secret-delete", "DELETE", func(_ envHarness, id string) string { return "/api/apps/" + id + "/secrets/settings.admin_password" }, nil, "wiki"},
		{"hosts", "PUT", func(_ envHarness, id string) string { return "/api/apps/" + id + "/extra-hosts" }, map[string]any{"extra_hosts": []string{"wiki.acme.org"}}, "wiki"},
	}
	members := map[string]map[string]any{
		model.RoleAdmin:       admin1,
		model.RoleDeveloper:   dev3,
		model.RoleContributor: {"member": "4", "role": "contributor", "email": "contrib@example.com"},
	}
	for _, rt := range routes {
		for role, acting := range members {
			t.Run(rt.name+"/"+role, func(t *testing.T) {
				h := newEnvHarness(t)
				h.g.opts.RecipeFS = fstest.MapFS{"wiki/recipe.yaml": {Data: []byte(reviewWikiRecipe)}}
				if err := h.g.initRecipes(); err != nil {
					t.Fatal(err)
				}
				putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
					p.AnyTime = true
					p.Members = append(p.Members, model.ChangeMember{Account: "3", Role: model.RoleDeveloper}, model.ChangeMember{Account: "4", Role: model.RoleContributor})
				})
				var id string
				switch rt.app {
				case "acme":
					id = h.id
				case "new":
					id = h.createApp(t, "spare", "wiki")
				default:
					id = h.createApp(t, "wiki", "wiki")
					if err := h.g.PutAppCredential(context.Background(), "k", id, "settings.admin_password", []byte("the-first-password")); err != nil {
						t.Fatal(err)
					}
					h.setApp(t, id, func(a *App) { a.State, a.Placed, a.RecipeVersion = "running", true, "0.9.0" })
				}
				body := map[string]any{"acting": acting}
				for k, v := range rt.body {
					body[k] = v
				}
				if rt.name == "install" {
					body["app"] = id
				}
				code, _, raw := h.do(t, h.operator, rt.method, rt.path(h, id), body)
				if code >= 400 {
					t.Fatalf("%d %s", code, raw)
				}
				list, err := h.g.ListChanges(context.Background(), ChangeQuery{All: true})
				if err != nil {
					t.Fatal(err)
				}
				waiting := 0
				for _, c := range list.Changes {
					if c.AppID == id && c.State == model.ChangeWaitingApproval {
						waiting++
					}
				}
				if role == model.RoleAdmin {
					if waiting != 0 {
						t.Fatalf("an admin's call waits: %+v (%s)", list.Changes, raw)
					}
					return
				}
				if waiting != 1 {
					t.Fatalf("a %s's call: %d waiting changes %+v (%d %s)", role, waiting, list.Changes, code, raw)
				}
			})
		}
	}
}
