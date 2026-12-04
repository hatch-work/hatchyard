package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// workFor plans a shipped template the way the console does and returns
// the queue payload.
func workFor(t *testing.T, g *Gateway, tmpl, name string) *TemplateWork {
	t.Helper()
	tp := g.templates[tmpl]
	if tp == nil {
		t.Fatalf("template %s is not loaded", tmpl)
	}
	p, err := tp.Plan(templates.PlanInput{Name: name, Domain: "d.example", Installed: []string{"gitea", "jenkins", "argocd", "rollouts"}, Catalog: g.recipes})
	if err != nil {
		t.Fatal(err)
	}
	w, err := templates.PlanWork(p)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestTemplateInstallQueue(t *testing.T) {
	h := newAppsHarness(t)
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "guests", "template": "web-app-postgres"})
	if code != http.StatusCreated || m["template"] != "web-app-postgres" || m["recipe"] != "" || m["namespace"] != "app-guests" {
		t.Fatalf("create: %d %s", code, raw)
	}
	id := m["id"].(string)
	// A template install takes no recipe or settings of its own.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "other", "template": "website", "recipe": "postgres"}); code != http.StatusBadRequest {
		t.Fatalf("template with a recipe: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "other", "template": "no-such"}); code != http.StatusBadRequest {
		t.Fatalf("unknown template: %d %s", code, raw)
	}
	// Its values are its inputs and its credentials' fields, nothing else.
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/secrets/input.site_title", map[string]string{"value": "Our book"}); code != http.StatusNoContent {
		t.Fatalf("input: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/secrets/input.nope", map[string]string{"value": "x"}); code != http.StatusBadRequest {
		t.Fatalf("unknown input: %d %s", code, raw)
	}

	w := workFor(t, h.g, "web-app-postgres", "guests")
	// A recipe request for a template install is refused.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "add", "app": id}); code != http.StatusBadRequest {
		t.Fatalf("recipe kind: %d %s", code, raw)
	}
	// Add needs the work, and the work must be the template's.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "template", "action": "add", "app": id}); code != http.StatusBadRequest {
		t.Fatalf("no work: %d %s", code, raw)
	}
	// Without its own domain the gateway checks nothing against one it
	// would read from the request: it refuses.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "template", "action": "add", "app": id, "template": w}); code != http.StatusConflict || !strings.Contains(raw, "domain") {
		t.Fatalf("no domain: %d %s", code, raw)
	}
	h.g.opts.Domain = "d.example"
	// The repository is the plan's: the yard organisation, the install's name.
	for _, repo := range []string{"https://gitea.d.example/other/guests.git", "https://gitea.d.example/yard/someone-else.git"} {
		moved := *w
		moved.RepoURL = repo
		if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "template", "action": "add", "app": id, "template": moved}); code != http.StatusBadRequest {
			t.Fatalf("repository %s: %d %s", repo, code, raw)
		}
	}
	bad := *w
	bad.Quota.CPU = "64"
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "template", "action": "add", "app": id, "template": bad}); code != http.StatusBadRequest || !strings.Contains(raw, "not what template") {
		t.Fatalf("tampered work: %d %s", code, raw)
	}
	other := workFor(t, h.g, "web-app-postgres", "shop")
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "template", "action": "add", "app": id, "template": other}); code != http.StatusBadRequest {
		t.Fatalf("another install's work: %d %s", code, raw)
	}
	// Work on a bundle request is refused.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"action": "add", "bundle": "gitea", "template": w}); code != http.StatusBadRequest {
		t.Fatalf("bundle with work: %d %s", code, raw)
	}
	// Only operator keys queue.
	if code, _, _ := h.do(t, h.reader, "POST", "/api/installs", map[string]any{"kind": "template", "action": "add", "app": id, "template": w}); code != http.StatusForbidden {
		t.Fatalf("reader queued: %d", code)
	}
	code, m, raw = h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "template", "action": "add", "app": id, "template": w, "requested_by": "console:a@example.test"})
	if code != http.StatusCreated || m["kind"] != "template" || m["app"] != id {
		t.Fatalf("queue: %d %s", code, raw)
	}
	// One open request per install.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "template", "action": "add", "app": id, "template": w}); code != http.StatusConflict {
		t.Fatalf("second: %d %s", code, raw)
	}
	// The agent gets the work as it was queued.
	req, ok, err := h.g.NextInstall(context.Background(), "agent", time.Second)
	if err != nil || !ok {
		t.Fatalf("next: %v %v", ok, err)
	}
	if req.Kind != "template" || req.Template == nil {
		t.Fatalf("handed out %+v", req)
	}
	a, _ := json.Marshal(req.Template)
	b, _ := json.Marshal(w)
	if string(a) != string(b) {
		t.Fatalf("the work changed in the queue:\n%s\n%s", a, b)
	}
	if err := templates.CheckWork(h.g.templates["web-app-postgres"], req.Template, "d.example"); err != nil {
		t.Fatal(err)
	}
	// The audit row names the template, never a value.
	calls, _ := h.g.store.ListCalls(CallFilter{Limit: 50})
	found := false
	for _, c := range calls {
		if c.Tool == "installs.create" && strings.Contains(c.ArgsSummary, `"template":"web-app-postgres"`) {
			found = true
		}
		if strings.Contains(c.ArgsSummary, "Our book") {
			t.Fatalf("a value is audited: %s", c.ArgsSummary)
		}
	}
	if !found {
		t.Fatal("no audit row for the template request")
	}
	// Remove carries no work.
	if _, err := h.g.ReportInstall(context.Background(), "agent", req.ID, InstallUpdate{State: "done"}); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "template", "action": "remove", "app": id, "template": w}); code != http.StatusBadRequest {
		t.Fatalf("remove with work: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "template", "action": "remove", "app": id, "purge": true}); code != http.StatusCreated {
		t.Fatalf("remove: %d %s", code, raw)
	}
	// A template request for a recipe app is refused.
	rid := h.createApp(t, "status", "uptime-kuma")
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "template", "action": "add", "app": rid, "template": w}); code != http.StatusBadRequest {
		t.Fatalf("template kind on a recipe app: %d %s", code, raw)
	}
}

// Required inputs must be on the gateway before the install is queued.
func TestTemplateInstallNeedsItsValues(t *testing.T) {
	h := newAppsHarness(t)
	// The website template has no inputs: nothing is missing.
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "acme", "template": "website"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	w := workFor(t, h.g, "website", "acme")
	h.g.opts.Domain = "d.example"
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "template", "action": "add", "app": m["id"], "template": w}); code != http.StatusCreated {
		t.Fatalf("queue: %d %s", code, raw)
	}
}
