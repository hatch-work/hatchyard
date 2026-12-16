package recipes_test

import (
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hatch-work/hatchyard/internal/recipes"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

// listingBlock is a verified listing, with the headline and use_when a
// verified recipe needs.
const listingBlock = `headline: Your own demo
use_when: You want to see how a demo app runs.
listing:
  icon: icon.svg
  screenshots: [shot.png]
  publisher: { name: Hatch Work, url: "https://example.com" }
  verified: true
  source_url: https://example.com/src
  docs_url: https://example.com/docs
`

const iconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><path d="M0 0h1v1z"/></svg>`

// pngBytes is a 1x1 PNG.
var pngBytes = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x00\x00\x00\x00:~\x9bU\x00\x00\x00\nIDATx\x9cc`\x00\x00\x00\x02\x00\x01H\xaf\xa4q\x00\x00\x00\x00IEND\xaeB`\x82")

func rulesOf(err error) []string {
	var vs recipes.Violations
	if !errors.As(err, &vs) {
		return nil
	}
	var out []string
	for _, v := range vs {
		out = append(out, v.Rule+": "+v.Msg)
	}
	return out
}

func TestListingParses(t *testing.T) {
	r, vs := parse(t, base+listingBlock)
	if vs != nil {
		t.Fatal(vs)
	}
	if r.Listing == nil || r.Listing.Icon != "icon.svg" || r.Listing.Publisher.Name != "Hatch Work" || !r.Listing.Verified {
		t.Fatalf("listing %+v", r.Listing)
	}
	// Parse alone is not the binary: no badge.
	if r.Verified() {
		t.Fatal("a parsed recipe claims the verified badge")
	}
}

func TestListingRules(t *testing.T) {
	cases := map[string]struct{ text, rule string }{
		"traversal icon":   {strings.Replace(listingBlock, "icon: icon.svg", "icon: ../x.svg", 1), recipes.RuleListing},
		"png icon":         {strings.Replace(listingBlock, "icon: icon.svg", "icon: icon.png", 1), recipes.RuleListing},
		"gif screenshot":   {strings.Replace(listingBlock, "[shot.png]", "[shot.gif]", 1), recipes.RuleListing},
		"five screenshots": {strings.Replace(listingBlock, "[shot.png]", "[a.png, b.png, c.png, d.png, e.png]", 1), recipes.RuleSchema},
		"no publisher":     {strings.Replace(listingBlock, "  publisher: { name: Hatch Work, url: \"https://example.com\" }\n", "", 1), recipes.RuleSchema},
		"http source":      {strings.Replace(listingBlock, "https://example.com/src", "http://example.com/src", 1), recipes.RuleSchema},
		"unknown field":    {listingBlock + "  stars: 5\n", recipes.RuleSchema},
		"scan wrong digest": {listingBlock + "  scan: { scanner: trivy, date: 2026-12-04, digest: \"sha256:" + strings.Repeat("b", 64) + "\" }\n",
			recipes.RuleListing},
	}
	for name, c := range cases {
		_, vs := parse(t, base+c.text)
		found := false
		for _, v := range vs {
			found = found || v.Rule == c.rule
		}
		if !found {
			t.Errorf("%s: want rule %s, got %v", name, c.rule, vs)
		}
	}
	// A scan of the pinned digest is fine.
	_, vs := parse(t, base+listingBlock+"  scan: { scanner: trivy, date: 2026-12-04, digest: \"sha256:"+strings.Repeat("a", 64)+"\", high: 2 }\n")
	if vs != nil {
		t.Fatalf("scan of the pinned digest: %v", vs)
	}
}

// Every address the marketplace links to is a plain https address.
func TestListingLinksAreHTTPS(t *testing.T) {
	for name, text := range map[string]string{
		"http homepage":    strings.Replace(base, "homepage: https://example.com", "homepage: http://example.com", 1) + listingBlock,
		"quoted homepage":  strings.Replace(base, "homepage: https://example.com", `homepage: 'https://example.com/" onclick="x'`, 1) + listingBlock,
		"bare homepage":    strings.Replace(base, "homepage: https://example.com", "homepage: https://", 1) + listingBlock,
		"http source_url":  base + strings.Replace(listingBlock, "https://example.com/src", "http://example.com/src", 1),
		"mailto docs_url":  base + strings.Replace(listingBlock, "https://example.com/docs", "mailto:a@example.com", 1),
		"spaced docs_url":  base + strings.Replace(listingBlock, "https://example.com/docs", "'https://example.com/a b'", 1),
		"relative src_url": base + strings.Replace(listingBlock, "https://example.com/src", "//example.com/src", 1),
	} {
		if _, vs := parse(t, text); len(vs) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestVerifiedNeedsNonRoot(t *testing.T) {
	_, vs := parse(t, strings.Replace(base, "user: 1000", "user: 0", 1)+listingBlock)
	if len(vs) != 1 || vs[0].Rule != recipes.RuleListingVerified {
		t.Fatalf("root and verified: %v", vs)
	}
	if _, vs := parse(t, strings.Replace(base, "user: 1000", "user: 0", 1)+strings.Replace(listingBlock, "verified: true", "verified: false", 1)); vs != nil {
		t.Fatalf("root, not verified: %v", vs)
	}
}

func TestListingFilesChecked(t *testing.T) {
	fsys := fstest.MapFS{
		"demo/recipe.yaml": {Data: []byte(base + listingBlock)},
		"demo/icon.svg":    {Data: []byte(iconSVG)},
		"demo/shot.png":    {Data: pngBytes},
	}
	if _, err := recipes.LoadWith(fsys, "demo", fakeTypes); err != nil {
		t.Fatal(err)
	}
	bad := map[string]fstest.MapFS{
		"missing icon": {"demo/recipe.yaml": fsys["demo/recipe.yaml"], "demo/shot.png": fsys["demo/shot.png"]},
		"script icon": {"demo/recipe.yaml": fsys["demo/recipe.yaml"], "demo/shot.png": fsys["demo/shot.png"],
			"demo/icon.svg": {Data: []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)}},
		"fake png": {"demo/recipe.yaml": fsys["demo/recipe.yaml"], "demo/icon.svg": fsys["demo/icon.svg"],
			"demo/shot.png": {Data: []byte("<html>")}},
	}
	for name, f := range bad {
		_, err := recipes.LoadWith(f, "demo", fakeTypes)
		rules := rulesOf(err)
		if len(rules) == 0 || !strings.HasPrefix(rules[0], recipes.RuleListingFile) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestShippedRecipesHaveListings(t *testing.T) {
	all, err := recipes.LoadShipped(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range all {
		if !r.Shipped() {
			t.Errorf("%s is not marked shipped", name)
		}
		if r.Unlisted() && r.Listing == nil {
			continue // offered in no list, so it needs no listing
		}
		if r.Listing == nil || r.Listing.Icon == "" || r.Listing.Publisher.Name == "" {
			t.Errorf("%s has no listing icon or publisher", name)
			continue
		}
		if r.Verified() && r.RunsAsRoot() {
			t.Errorf("%s is verified and runs as root", name)
		}
		for _, f := range r.Listing.Files() {
			if _, err := recipes.ListingFile(recipesfs.FS, r, f); err != nil {
				t.Errorf("%s: %s: %v", name, f, err)
			}
		}
	}
	if !all["postgres"].Verified() {
		t.Error("postgres should carry the verified badge")
	}
	// LoadAll is not LoadShipped: no badge.
	plain, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	if plain["postgres"].Verified() {
		t.Error("LoadAll gave the verified badge")
	}
}

func TestListingFileServesOnlyDeclared(t *testing.T) {
	all, err := recipes.LoadShipped(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	r := all["uptime-kuma"]
	for _, name := range []string{"recipe.yaml", "ASSETS.md", "../postgres/icon.svg", "./icon.svg", "", "icon.svg/", "ICON.SVG"} {
		if _, err := recipes.ListingFile(recipesfs.FS, r, name); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%q: %v", name, err)
		}
	}
}
