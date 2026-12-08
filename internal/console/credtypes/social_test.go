package credtypes

import (
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// The social network app keys: an id the person may see again and a
// secret, a note with the address to give the network, and the same
// fields the recipe checker knows, so a recipe's env mapping and the vault
// agree.
func TestSocialTypes(t *testing.T) {
	r, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ty := range r.All() {
		if !strings.HasPrefix(ty.Name, "social.") {
			continue
		}
		n++
		if !strings.HasSuffix(ty.Title, " app keys") {
			t.Errorf("%s: title %q does not end in \"app keys\"", ty.Name, ty.Title)
		}
		if !strings.Contains(ty.Note, "/integrations/social/") {
			t.Errorf("%s: the note does not give the address to send people back to: %q", ty.Name, ty.Note)
		}
		var names []string
		secrets := 0
		for _, f := range ty.Fields {
			names = append(names, f.Name)
			if f.Secret {
				secrets++
				if !strings.HasSuffix(f.Name, "secret") {
					t.Errorf("%s: field %s is secret but is not the app secret", ty.Name, f.Name)
				}
			} else if f.Pattern == "" {
				t.Errorf("%s: field %s is shown again but has no pattern", ty.Name, f.Name)
			}
		}
		if secrets != 1 {
			t.Errorf("%s: %d secret fields, want 1", ty.Name, secrets)
		}
		want, ok := recipes.BuiltinTypes.Fields(ty.Name)
		if !ok {
			t.Errorf("%s: recipes.BuiltinTypes does not know it, so no recipe can ask for it", ty.Name)
		} else if !slices.Equal(want, names) {
			t.Errorf("%s: fields %v here, %v in recipes.BuiltinTypes", ty.Name, names, want)
		}
	}
	if n != 10 {
		t.Fatalf("%d social types, want 10", n)
	}
}

// Owner, 2026-12-09: another company's name is shown only where a person
// connects their own account on it. A credential type's title, field
// labels and note may carry it; the same words as an entry's headline,
// summary or use_when are refused.
func TestBrandNamesOnlyInCredentialTypes(t *testing.T) {
	r, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	named := map[string]string{}
	for _, ty := range r.All() {
		if b := listing.BrandIn(ty.Title); b != "" {
			named[ty.Name] = b
			ps := listing.CheckWords(listing.Words{Headline: ty.Title, Summary: ty.Title, UseWhen: ty.Title})
			if len(ps) != 3 {
				t.Errorf("%s: %q as a headline, summary and use_when gave %+v, want three refusals", ty.Name, ty.Title, ps)
			}
		}
	}
	for typ, brand := range map[string]string{
		"social.linkedin": "LinkedIn", "social.facebook": "Facebook", "social.instagram": "Instagram",
		"social.youtube": "YouTube", "social.tiktok": "TikTok", "social.pinterest": "Pinterest",
		"social.reddit": "Reddit", "social.mastodon": "Mastodon", "github.token": "GitHub", "openai.api_key": "OpenAI",
	} {
		if named[typ] != brand {
			t.Errorf("%s: its title names %q, want %q (it loads, and listing.Brands knows the name)", typ, named[typ], brand)
		}
	}
	// Search terms stay free to name them: no page shows them.
	if ps := listing.CheckWords(listing.Words{SearchTerms: []string{"LinkedIn", "YouTube"}}); len(ps) != 0 {
		t.Fatalf("brand names in search_terms refused: %+v", ps)
	}
}
