package recipes_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// fakeTypes is the credential registry the rule tests use.
var fakeTypes = recipes.StaticTypes{
	"openai.api_key": {"key", "org"},
	"github.token":   {"token"},
	"smtp":           {"host", "port", "username", "password", "from"},
}

// base is a valid recipe. Line numbers in the cases below refer to it.
const base = `recipe: 1
name: demo
version: "1.0.0"
revision: 1
title: Demo
summary: A demo app.
homepage: https://example.com
license: MIT
source:
  image: docker.io/example/demo:1.0.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
run:
  user: 1000
  ports:
    - { name: http, port: 8080, public: true }
  volumes:
    - { name: data, path: /data, size: "${size.storage}" }
  env:
    GREETING: ${config.greeting}
    OPENAI_KEY_FROM: ${cred.openai.key}
config:
  greeting: { type: string, default: hello }
  level: { type: enum, values: [low, high], default: low }
secrets:
  - { name: session, length: 32, env: SESSION_SECRET }
needs:
  - type: openai.api_key
    as: openai
    env: { OPENAI_API_KEY: key }
sizes:
  small: { cpu: 250m, memory: 256Mi, storage: 1Gi }
health:
  http: { port: http, path: /health }
  start: 60s
tools: none
`

func parse(t *testing.T, text string) (*recipes.Recipe, recipes.Violations) {
	t.Helper()
	r, err := recipes.Parse("demo/recipe.yaml", []byte(text), fakeTypes)
	if err == nil {
		return r, nil
	}
	var vs recipes.Violations
	if !errors.As(err, &vs) {
		t.Fatalf("not violations: %v", err)
	}
	return nil, vs
}

func TestBaseIsValid(t *testing.T) {
	if _, vs := parse(t, base); vs != nil {
		t.Fatal(vs)
	}
}

func TestRules(t *testing.T) {
	cases := []struct {
		name    string
		old     string
		new     string
		rule    string
		line    int
		contain string
	}{
		{"unknown field", "license: MIT", "license: MIT\nfoo: bar", recipes.RuleSchema, 9, `unknown field "foo"`},
		{"x- field", "license: MIT", "license: MIT\nx-extra: 1", recipes.RuleForbidden, 9, "x- fields"},
		{"privileged", "  user: 1000", "  user: 1000\n  privileged: true", recipes.RuleForbidden, 13, "privileged"},
		{"hostPath", "  user: 1000", "  user: 1000\n  hostPath: /var", recipes.RuleForbidden, 13, "host"},
		{"format version", "recipe: 1", "recipe: 2", recipes.RuleFormat, 1, "recipe: 1"},
		{"bad name", "name: demo", "name: Demo_App", recipes.RuleNameFormat, 2, "lower-case"},
		{"folder", "name: demo", "name: other", recipes.RuleNameMatchesFolder, 2, "folder"},
		{"tag without digest", "demo:1.0.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "demo:1.0.0", recipes.RuleImageDigest, 10, "no digest"},
		{"short digest", "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "@sha256:abc", recipes.RuleImageDigest, 10, "pinned"},
		{"image and build", "  image: docker.io", "  build: { git: https://example.com/x.git, ref: 0123456789abcdef0123456789abcdef01234567 }\n  image: docker.io", recipes.RuleSource, 9, "exactly one"},
		{"branch ref", "  image: docker.io/example/demo:1.0.0@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "  build: { git: https://example.com/x.git, ref: main }", recipes.RuleBuildRef, 10, "40-character commit"},
		{"port range", "port: 8080, public", "port: 70000, public", recipes.RulePortRange, 14, "1-65535"},
		{"port zero", "port: 8080, public", "port: 0, public", recipes.RulePortRange, 14, "1-65535"},
		{"duplicate port", "    - { name: http, port: 8080, public: true }", "    - { name: http, port: 8080, public: true }\n    - { name: http, port: 9090 }", recipes.RuleDuplicate, 15, `port "http"`},
		{"relative path", "path: /data", "path: data", recipes.RulePath, 16, "absolute"},
		{"proc path", "path: /data", "path: /proc/x", recipes.RulePath, 16, "/proc"},
		{"root path", "path: /data", "path: /", recipes.RulePath, 16, "not /"},
		{"cpu too big", "cpu: 250m", "cpu: \"8\"", recipes.RuleBound, 30, "between"},
		{"memory too big", "memory: 256Mi", "memory: 32Gi", recipes.RuleBound, 30, "between"},
		{"memory not quantity", "memory: 256Mi", "memory: lots", recipes.RuleQuantity, 30, "quantity"},
		{"no small size", "  small: { cpu", "  medium: { cpu", recipes.RuleSchema, 29, `small`},
		{"bad default", "default: low }", "default: medium }", recipes.RuleConfig, 22, "not one of"},
		{"enum without values", "type: enum, values: [low, high],", "type: enum,", recipes.RuleConfig, 22, "needs values"},
		{"int default", "greeting: { type: string, default: hello }", "greeting: { type: int, default: hello }", recipes.RuleConfig, 21, "whole number"},
		{"unknown credential type", "type: openai.api_key", "type: openai.apikey", recipes.RuleCredentialType, 26, "not a known type"},
		{"unknown credential field", "OPENAI_API_KEY: key }", "OPENAI_API_KEY: secret_key }", recipes.RuleCredentialField, 28, "no field"},
		{"unknown ref", "${config.greeting}", "${env.HOME}", recipes.RuleRef, 18, "not a reference"},
		{"unclosed ref", "${config.greeting}", "${config.greeting", recipes.RuleRef, 18, "no closing"},
		{"undeclared config", "${config.greeting}", "${config.missing}", recipes.RuleRefUndeclared, 18, "not declared"},
		{"undeclared secret", "${config.greeting}", "${secret.missing}", recipes.RuleRefUndeclared, 18, "not declared in secrets"},
		{"undeclared cred", "${cred.openai.key}", "${cred.github.token}", recipes.RuleRefUndeclared, 19, "not an as name"},
		{"undeclared dep", "${config.greeting}", "${dep.db.url}", recipes.RuleRefUndeclared, 18, "not an as name in requires"},
		{"secret in args", "  user: 1000", "  user: 1000\n  args: [\"--key=${secret.session}\"]", recipes.RuleRefPlace, 13, "visible in the pod spec"},
		{"secret-shaped literal", "${config.greeting}", "sk-abcdefghijklmnopqrstuvwxyz123456", recipes.RuleSecretLiteral, 18, "real credential"},
		{"secret-named literal", "    GREETING: ${config.greeting}", "    DB_PASSWORD: hunter2", recipes.RuleSecretLiteral, 18, "secret"},
		{"env name", "    GREETING:", "    1GREETING:", recipes.RuleEnvName, 18, "not an environment variable"},
		{"duplicate env", "env: SESSION_SECRET }", "env: GREETING }", recipes.RuleDuplicate, 24, "GREETING"},
		{"health port", "http: { port: http, path: /health }", "http: { port: web, path: /health }", recipes.RulePortRef, 32, "not in run.ports"},
		{"health duration", "start: 60s", "start: soon", recipes.RuleDuration, 33, "duration"},
		{"bluegreen with volume", "tools: none", "upgrade: { strategy: bluegreen }\ntools: none", recipes.RuleStrategy, 34, "recreate"},
		{"replicas with volume", "  user: 1000", "  user: 1000\n  replicas: 2", recipes.RuleReplicas, 13, "one replica"},
		{"storage missing", "storage: 1Gi }", "}", recipes.RuleRefUndeclared, 30, "no storage"},
		{"reserved name", "name: demo", "name: kube-demo", recipes.RuleNameReserved, 2, "uses for itself"},
		{"yaml", "license: MIT", "license: [MIT", recipes.RuleYAML, 7, "did not find"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !strings.Contains(base, c.old) {
				t.Fatalf("base has no %q", c.old)
			}
			_, vs := parse(t, strings.Replace(base, c.old, c.new, 1))
			for _, v := range vs {
				if v.Rule == c.rule && v.Line == c.line && strings.Contains(v.Msg, c.contain) {
					if v.File != "demo/recipe.yaml" {
						t.Errorf("file %q", v.File)
					}
					return
				}
			}
			t.Errorf("want %s at line %d containing %q; got:\n%v", c.rule, c.line, c.contain, vs)
		})
	}
}

func TestCatalogRules(t *testing.T) {
	mk := func(name, requires string) *recipes.Recipe {
		text := strings.Replace(base, "name: demo", "name: "+name, 1)
		text = strings.Replace(text, "tools: none", requires+"tools: none", 1)
		text = strings.Replace(text, "health:", "exports:\n  url: x\nhealth:", 1)
		r, err := recipes.Parse(name+"/recipe.yaml", []byte(text), fakeTypes)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	req := func(r string) string { return "requires:\n  - { recipe: " + r + ", as: dep }\n" }

	vs := recipes.CheckCatalog(map[string]*recipes.Recipe{"a": mk("a", req("b")), "b": mk("b", req("a"))})
	if !hasRule(vs, recipes.RuleRequiresCycle) {
		t.Errorf("cycle not found: %v", vs)
	}
	vs = recipes.CheckCatalog(map[string]*recipes.Recipe{"a": mk("a", req("nope"))})
	if !hasRule(vs, recipes.RuleRequiresUnknown) {
		t.Errorf("unknown not found: %v", vs)
	}
	vs = recipes.CheckCatalog(map[string]*recipes.Recipe{
		"a": mk("a", "requires:\n  - { recipe: b, as: dep, version: \">=2\" }\n"), "b": mk("b", ""),
	})
	if !hasRule(vs, recipes.RuleRequiresVersion) {
		t.Errorf("version not found: %v", vs)
	}
	vs = recipes.CheckCatalog(map[string]*recipes.Recipe{
		"a": mk("a", "requires:\n  - { recipe: b, as: dep, env: { X: \"${dep.dep.nope}\" } }\n"), "b": mk("b", ""),
	})
	if !hasRule(vs, recipes.RuleDepExport) {
		t.Errorf("export not found: %v", vs)
	}
	if vs := recipes.CheckCatalog(map[string]*recipes.Recipe{"a": mk("a", req("b")), "b": mk("b", "")}); len(vs) != 0 {
		t.Errorf("valid catalog: %v", vs)
	}
}

func hasRule(vs recipes.Violations, rule string) bool {
	for _, v := range vs {
		if v.Rule == rule {
			return true
		}
	}
	return false
}
