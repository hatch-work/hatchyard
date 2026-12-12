package gateway

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// whereHarness is a gateway with stand-ins for Gitea, ArgoCD and apps, a
// template install and a removed one, and one key per mix of grants.
type whereHarness struct {
	g    *Gateway
	srv  *httptest.Server
	keys map[string]string // by name: the plain key
}

func stubBundle(name string, scopes map[string][]string) Bundle {
	b := Bundle{Name: name, Scopes: scopes}
	seen := map[string]bool{}
	for _, tools := range scopes {
		for _, tn := range tools {
			if seen[tn] {
				continue
			}
			seen[tn] = true
			b.Tools = append(b.Tools, Tool{Name: tn, Description: tn + " does a thing.", InputSchema: json.RawMessage(`{"type":"object"}`),
				Handler: func(HandlerContext, json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`{}`), nil }})
		}
	}
	return b
}

func newWhereHarness(t *testing.T, opts Options) *whereHarness {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := New(s, opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, b := range []Bundle{
		InstalledBundle(g),
		fakeBundle(),
		stubBundle("gitea", map[string][]string{"read": {"gitea.org_list_repos", "gitea.repo_get"}}),
		stubBundle("argocd", map[string][]string{"read": {"argocd.app_list", "argocd.app_get"}}),
		stubBundle("apps", map[string][]string{"read": {"apps.list"}}),
	} {
		if err := g.RegisterBundle(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	for _, a := range []App{
		{ID: randomHex(16), Name: "shop", Template: "website", Namespace: AppNamespace("shop"), Size: "small", State: "running", CreatedAt: now, UpdatedAt: now},
		{ID: randomHex(16), Name: "blog", Template: "website", Namespace: AppNamespace("blog"), Size: "small", State: "running", CreatedAt: now, UpdatedAt: now},
		{ID: randomHex(16), Name: "gone", Template: "website", Namespace: AppNamespace("gone"), Size: "small", State: "removed", CreatedAt: now, UpdatedAt: now},
		{ID: randomHex(16), Name: "crm", Recipe: "crm", Namespace: AppNamespace("crm"), Size: "small", State: "running", CreatedAt: now, UpdatedAt: now},
	} {
		if err := g.store.InsertApp(a, randomHex(16)); err != nil {
			t.Fatal(err)
		}
	}
	h := &whereHarness{g: g, keys: map[string]string{}}
	for name, grants := range map[string][]string{
		"all":    {"gitea:read", "argocd:read", "apps:read"},
		"gitea":  {"gitea:read"},
		"argocd": {"argocd:read"},
		"apps":   {"apps:read"},
		"fake":   {"fake:read"},
		"none":   nil,
	} {
		plain, _, err := g.CreateKey(ctx, "k-"+name, grants)
		if err != nil {
			t.Fatal(err)
		}
		h.keys[name] = plain
	}
	h.srv = httptest.NewServer(g.Handler())
	t.Cleanup(h.srv.Close)
	return h
}

func (h *whereHarness) session(t *testing.T, key string) *mcp.ClientSession {
	t.Helper()
	cs, err := mcpSession(t, h.srv.URL, h.keys[key])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// where calls hatchyard.where as key and returns its answer.
func (h *whereHarness) where(t *testing.T, key string) map[string]any {
	t.Helper()
	res, err := h.session(t, key).CallTool(context.Background(), &mcp.CallToolParams{Name: WhereTool, Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("%s: err=%v res=%+v", key, err, res)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestInstructionsSayWhereThingsLiveForTheCallersGrants(t *testing.T) {
	h := newWhereHarness(t, Options{Domain: "example.com"})
	cases := []struct {
		key        string
		want, none []string
	}{
		{"all", []string{"Gitea organization yard", "app-<install name>", "yard-<repo>", "permission denied", "argocd.app_list", "under example.com", WhereTool}, nil},
		{"gitea", []string{"Gitea organization yard", WhereTool}, []string{"ArgoCD", "example.com"}},
		{"argocd", []string{"app-<install name>", "yard-<repo>", "permission denied", "argocd.app_list", "under example.com", WhereTool}, []string{"Gitea organization"}},
		{"apps", []string{"under example.com"}, []string{"Gitea", "ArgoCD", WhereTool}},
		{"fake", []string{"Each tool is named"}, []string{"Gitea", "ArgoCD", "example.com", WhereTool}},
	}
	for _, c := range cases {
		got := h.session(t, c.key).InitializeResult().Instructions
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: instructions lack %q:\n%s", c.key, w, got)
			}
		}
		for _, n := range c.none {
			if strings.Contains(got, n) {
				t.Errorf("%s: instructions name %q, which its grants do not show:\n%s", c.key, n, got)
			}
		}
	}
}

func TestWhereShowsOnlyWhatTheKeysGrantsSee(t *testing.T) {
	h := newWhereHarness(t, Options{Domain: "example.com"})

	all := h.where(t, "all")
	if got, _ := json.Marshal(all["gitea_orgs"]); string(got) != `["yard"]` {
		t.Fatalf("gitea_orgs = %s", got)
	}
	if all["argocd_project"] != "app-<install name>" || all["apps_domain"] != "example.com" {
		t.Fatalf("answer = %+v", all)
	}
	// The template installs' projects: not the removed one, not an app
	// from a recipe (ArgoCD does not deploy it).
	if got, _ := json.Marshal(all["argocd_projects"]); string(got) != `["app-blog","app-shop"]` {
		t.Fatalf("argocd_projects = %s", got)
	}
	if !strings.Contains(all["argocd_app_names"].(string), "yard-<repo>") {
		t.Fatalf("argocd_app_names = %v", all["argocd_app_names"])
	}

	gitea := h.where(t, "gitea")
	for _, k := range []string{"argocd_project", "argocd_projects", "argocd_app_names", "apps_domain"} {
		if _, ok := gitea[k]; ok {
			t.Errorf("a Gitea-only key sees %s: %+v", k, gitea)
		}
	}
	if _, ok := gitea["gitea_orgs"]; !ok {
		t.Errorf("a Gitea key does not see gitea_orgs: %+v", gitea)
	}

	argo := h.where(t, "argocd")
	if _, ok := argo["gitea_orgs"]; ok {
		t.Errorf("an ArgoCD-only key sees gitea_orgs: %+v", argo)
	}
	if argo["apps_domain"] != "example.com" || argo["argocd_projects"] == nil {
		t.Errorf("an ArgoCD key's answer = %+v", argo)
	}

	apps := h.where(t, "apps")
	if len(apps) != 2 || apps["apps_domain"] != "example.com" {
		t.Errorf("an apps-only key's answer = %+v", apps)
	}

	fake := h.where(t, "fake")
	if len(fake) != 1 || len(fake["notes"].([]any)) != 0 {
		t.Errorf("a key with no Gitea, ArgoCD or apps grant sees %+v", fake)
	}
}

func TestWhereNeedsAGrant(t *testing.T) {
	h := newWhereHarness(t, Options{Domain: "example.com"})
	cs := h.session(t, "none")
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := toolNames(list); got != InstalledTool {
		t.Fatalf("a key with no grant lists %q", got)
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: WhereTool, Arguments: map[string]any{}})
	if err != nil || !res.IsError {
		t.Fatalf("a key with no grant called %s: err=%v res=%+v", WhereTool, err, res)
	}
	if got := h.session(t, "none").InitializeResult().Instructions; strings.Contains(got, WhereTool) {
		t.Fatalf("instructions point a key with no grant at %s: %s", WhereTool, got)
	}
}

func TestGiteaAndArgoCDDescriptionsPointAtWhere(t *testing.T) {
	h := newWhereHarness(t, Options{Domain: "example.com"})
	list, err := h.session(t, "all").ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, tl := range list.Tools {
		hinted := strings.Contains(tl.Description, "Call "+WhereTool+" first")
		want := strings.HasPrefix(tl.Name, "gitea.") || strings.HasPrefix(tl.Name, "argocd.")
		if hinted != want {
			t.Errorf("%s: description %q", tl.Name, tl.Description)
		}
		if want {
			seen++
		}
	}
	if seen != 4 {
		t.Fatalf("saw %d Gitea and ArgoCD tools, want 4", seen)
	}
	// The registry keeps the building block's own words.
	if tl, _ := h.g.Tool("gitea.repo_get"); strings.Contains(tl.Description, WhereTool) {
		t.Fatalf("the registry's description changed: %q", tl.Description)
	}
}

// The rules hatchyard.where states are the ones installs follow.
func TestWhereRulesMatchHowInstallsNameThings(t *testing.T) {
	if a, err := templates.PipelineApp(templates.DefaultOrg, "shop", ""); err != nil || a != "yard-shop" || !strings.HasPrefix(whereAppRule, "yard-<repo>") {
		t.Fatalf("app = %q %v; rule %q", a, err, whereAppRule)
	}
	if a, err := templates.PipelineApp(templates.DefaultOrg, "shop", "api"); err != nil || a != "yard-shop-api" || !strings.Contains(whereAppRule, "yard-<repo>-<component>") {
		t.Fatalf("component app = %q %v", a, err)
	}
	if ns := AppNamespace("shop"); ns != "app-shop" || whereProjectRule != "app-<install name>" {
		t.Fatalf("namespace = %q, rule %q", ns, whereProjectRule)
	}
}

func TestWhereInIPModeShowsNoAddress(t *testing.T) {
	h := newWhereHarness(t, Options{IP: "192.0.2.10", SetupURL: "http://192.0.2.10:8081"})
	all := h.where(t, "all")
	if _, ok := all["apps_domain"]; ok {
		t.Fatalf("IP mode shows apps_domain: %+v", all)
	}
	raw, _ := json.Marshal(all)
	got := h.session(t, "all").InitializeResult().Instructions
	for _, s := range []string{string(raw), got} {
		if strings.Contains(s, "192.0.2.10") {
			t.Fatalf("an IP address is shown: %s", s)
		}
	}
}
