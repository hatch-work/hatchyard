package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// simpleSite is a stand-in for a plain static site template, so the
// ranking is checked against three templates of different weight.
const simpleSite = `template: 1
name: simple-site
title: Simple website
summary: A plain static site from its own Git repository, served as soon as you push.
category: website
use_when: Plain HTML, CSS and images with no build step. Changes go live a few seconds after each push.
tags: [website, static, no-build, small-server]
needs_platform: [gitea]
# A template needs one component; a recipe adds no platform tools, so this
# keeps needs_platform at [gitea]. Ranking reads only the text fields above.
components:
  - name: db
    recipe: postgres
ai:
  tools: [gitea, apps]
`

func withSimpleSite(t *testing.T, g *Gateway) map[string]*templates.Template {
	t.Helper()
	tp, err := templates.Parse("simple-site/template.yaml", []byte(simpleSite), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]*templates.Template{"simple-site": tp}
	for n, x := range g.templates {
		all[n] = x
	}
	return all
}

func names(fs []foundTemplate) string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Name)
	}
	return strings.Join(out, ",")
}

func TestFindTemplatesRanksByQueryAndFiltersByTags(t *testing.T) {
	g := newTestGateway(t)
	all := withSimpleSite(t, g)
	none := func(string) bool { return false }
	cases := []struct {
		query string
		tags  []string
		first string
		only  string
	}{
		{query: "plain portfolio site", first: "simple-site"},
		{query: "react app with build", first: "website"},
		{query: "guest book that stores entries in postgres", first: "web-app-postgres"},
		{tags: []string{"database"}, only: "app-postgres,web-app-postgres"},
		{tags: []string{"WEBSITE", "static"}, only: "simple-site"},
		{only: "ad-studio,app,app-postgres,automation-hub,marketing-kit,private-ai-workspace,simple-site,web-app-postgres,website"},
		{query: "the and with", only: "ad-studio,app,app-postgres,automation-hub,marketing-kit,private-ai-workspace,simple-site,web-app-postgres,website"},
		{query: "kubernetes operator", only: ""},
		{query: "schedule social media posts", first: "ad-studio"},
	}
	for _, c := range cases {
		got := findTemplates(all, none, c.query, c.tags)
		if c.first != "" && (len(got) == 0 || got[0].Name != c.first) {
			t.Errorf("query %q tags %v: got %s, want %s first", c.query, c.tags, names(got), c.first)
		}
		if c.first == "" && names(got) != c.only {
			t.Errorf("query %q tags %v: got %q, want %q", c.query, c.tags, names(got), c.only)
		}
	}
}

func TestANegatedQueryWordDoesNotCount(t *testing.T) {
	g := newTestGateway(t)
	all := withSimpleSite(t, g)
	none := func(string) bool { return false }
	site := names(findTemplates(all, none, "site", nil))
	if got := names(findTemplates(all, none, "site without a build", nil)); got != site {
		t.Errorf("\"site without a build\" = %s, want the same as \"site\" (%s)", got, site)
	}
	if got := names(findTemplates(all, none, "site with no build", nil)); got != site {
		t.Errorf("\"site with no build\" = %s, want %s", got, site)
	}
	if got := findTemplates(all, none, "plain site without a build step", nil); len(got) == 0 || got[0].Name != "simple-site" {
		t.Errorf("got %s, want simple-site first", names(got))
	}
}

func TestTemplatesFindRefusesTrailingDataAndCountsCharacters(t *testing.T) {
	g := newTestGateway(t)
	h := TemplatesBundle(g).Tools[0].Handler
	if _, err := h(nil, json.RawMessage(`{"query":"site"} {"tags":["x"]}`)); err == nil {
		t.Error("trailing data after the input was accepted")
	}
	if _, err := h(nil, json.RawMessage(`{"query":"`+strings.Repeat("é", 1000)+`"}`)); err != nil {
		t.Errorf("1000 characters refused: %v", err)
	}
	if _, err := h(nil, json.RawMessage(`{"query":"`+strings.Repeat("é", 1001)+`"}`)); err == nil {
		t.Error("1001 characters accepted")
	}
}

func TestFindTemplatesSaysWhichPlatformToolsAreInstalled(t *testing.T) {
	g := newTestGateway(t)
	got := findTemplates(g.templates, func(b string) bool { return b == "gitea" || b == "argocd" }, "", []string{"blue-green", "website"})
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	w := got[0]
	if w.Name != "website" || w.Title != "Website with a build" || w.UseWhen == "" || w.Summary == "" ||
		strings.Join(w.NeedsPlatform, ",") != "gitea,registry,argocd,rollouts" || strings.Join(w.Installed, ",") != "gitea,argocd" ||
		strings.Join(w.Tags, ",") != "website,build-step,blue-green" {
		t.Fatalf("website = %+v", w)
	}
}

func TestTemplatesFindNeedsItsOwnReadGrant(t *testing.T) {
	g, srv, _ := serveTestGateway(t)
	ctx := context.Background()
	if err := g.RegisterBundle(ctx, TemplatesBundle(g)); err != nil {
		t.Fatal(err)
	}
	if err := g.RegisterBundle(ctx, Bundle{Name: "gitea", Tools: []Tool{{Name: "gitea.repo_get", Description: "x", InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: json.RawMessage(`{"kind":"http","url":"https://x/"}`)}}, Scopes: map[string][]string{"read": {"gitea.repo_get"}}}); err != nil {
		t.Fatal(err)
	}
	finder, _, err := g.CreateKey(ctx, "finder", []string{"templates:read"})
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := g.CreateKey(ctx, "other", []string{"gitea:read"})
	if err != nil {
		t.Fatal(err)
	}

	cs, err := mcpSession(t, srv.URL, finder)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := toolNames(list); !strings.Contains(got, TemplatesFindTool) {
		t.Fatalf("a key with templates:read sees %q", got)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: TemplatesFindTool, Arguments: map[string]any{"query": "react app with build"}})
	if err != nil || res.IsError {
		t.Fatalf("err=%v res=%+v", err, res)
	}
	var out struct {
		Templates []foundTemplate `json:"templates"`
	}
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Templates) == 0 || out.Templates[0].Name != "website" || strings.Join(out.Templates[0].Installed, ",") != "gitea" {
		t.Fatalf("templates = %+v", out.Templates)
	}
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: TemplatesFindTool, Arguments: map[string]any{"tags": "database"}})
	if err == nil && !res.IsError {
		t.Fatalf("tags as a string was accepted: %+v", res)
	}

	cs2, err := mcpSession(t, srv.URL, other)
	if err != nil {
		t.Fatal(err)
	}
	defer cs2.Close()
	list, err = cs2.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := toolNames(list); strings.Contains(got, TemplatesFindTool) {
		t.Fatalf("a key with only gitea:read sees %q", got)
	}
	res, err = cs2.CallTool(ctx, &mcp.CallToolParams{Name: TemplatesFindTool, Arguments: map[string]any{}})
	if err == nil && !res.IsError {
		t.Fatalf("a key with only gitea:read called %s: %+v", TemplatesFindTool, res)
	}
}

// shopTemplate has a required input, one with a default, a secret one and
// a credential from the team's vault, so templates.install refuses it.
const shopTemplate = `template: 1
name: shop
title: Shop
summary: A shop.
needs_platform: [gitea, registry, argocd, rollouts]
source: { starter: starter }
inputs:
  site_title: { default: "My shop" }
  owner_email: { describe: "Who gets the orders." }
  stripe_key: { secret: true }
components:
  - name: db
    recipe: postgres
    config: { database: shop }
  - name: web
    build: { from: source, dockerfile: Dockerfile, context: . }
    expose: { port: 3000 }
wiring:
  web.env.DATABASE_URL: ${dep.db.url}
  web.env.STRIPE_KEY: ${input.stripe_key}
  web.env.TITLE: ${input.site_title}
  web.env.OWNER: ${input.owner_email}
credentials:
  - { type: smtp, for: web, env: { SMTP_HOST: host, SMTP_PASSWORD: password } }
ai:
  tools: [gitea, builds, argocd, apps]
`

func TestFindTemplatesKindInstallableAndInputs(t *testing.T) {
	g := newTestGateway(t)
	shop, err := templates.Parse("shop/template.yaml", []byte(shopTemplate), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]*templates.Template{"shop": shop}
	for n, x := range g.templates {
		all[n] = x
	}
	byName := map[string]foundTemplate{}
	for _, f := range findTemplates(all, func(string) bool { return false }, "", nil) {
		byName[f.Name] = f
	}

	// A project template with a vault credential: kind template, but
	// templates.install refuses it. Inputs in file order, labels derived.
	raw, err := json.Marshal(byName["shop"])
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["kind"] != templates.KindTemplate || got["installable"] != false {
		t.Errorf("shop: kind %v installable %v", got["kind"], got["installable"])
	}
	inputs, _ := got["inputs"].([]any)
	want := []map[string]any{
		{"name": "site_title", "label": "Site title", "required": false, "secret": false, "default": "My shop"},
		{"name": "owner_email", "label": "Owner email", "required": true, "secret": false},
		{"name": "stripe_key", "label": "Stripe key", "required": true, "secret": true},
	}
	if len(inputs) != len(want) {
		t.Fatalf("shop inputs: %s", raw)
	}
	for i, w := range want {
		in, _ := inputs[i].(map[string]any)
		if len(in) != len(w) {
			t.Errorf("shop input %d: got %v, want %v", i, in, w)
			continue
		}
		for k, v := range w {
			if in[k] != v {
				t.Errorf("shop input %d %s: got %v, want %v", i, k, in[k], v)
			}
		}
	}
	if _, ok := inputs[2].(map[string]any)["default"]; ok {
		t.Errorf("a secret input shows a default: %s", raw)
	}

	// A shipped project template templates.install takes.
	if w := byName["website"]; w.Kind != templates.KindTemplate || !w.Installable || w.Inputs == nil || len(w.Inputs) != 0 {
		t.Errorf("website: %+v", w)
	}
	if w := byName["web-app-postgres"]; len(w.Inputs) != 1 || w.Inputs[0].Name != "site_title" || w.Inputs[0].Required || w.Inputs[0].Default == nil || *w.Inputs[0].Default != "Guest book" {
		t.Errorf("web-app-postgres inputs: %+v", w.Inputs)
	}

	// The templates that build the team's own Dockerfile: installable,
	// with the team's code, and the port as an optional input.
	for _, n := range []string{"app", "app-postgres"} {
		raw, _ := json.Marshal(byName[n])
		for _, want := range []string{`"kind":"template","installable":true`, `"own_repo":true`,
			`"inputs":[{"name":"port","label":"Port","required":false,"secret":false,"default":""}]`} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("%s JSON lacks %s: %s", n, want, raw)
			}
		}
	}

	// An app stack: installed app by app with apps.install, so not here.
	a := byName["ad-studio"]
	if a.Kind != templates.KindAppStack || a.Installable || a.Inputs == nil || len(a.NeedsPlatform) != 0 {
		t.Errorf("ad-studio: %+v", a)
	}
	if raw, _ := json.Marshal(a); !strings.Contains(string(raw), `"kind":"app-stack","installable":false,"inputs":[]`) {
		t.Errorf("ad-studio JSON: %s", raw)
	}
}
