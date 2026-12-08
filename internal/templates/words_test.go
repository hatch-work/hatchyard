package templates_test

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// shippedWords are what a template shipped with Hatchyard needs besides
// use_when: a headline, and its own version and revision.
const shippedWords = "headline: Your own shop\nversion: \"1.0.0\"\nrevision: 1\n"

// allWords sets every catalog word a template may have.
const allWords = shippedWords + `search_terms: [Shopify, Big Cartel]
category: web-app
use_when: A shop with a database.
tags: [shop, database]
upgrade:
  notes: Nothing to do; new installs get the new starter.
`

func TestTemplateWordsParse(t *testing.T) {
	tp, vs := parse(t, base+allWords)
	if vs != nil {
		t.Fatal(vs)
	}
	if tp.Headline != "Your own shop" || tp.Version != "1.0.0" || tp.Revision != 1 || !slices.Equal(tp.SearchTerms, []string{"Shopify", "Big Cartel"}) ||
		tp.Category != "web-app" || !strings.HasPrefix(tp.Upgrade.Notes, "Nothing to do") {
		t.Fatalf("words not read: %+v", tp)
	}
}

func TestTemplateWordsRules(t *testing.T) {
	cases := []struct {
		name, old, new, rule, contain string
	}{
		{"headline too long", "headline: Your own shop", "headline: " + strings.Repeat("a", 61), templates.RuleMeta, "at most 60"},
		{"four search terms", "search_terms: [Shopify, Big Cartel]", "search_terms: [A, B, C, D]", templates.RuleMeta, "at most 3"},
		{"replace too long", "search_terms: [Shopify, Big Cartel]", "search_terms: [" + strings.Repeat("a", 41) + "]", templates.RuleMeta, "longer than 40"},
		{"replace with markup", "search_terms: [Shopify, Big Cartel]", `search_terms: ["<i>x</i>"]`, templates.RuleMeta, "only letters"},
		{"category off the list", "category: web-app", "category: shop", templates.RuleCategory, "not one Hatchyard lists"},
		{"category platform", "category: web-app", "category: platform", templates.RuleCategory, "platform tools"},
		{"upgrade notes too long", "notes: Nothing to do; new installs get the new starter.", "notes: " + strings.Repeat("a", 301), templates.RuleMeta, "at most 300"},
		{"version a word", `version: "1.0.0"`, "version: latest", templates.RuleVersion, "dotted numbers"},
		{"version with v", `version: "1.0.0"`, "version: v1.0.0", templates.RuleVersion, "dotted numbers"},
		{"version four parts", `version: "1.0.0"`, `version: "1.0.0.1"`, templates.RuleVersion, "dotted numbers"},
		{"version pre-release", `version: "1.0.0"`, `version: "1.0.0-rc1"`, templates.RuleVersion, "dotted numbers"},
		{"revision zero", "revision: 1", "revision: 0", templates.RuleVersion, "1 or more"},
		{"no revision", "revision: 1\n", "", templates.RuleVersion, "1 or more"},
		{"revision without version", "version: \"1.0.0\"\n", "", templates.RuleVersion, "needs a version"},
		{"unknown upgrade field", "upgrade:\n", "upgrade:\n  auto: patch\n", templates.RuleSchema, "auto"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			text := strings.Replace(base+allWords, c.old, c.new, 1)
			if text == base+allWords {
				t.Fatalf("%q is not in the template", c.old)
			}
			_, vs := parse(t, text)
			for _, v := range vs {
				if v.Rule == c.rule && strings.Contains(v.Msg, c.contain) {
					return
				}
			}
			t.Fatalf("want %s containing %q, got %v", c.rule, c.contain, vs)
		})
	}
}

// A template shipped with Hatchyard is verified, so it needs a headline
// and its own version; a template from anywhere else does not.
func TestShippedTemplateNeedsHeadlineAndVersion(t *testing.T) {
	cases := map[string]struct{ text, want string }{
		"no headline": {base + meta + "version: \"1.0.0\"\nrevision: 1\n", "headline"},
		"no version":  {base + meta + "headline: Your own shop\n", "version and revision"},
	}
	for name, c := range cases {
		fsys := fstest.MapFS{"shop/template.yaml": {Data: []byte(c.text)}, "shop/starter/Dockerfile": {Data: []byte("FROM scratch\n")}}
		if _, err := templates.Load(fsys, "shop", recipes.BuiltinTypes); err != nil {
			t.Errorf("%s: a local template refused: %v", name, err)
		}
		_, err := templates.LoadShippedTemplate(fsys, "shop", recipes.BuiltinTypes)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: shipped: %v", name, err)
		}
	}
}

func TestShippedTemplatesHaveCatalogWords(t *testing.T) {
	for name, tp := range shipped(t) {
		if tp.Headline == "" || tp.UseWhen == "" || tp.Version == "" || tp.Revision < 1 || tp.Category == "" {
			t.Errorf("%s: headline %q, use_when %q, version %q, revision %d, category %q", name, tp.Headline, tp.UseWhen, tp.Version, tp.Revision, tp.Category)
		}
	}
}
