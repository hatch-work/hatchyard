package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
)

const wikiRecipe = `recipe: 1
name: wiki
version: "1.0.0"
revision: 1
title: Wiki
summary: A test wiki.
homepage: https://example.org/wiki
license: MIT
source:
  image: docker.io/library/nginx:1.27.3@sha256:0a399eb16751829e1af26fea27b20c3ec28d7ab1fb72182879dcae1cca21206a
run:
  user: 101
  ports:
    - { name: http, port: 8080, public: true }
config:
  site_name:      { type: string, default: "Wiki", env: SITE_NAME }
  admin_password: { type: string, secret: true, env: ADMIN_PASSWORD }
sizes:
  small: { cpu: 250m, memory: 256Mi }
health:
  http: { port: http, path: / }
  start: 60s
tools: none
`

// A secret setting never sits in the app record: it is refused in config,
// goes in through the write-only secrets route as settings.<name>, blocks
// the queue until set, and only the agent reads it back.
func TestSecretSettingsAreWriteOnly(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.RecipeFS = fstest.MapFS{"wiki/recipe.yaml": {Data: []byte(wikiRecipe)}}
	if err := h.g.initRecipes(); err != nil {
		t.Fatal(err)
	}
	const pw = "the-wiki-admin-password"
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "wiki", "recipe": "wiki", "size": "small", "config": map[string]string{"admin_password": pw}})
	if code != http.StatusBadRequest || strings.Contains(raw, pw) || !strings.Contains(raw, "settings.admin_password") {
		t.Fatalf("secret in config: %d %s", code, raw)
	}
	id := h.createApp(t, "wiki", "wiki")
	body := map[string]any{"kind": "recipe", "action": "add", "app": id}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", body); code != http.StatusBadRequest || !strings.Contains(raw, "settings.admin_password") {
		t.Fatalf("queue without the setting: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/secrets/settings.site_name", map[string]string{"value": "x"}); code != http.StatusBadRequest {
		t.Fatalf("a plain setting as a secret: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/secrets/settings.admin_password", map[string]string{"value": pw}); code != http.StatusNoContent {
		t.Fatalf("put: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", body); code != http.StatusCreated {
		t.Fatalf("queue: %d %s", code, raw)
	}
	for _, p := range []string{"/api/apps/" + id, "/api/apps"} {
		_, _, raw := h.do(t, h.operator, "GET", p, nil)
		noValue(t, p, raw, pw)
		if !strings.Contains(raw, "settings.admin_password") {
			t.Fatalf("%s does not say the setting is set: %s", p, raw)
		}
	}
	cs := appsSession(t, h, "apps:read")
	for _, tool := range []string{"apps.get", "apps.list"} {
		text, _ := callText(t, cs, tool, map[string]any{"name": "wiki"})
		noValue(t, tool, text, pw)
	}
	if code, _, _ := h.do(t, h.operator, "GET", "/api/apps/"+id+"/secrets", nil); code != http.StatusForbidden {
		t.Fatalf("operator reads values: %d", code)
	}
	s, err := h.g.AppSecretsFor(context.Background(), "agent", id)
	if err != nil || s.Creds["settings"]["admin_password"] != pw {
		t.Fatalf("agent read: %+v %v", s.Creds, err)
	}
}

// An AI sets secret settings over MCP: in the secrets of apps.install, or
// with apps.set_secret (apps:deploy). The value is never echoed and never
// in the audit log, also for a call refused before the tool runs.
func TestSecretSettingsOverMCP(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.RecipeFS = fstest.MapFS{"wiki/recipe.yaml": {Data: []byte(wikiRecipe)}}
	if err := h.g.initRecipes(); err != nil {
		t.Fatal(err)
	}
	const pw, pw2 = "the-wiki-admin-password", "another-wiki-admin-password"
	ctx := context.Background()
	read, deploy := appsSession(t, h, "apps:read"), appsSession(t, h, "apps:deploy")
	if text, isErr := callText(t, read, "apps.set_secret", map[string]any{"app": "wiki", "name": "admin_password", "value": pw}); !isErr || !strings.Contains(text, "no grant") {
		t.Fatalf("read sets a secret: %s", text)
	}
	// Without the secret the install is refused, and says how to give it.
	text, isErr := callText(t, deploy, "apps.install", map[string]any{"recipe": "wiki", "name": "wiki"})
	if !isErr || !strings.Contains(text, "apps.set_secret") {
		t.Fatalf("install without the secret: %s", text)
	}
	// A secret in config, a plain setting in secrets, an unknown one: refused.
	for _, args := range []map[string]any{
		{"recipe": "wiki", "name": "wiki2", "config": map[string]any{"admin_password": pw}},
		{"recipe": "wiki", "name": "wiki2", "secrets": map[string]any{"site_name": pw}},
		{"recipe": "wiki", "name": "wiki2", "secrets": map[string]any{"nope": pw}},
	} {
		if text, isErr := callText(t, deploy, "apps.install", args); !isErr || strings.Contains(text, pw) {
			t.Fatalf("install %v: %s", args, text)
		}
	}
	if _, err := h.g.AppByName(ctx, "wiki2"); err == nil {
		t.Fatal("a refused install recorded its app")
	}
	aiSecretValuesOn(t, h.g)
	text, isErr = callText(t, deploy, "apps.install", map[string]any{"recipe": "wiki", "name": "wiki", "secrets": map[string]any{"admin_password": pw}})
	if isErr || !strings.Contains(text, "queued") {
		t.Fatalf("install with the secret: %s", text)
	}
	noValue(t, "apps.install", text, pw)
	a, err := h.g.AppByName(ctx, "wiki")
	if err != nil {
		t.Fatal(err)
	}
	s, err := h.g.AppSecretsFor(ctx, "agent", a.ID)
	if err != nil || s.Creds["settings"]["admin_password"] != pw {
		t.Fatalf("agent read: %v", err)
	}
	// apps.set_secret, with or without "settings.".
	text, isErr = callText(t, deploy, "apps.set_secret", map[string]any{"app": "wiki", "name": "settings.admin_password", "value": pw2})
	if isErr || !strings.Contains(text, "Saved") {
		t.Fatalf("set_secret: %s", text)
	}
	noValue(t, "apps.set_secret", text, pw2)
	if s, _ := h.g.AppSecretsFor(ctx, "agent", a.ID); s.Creds["settings"]["admin_password"] != pw2 {
		t.Fatal("set_secret did not store the value")
	}
	if text, isErr := callText(t, deploy, "apps.set_secret", map[string]any{"app": "wiki", "name": "site_name", "value": "x"}); !isErr || !strings.Contains(text, "not secret") {
		t.Fatalf("set_secret of a plain setting: %s", text)
	}
	calls, _ := h.g.Calls(ctx, CallFilter{Limit: 1000})
	for _, c := range calls {
		noValue(t, "audit row "+c.Tool, c.ArgsSummary+c.Error, pw)
		noValue(t, "audit row "+c.Tool, c.ArgsSummary+c.Error, pw2)
	}
}

// aiSecretValuesOn turns the team setting on that lets AI tools send
// secret values, as a team admin does in the console.
func aiSecretValuesOn(t *testing.T, g *Gateway) {
	t.Helper()
	cur, err := g.TeamSettings()
	if err != nil {
		t.Fatal(err)
	}
	on := TeamSettings{Version: cur.Version + 1, ContentHash: fmt.Sprint("on-", cur.Version+1), Settings: map[string]bool{TeamSettingAISecretValues: true}}
	if _, err := g.PutTeamSettings(context.Background(), "console", on); err != nil {
		t.Fatal(err)
	}
}

// With the team setting off (its default), an AI's secret value is
// refused on every way in: apps.install's secrets and apps.set_secret as
// well as env.set, before anything is recorded, with words that say why
// and what to do. With it on they are taken. A person's value through the
// console's key is never refused.
func TestAppSecretsFromAIFollowTeamSetting(t *testing.T) {
	h := newAppsHarness(t)
	h.g.opts.RecipeFS = fstest.MapFS{"wiki/recipe.yaml": {Data: []byte(wikiRecipe)}}
	if err := h.g.initRecipes(); err != nil {
		t.Fatal(err)
	}
	const pw = "the-wiki-admin-password"
	ctx := context.Background()
	ai := appsSession(t, h, "apps:deploy")
	text, isErr := callText(t, ai, "apps.install", map[string]any{"recipe": "wiki", "name": "wiki", "secrets": map[string]any{"admin_password": pw}})
	if !isErr || text != AppAISecretRefusal {
		t.Fatalf("install with a secret, setting off: %s", text)
	}
	if _, err := h.g.AppByName(ctx, "wiki"); err == nil {
		t.Fatal("a refused install recorded its app")
	}
	id := h.createApp(t, "wiki", "wiki")
	if text, isErr := callText(t, ai, "apps.set_secret", map[string]any{"app": "wiki", "name": "admin_password", "value": pw}); !isErr || text != AppAISecretRefusal {
		t.Fatalf("set_secret, setting off: %s", text)
	}
	if s, _ := h.g.AppSecretsFor(ctx, "agent", id); s.Creds["settings"]["admin_password"] != "" {
		t.Fatal("a refused value was stored")
	}
	// The console's key, for a person: taken with the setting off.
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/apps/"+id+"/secrets/settings.admin_password", map[string]string{"value": pw}); code != http.StatusNoContent {
		t.Fatalf("console put, setting off: %d %s", code, raw)
	}
	if s, _ := h.g.AppSecretsFor(ctx, "agent", id); s.Creds["settings"]["admin_password"] != pw {
		t.Fatal("the console's value was not stored")
	}

	aiSecretValuesOn(t, h.g)
	const pw2 = "another-wiki-admin-password"
	if text, isErr := callText(t, ai, "apps.set_secret", map[string]any{"app": "wiki", "name": "admin_password", "value": pw2}); isErr || !strings.Contains(text, "Saved") {
		t.Fatalf("set_secret, setting on: %s", text)
	}
	if s, _ := h.g.AppSecretsFor(ctx, "agent", id); s.Creds["settings"]["admin_password"] != pw2 {
		t.Fatal("set_secret did not store the value")
	}
	if text, isErr := callText(t, ai, "apps.install", map[string]any{"recipe": "wiki", "name": "wiki", "secrets": map[string]any{"admin_password": pw}}); isErr || !strings.Contains(text, "queued") {
		t.Fatalf("install with a secret, setting on: %s", text)
	}
}

// The audit summary of a tool with secret arguments keeps their names,
// never their values, whatever the values look like.
func TestSummarizeCallRedactsSecretArguments(t *testing.T) {
	got := SummarizeCall("apps.install", json.RawMessage(`{"name":"wiki","secrets":{"site_title":"plain words","x":"y"}}`))
	if strings.Contains(got, "plain words") || !strings.Contains(got, `"site_title":"[redacted]"`) || !strings.Contains(got, `"name":"wiki"`) {
		t.Fatalf("apps.install: %s", got)
	}
	got = SummarizeCall("apps.set_secret", json.RawMessage(`{"app":"wiki","name":"site_title","value":"plain words"}`))
	if strings.Contains(got, "plain words") || !strings.Contains(got, `"name":"site_title"`) {
		t.Fatalf("apps.set_secret: %s", got)
	}
	// Any tool: everything under a secret key.
	got = Summarize(json.RawMessage(`{"credentials":{"user":"ana","note":"plain words"}}`))
	if strings.Contains(got, "plain words") || strings.Contains(got, "ana") {
		t.Fatalf("under a secret key: %s", got)
	}
}
