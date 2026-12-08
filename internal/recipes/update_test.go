package recipes_test

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

func TestUpdateBlock(t *testing.T) {
	good := base + "update:\n  watch: github-releases\n  repo: example/demo\n  tag: '^v?(\\d+\\.\\d+\\.\\d+)$'\n"
	r, vs := parse(t, good)
	if vs != nil {
		t.Fatal(vs)
	}
	if r.Update == nil || r.Update.Repo != "example/demo" {
		t.Fatalf("update not read: %+v", r.Update)
	}
	cases := []struct{ name, block, want string }{
		{"unknown field", "update:\n  watch: github-releases\n  repo: a/b\n  tag: '^(\\d+)$'\n  branch: main\n", "branch"},
		{"no repo", "update:\n  watch: github-releases\n  tag: '^(\\d+)$'\n", "repo is required"},
		{"unanchored tag", "update:\n  watch: github-releases\n  repo: a/b\n  tag: '(\\d+)'\n", "must start with ^"},
		{"chart", "update:\n  watch: github-releases\n  repo: a/b\n  tag: '^(\\d+)$'\n  chart: { app_version: 'v{version}' }\n", "chart is for building blocks"},
		{"bad image", "update:\n  watch: registry-tags\n  tag: '^(\\d+)$'\n  images:\n    - { file: recipe.yaml, image: 'demo:1' }\n", "must not hold a tag"},
	}
	for _, c := range cases {
		_, vs := parse(t, base+c.block)
		if vs == nil {
			t.Errorf("%s: no violation", c.name)
			continue
		}
		if !strings.Contains(vs.Error(), c.want) {
			t.Errorf("%s: want %q in %v", c.name, c.want, vs)
		}
		if c.name != "unknown field" && !hasRule(vs, recipes.RuleUpdate) {
			t.Errorf("%s: no %s rule in %v", c.name, recipes.RuleUpdate, vs)
		}
	}
}
