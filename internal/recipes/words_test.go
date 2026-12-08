package recipes_test

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// words are the catalog words of a recipe that sets every one.
const words = `headline: Your own demo
search_terms: [Demo Cloud, Demo+ 2]
use_when: You want to see how a demo app runs.
tags: [demo, example]
category: dev-tools
upgrade:
  notes: Take a backup first.
`

func TestWordsParse(t *testing.T) {
	r, vs := parse(t, base+words)
	if vs != nil {
		t.Fatal(vs)
	}
	if r.Headline != "Your own demo" || strings.Join(r.SearchTerms, ",") != "Demo Cloud,Demo+ 2" || r.UseWhen == "" ||
		strings.Join(r.Tags, ",") != "demo,example" || r.Category != "dev-tools" || r.Upgrade.Notes != "Take a backup first." {
		t.Fatalf("words not read: %+v", r)
	}
	// Every word is optional for a recipe that is not verified.
	if _, vs := parse(t, base); vs != nil {
		t.Fatal(vs)
	}
}

func TestWordsRules(t *testing.T) {
	cases := []struct {
		name, old, new, rule, contain string
	}{
		{"headline too long", "headline: Your own demo", "headline: " + strings.Repeat("a", 61), recipes.RuleWords, "at most 60"},
		{"headline not text", "headline: Your own demo", "headline: [a, b]", recipes.RuleSchema, "string"},
		{"four search terms", "search_terms: [Demo Cloud, Demo+ 2]", "search_terms: [A, B, C, D]", recipes.RuleWords, "at most 3"},
		{"replace too long", "search_terms: [Demo Cloud, Demo+ 2]", "search_terms: [" + strings.Repeat("a", 41) + "]", recipes.RuleWords, "longer than 40"},
		{"replace with markup", "search_terms: [Demo Cloud, Demo+ 2]", `search_terms: ["<b>x</b>"]`, recipes.RuleWords, "only letters"},
		{"replace not a list", "search_terms: [Demo Cloud, Demo+ 2]", "search_terms: Demo Cloud", recipes.RuleSchema, "array"},
		{"use_when too long", "use_when: You want to see how a demo app runs.", "use_when: " + strings.Repeat("a", 161), recipes.RuleWords, "at most 160"},
		{"nine tags", "tags: [demo, example]", "tags: [a, b, c, d, e, f, g, h, i]", recipes.RuleWords, "at most 8"},
		{"bad tag", "tags: [demo, example]", "tags: [Demo]", recipes.RuleWords, "lower-case"},
		{"tag twice", "tags: [demo, example]", "tags: [demo, demo]", recipes.RuleWords, "twice"},
		{"category off the list", "category: dev-tools", "category: docs", recipes.RuleCategory, "not one Hatchyard lists"},
		{"category platform", "category: dev-tools", "category: platform", recipes.RuleCategory, "platform tools"},
		{"upgrade notes too long", "notes: Take a backup first.", "notes: " + strings.Repeat("a", 301), recipes.RuleWords, "at most 300"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			text := strings.Replace(base+words, c.old, c.new, 1)
			if text == base+words {
				t.Fatalf("%q is not in the recipe", c.old)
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

// A verified recipe is listed first, so it must say what someone gets and
// when to pick it.
func TestVerifiedNeedsHeadlineAndUseWhen(t *testing.T) {
	verified := "listing:\n  publisher: { name: Someone }\n  verified: true\n"
	if _, vs := parse(t, base+words+verified); vs != nil {
		t.Fatalf("verified with words: %v", vs)
	}
	cases := map[string]string{
		"no headline": strings.Replace(words, "headline: Your own demo\n", "", 1),
		"no use_when": strings.Replace(words, "use_when: You want to see how a demo app runs.\n", "", 1),
		"blank":       strings.Replace(words, "headline: Your own demo", `headline: " "`, 1),
	}
	for name, w := range cases {
		_, vs := parse(t, base+w+verified)
		found := false
		for _, v := range vs {
			found = found || v.Rule == recipes.RuleListingVerified
		}
		if !found {
			t.Errorf("%s: want %s, got %v", name, recipes.RuleListingVerified, vs)
		}
	}
	// Not verified, the same recipe is fine without them.
	if _, vs := parse(t, base+"listing:\n  publisher: { name: Someone }\n"); vs != nil {
		t.Fatalf("not verified, no words: %v", vs)
	}
}

func TestParseVersion(t *testing.T) {
	cases := []struct {
		in   string
		want [3]int
		ok   bool
	}{
		{"2.5.13", [3]int{2, 5, 13}, true},
		{"v17.12", [3]int{17, 12, 0}, true},
		{"1.4.1-rc1", [3]int{1, 4, 1}, true},
		{"3", [3]int{3, 0, 0}, true},
		{"1.2.3.4", [3]int{}, false},
		{"latest", [3]int{}, false},
		{"", [3]int{}, false},
	}
	for _, c := range cases {
		got, ok := recipes.ParseVersion(c.in)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("ParseVersion(%q) = %v, %v; want %v, %v", c.in, got, ok, c.want, c.ok)
		}
	}
	if recipes.CompareVersions([3]int{1, 2, 3}, [3]int{1, 10, 0}) != -1 || recipes.CompareVersions([3]int{2, 0, 0}, [3]int{1, 9, 9}) != 1 ||
		recipes.CompareVersions([3]int{1, 0, 0}, [3]int{1, 0, 0}) != 0 {
		t.Error("CompareVersions")
	}
}
