package engine

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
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
  admin_password: { type: string, secret: true, env: ADMIN_PASSWORD }
sizes:
  small: { cpu: 250m, memory: 256Mi }
health:
  http: { port: http, path: / }
  start: 60s
tools: none
`

// The agent reads secret settings like credentials (need "settings") and
// they end up in the app's Secret only, never in a log.
func TestDeployUsesSecretSettings(t *testing.T) {
	fsys := fstest.MapFS{"wiki/recipe.yaml": {Data: []byte(wikiRecipe)}}
	digest, err := recipes.Digest(fsys, "wiki")
	if err != nil {
		t.Fatal(err)
	}
	app := gateway.App{ID: appID, Name: "wiki", Recipe: "wiki", RecipeVersion: "1.0.0", RecipeSHA256: digest,
		Namespace: "app-wiki", Size: "small", Config: map[string]string{}, State: "new"}
	h := newHarness(t, app)
	h.e.Recipes = fsys
	const pw = "the-wiki-admin-password"
	h.g.secrets.Creds = map[string]map[string]string{recipes.SettingsNeed: {"admin_password": pw}}
	if _, err := h.e.Run(context.Background(), request("add", app)); err != nil {
		t.Fatalf("run: %v\n%s", err, h.logs)
	}
	var inSecret bool
	for _, a := range h.c.applies {
		for _, d := range a.docs {
			if strings.Contains(toString(d), pw) {
				if d["kind"] != "Secret" {
					t.Fatalf("the secret setting is in a %s", d["kind"])
				}
				inSecret = true
			}
		}
	}
	if !inSecret || strings.Contains(h.logs.String(), pw) {
		t.Fatalf("in the Secret: %v; logs:\n%s", inSecret, h.logs)
	}
	// Without it the deploy fails and says which setting, not a value.
	h2 := newHarness(t, app)
	h2.e.Recipes = fsys
	h2.g.secrets.Creds = map[string]map[string]string{}
	if _, err := h2.e.Run(context.Background(), request("add", app)); err == nil || !strings.Contains(err.Error(), "admin_password") {
		t.Fatalf("missing setting: %v", err)
	}
}
