package listing

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The words a catalog entry is chosen by: a headline, search terms (names
// people may search for, matched by search only and never shown: no other
// company's brand names appear on a page), when to use it, its tags and
// its category. Recipes and templates check them with CheckWords and
// CheckCategory, each under its own rule ids. The contract is section 2 of
// docs/specs/2026-12-08-hatchyard-catalog.md.
//
// The one place another company's name is shown is where a person
// connects their own account on it: a credential type's title, field
// labels and note (internal/console/credtypes). Brands lists the names
// those carry, and CheckWords refuses them in the shown words of an entry.

// Caps on the words.
const (
	// MaxHeadline is the longest headline: a plain outcome phrase, such
	// as "Your own photo library".
	MaxHeadline = 60
	// MaxSearchTerms is how many search terms an entry may have, and
	// MaxSearchTerm the longest one.
	MaxSearchTerms = 3
	MaxSearchTerm  = 40
	// MaxUseWhen is the longest use_when: one plain sentence.
	MaxUseWhen = 160
	// MaxTags is how many tags an entry may have.
	MaxTags = 8
	// MaxUpgradeNotes is the longest upgrade.notes: what to do before
	// upgrading to this revision.
	MaxUpgradeNotes = 300
)

var (
	replaceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 .&+'-]*$`)
	tagRe     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,23}$`)
)

// PlatformCategory is the category of every platform tool. Apps and
// templates may not use it.
const PlatformCategory = "platform"

// Categories is the closed list of categories an app or a template may
// name, in order. Adding one is a one-line change reviewed like any other.
var Categories = []string{
	"ai", "analytics", "automation", "backup", "chat", "cms", "crm", "database",
	"dev-tools", "documents", "email", "files", "finance", "media",
	"monitoring", "notes", "photos", "project-management", "search",
	"security", "web-app", "website",
}

// Brands are other companies' names that Hatchyard's own text carries,
// and only in a credential type, where a person connects their own
// account (section 2.1 of the catalog spec). CheckWords refuses them in
// an entry's headline, summary and use_when, matched as whole words with
// the case written here. Names that are also everyday words (the
// one-letter name of one network, and "Threads" and "Meta") are left out,
// since matching them would refuse ordinary sentences; review catches
// those. A credential type that names a new company adds it here.
var Brands = []string{
	"Amazon", "Anthropic", "AWS", "Facebook", "GitHub", "GitLab", "Google",
	"Instagram", "LinkedIn", "Mastodon", "OpenAI", "Pinterest", "Reddit",
	"Stripe", "TikTok", "Twitter", "YouTube",
}

// BrandIn returns the first name from Brands that text holds as a whole
// word, or "".
func BrandIn(text string) string {
	words := strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, w := range words {
		if slices.Contains(Brands, w) {
			return w
		}
	}
	return ""
}

// IsCategory reports whether c is in Categories.
func IsCategory(c string) bool { return slices.Contains(Categories, c) }

// CheckCategory says what is wrong with an app's or a template's category,
// or "". An empty category is not checked here: whether one is required
// is the caller's rule.
func CheckCategory(c string) string {
	switch {
	case c == "" || IsCategory(c):
		return ""
	case c == PlatformCategory:
		return "category platform is kept for the platform tools; choose one of " + strings.Join(Categories, ", ")
	}
	return fmt.Sprintf("category %q is not one Hatchyard lists; choose one of %s", c, strings.Join(Categories, ", "))
}

// Words are the words of one entry that CheckWords checks. Every field is
// optional here; which are required (a headline for a verified entry, say)
// is the caller's rule.
type Words struct {
	Headline string
	// Summary is checked here only for brand names; its length is the
	// caller's rule.
	Summary      string
	SearchTerms  []string
	UseWhen      string
	Tags         []string
	UpgradeNotes string
}

// CheckWords checks the words' lengths and shapes. Each Problem's Loc is
// the field in the manifest: ["headline"], ["search_terms", "1"], ["use_when"],
// ["tags", "0"] or ["upgrade", "notes"]. Search terms may name other
// companies (no page shows them); the headline, summary and use_when may
// not (Brands).
func CheckWords(w Words) []Problem {
	var ps []Problem
	add := func(msg string, loc ...string) { ps = append(ps, Problem{Loc: loc, Msg: msg}) }
	for _, f := range []struct{ name, v string }{{"headline", w.Headline}, {"summary", w.Summary}, {"use_when", w.UseWhen}} {
		if b := BrandIn(f.v); b != "" {
			add(fmt.Sprintf("%s names %s: another company's name is shown only where a person connects their own account, so say what it does in plain words (search_terms may hold the name, for search)", f.name, b), f.name)
		}
	}
	if msg := lineProblem("headline", w.Headline, MaxHeadline); msg != "" {
		add(msg+": a short plain phrase that says what someone gets, such as \"Your own photo library\"", "headline")
	}
	if len(w.SearchTerms) > MaxSearchTerms {
		add(fmt.Sprintf("search_terms lists %d terms; at most %d", len(w.SearchTerms), MaxSearchTerms), "search_terms")
	}
	seen := map[string]bool{}
	for i, r := range w.SearchTerms {
		loc := []string{"search_terms", strconv.Itoa(i)}
		switch {
		case utf8.RuneCountInString(r) > MaxSearchTerm:
			add(fmt.Sprintf("search term %q is longer than %d characters", r, MaxSearchTerm), loc...)
		case !replaceRe.MatchString(r) || strings.TrimSpace(r) != r:
			add(fmt.Sprintf("search term %q may use only letters, digits, spaces and . & + ' -, starting with a letter or digit", r), loc...)
		case seen[strings.ToLower(r)]:
			add(fmt.Sprintf("search_terms lists %s twice", r), loc...)
		}
		seen[strings.ToLower(r)] = true
	}
	if msg := lineProblem("use_when", w.UseWhen, MaxUseWhen); msg != "" {
		add(msg+": one plain sentence on when to pick this", "use_when")
	}
	if len(w.Tags) > MaxTags {
		add(fmt.Sprintf("%d tags; at most %d", len(w.Tags), MaxTags), "tags")
	}
	seenTag := map[string]bool{}
	for i, tag := range w.Tags {
		loc := []string{"tags", strconv.Itoa(i)}
		switch {
		case !tagRe.MatchString(tag):
			add(fmt.Sprintf("tag %q must be 1 to 24 lower-case letters, digits and dashes, starting with a letter", tag), loc...)
		case seenTag[tag]:
			add(fmt.Sprintf("tag %s is listed twice", tag), loc...)
		}
		seenTag[tag] = true
	}
	if utf8.RuneCountInString(w.UpgradeNotes) > MaxUpgradeNotes {
		add(fmt.Sprintf("upgrade.notes is %d characters; at most %d: say in plain words what to do before upgrading", utf8.RuneCountInString(w.UpgradeNotes), MaxUpgradeNotes), "upgrade", "notes")
	}
	return ps
}

// lineProblem says what is wrong with a one-line text field, or "".
func lineProblem(field, v string, limit int) string {
	switch {
	case v == "":
		return ""
	case utf8.RuneCountInString(v) > limit:
		return fmt.Sprintf("%s is %d characters; at most %d", field, utf8.RuneCountInString(v), limit)
	case strings.ContainsAny(v, "\r\n\t"):
		return field + " is one line, with no line breaks or tabs"
	case strings.TrimSpace(v) != v:
		return field + " has a space at one end"
	}
	return ""
}
