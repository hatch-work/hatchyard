package listing

import (
	"slices"
	"strings"
	"testing"
)

func TestCheckWordsAcceptsGoodWords(t *testing.T) {
	w := Words{
		Headline:     "Your own photo library",
		SearchTerms:  []string{"Google Photos", "iCloud Photos", "AT&T Locker+ 2.0 'X' - y"},
		UseWhen:      "You want your photos backed up from your phone to your own server.",
		Tags:         []string{"photos", "backup", "a", strings.Repeat("b", 24)},
		UpgradeNotes: "Nothing to do.",
	}
	if ps := CheckWords(w); len(ps) > 0 {
		t.Fatalf("good words refused: %+v", ps)
	}
	if ps := CheckWords(Words{}); len(ps) > 0 {
		t.Fatalf("empty words refused: %+v", ps)
	}
	// Caps count characters, not bytes.
	if ps := CheckWords(Words{Headline: strings.Repeat("é", MaxHeadline)}); len(ps) > 0 {
		t.Fatalf("a 60-character headline is refused: %+v", ps)
	}
}

func TestCheckWordsRules(t *testing.T) {
	cases := []struct {
		name string
		w    Words
		loc  string
		want string
	}{
		{"headline too long", Words{Headline: strings.Repeat("a", MaxHeadline+1)}, "headline", "at most 60"},
		{"headline line break", Words{Headline: "Your own\nphotos"}, "headline", "one line"},
		{"headline space at end", Words{Headline: "Your own photos "}, "headline", "space at one end"},
		{"too many search terms", Words{SearchTerms: []string{"A", "B", "C", "D"}}, "search_terms", "at most 3"},
		{"replace too long", Words{SearchTerms: []string{strings.Repeat("a", MaxSearchTerm+1)}}, "search_terms.0", "longer than 40"},
		{"replace with markup", Words{SearchTerms: []string{"<b>Photos</b>"}}, "search_terms.0", "only letters"},
		{"replace starts with dash", Words{SearchTerms: []string{"-Photos"}}, "search_terms.0", "only letters"},
		{"replace space at end", Words{SearchTerms: []string{"Photos "}}, "search_terms.0", "only letters"},
		{"replace twice", Words{SearchTerms: []string{"Dropbox", "dropbox"}}, "search_terms.1", "twice"},
		{"use_when too long", Words{UseWhen: strings.Repeat("a", MaxUseWhen+1)}, "use_when", "at most 160"},
		{"use_when two lines", Words{UseWhen: "One.\nTwo."}, "use_when", "one line"},
		{"too many tags", Words{Tags: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}}, "tags", "at most 8"},
		{"tag upper case", Words{Tags: []string{"Photos"}}, "tags.0", "lower-case"},
		{"tag starts with digit", Words{Tags: []string{"1photos"}}, "tags.0", "lower-case"},
		{"tag too long", Words{Tags: []string{strings.Repeat("a", 25)}}, "tags.0", "lower-case"},
		{"tag twice", Words{Tags: []string{"photos", "photos"}}, "tags.1", "twice"},
		{"brand in headline", Words{Headline: "Post to LinkedIn on time"}, "headline", "names LinkedIn"},
		{"brand in summary", Words{Summary: "A chat front end for OpenAI-compatible models."}, "summary", "names OpenAI"},
		{"brand in use_when", Words{UseWhen: "You want your YouTube videos to go out on time."}, "use_when", "names YouTube"},
		{"upgrade notes too long", Words{UpgradeNotes: strings.Repeat("a", MaxUpgradeNotes+1)}, "upgrade.notes", "at most 300"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ps := CheckWords(c.w)
			if len(ps) != 1 {
				t.Fatalf("want one problem, got %+v", ps)
			}
			if got := strings.Join(ps[0].Loc, "."); got != c.loc {
				t.Errorf("loc %q, want %q", got, c.loc)
			}
			if !strings.Contains(ps[0].Msg, c.want) {
				t.Errorf("message %q does not say %q", ps[0].Msg, c.want)
			}
		})
	}
}

func TestBrandIn(t *testing.T) {
	for text, want := range map[string]string{
		"Plan and schedule your social media posts":        "",
		"Post to LinkedIn, then to YouTube":                "LinkedIn",
		"(TikTok)":                                         "TikTok",
		"A Googleplex of posts":                            "", // whole words only
		"linkedin in lower case is a tag, not a brand":     "",
		"Pinterest-style boards":                           "Pinterest",
		"Threads of comments and an X on the map are fine": "",
	} {
		if got := BrandIn(text); got != want {
			t.Errorf("BrandIn(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestCheckCategory(t *testing.T) {
	for _, c := range append(slices.Clone(Categories), "") {
		if msg := CheckCategory(c); msg != "" {
			t.Errorf("%q refused: %s", c, msg)
		}
	}
	if msg := CheckCategory("platform"); !strings.Contains(msg, "platform tools") {
		t.Errorf("platform: %q", msg)
	}
	if msg := CheckCategory("docs"); !strings.Contains(msg, "not one Hatchyard lists") || !strings.Contains(msg, "documents") {
		t.Errorf("docs: %q", msg)
	}
	if slices.Contains(Categories, PlatformCategory) {
		t.Error("platform is in the list apps and templates choose from")
	}
	if len(Categories) != 22 {
		t.Errorf("%d categories; section 2.6 of the catalog spec lists 22 besides platform", len(Categories))
	}
}
