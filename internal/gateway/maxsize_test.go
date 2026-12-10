package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

const smallOnly = "This server allows apps up to size small. A bigger size needs a server that allows it."

// sizeRefused fails unless the answer is the size refusal.
func sizeRefused(t *testing.T, what string, code int, raw string) {
	t.Helper()
	var m map[string]string
	json.Unmarshal([]byte(raw), &m)
	if code != http.StatusConflict || m["error"] != smallOnly || m["reason"] != ReasonSizeNotAllowed {
		t.Fatalf("%s: %d %s", what, code, raw)
	}
}

// A server that sets no biggest size allows every size, and says large.
func TestMaxSizeDefaultAllowsEverySize(t *testing.T) {
	h := newAppsHarness(t)
	if h.g.MaxSize() != "large" || len(h.g.AllowedSizes()) != 3 {
		t.Fatalf("max %q, allowed %v", h.g.MaxSize(), h.g.AllowedSizes())
	}
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "status", "recipe": "uptime-kuma", "size": "large"})
	if code != http.StatusCreated {
		t.Fatalf("large: %d %s", code, raw)
	}
	if code, m, raw := h.do(t, h.operator, "GET", "/api/install", nil); code != 200 || m["max_size"] != "large" || m["id"] != h.g.InstallID() {
		t.Fatalf("install: %d %s", code, raw)
	}
}

// A bigger size than the server allows is refused, plainly and with a
// reason, and nothing is recorded; the biggest allowed and smaller pass,
// and no size at all is small.
func TestMaxSizeRefusesBiggerApps(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.MaxSize = "small"
	for _, size := range []string{"medium", "large"} {
		code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "status", "recipe": "uptime-kuma", "size": size})
		sizeRefused(t, size, code, raw)
	}
	if _, _, raw := h.do(t, h.operator, "GET", "/api/apps", nil); strings.Contains(raw, "status") {
		t.Fatalf("a refused app was recorded: %s", raw)
	}
	h.createApp(t, "status", "uptime-kuma")
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "other", "recipe": "uptime-kuma"})
	if code != http.StatusCreated || m["size"] != "small" {
		t.Fatalf("no size: %d %s", code, raw)
	}
	if code, m, raw := h.do(t, h.operator, "GET", "/api/install", nil); code != 200 || m["max_size"] != "small" {
		t.Fatalf("install: %d %s", code, raw)
	}
	// An observer key reads it too (GET /api/install is an observer route).
	obs, _, err := h.g.CreateKey(context.Background(), "watcher", []string{"observer"})
	if err != nil {
		t.Fatal(err)
	}
	if code, m, raw := h.do(t, obs, "GET", "/api/install", nil); code != 200 || m["max_size"] != "small" {
		t.Fatalf("observer: %d %s", code, raw)
	}

	h.g.opts.MaxSize = "medium"
	code, _, raw = h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "mid", "recipe": "uptime-kuma", "size": "medium"})
	if code != http.StatusCreated {
		t.Fatalf("medium under medium: %d %s", code, raw)
	}
	code, _, raw = h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "big", "recipe": "uptime-kuma", "size": "large"})
	if code != http.StatusConflict || !strings.Contains(raw, "up to size medium.") {
		t.Fatalf("large under medium: %d %s", code, raw)
	}
}

// apps.install through MCP is held to the same limit, and offers only the
// sizes the server allows.
func TestMaxSizeMCPInstall(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.MaxSize = "small"
	deploy := appsSession(t, h, "apps:deploy")
	text, isErr := callText(t, deploy, "apps.install", map[string]any{"recipe": "uptime-kuma", "name": "status", "size": "large"})
	if !isErr || !strings.Contains(text, smallOnly) {
		t.Fatalf("large: %q", text)
	}
	text, isErr = callText(t, deploy, "apps.install", map[string]any{"recipe": "uptime-kuma", "name": "status"})
	// Only small is allowed, so there is no size to choose: the tools
	// leave sizes out of what they show and take.
	if isErr || !strings.Contains(text, "queued") || strings.Contains(text, `"size"`) {
		t.Fatalf("no size: %q", text)
	}
	for _, tool := range AppsBundle(h.g).Tools {
		if strings.Contains(string(tool.InputSchema), `"size"`) || strings.Contains(tool.Description, "size") {
			t.Fatalf("%s shows sizes: %s %s", tool.Name, tool.Description, tool.InputSchema)
		}
	}
	if text, _ := callText(t, deploy, "apps.list", map[string]any{}); strings.Contains(text, `"size"`) {
		t.Fatalf("list: %q", text)
	}
	// With more than one size allowed, the sizes show again.
	h.g.opts.MaxSize = "medium"
	if text, _ := callText(t, deploy, "apps.get", map[string]any{"name": "status"}); !strings.Contains(text, `"size":"small"`) {
		t.Fatalf("get, medium: %q", text)
	}
	for _, tool := range AppsBundle(h.g).Tools {
		if tool.Name == "apps.install" && !strings.Contains(string(tool.InputSchema), `"enum":["small","medium"]`) {
			t.Fatalf("schema %s", tool.InputSchema)
		}
	}
	if s := sizeEnum(nil); s != `["small","medium","large"]` {
		t.Fatalf("no gateway: %s", s)
	}
}

// The room check for an app stack refuses a size above the biggest.
func TestMaxSizeRoomCheck(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.MaxSize = "small"
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps/room", map[string]any{"what": "Status kit", "apps": []map[string]any{
		{"recipe": "uptime-kuma", "size": "small"}, {"recipe": "uptime-kuma", "size": "medium"}}})
	sizeRefused(t, "room", code, raw)
	code, _, raw = h.do(t, h.operator, "POST", "/api/apps/room", map[string]any{"what": "Status kit", "apps": []map[string]any{{"recipe": "uptime-kuma"}}})
	if code != http.StatusOK {
		t.Fatalf("small: %d %s", code, raw)
	}
}

// A template whose components are bigger than the server allows is
// refused; the shipped ones (all small) pass.
func TestMaxSizeTemplates(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.MaxSize = "small"
	h.g.templates["big-kit"] = &templates.Template{Name: "big-kit", Components: []templates.Component{
		{Name: "status", Recipe: "uptime-kuma", Size: "small"},
		{Name: "monitor", Recipe: "uptime-kuma", Size: "medium"},
	}}
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "kit", "template": "big-kit"})
	sizeRefused(t, "template", code, raw)
	code, _, raw = h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "guests", "template": "web-app-postgres"})
	if code != http.StatusCreated {
		t.Fatalf("shipped template: %d %s", code, raw)
	}
	// A built component counts too.
	h.g.templates["big-kit"].Components = []templates.Component{{Name: "web", Size: "large", Build: &templates.ComponentBuild{}}}
	if err := h.g.checkTemplateSize(h.g.templates["big-kit"]); RefusalReason(err) != ReasonSizeNotAllowed {
		t.Fatalf("built: %v", err)
	}
}

// An instance of its own an app starts at a fixed size counts; one that
// inherits the app's size, and a shared instance, do not push it over.
func TestMaxSizeDependencies(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.MaxSize = "medium"
	r := &recipes.Recipe{Name: "x", Requires: []recipes.Require{{As: "db", Recipe: "postgres", Size: "large"}}}
	if err := h.g.checkAppSize(r, "small", nil); RefusalReason(err) != ReasonSizeNotAllowed {
		t.Fatalf("a large instance of its own: %v", err)
	}
	if err := h.g.checkAppSize(r, "small", []AppDependency{{As: "db", Recipe: "postgres", Shared: true}}); err != nil {
		t.Fatalf("a shared instance: %v", err)
	}
	r.Requires[0].Size = "inherit"
	if err := h.g.checkAppSize(r, "medium", nil); err != nil {
		t.Fatalf("inherited: %v", err)
	}
	if err := h.g.checkAppSize(r, "large", nil); RefusalReason(err) != ReasonSizeNotAllowed {
		t.Fatalf("large app: %v", err)
	}
}

// An app that already runs above the limit keeps running and is
// re-applied and upgraded at its size; one removed, or recorded but never
// installed, is not installed again above it.
func TestMaxSizeExistingApps(t *testing.T) {
	h := newAppsHarness(t)
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "status", "recipe": "uptime-kuma", "size": "large"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	id := m["id"].(string)
	code, m, raw = h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "later", "recipe": "uptime-kuma", "size": "large"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	never := m["id"].(string)
	h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", AppStatus{State: "running", Hosts: []string{"status.example.com"}})
	h.g.opts.MaxSize = "small"

	// Recorded before the limit but never installed: refused.
	code, _, raw = h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "add", "app": never})
	sizeRefused(t, "never installed", code, raw)

	// Running: re-applied at its size.
	code, _, raw = h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "add", "app": id})
	if code != http.StatusCreated {
		t.Fatalf("re-apply: %d %s", code, raw)
	}
	req, _, _ := h.g.NextInstall(context.Background(), AgentKeyName, 0)
	h.g.ReportInstall(context.Background(), AgentKeyName, req.ID, InstallUpdate{State: "done"})

	// Upgraded at its size.
	old, _ := h.g.GetApp(context.Background(), id)
	carry(t, h.g, bumped(t, "uptime-kuma", old.RecipeRevision+1))
	if code, _, raw := h.upgrade(t, id, AppUpgradeInput{}); code != http.StatusAccepted {
		t.Fatalf("upgrade: %d %s", code, raw)
	}

	// Removed: installing it again at large is refused.
	a, _ := h.g.GetApp(context.Background(), id)
	a.State = "removed"
	if err := h.g.checkReinstallSize(a); RefusalReason(err) != ReasonSizeNotAllowed {
		t.Fatalf("removed: %v", err)
	}
	var qe *queueError
	if err := h.g.checkReinstallSize(a); !errors.As(err, &qe) || qe.status != http.StatusConflict {
		t.Fatalf("status: %v", err)
	}
}
