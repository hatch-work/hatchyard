package generate_test

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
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
  env:
    ADMIN_URL: "https://admin:${config.admin_password}@${app.host}"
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

// A secret setting goes to the app's Secret, never its ConfigMap, also
// when another variable is built from it.
func TestSecretSettingGoesToTheSecret(t *testing.T) {
	r, err := recipes.Parse("wiki/recipe.yaml", []byte(wikiRecipe), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	const pw = "the-wiki-admin-password"
	res := resolve(t, r, recipes.Inputs{App: "wiki", Settings: map[string]string{"admin_password": pw}})
	objs, err := generate.Generate(res, generate.App{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := generate.YAML(objs)
	var inSecret bool
	for _, d := range docs(t, b) {
		text := strings.Join(flatten(d), "\n")
		switch d["kind"] {
		case "ConfigMap":
			if strings.Contains(text, pw) {
				t.Fatal("the ConfigMap holds the secret setting")
			}
			if !strings.Contains(text, "Wiki") {
				t.Error("the plain setting is not in the ConfigMap")
			}
		case "Secret":
			inSecret = inSecret || strings.Contains(text, pw)
		default:
			if strings.Contains(text, pw) {
				t.Fatalf("a %v holds the secret setting", d["kind"])
			}
		}
	}
	if !inSecret {
		t.Fatal("the Secret does not hold the secret setting")
	}
}

// flatten lists every string in a decoded document.
func flatten(v any) []string {
	switch x := v.(type) {
	case string:
		return []string{x}
	case map[string]any:
		var out []string
		for _, e := range x {
			out = append(out, flatten(e)...)
		}
		return out
	case []any:
		var out []string
		for _, e := range x {
			out = append(out, flatten(e)...)
		}
		return out
	}
	return nil
}
