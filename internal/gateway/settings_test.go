package gateway

import (
	"context"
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
