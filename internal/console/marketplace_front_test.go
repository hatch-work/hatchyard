package console

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/catalog"
	"github.com/hatch-work/hatchyard/internal/listing"
)

// fakeEntries is n made-up catalog entries: apps, templates and tools in
// turn, some verified, across a few categories. No summary has a digit.
func fakeEntries(n int) []catalog.Entry {
	kinds := []catalog.Kind{catalog.KindApp, catalog.KindTemplate, catalog.KindTool}
	cats := []string{"photos", "website", "automation", "ai"}
	out := make([]catalog.Entry, 0, n)
	for i := 0; i < n; i++ {
		e := catalog.Entry{Kind: kinds[i%3], Name: fmt.Sprintf("fake-%03d", i), Title: fmt.Sprintf("Made-up entry %d", i),
			Summary: "A made-up entry for the tests. It does nothing at all.", Headline: fmt.Sprintf("Something useful %d", i),
			Category: cats[i%len(cats)], Trust: catalog.TrustCommunity, Origin: catalog.OriginShipped,
			Listing: &listing.Listing{Publisher: listing.Link{Name: "Example Co"}}}
		if i%4 == 0 {
			e.Trust = catalog.TrustVerified
		}
		out = append(out, e)
	}
	return out
}

// seedMarketCount counts one install of the first catalog entry, so the hot and
// used shelves (which stay hidden while every score is 0) have something.
func seedMarketCount(t *testing.T, e *testEnv) {
	t.Helper()
	acct := e.addAccount("seed-installer@example.test", "pw-pw-pw-pw", false)
	var team int64
	if err := e.store.db.QueryRow(`SELECT team_id FROM memberships WHERE account_id = ?`, acct).Scan(&team); err != nil {
		t.Fatal(err)
	}
	en := e.srv.entries()[0]
	if err := e.store.CountInstall(team, string(en.Kind), en.Name, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
}

func fakeEnv(t *testing.T, es []catalog.Entry) *testEnv {
	t.Helper()
	return newEnvWith(t, "", func(c *Config) { c.Entries = es })
}

var cardRe = regexp.MustCompile(`(?s)<article class="mkt-card".*?</article>`)

func cardsOf(body string) []string { return cardRe.FindAllString(body, -1) }

var nameRe = regexp.MustCompile(`data-name="([^"]*)"`)

// nameOf is the entry name a card is for.
func nameOf(card string) string {
	if m := nameRe.FindStringSubmatch(card); m != nil {
		return m[1]
	}
	return ""
}

var shelfRe = regexp.MustCompile(`<section class="mkt-shelf" data-shelf="(\d+)"`)

// The landing page shows the shelves, in the order the sections table
// gives, and no result grid.
func TestFrontShelvesDefault(t *testing.T) {
	es := fakeEntries(30)
	es[5].Added = "2026-12-01" // new this month, at the test clock
	e := fakeEnv(t, es)
	secs, err := e.store.Sections()
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, s := range secs {
		if s.Rule == "picks" {
			pinSection(t, e, s.ID, "app/fake-003", "tool/fake-002")
		}
		if s.Shelf {
			want = append(want, strconv.FormatInt(s.ID, 10))
		}
	}
	// The hot and used shelves show only once something has been installed.
	acct := e.addAccount("dev@example.test", "pw-pw-pw-pw", false)
	var team int64
	if err := e.store.db.QueryRow(`SELECT team_id FROM memberships WHERE account_id = ?`, acct).Scan(&team); err != nil {
		t.Fatal(err)
	}
	if err := e.store.CountInstall(team, "app", "fake-000", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	body := e.browser("192.0.2.120").do("GET", "/marketplace", nil).Body.String()
	var got []string
	for _, m := range shelfRe.FindAllStringSubmatch(body, -1) {
		got = append(got, m[1])
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("shelves %v, want %v", got, want)
	}
	if strings.Contains(body, `class="mkt-results"`) || strings.Contains(body, `class="mkt-more"`) {
		t.Error("the landing page has a result grid")
	}
	for _, label := range []string{"Hot this week", "Staff picks", "Most installed", "New this month"} {
		if !strings.Contains(body, label) {
			t.Errorf("no %q shelf", label)
		}
	}
	picks := between(body, "Staff picks", "</section>")
	if len(cardsOf(picks)) != 2 || !strings.Contains(picks, `data-name="fake-003"`) {
		t.Errorf("the picks shelf does not hold its pinned entries: %d cards", len(cardsOf(picks)))
	}
	if !strings.Contains(between(body, "New this month", "</section>"), `data-name="fake-005"`) {
		t.Error("the new entry is not on the New shelf")
	}
	if n := len(cardsOf(between(body, "Hot this week", "</section>"))); n != shelfSize {
		t.Errorf("the hot shelf has %d cards", n)
	}
	// A shelf leads to its whole section.
	if !strings.Contains(body, `href="/marketplace?section=`+want[0]+`"`) {
		t.Error("the first shelf does not link to its section")
	}
}

var railCountRe = regexp.MustCompile(`(?s)data-section="all"[^>]*>.*?<span class="mkt-n">(\d+)</span>`)

func everythingCount(t *testing.T, body string) int {
	t.Helper()
	m := railCountRe.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no Everything count in the rail")
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// A search narrows the cards, puts the best match first, marks what
// matched and moves the rail's counts.
func TestFrontSearchNarrows(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.121")
	all := anon.do("GET", "/marketplace", nil).Body.String()
	rec := anon.do("GET", "/marketplace?q=kuma", nil)
	body := rec.Body.String()
	cards := cardsOf(body)
	if len(cards) == 0 || !strings.Contains(cards[0], `data-name="uptime-kuma"`) {
		t.Fatalf("q=kuma does not put Uptime Kuma first (%d cards)", len(cards))
	}
	if !strings.Contains(body, "<mark>") || !strings.Contains(cards[0], "<mark>Kuma</mark>") {
		t.Error("the match is not marked")
	}
	if strings.Contains(body, `class="mkt-shelf"`) {
		t.Error("a search still shows the shelves")
	}
	if a, q := everythingCount(t, all), everythingCount(t, body); q >= a || q != len(cards) {
		t.Errorf("rail counts: %d without the search, %d with it, %d cards", a, q, len(cards))
	}
	if !strings.Contains(body, `value="kuma"`) {
		t.Error("the search box lost the query")
	}
}

// wordRe matches w as a whole word, in any case.
func wordRe(w string) *regexp.Regexp {
	return regexp.MustCompile(`(?i)(^|[^\pL\pN])` + regexp.QuoteMeta(w) + `($|[^\pL\pN])`)
}

// flipCase types a term differently from how the catalog writes it, so
// the page's echo of the query can be told apart from the term itself.
func flipCase(s string) string {
	if u := strings.ToUpper(s); u != s {
		return u
	}
	return strings.ToLower(s)
}

// Search terms are searched and never shown: not in a card, an attribute,
// the rail or the fragment. A term may appear only where some entry's own
// shown words (title, summary, headline, tags, category, publisher) hold
// it too.
func TestFrontSearchTermsNeverRendered(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.122")
	var shown []string
	for _, en := range e.srv.entries() {
		pub := ""
		if en.Listing != nil {
			pub = en.Listing.Publisher.Name
		}
		shown = append(shown, en.Title, en.Summary, en.Headline, en.Category, categoryLabel(en.Category), pub, strings.Join(en.Tags, "\n"))
	}
	shownText := strings.Join(shown, "\n")
	checked := 0
	front := html.UnescapeString(anon.do("GET", "/marketplace", nil).Body.String())
	everything := html.UnescapeString(anon.do("GET", "/marketplace?section=all", nil).Body.String())
	for _, en := range e.srv.entries() {
		for _, term := range en.SearchTerms {
			re := wordRe(term)
			if re.MatchString(shownText) {
				continue // the catalog shows this word anyway
			}
			checked++
			if re.MatchString(front) || re.MatchString(everything) {
				t.Errorf("%s: the front page shows the search term %q", en.Name, term)
			}
			q := flipCase(term)
			for _, p := range []string{"/marketplace?q=" + url.QueryEscape(q), "/marketplace?partial=grid&q=" + url.QueryEscape(q)} {
				body := html.UnescapeString(anon.do("GET", p, nil).Body.String())
				if !strings.Contains(body, `data-name="`+en.Name+`"`) {
					t.Errorf("%s: a search for %q does not find it", p, term)
				}
				for _, echo := range []string{q, url.QueryEscape(q), strings.ReplaceAll(q, " ", "%20")} {
					body = strings.ReplaceAll(body, echo, "")
				}
				if re.MatchString(body) {
					t.Errorf("%s: the search term %q of %s is on the page", p, term, en.Name)
				}
			}
		}
	}
	t.Logf("%d search terms checked", checked)
	if checked == 0 {
		t.Fatal("no entry has a search term to check")
	}
}

// The grid shows 50 at a time; a bad page number is the first page, and a
// page past the end is empty with no link onwards.
func TestFrontPaging(t *testing.T) {
	e := fakeEnv(t, fakeEntries(120))
	anon := e.browser("192.0.2.123")
	first := anon.do("GET", "/marketplace?section=all", nil).Body.String()
	if n := len(cardsOf(first)); n != frontPageSize {
		t.Fatalf("page 1 has %d cards", n)
	}
	if !strings.Contains(first, `<a class="mkt-more" href="/marketplace?page=2&amp;section=all">Show 50 more</a>`) {
		t.Error("page 1 has no Next link")
	}
	if !strings.Contains(first, "<b>120</b> results") {
		t.Error("the total is not shown")
	}
	third := anon.do("GET", "/marketplace?section=all&page=3", nil).Body.String()
	if n := len(cardsOf(third)); n != 20 || strings.Contains(third, `class="mkt-more"`) {
		t.Errorf("page 3: %d cards, more link %v", n, strings.Contains(third, `class="mkt-more"`))
	}
	for _, p := range []string{"999", "9223372036854775807"} {
		rec := anon.do("GET", "/marketplace?section=all&page="+p, nil)
		if rec.Code != http.StatusOK || len(cardsOf(rec.Body.String())) != 0 || strings.Contains(rec.Body.String(), `class="mkt-more"`) {
			t.Errorf("page=%s: %d, %d cards", p, rec.Code, len(cardsOf(rec.Body.String())))
		}
	}
	names := func(b string) string {
		var out []string
		for _, c := range cardsOf(b) {
			out = append(out, nameOf(c))
		}
		return strings.Join(out, ",")
	}
	for _, p := range []string{"-1", "0", "abc", "", "1.5", "1000000000000000000000"} {
		b := anon.do("GET", "/marketplace?section=all&page="+p, nil).Body.String()
		if names(b) != names(first) {
			t.Errorf("page=%q is not the first page", p)
		}
	}
	frag := anon.do("GET", "/marketplace?section=all&page=2&partial=grid", nil)
	if len(cardsOf(frag.Body.String())) != 50 || strings.Contains(frag.Body.String(), `class="site-head"`) {
		t.Error("the fragment is not page 2's grid alone")
	}
}

// Text from an entry is escaped on the page, in the fragment and around
// the marks.
func TestFrontEscapes(t *testing.T) {
	es := fakeEntries(3)
	es = append(es, catalog.Entry{Kind: catalog.KindApp, Name: "evil", Title: `<script>x</script>"'`, Summary: `<b>bold</b> "quoted"`,
		Listing: &listing.Listing{Publisher: listing.Link{Name: "<i>me</i>"}}})
	e := fakeEnv(t, es)
	anon := e.browser("192.0.2.124")
	for _, p := range []string{"/marketplace?q=script", "/marketplace?q=script&partial=grid", "/marketplace?q=%3Cscript%3E", "/marketplace?section=all"} {
		body := anon.do("GET", p, nil).Body.String()
		card := between(body, `data-name="evil"`, `</article>`)
		if card == "" {
			t.Fatalf("%s: no card for the entry", p)
		}
		for _, bad := range []string{"<script>", "</script>", "<b>bold", "<i>me", `"'`} {
			if strings.Contains(card, bad) {
				t.Errorf("%s: the card has %q unescaped: %s", p, bad, card)
			}
		}
		if !strings.Contains(card, "&lt;") || !strings.Contains(card, "&lt;i&gt;me&lt;/i&gt;") {
			t.Errorf("%s: the card does not show the escaped text: %s", p, card)
		}
	}
	marked := anon.do("GET", "/marketplace?q=script", nil).Body.String()
	if !strings.Contains(marked, "&lt;<mark>script</mark>&gt;x&lt;/<mark>script</mark>&gt;") {
		t.Errorf("the marks are not around escaped text: %s", between(marked, `data-name="evil"`, `</h3>`))
	}
}

// A card for an entry with nothing optional is still whole: a glyph for
// its kind, the title as its headline, and no New tag.
func TestFrontCardFallbacks(t *testing.T) {
	e := fakeEnv(t, fakeEntries(1))
	en := catalog.Entry{Kind: catalog.KindTool, Name: "bare", Title: "Bare tool", Summary: "Does one thing. Then another."}
	c := e.srv.frontCardOf(&en, nil, e.clock.Now())
	if c.Icon != "" || c.Glyph != "tool" || c.Headline != "Bare tool" || c.New || c.Setup || c.Verified || c.Line != "Does one thing." {
		t.Errorf("card %+v", c)
	}
	if c.Href != "/marketplace/tools/bare" {
		t.Errorf("href %q", c.Href)
	}
	en.Added = "2026-11-20"
	en.Kind = catalog.KindTemplate
	if c := e.srv.frontCardOf(&en, nil, e.clock.Now()); !c.New || !c.Setup || c.Glyph != "template" {
		t.Errorf("a template added this month: %+v", c)
	}
	en.Added = "2026-10-01"
	if c := e.srv.frontCardOf(&en, nil, e.clock.Now()); c.New {
		t.Error("an entry from two months ago is New")
	}
	body := e.browser("192.0.2.125").do("GET", "/marketplace?section=all", nil).Body.String()
	card := cardsOf(body)[0]
	if !strings.Contains(card, `class="mkt-glyph"`) || strings.Contains(card, "app-icon-letter") {
		t.Errorf("a card without an icon has no glyph: %s", card)
	}
}

// Cards carry no numbers: no likes, installs or counts, even for an
// entry that has installs.
func TestFrontNoNumbersOnCards(t *testing.T) {
	es := fakeEntries(20)
	e := fakeEnv(t, es)
	acct := e.addAccount("dev@example.test", "pw-pw-pw-pw", false)
	var team int64
	if err := e.store.db.QueryRow(`SELECT team_id FROM memberships WHERE account_id = ?`, acct).Scan(&team); err != nil {
		t.Fatal(err)
	}
	addInstallRow(t, e, acct, team, e.clock.Now())
	if err := e.store.SetLike(acct, "app", "fake-000", true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := e.store.CountInstall(team, "app", "fake-000", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	byName := map[string]catalog.Entry{}
	for _, en := range es {
		byName[en.Name] = en
	}
	anon := e.browser("192.0.2.126")
	for _, p := range []string{"/marketplace", "/marketplace?section=all", "/marketplace?q=made"} {
		cards := cardsOf(anon.do("GET", p, nil).Body.String())
		if len(cards) == 0 {
			t.Fatalf("%s: no cards", p)
		}
		for _, c := range cards {
			en := byName[nameOf(c)]
			text := visibleText(strings.NewReplacer("<mark>", "", "</mark>", "").Replace(c))
			text = strings.ReplaceAll(text, en.Title, "")
			text = strings.ReplaceAll(text, en.Headline, "")
			if strings.ContainsAny(text, "0123456789") {
				t.Errorf("%s: a card shows a number: %q", p, strings.Join(strings.Fields(text), " "))
			}
		}
	}
}

// The front page in every view is public, signed in or out, and the
// fragment answers with the page's headers.
func TestFrontWorksSignedInAndOut(t *testing.T) {
	_, a, _, _ := marketSetup(t)
	seedMarketCount(t, a.e)
	anon := a.e.browser("192.0.2.127")
	views := []string{"/marketplace", "/marketplace?q=ph", "/marketplace?section=all", "/marketplace?kind=template", "/marketplace?kind=app&verified=1",
		"/marketplace?sort=new&section=all", "/marketplace?q=%22%3E%3Cscript%3E", "/marketplace?section=999999&kind=bogus"}
	for _, p := range views {
		out := anon.do("GET", p, nil)
		if out.Code != http.StatusOK {
			t.Fatalf("signed out %s: %d", p, out.Code)
		}
		checkNoSessionContent(t, p, out.Body.String())
		in := a.do("GET", p, nil)
		if in.Code != http.StatusOK || !strings.Contains(in.Body.String(), `class="sidebar"`) {
			t.Errorf("signed in %s: %d", p, in.Code)
		}
		frag := anon.do("GET", p+"&partial=grid", nil)
		if strings.HasSuffix(p, "/marketplace") {
			frag = anon.do("GET", p+"?partial=grid", nil)
		}
		fb := frag.Body.String()
		if frag.Code != http.StatusOK || frag.Header().Get("Content-Type") != "text/html; charset=utf-8" || !strings.Contains(frag.Header().Get("Vary"), "Cookie") {
			t.Errorf("fragment %s: %d %q %q", p, frag.Code, frag.Header().Get("Content-Type"), frag.Header().Get("Vary"))
		}
		if strings.Contains(fb, "<html") || strings.Contains(fb, `class="mkt-top"`) || !strings.Contains(fb, "data-rail") {
			t.Errorf("fragment %s is not the grid and rail alone", p)
		}
		checkNoSessionContent(t, p+" fragment", fb)
	}
	// Odd queries: only spaces, only punctuation, and one longer than
	// maxQuery. Each is a normal page, signed in or out, with no error.
	long := strings.Repeat("é", 150)
	for _, q := range []string{"%20%20", "...", url.QueryEscape(long)} {
		for _, b := range []*browser{anon, a} {
			rec := b.do("GET", "/marketplace?q="+q, nil)
			body := rec.Body.String()
			if rec.Code != http.StatusOK || strings.Contains(body, "Something went wrong") || strings.Contains(body, `class="error"`) || !strings.Contains(body, `class="mkt-top`) {
				t.Errorf("q=%s: %d, or an error on the page", q, rec.Code)
			}
		}
	}
	if b := anon.do("GET", "/marketplace?q=%20%20", nil).Body.String(); !strings.Contains(b, `class="mkt-shelf"`) {
		t.Error("a query of only spaces is not the landing page")
	}
	if b := anon.do("GET", "/marketplace?q="+url.QueryEscape(long), nil).Body.String(); !strings.Contains(b, `value="`+strings.Repeat("é", maxQuery)+`"`) {
		t.Error("a long query is not cut to maxQuery")
	}
	// Unknown filters are ignored: the landing shelves.
	if b := anon.do("GET", "/marketplace?section=999999&kind=bogus&verified=yes", nil).Body.String(); !strings.Contains(b, `class="mkt-shelf"`) {
		t.Error("unknown filters are not ignored")
	}
}

// Kind and Verified narrow the grid; the old plural kind addresses the item
// pages link to still work.
func TestFrontKindAndTrust(t *testing.T) {
	e := fakeEnv(t, fakeEntries(30))
	anon := e.browser("192.0.2.128")
	for _, p := range []string{"/marketplace?kind=template", "/marketplace?kind=templates"} {
		cards := cardsOf(anon.do("GET", p, nil).Body.String())
		if len(cards) != 10 {
			t.Errorf("%s: %d cards", p, len(cards))
		}
		for _, c := range cards {
			if !strings.Contains(c, `data-kind="template"`) || !strings.Contains(c, "Ready-made setup") {
				t.Errorf("%s: %s", p, c)
			}
		}
	}
	ver := anon.do("GET", "/marketplace?verified=1", nil).Body.String()
	if n := len(cardsOf(ver)); n != 8 {
		t.Errorf("verified: %d cards", n)
	}
	for _, c := range cardsOf(ver) {
		if !strings.Contains(c, "Verified") {
			t.Errorf("an unverified card under Verified only: %s", c)
		}
	}
	rail := between(ver, "data-rail", "</nav>")
	for _, want := range []string{"Ready-made setups", "Apps", "Building blocks", "Verified only", `href="/marketplace"`} {
		if !strings.Contains(rail, want) {
			t.Errorf("the rail lacks %q", want)
		}
	}
	for _, bad := range []string{"droplet", "Droplet", "bundle", "Bundle"} {
		if strings.Contains(visibleText(ver), bad) {
			t.Errorf("the page says %q", bad)
		}
	}
}

// Every card on the shipped catalog links to an item page that exists.
func TestFrontCardLinksResolve(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.129")
	hrefRe := regexp.MustCompile(`<a class="mkt-card-link" href="([^"]+)"`)
	n := 0
	for pg := 1; ; pg++ {
		body := anon.do("GET", "/marketplace?section=all&page="+strconv.Itoa(pg), nil).Body.String()
		ms := hrefRe.FindAllStringSubmatch(body, -1)
		if len(ms) == 0 {
			break
		}
		for _, m := range ms {
			n++
			parts := strings.Split(strings.TrimPrefix(html.UnescapeString(m[1]), "/marketplace/"), "/")
			kind := map[string]string{"templates": kindTemplate, "apps": kindApp, "tools": kindTool}[parts[0]]
			name, _ := url.PathUnescape(parts[1])
			if _, ok := e.srv.marketItemAny(kind, name); !ok || len(parts) != 2 {
				t.Errorf("card link %s has no item page", m[1])
			}
		}
	}
	if n != len(e.srv.entries()) {
		t.Errorf("%d cards over all pages, %d entries", n, len(e.srv.entries()))
	}
}

func TestHighlight(t *testing.T) {
	join := func(ps []textPart) string {
		var b strings.Builder
		for _, p := range ps {
			if p.Hit {
				b.WriteString("[" + p.Text + "]")
			} else {
				b.WriteString(p.Text)
			}
		}
		return b.String()
	}
	for _, tc := range []struct {
		text  string
		terms []string
		want  string
	}{
		{"Photo library", []string{"ph"}, "[Ph]oto library"},
		{"Photo photo", []string{"photo"}, "[Photo] [photo]"},
		{"Uptime Kuma", []string{"up", "time"}, "[Uptime] Kuma"},
		{"abc", nil, "abc"},
		{"", []string{"a"}, ""},
		{"Café crème", []string{"é"}, "Caf[é] crème"},
	} {
		if got := join(highlight(tc.text, tc.terms)); got != tc.want {
			t.Errorf("highlight(%q, %v) = %q, want %q", tc.text, tc.terms, got, tc.want)
		}
	}
}

// Every category reads as a plain label, and so does every rail entry a
// fresh database seeds from them.
func TestCategoryLabelsPlain(t *testing.T) {
	plain := func(what, l string) {
		t.Helper()
		r, _ := utf8.DecodeRuneInString(l)
		if l == "" || strings.Contains(l, "-") || !unicode.IsUpper(r) {
			t.Errorf("%s reads %q", what, l)
		}
	}
	for _, c := range append(slices.Clone(listing.Categories), "platform") {
		plain(c, categoryLabel(c))
	}
	for c, want := range map[string]string{"cms": "CMS", "dev-tools": "Developer tools", "project-management": "Project management", "ai": "AI", "web-app": "Web app"} {
		if got := categoryLabel(c); got != want {
			t.Errorf("categoryLabel(%q) = %q, want %q", c, got, want)
		}
	}
	e := newEnv(t, "")
	secs, err := e.store.Sections()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range secs {
		plain("section "+s.Label, s.Label)
	}
	body := e.browser("192.0.2.130").do("GET", "/marketplace", nil).Body.String()
	labelRe := regexp.MustCompile(`class="mkt-it[^"]*" href="[^"]*" data-section="[^"]*"[^>]*>([^<]*)<`)
	ms := labelRe.FindAllStringSubmatch(body, -1)
	if len(ms) < len(listing.Categories) {
		t.Fatalf("%d rail entries", len(ms))
	}
	for _, m := range ms {
		plain("rail entry", html.UnescapeString(m[1]))
	}
}

// Past the last page, the way back is page 1 of the same search and
// filters.
func TestFrontBackToFirstPage(t *testing.T) {
	e := fakeEnv(t, fakeEntries(30))
	body := e.browser("192.0.2.131").do("GET", "/marketplace?q=made&kind=app&verified=1&page=9", nil).Body.String()
	if len(cardsOf(body)) != 0 || !strings.Contains(body, `<a href="/marketplace?kind=app&amp;q=made&amp;verified=1">Back to the first page</a>`) {
		t.Errorf("no way back to page 1 of the same view: %s", between(body, `class="mkt-end"`, `</p>`))
	}
}

// A picks section's own grid keeps the pinned order, like its shelf; a
// chosen sort or a search still orders it their way.
func TestFrontPicksKeepOrder(t *testing.T) {
	e := fakeEnv(t, fakeEntries(30))
	pins := []string{"app/fake-009", "tool/fake-002", "template/fake-001", "app/fake-003"}
	secs, _ := e.store.Sections()
	var id string
	for _, s := range secs {
		if s.Rule == "picks" {
			pinSection(t, e, s.ID, pins...)
			id = strconv.FormatInt(s.ID, 10)
		}
	}
	want := "fake-009,fake-002,fake-001,fake-003"
	names := func(b string) string {
		var out []string
		for _, c := range cardsOf(b) {
			out = append(out, nameOf(c))
		}
		return strings.Join(out, ",")
	}
	anon := e.browser("192.0.2.132")
	if got := names(between(anon.do("GET", "/marketplace", nil).Body.String(), `data-shelf="`+id+`"`, `</section>`)); got != want {
		t.Errorf("shelf: %s", got)
	}
	if got := names(anon.do("GET", "/marketplace?section="+id, nil).Body.String()); got != want {
		t.Errorf("See all: %s, want %s", got, want)
	}
	if got := names(anon.do("GET", "/marketplace?section="+id+"&sort=new", nil).Body.String()); got == want || len(strings.Split(got, ",")) != 4 {
		t.Errorf("a chosen sort is ignored: %s", got)
	}
}

// With no installs, the hot and used shelves would only repeat name order,
// so they are left out; their section grids still list everything.
func TestFrontHidesEmptyHotAndUsedShelves(t *testing.T) {
	e := fakeEnv(t, fakeEntries(30))
	b := e.browser("192.0.2.121")
	body := b.do("GET", "/marketplace", nil).Body.String()
	if n := len(shelfRe.FindAllString(body, -1)); n != 0 || strings.Contains(body, `class="mkt-shelf"`) {
		t.Errorf("%d shelves show with no installs, pins or dates", n)
	}
	// Instead of an empty page, the whole catalog is the grid.
	if n := len(cardsOf(body)); n != 30 {
		t.Errorf("the fallback grid has %d cards, want 30", n)
	}
	if p := b.do("GET", "/marketplace?partial=grid", nil); p.Code != http.StatusOK || len(cardsOf(p.Body.String())) != 30 {
		t.Errorf("partial=grid: %d, %d cards", p.Code, len(cardsOf(p.Body.String())))
	}
	// Nothing was chosen: Everything is marked, and there is nothing to clear.
	if strings.Contains(body, `class="mkt-clear"`) {
		t.Error("the fallback grid offers to clear a search nobody made")
	}
	if !strings.Contains(body, `data-section="all" aria-current="true"`) {
		t.Error("the fallback grid does not mark Everything in the rail")
	}
	secs, err := e.store.Sections()
	if err != nil {
		t.Fatal(err)
	}
	for _, sec := range secs {
		if sec.Rule != "hot" && sec.Rule != "used" {
			continue
		}
		g := b.do("GET", "/marketplace?section="+strconv.FormatInt(sec.ID, 10), nil).Body.String()
		if n := len(cardsOf(g)); n != 30 {
			t.Errorf("section %s grid has %d cards, want 30", sec.Label, n)
		}
	}
}

// pinSection sets a section's pinned column straight in the table, the way
// the owner would.
func pinSection(t *testing.T, e *testEnv, id int64, pins ...string) {
	t.Helper()
	if _, err := e.store.db.Exec(`UPDATE market_sections SET pinned = ? WHERE id = ?`, strings.Join(pins, ","), id); err != nil {
		t.Fatal(err)
	}
}
