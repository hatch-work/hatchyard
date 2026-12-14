package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// A person's forget of an app already removed (its removal went through
// its own change) is made at once; of one never removed it is held.
func TestForgetOfARemovedAppIsMadeAtOnce(t *testing.T) {
	h := newAppsHarness(t)
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Members = append(p.Members, model.ChangeMember{Account: "3", Role: model.RoleDeveloper})
	})
	now := time.Now().UTC()
	for _, a := range []App{
		{ID: randomHex(16), Name: "gone", Namespace: AppNamespace("gone"), State: "removed", CreatedAt: now, UpdatedAt: now},
		{ID: randomHex(16), Name: "fresh", Namespace: AppNamespace("fresh"), State: "new", CreatedAt: now, UpdatedAt: now},
	} {
		if err := h.g.store.InsertApp(a, "k"); err != nil {
			t.Fatal(err)
		}
		code, _, raw := h.do(t, h.operator, "DELETE", "/api/apps/"+a.ID, map[string]any{"acting": dev3})
		want := http.StatusAccepted
		if a.State == "removed" {
			want = http.StatusNoContent
		}
		if code != want {
			t.Fatalf("forget %s: %d %s", a.Name, code, raw)
		}
	}
}

// A person's write of a building block's secret is held as a settings
// change, its value kept sealed and never in the change; it is written
// when the change goes live, and the kept copy goes. The operator's write
// is made at once.
func TestBlockSecretWaitsForItsChange(t *testing.T) {
	h := newAppsHarness(t)
	h.g.SetReleaser(gatewayReleaser{g: h.g})
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Members = append(p.Members, model.ChangeMember{Account: "3", Role: model.RoleDeveloper})
	})
	ctx := t.Context()
	code, _, raw := h.do(t, h.operator, "PUT", "/api/secrets/gitea/api-token", map[string]any{"value": "the-held-value", "acting": dev3})
	if code != http.StatusAccepted {
		t.Fatalf("a developer's write: %d %s", code, raw)
	}
	var ans struct {
		Change int64 `json:"change"`
	}
	_ = json.Unmarshal([]byte(raw), &ans)
	c := changeNow(t, h.g, ans.Change)
	if b, _ := json.Marshal(c); strings.Contains(string(b), "the-held-value") || c.Kind != model.ChangeKindSettings || !strings.Contains(c.Summary, "api-token") {
		t.Fatalf("the change: %s", b)
	}
	if _, err := h.g.secrets.Get(ctx, "gitea", "api-token"); err == nil {
		t.Fatal("written before its change went live")
	}
	approveAsOperator(t, h.g, ans.Change)
	tickChanges(t, h.g)
	if c := changeNow(t, h.g, ans.Change); c.State != model.ChangeLive {
		t.Fatalf("after approval: %s %q", c.State, c.StateReason)
	}
	if v, err := h.g.secrets.Get(ctx, "gitea", "api-token"); err != nil || string(v) != "the-held-value" {
		t.Fatalf("after its change: %q %v", v, err)
	}
	if names, _ := h.g.store.SecretNames(heldValuesBundle); len(names) != 0 {
		t.Fatalf("the kept copy stayed: %v", names)
	}
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/secrets/gitea/api-token", map[string]any{"value": "the-operator-value"}); code != http.StatusNoContent {
		t.Fatalf("the operator's write: %d %s", code, raw)
	}
	// A held value whose change is cancelled is deleted on the next tick.
	code, _, raw = h.do(t, h.operator, "PUT", "/api/secrets/gitea/api-token", map[string]any{"value": "never-live", "acting": dev3})
	if code != http.StatusAccepted {
		t.Fatalf("a second write: %d %s", code, raw)
	}
	_ = json.Unmarshal([]byte(raw), &ans)
	if names, _ := h.g.store.SecretNames(heldValuesBundle); len(names) != 1 {
		t.Fatalf("kept values: %v", names)
	}
	if _, err := h.g.CancelChange(ctx, model.ChangeActor{Operator: true}, ans.Change); err != nil {
		t.Fatal(err)
	}
	tickChanges(t, h.g)
	if names, _ := h.g.store.SecretNames(heldValuesBundle); len(names) != 0 {
		t.Fatalf("a cancelled change's value stayed: %v", names)
	}
}

// A push from the gateway's own Gitea account is credited to no one: its
// change needs approval, even while an admin's env wire pushes the same
// way. The wire opens its own commit's change as the admin (takeOver),
// matched by the exact commit; another commit (a member's AI pushing then)
// stays unknown and waits for approval.
func TestOwnPushOpensItsChangeAsTheCaller(t *testing.T) {
	h := newChangesHarness(t)
	ctx := t.Context()
	admin := model.ChangeActor{Member: "1", Email: "admin@example.com", Role: model.RoleAdmin}
	push := func(commit string) model.Change {
		t.Helper()
		ch, err := h.g.OpenCodeChange(ctx, CodePush{Repo: "yard/site", Commit: commit, Ref: "refs/heads/main", PusherLogin: templates.GiteaAdmin, Push: true})
		if err != nil {
			t.Fatal(err)
		}
		return ch
	}
	wire, other := strings.Repeat("2", 40), strings.Repeat("3", 40)
	if c := push(wire); c.RequestedBy.Member != "" || !c.ApprovalNeeded {
		t.Fatalf("the wire's webhook: %+v needs approval %v", c.RequestedBy, c.ApprovalNeeded)
	}
	if c := push(other); c.RequestedBy.Member != "" || !c.ApprovalNeeded {
		t.Fatalf("the AI's push during the wire: %+v needs approval %v", c.RequestedBy, c.ApprovalNeeded)
	}
	c, err := h.g.OpenCodeChange(withCaller(ctx, admin, model.ChangeConsoleClient), CodePush{Repo: "yard/site", Commit: wire, Ref: "refs/heads/main"})
	if err != nil || c.RequestedBy.Member != "1" {
		t.Fatalf("the wire's own open: %+v %v", c.RequestedBy, err)
	}
	if c := push(other); c.RequestedBy.Member != "" || !c.ApprovalNeeded {
		t.Fatalf("the AI's push after: %+v", c.RequestedBy)
	}
}

// A person's held PATCH names the app and says what changes, in words.
// A lockdown is judged again when it goes live: when the app changed
// meanwhile so that it would now let more people in, it fails with a
// plain reason and changes nothing.
func TestHeldPatchSaysWhatAndRechecksALockdown(t *testing.T) {
	h := newAppsHarness(t)
	h.g.SetReleaser(gatewayReleaser{g: h.g})
	id := h.createApp(t, "kuma", "uptime-kuma")
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Members = append(p.Members, model.ChangeMember{Account: "3", Role: model.RoleDeveloper})
	})
	held := func(body map[string]any) model.Change {
		t.Helper()
		body["acting"] = dev3
		code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+id, body)
		if code != http.StatusAccepted {
			t.Fatalf("not held: %d %s", code, raw)
		}
		var ans struct {
			Change int64 `json:"change"`
		}
		_ = json.Unmarshal([]byte(raw), &ans)
		return changeNow(t, h.g, ans.Change)
	}
	c := held(map[string]any{"sleep": "never", "roles": map[string]string{"ana@example.com": "admin", "bo@example.com": "team"}})
	for _, want := range []string{"Change kuma: ", "Sleep: the app's default → never", "Give ana@example.com the admin role", "Give bo@example.com their team role back"} {
		if !strings.Contains(c.Summary, want) {
			t.Fatalf("summary %q lacks %q", c.Summary, want)
		}
	}
	if strings.Contains(c.Summary, id) {
		t.Fatalf("summary names the app's id: %q", c.Summary)
	}

	lock := held(map[string]any{"allow_mode": model.AllowNetworks, "allow_from": []map[string]string{{"cidr": "192.0.2.0/24"}}})
	if lock.Kind != model.ChangeKindLockdown || !strings.Contains(lock.Summary, "Reach: any network → only 192.0.2.0/24") {
		t.Fatalf("lockdown: %+v", lock)
	}
	// Meanwhile the operator lets in another network only.
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+id, map[string]any{"allow_mode": model.AllowNetworks, "allow_from": []map[string]string{{"cidr": "198.51.100.0/24"}}}); code != http.StatusOK {
		t.Fatalf("operator: %d %s", code, raw)
	}
	if cur := changeNow(t, h.g, lock.Number); cur.State == model.ChangeWaitingApproval {
		approveAsOperator(t, h.g, lock.Number)
	}
	tickChanges(t, h.g)
	got := changeNow(t, h.g, lock.Number)
	if got.State != model.ChangeFailed || !strings.Contains(got.StateReason, "would now let more people in") {
		t.Fatalf("the lockdown after the app changed: %s %q", got.State, got.StateReason)
	}
	if a, _ := h.g.GetApp(t.Context(), id); len(a.AllowFrom) != 1 || a.AllowFrom[0].CIDR != "198.51.100.0/24" {
		t.Fatalf("the lockdown applied: %+v", a.AllowFrom)
	}
}

// A held settings version that a newer one overtook (the operator saved
// and released one meanwhile) can no longer go live: approved, its change
// ends superseded with a plain reason, not live, and the newer version
// stays what runs.
func TestEnvChangeOvertakenEndsSuperseded(t *testing.T) {
	h := newEnvHarness(t)
	h.g.SetReleaser(gatewayReleaser{g: h.g})
	dev := heldSession(t, h.appsHarness, "env:write")
	if text, isErr := callText(t, dev, EnvSetTool, map[string]any{"app": "acme", "base_version": 0, "set": map[string]any{"HELD_VAR": map[string]any{"value": "held"}}}); isErr ||
		!strings.Contains(text, `"done":false`) {
		t.Fatalf("env.set: %s", text)
	}
	list, err := h.g.ListChanges(t.Context(), ChangeQuery{})
	if err != nil || len(list.Changes) != 1 {
		t.Fatalf("changes %+v %v", list.Changes, err)
	}
	held := list.Changes[0].Number
	if _, err := h.c.PatchAppEnv(t.Context(), h.id, "", model.EnvPatch{BaseVersion: 1, Set: map[string]model.EnvChange{"OWN_VAR": {Value: strp("own")}}}); err != nil {
		t.Fatal(err)
	}
	approveAsOperator(t, h.g, held)
	tickChanges(t, h.g)
	c := changeNow(t, h.g, held)
	if c.State != model.ChangeSuperseded || !strings.Contains(c.StateReason, "can no longer go live") {
		t.Fatalf("the overtaken change: %s %q", c.State, c.StateReason)
	}
	if got := h.agentWrites(t, true); got["OWN_VAR"] != "own" || got["HELD_VAR"] != "" {
		t.Fatalf("written: %v", got)
	}
}

// argoRemovalFixture is a template install acme on the fake ArgoCD with its
// own application, another install's, and one deploying into its
// namespace from another project.
func argoRemovalFixture(t *testing.T, h appsHarness, f *fakeForge, name string) (App, func(), func(deleted, forgot string)) {
	t.Helper()
	now := time.Now().UTC()
	a := App{ID: randomHex(16), Name: name, Template: "website", Namespace: AppNamespace(name), State: "running", CreatedAt: now, UpdatedAt: now}
	if err := h.g.store.InsertApp(a, "k"); err != nil {
		t.Fatal(err)
	}
	reset := func() {
		f.mu.Lock()
		f.argo = map[string]map[string]any{
			name + "-web": argoApp(name+"-web", a.Namespace, a.Namespace, "https://gitea.d.example/yard/"+name+".git", "yard/"+name),
			"other":       argoApp("other", "app-other", "app-other", "https://gitea.d.example/yard/other.git", "yard/other"),
			"intruder":    argoApp("intruder", "default", a.Namespace, "https://git.example.com/x.git", ""),
		}
		f.deleted, f.forgot = nil, nil
		f.mu.Unlock()
	}
	check := func(deleted, forgot string) {
		t.Helper()
		f.mu.Lock()
		defer f.mu.Unlock()
		if strings.Join(f.deleted, ",") != deleted || strings.Join(f.forgot, ",") != forgot || f.argo["other"] == nil || f.argo["intruder"] == nil {
			t.Fatalf("deleted %v forgot %v left %v", f.deleted, f.forgot, f.argo)
		}
	}
	reset()
	return a, reset, check
}

// A template install's removal removes its ArgoCD applications (its own
// project, deploying to its own namespace) once the request is accepted
// and before an agent is handed it: with the data, what they deployed goes
// too (cascade); keeping it, they are only forgotten (the box stops what
// ran and keeps the volumes). Other applications are left alone. A
// refused removal, or a held one that waits behind another request,
// leaves them untouched.
func TestTemplateRemovalRemovesItsArgoApps(t *testing.T) {
	h, f := templateHarness(t)
	ctx := asOperator(t.Context())
	for _, purge := range []bool{true, false} {
		name := "keep"
		if purge {
			name = "purge"
		}
		a, reset, check := argoRemovalFixture(t, h, f, name)
		q, err := h.g.QueueInstall(ctx, "ops", InstallInput{Kind: "template", Action: "remove", App: a.ID, Purge: purge})
		if err != nil {
			t.Fatal(err)
		}
		if purge {
			check(name+"-web", "")
		} else {
			check("", name+"-web")
		}
		if l, _ := h.g.store.ArgoClearing(); len(l) != 0 {
			t.Fatalf("still waiting for ArgoCD: %+v", l)
		}
		// A second removal is refused (one is open) and touches nothing.
		reset()
		if _, err := h.g.QueueInstall(ctx, "ops", InstallInput{Kind: "template", Action: "remove", App: a.ID, Purge: purge}); err == nil {
			t.Fatal("a second removal was accepted")
		}
		check("", "")
		// A held removal whose change went live waits behind the open one
		// (busy) and touches nothing.
		held := model.InstallRequest{ID: randomHex(16), Nonce: randomHex(8), Kind: "template", Action: "remove", App: a.ID, Purge: purge, State: model.InstallHeld, ChangeID: 77, CreatedAt: time.Now(), UpdatedAt: time.Now()}
		if err := h.g.store.InsertInstallRequest(held); err != nil {
			t.Fatal(err)
		}
		if ok, busy, err := h.g.handOnHeld(ctx, held.ID, 77); ok || !busy || err != nil {
			t.Fatalf("handed on beside an open request: %v %v %v", ok, busy, err)
		}
		check("", "")
		_ = q
	}
}

// When ArgoCD cannot be read, an accepted removal is not handed to an
// agent: its project and namespace stay until the applications are gone,
// and after InstallArgoClearLimit it fails with nothing of it done.
func TestTemplateRemovalWaitsForArgoCD(t *testing.T) {
	h, f := templateHarness(t)
	ctx := asOperator(t.Context())
	a, _, _ := argoRemovalFixture(t, h, f, "acme")
	f.mu.Lock()
	f.listFails = true
	f.mu.Unlock()
	q, err := h.g.QueueInstall(ctx, "ops", InstallInput{Kind: "template", Action: "remove", App: a.ID, Purge: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.g.store.NextInstallRequest(time.Now(), time.Now().Add(time.Minute)); err == nil {
		t.Fatal("an agent was handed the removal before its ArgoCD applications went")
	}
	if r, _ := h.g.store.InstallRequest(q.ID); r.Progress != model.InstallArgoClearing {
		t.Fatalf("progress while clearing: %q", r.Progress)
	}
	r, _ := h.g.store.InstallRequest(q.ID)
	r.UpdatedAt = r.UpdatedAt.Add(-model.InstallArgoClearLimit - time.Minute)
	h.g.clearRemoval(ctx, r)
	if r, _ := h.g.store.InstallRequest(q.ID); r.State != "failed" || !strings.Contains(r.Message, "ArgoCD could not remove") || !strings.Contains(r.Message, "may still finish deleting") {
		t.Fatalf("after the limit: %s %q", r.State, r.Message)
	}
}

// A removal that keeps the data and stops waiting names what ArgoCD
// already forgot; one with purge says ArgoCD may still finish.
func TestClearFailWords(t *testing.T) {
	if w := clearFailWords(false, nil, []string{"acme-web", "acme-api"}); !strings.Contains(w, "acme-web, acme-api") || !strings.Contains(w, "keeps running") {
		t.Fatal(w)
	}
	if w := clearFailWords(false, nil, nil); !strings.Contains(w, "No application was forgotten") {
		t.Fatal(w)
	}
	if w := clearFailWords(true, nil, nil); !strings.Contains(w, "may still finish deleting") {
		t.Fatal(w)
	}
}

// A held value no change holds goes once it is older than any change can
// stay open; one an open change holds stays however old.
func TestHeldValuesOrphansGoAfterTheirAge(t *testing.T) {
	h := newAppsHarness(t)
	putPolicy(t, h.apiHarness, 1, func(p *model.ChangePolicy) {
		p.AnyTime = true
		p.Members = append(p.Members, model.ChangeMember{Account: "3", Role: model.RoleDeveloper})
	})
	clk := &fakeClock{t: time.Now().UTC()}
	h.g.opts.Now = clk.Now
	ctx := t.Context()
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/secrets/gitea/api-token", map[string]any{"value": "held", "acting": dev3}); code != http.StatusAccepted {
		t.Fatalf("held write: %d %s", code, raw)
	}
	if err := h.g.secrets.Put(ctx, heldValuesBundle, "orphan", []byte("x")); err != nil {
		t.Fatal(err)
	}
	h.g.sweepHeldValues(ctx)
	if names, _ := h.g.store.SecretNames(heldValuesBundle); len(names) != 2 {
		t.Fatalf("young values: %v", names)
	}
	clk.Add(model.HeldValueOrphanAge + time.Hour)
	h.g.sweepHeldValues(ctx)
	if names, _ := h.g.store.SecretNames(heldValuesBundle); len(names) != 1 || names[0] == "orphan" {
		t.Fatalf("after the age: %v", names)
	}
}
