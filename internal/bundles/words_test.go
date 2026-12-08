package bundles

import (
	"errors"
	"slices"
	"strings"
	"testing"

	shipped "github.com/hatch-work/hatchyard/bundles"
)

func TestParseUseWhenAndTags(t *testing.T) {
	src := strings.Replace(validManifest, "summary: Git hosting.\n",
		"summary: Git hosting.\nuse_when: Your team needs a place to keep code.\ntags: [git, code-hosting]\n", 1)
	m, err := Parse("gitea/hatchyard.yaml", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if m.UseWhen != "Your team needs a place to keep code." || !slices.Equal(m.Tags, []string{"git", "code-hosting"}) {
		t.Fatalf("use_when %q, tags %v", m.UseWhen, m.Tags)
	}
	cases := map[string]string{
		"use_when too long":  "use_when: " + strings.Repeat("a", 161) + "\n",
		"use_when empty":     "use_when: \"\"\n",
		"use_when two lines": "use_when: \"One.\\nTwo.\"\n",
		"nine tags":          "tags: [a, b, c, d, e, f, g, h, i]\n",
		"upper-case tag":     "tags: [Git]\n",
		"long tag":           "tags: [" + strings.Repeat("a", 25) + "]\n",
		"tag twice":          "tags: [git, git]\n",
	}
	for name, add := range cases {
		_, err := Parse("gitea/hatchyard.yaml", []byte(strings.Replace(validManifest, "summary: Git hosting.\n", "summary: Git hosting.\n"+add, 1)))
		var vs Violations
		if !errors.As(err, &vs) || vs[0].Rule != RuleSchema {
			t.Errorf("%s: want a schema violation, got %v", name, err)
		}
	}
}

func TestShippedBundlesSayWhenToUseThem(t *testing.T) {
	c, err := NewShippedCatalog(shipped.FS)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range c.Names() {
		m, _, err := c.Get(n)
		if err != nil {
			t.Fatal(err)
		}
		if m.UseWhen == "" || len(m.Tags) == 0 {
			t.Errorf("%s: use_when %q, tags %v", n, m.UseWhen, m.Tags)
		}
	}
}
