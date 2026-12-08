package console

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/catalog"
)

var rankNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func TestHotScore(t *testing.T) {
	day := func(n int) string { return rankNow.AddDate(0, 0, -n).Format("2006-01-02") }
	today := rankNow.Format("2006-01-02")
	tests := []struct {
		name string
		c    MarketCounts
		e    catalog.Entry
		want float64
	}{
		{"week only", MarketCounts{Week: 10}, catalog.Entry{Added: today}, 10},
		{"verified", MarketCounts{Week: 10}, catalog.Entry{Added: today, Trust: catalog.TrustVerified}, 11},
		{"likes", MarketCounts{Likes: 20}, catalog.Entry{Added: today}, 7},
		{"age 30", MarketCounts{Week: 10}, catalog.Entry{Added: day(30)}, 10 / math.Pow(2, 0.6)},
		{"released fallback", MarketCounts{Week: 10}, catalog.Entry{Released: day(30)}, 10 / math.Pow(2, 0.6)},
		{"no dates", MarketCounts{Week: 10}, catalog.Entry{}, 10 / math.Pow(1+365.0/30, 0.6)},
		{"bad date", MarketCounts{Week: 10}, catalog.Entry{Added: "soon"}, 10 / math.Pow(1+365.0/30, 0.6)},
		{"future date", MarketCounts{Week: 10}, catalog.Entry{Added: rankNow.AddDate(0, 0, 40).Format("2006-01-02")}, 10},
	}
	for _, tc := range tests {
		e := tc.e
		got := hotScore(tc.c, &e, rankNow)
		if math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMatchScoreRanksTitleFirst(t *testing.T) {
	photo := &catalog.Entry{Name: "photos", Title: "Photo library"}
	other := &catalog.Entry{Name: "charts", Title: "Charts", Summary: "Draws a graph"}
	terms := []string{"ph"}
	a, b := matchScore(photo, "", terms), matchScore(other, "", terms)
	if a != 100 || b != 20 || a <= b {
		t.Fatalf("title %d, summary %d", a, b)
	}
}

func TestMatchScoreFields(t *testing.T) {
	cases := []struct {
		name string
		e    catalog.Entry
		pub  string
		want int
	}{
		{"word in title", catalog.Entry{Title: "My Zed"}, "", 60},
		{"substring in title", catalog.Entry{Title: "Bazed"}, "", 60},
		{"name", catalog.Entry{Name: "xzedx"}, "", 50},
		{"headline", catalog.Entry{Headline: "A zed"}, "", 40},
		{"use when", catalog.Entry{UseWhen: "zed"}, "", 20},
		{"category", catalog.Entry{Category: "zed"}, "", 15},
		{"publisher", catalog.Entry{}, "Zed Co", 15},
		{"tags", catalog.Entry{Tags: []string{"zed"}}, "", 10},
		{"search terms", catalog.Entry{SearchTerms: []string{"Zed"}}, "", 8},
		{"best field only", catalog.Entry{Title: "Zed", Name: "zed", Tags: []string{"zed"}}, "", 100},
	}
	for _, tc := range cases {
		e := tc.e
		if got := matchScore(&e, tc.pub, []string{"zed"}); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestSearchTermsMatchLast(t *testing.T) {
	e := &catalog.Entry{Name: "files", Title: "Files", SearchTerms: []string{"Dropbox"}}
	if got := matchScore(e, "", []string{"dropbox"}); got != 8 {
		t.Fatalf("got %d, want 8", got)
	}
}

func TestMatchAllTermsRequired(t *testing.T) {
	e := &catalog.Entry{Name: "photos", Title: "Photo library"}
	if got := matchScore(e, "", []string{"photo", "nothing"}); got != 0 {
		t.Fatalf("got %d, want 0", got)
	}
	if got := matchScore(e, "", []string{"photo", "library"}); got != 160 {
		t.Fatalf("got %d, want 160", got)
	}
}

func rankNames(es []*catalog.Entry) string {
	var n []string
	for _, e := range es {
		n = append(n, e.Name)
	}
	return strings.Join(n, ",")
}

func rankFixture() ([]*catalog.Entry, map[string]MarketCounts) {
	es := []*catalog.Entry{
		{Kind: catalog.KindApp, Name: "b", Added: "2026-12-01"},
		{Kind: catalog.KindApp, Name: "a", Added: "2026-11-01"},
		{Kind: catalog.KindApp, Name: "c", Added: "2026-12-05"},
	}
	counts := map[string]MarketCounts{
		entryKey(catalog.KindApp, "a"): {Week: 5, Total: 50},
		entryKey(catalog.KindApp, "b"): {Week: 5, Total: 10},
	}
	return es, counts
}

func TestRankEntriesSorts(t *testing.T) {
	es, counts := rankFixture()
	if got := rankNames(rankEntries(es, counts, nil, sortUsed, rankNow)); got != "a,b,c" {
		t.Errorf("used: %s", got)
	}
	if got := rankNames(rankEntries(es, counts, nil, sortNew, rankNow)); got != "c,b,a" {
		t.Errorf("new: %s", got)
	}
	if got := rankNames(rankEntries(es, counts, nil, sortHot, rankNow)); got != "b,a,c" {
		t.Errorf("hot: %s", got)
	}
	if rankNames(es) != "b,a,c" {
		t.Errorf("input was reordered: %s", rankNames(es))
	}
}

func TestRankEntriesQueryOnlySpaces(t *testing.T) {
	es, counts := rankFixture()
	terms := strings.Fields(strings.ToLower(cleanQuery("   ")))
	if len(terms) != 0 {
		t.Fatalf("terms %v", terms)
	}
	if got := rankNames(rankEntries(es, counts, terms, sortHot, rankNow)); got != "b,a,c" {
		t.Errorf("got %s", got)
	}
}

func TestRankEntriesSearch(t *testing.T) {
	es := []*catalog.Entry{
		{Kind: catalog.KindApp, Name: "x", Title: "Other", Summary: "graph"},
		{Kind: catalog.KindApp, Name: "y", Title: "Photo library"},
		{Kind: catalog.KindApp, Name: "z", Title: "Nope"},
	}
	got := rankNames(rankEntries(es, nil, []string{"ph"}, sortHot, rankNow))
	if got != "y,x" {
		t.Errorf("got %s", got)
	}
}

func TestRankEntriesLongQuery(t *testing.T) {
	es, counts := rankFixture()
	terms := strings.Fields(strings.ToLower(cleanQuery(strings.Repeat("é", 300))))
	if len(terms) != 1 || len([]rune(terms[0])) != maxQuery {
		t.Fatalf("terms %d", len(terms))
	}
	if got := rankEntries(es, counts, terms, sortHot, rankNow); len(got) != 0 {
		t.Errorf("got %d", len(got))
	}
}

func TestRankEntriesTiesVerifiedThenNewestThenName(t *testing.T) {
	es := []*catalog.Entry{
		{Kind: catalog.KindApp, Name: "a", Added: "2026-11-01"},
		{Kind: catalog.KindApp, Name: "b", Added: "2026-12-01"},
		{Kind: catalog.KindApp, Name: "c", Released: "2026-12-03"},
		{Kind: catalog.KindApp, Name: "d", Added: "2026-10-01", Trust: catalog.TrustVerified},
		{Kind: catalog.KindApp, Name: "e", Added: "2026-12-01"},
	}
	// With no counts at all, hot and used order the same way.
	for _, by := range []sortBy{sortHot, sortUsed} {
		if got := rankNames(rankEntries(es, nil, nil, by, rankNow)); got != "d,c,b,e,a" {
			t.Errorf("%s: %s, want d,c,b,e,a", by, got)
		}
	}
}
