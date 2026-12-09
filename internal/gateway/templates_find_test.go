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
		{tags: []string{"database"}, only: "web-app-postgres"},
		{tags: []string{"WEBSITE", "static"}, only: "simple-site"},
		{only: "ad-studio,automation-hub,marketing-kit,private-ai-workspace,simple-site,web-app-postgres,website"},
		{query: "the and with", only: "ad-studio,automation-hub,marketing-kit,private-ai-workspace,simple-site,web-app-postgres,website"},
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
