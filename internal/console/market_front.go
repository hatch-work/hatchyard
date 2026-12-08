package console

// The marketplace front page, /marketplace: shelves when nobody has asked
// for anything, and a grid of cards 50 at a time once they search or pick
// a filter. It is drawn on the server from the catalog entries, the
// sections table and the like and install totals, so it works with no
// script. ?partial=grid answers with the rail and the grid alone, for the
// page's own script to swap in.
//
// An entry's SearchTerms are matched and never drawn: no field below holds
// them.

import (
	"bytes"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/catalog"
)

const (
	// frontPageSize is how many cards one page of the grid holds.
	frontPageSize = 50
	// shelfSize is how many cards one shelf holds.
	shelfSize = 8
	// newDays is how long an entry is New after it was added.
	newDays = 30
	// sectionAll is the rail's Everything: the whole catalog as a grid.
	sectionAll = "all"
)

// textPart is a piece of shown text; Hit marks a piece the search matched.
// The template wraps hits in <mark> and escapes every piece.
type textPart struct {
	Text string
	Hit  bool
}

// frontCard is one entry as a card. It holds no numbers: no likes, no
// installs.
type frontCard struct {
	Kind, Name, Href, Icon string
	// Glyph is the kind's outline picture (template, app or tool), drawn
	// when the entry has no icon.
	Glyph               string
	Headline, Title     string
	Publisher           string
	Line                string // the summary's first sentence
	Verified, Setup     bool   // Setup: a ready-made setup (a template)
	New                 bool   // added in the last 30 days
	HeadlineHL, TitleHL []textPart
}

// railItem is one link in the rail. Its count follows the search and the
// other filters.
type railItem struct {
	Label, Href string
	Count       int
	Active      bool
	// ID is the section's id, or "all" for Everything; empty for Kind and
	// Trust.
	ID string
}

// shelf is one row of the landing page.
type shelf struct {
	ID, Label, Sub, Href string
	Cards                []frontCard
}

// sortLink is one way to order the grid.
type sortLink struct {
	Label, Href string
	Active      bool
}

// frontView is the front page.
type frontView struct {
	Query, Sort, Section, Kind string
	Verified                   bool
	// Rail is Browse: Everything, then the sections shown in the rail.
	Rail []railItem
	// Kinds and Trust are the rail's other two groups.
	Kinds []railItem
	Trust railItem
	// Shelves are the landing page; Cards, Total and Next are the grid.
	Shelves []shelf
	Cards   []frontCard
	Total   int
	// Next is the next page's address, or "" on the last page.
	Next string
	// First is page 1 of the same query and filters.
	First string
	// Searching is set when there is a query; Grid when anything at all is
	// asked for (query, section, kind or Verified only).
	Searching, Grid bool
	// Fallback is set when the landing view had no shelf with a card and
	// shows the whole catalog instead; nothing is chosen, so there is
	// nothing to clear.
	Fallback bool
	Sorts    []sortLink
}

// frontKinds are the kinds the rail offers, in its words.
var frontKinds = []struct {
	kind  catalog.Kind
	label string
}{
	{catalog.KindTemplate, "Ready-made setups"},
	{catalog.KindApp, "Apps"},
	{catalog.KindTool, "Building blocks"},
}

// frontKindOf reads the kind parameter. The plural forms are the older
// addresses item pages still link to.
func frontKindOf(v string) catalog.Kind {
	switch v {
	case "template", "templates":
		return catalog.KindTemplate
	case "app", "apps":
		return catalog.KindApp
	case "tool", "tools":
		return catalog.KindTool
	}
	return ""
}

// frontFilter is what the address asks for.
type frontFilter struct {
	q       string
	section string // a section id, "all", or ""
	kind    catalog.Kind
	ver     bool
	sort    sortBy // hot, used, new, or "" for the default
}

// href is the filter's address on the given page (1 leaves page out).
func (f frontFilter) href(page int) string {
	v := url.Values{}
	if f.q != "" {
		v.Set("q", f.q)
	}
	if f.section != "" {
		v.Set("section", f.section)
	}
	if f.kind != "" {
		v.Set("kind", string(f.kind))
	}
	if f.ver {
		v.Set("verified", "1")
	}
	if f.sort != "" {
		v.Set("sort", string(f.sort))
	}
	if page > 1 {
		v.Set("page", strconv.Itoa(page))
	}
	if q := v.Encode(); q != "" {
		return "/marketplace?" + q
	}
	return "/marketplace"
}

// grid reports whether the filter asks for the grid rather than shelves.
func (f frontFilter) grid() bool { return f.q != "" || f.section != "" || f.kind != "" || f.ver }

// pageOf reads the page parameter: anything but a whole number from 1 up
// is the first page.
func pageOf(v string) int {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 1
	}
	return n
}

// isNew reports whether the entry was added in the last 30 days.
func isNew(e *catalog.Entry, now time.Time) bool {
	t, ok := parseDay(e.Added)
	return ok && now.UTC().Sub(t) < newDays*24*time.Hour && !t.After(now.UTC())
}

// sectionHas reports whether the section's rule takes the entry.
func sectionHas(sec *Section, e *catalog.Entry, now time.Time) bool {
	switch sec.Rule {
	case "category":
		return slices.Contains(sec.Categories, e.Category)
	case "picks":
		return slices.Contains(sec.Pinned, entryKey(e.Kind, e.Name))
	case "new":
		return isNew(e, now)
	}
	return true // hot and used take everything, in their order
}

// sectionSort is the order a section's own rule gives.
func sectionSort(sec *Section) sortBy {
	switch sec.Rule {
	case "used":
		return sortUsed
	case "new":
		return sortNew
	}
	return sortHot
}

// shelfSub is the line beside a shelf's name.
func shelfSub(rule string) string {
	switch rule {
	case "hot":
		return "most added in the last 7 days"
	case "picks":
		return "hand-picked by Hatch Work"
	case "used":
		return "all time"
	case "new":
		return "just added"
	}
	return ""
}

func publisherOf(e *catalog.Entry) string {
	if e.Listing != nil {
		return e.Listing.Publisher.Name
	}
	return ""
}

// entryIcon is the entry's icon address, or "" when it has none.
func (s *Server) entryIcon(e *catalog.Entry) string {
	if e.Listing == nil || e.Listing.Icon == "" {
		return ""
	}
	prefix := e.Name + "/"
	switch e.Kind {
	case catalog.KindTemplate:
		prefix = "templates/" + e.Name + "/"
	case catalog.KindTool:
		prefix = "tools/" + e.Name + "/"
	}
	return s.assetURL(prefix + e.Listing.Icon)
}

// frontCardOf is one entry's card, with the search's matches marked.
func (s *Server) frontCardOf(e *catalog.Entry, terms []string, now time.Time) frontCard {
	c := frontCard{Kind: string(e.Kind), Name: e.Name, Href: "/marketplace/" + kindSlug(string(e.Kind)) + "/" + url.PathEscape(e.Name),
		Icon: s.entryIcon(e), Headline: e.Headline, Title: e.Title, Publisher: publisherOf(e), Line: firstSentence(e.Summary),
		Verified: e.Trust == catalog.TrustVerified, Setup: e.Kind == catalog.KindTemplate, New: isNew(e, now)}
	if c.Icon == "" {
		c.Glyph = string(e.Kind)
	}
	if c.Headline == "" {
		c.Headline = c.Title
	}
	c.HeadlineHL, c.TitleHL = highlight(c.Headline, terms), highlight(c.Title, terms)
	return c
}

// highlight splits text into pieces, marking every place a term (lower
// case) matches, whatever its case.
func highlight(text string, terms []string) []textPart {
	if text == "" {
		return nil
	}
	hit := make([]bool, len(text))
	found := false
	for i := 0; i < len(text); {
		_, size := utf8.DecodeRuneInString(text[i:])
		for _, t := range terms {
			if j := i + len(t); t != "" && j <= len(text) && (j == len(text) || utf8.RuneStart(text[j])) && strings.EqualFold(text[i:j], t) {
				for k := i; k < j; k++ {
					hit[k] = true
				}
				found = true
			}
		}
		i += size
	}
	if !found {
		return []textPart{{Text: text}}
	}
	var out []textPart
	start := 0
	for i := 1; i <= len(text); i++ {
		if i == len(text) || hit[i] != hit[start] {
			out = append(out, textPart{Text: text[start:i], Hit: hit[start]})
			start = i
		}
	}
	return out
}

// frontOf builds the front page from the address.
func (s *Server) frontOf(r *http.Request, now time.Time) *frontView {
	q := r.URL.Query()
	f := frontFilter{q: cleanQuery(q.Get("q")), kind: frontKindOf(q.Get("kind")), ver: q.Get("verified") == "1"}
	switch sb := sortBy(q.Get("sort")); sb {
	case sortHot, sortUsed, sortNew:
		f.sort = sb
	}
	terms := strings.Fields(strings.ToLower(f.q))

	secs, err := s.store.Sections()
	if err != nil {
		s.log.ErrorContext(r.Context(), "the marketplace sections could not be read", "err", err)
	}
	var sec *Section
	if id := q.Get("section"); id == sectionAll {
		f.section = sectionAll
	} else if id != "" {
		for i := range secs {
			if strconv.FormatInt(secs[i].ID, 10) == id {
				f.section, sec = id, &secs[i]
			}
		}
	}
	counts, err := s.store.MarketCounts(now)
	if err != nil {
		s.log.ErrorContext(r.Context(), "the marketplace counts could not be read", "err", err)
	}

	all := s.entries()
	es := make([]*catalog.Entry, len(all))
	matched := make([]bool, len(all))
	for i := range all {
		es[i] = &all[i]
		matched[i] = len(terms) == 0 || matchScore(es[i], publisherOf(es[i]), terms) > 0
	}
	// pass reports whether entry i passes the filter g with section sg.
	pass := func(i int, g frontFilter, sg *Section) bool {
		e := es[i]
		return matched[i] && (g.kind == "" || e.Kind == g.kind) && (!g.ver || e.Trust == catalog.TrustVerified) &&
			(sg == nil || sectionHas(sg, e, now))
	}
	count := func(g frontFilter, sg *Section) int {
		n := 0
		for i := range es {
			if pass(i, g, sg) {
				n++
			}
		}
		return n
	}

	v := &frontView{Query: f.q, Sort: string(f.sort), Section: f.section, Kind: string(f.kind), Verified: f.ver,
		Searching: f.q != "", Grid: f.grid()}

	// The rail: each link keeps the other filters and counts what they
	// leave. A second click on a Kind or on Verified only takes it off.
	g := f
	g.section, g.sort = sectionAll, ""
	v.Rail = append(v.Rail, railItem{ID: sectionAll, Label: "Everything", Href: g.href(1), Count: count(g, nil), Active: f.section == sectionAll})
	for i := range secs {
		if !secs[i].Rail {
			continue
		}
		id := strconv.FormatInt(secs[i].ID, 10)
		g.section = id
		v.Rail = append(v.Rail, railItem{ID: id, Label: secs[i].Label, Href: g.href(1), Count: count(g, &secs[i]), Active: f.section == id})
	}
	for _, k := range frontKinds {
		g := f
		g.kind = k.kind
		n := count(g, sec)
		if f.kind == k.kind {
			g.kind = ""
		}
		v.Kinds = append(v.Kinds, railItem{Label: k.label, Href: g.href(1), Count: n, Active: f.kind == k.kind})
	}
	g = f
	g.ver = true
	n := count(g, sec)
	g.ver = !f.ver
	v.Trust = railItem{Label: "Verified only", Href: g.href(1), Count: n, Active: f.ver}

	if !v.Grid {
		for i := range secs {
			if sh, ok := s.shelfOf(&secs[i], es, counts, now); ok {
				v.Shelves = append(v.Shelves, sh)
			}
		}
		if len(v.Shelves) > 0 {
			return v
		}
		// No shelf has a card (no installs, pins or dates yet): show the
		// whole catalog as the grid instead of an empty page.
		f.section, v.Grid, v.Fallback = sectionAll, true, true
		if len(v.Rail) > 0 && v.Rail[0].ID == sectionAll {
			v.Rail[0].Active = true
		}
	}

	var list []*catalog.Entry
	for i := range es {
		if pass(i, f, sec) {
			list = append(list, es[i])
		}
	}
	by := f.sort
	if by == "" {
		by = sortHot
		if sec != nil {
			by = sectionSort(sec)
		}
	}
	list = rankEntries(list, counts, terms, by, now)
	if sec != nil && sec.Rule == "picks" && len(terms) == 0 && f.sort == "" {
		// A picks section keeps the order its admin pinned, like its shelf.
		list = pinnedOrder(list, sec.Pinned)
		by = ""
	}
	v.Total = len(list)
	v.First = f.href(1)
	if !v.Searching {
		for _, o := range []struct {
			by    sortBy
			label string
		}{{sortHot, "Hot this week"}, {sortUsed, "Most used"}, {sortNew, "Newest"}} {
			g := f
			g.sort = o.by
			v.Sorts = append(v.Sorts, sortLink{Label: o.label, Href: g.href(1), Active: by == o.by})
		}
	}
	page := pageOf(q.Get("page"))
	if page-1 < (len(list)+frontPageSize-1)/frontPageSize { // a page past the end is empty
		start := (page - 1) * frontPageSize
		end := min(start+frontPageSize, len(list))
		for _, e := range list[start:end] {
			v.Cards = append(v.Cards, s.frontCardOf(e, terms, now))
		}
		if end < len(list) {
			v.Next = f.href(page + 1)
		}
	}
	return v
}

// pinnedOrder returns es in the order pins names them; entries not pinned
// keep their order after them.
func pinnedOrder(es []*catalog.Entry, pins []string) []*catalog.Entry {
	pos := make(map[string]int, len(pins))
	for i, k := range pins {
		if _, dup := pos[k]; !dup {
			pos[k] = i
		}
	}
	rank := func(e *catalog.Entry) int {
		if i, ok := pos[entryKey(e.Kind, e.Name)]; ok {
			return i
		}
		return len(pins)
	}
	out := slices.Clone(es)
	slices.SortStableFunc(out, func(a, b *catalog.Entry) int { return rank(a) - rank(b) })
	return out
}

// shelfOf is one shelf of the landing page; false when it is not a shelf
// or has nothing on it.
func (s *Server) shelfOf(sec *Section, es []*catalog.Entry, counts map[string]MarketCounts, now time.Time) (shelf, bool) {
	if !sec.Shelf {
		return shelf{}, false
	}
	var picked []*catalog.Entry
	if sec.Rule == "picks" {
		for _, e := range es {
			if sectionHas(sec, e, now) {
				picked = append(picked, e)
			}
		}
		picked = pinnedOrder(picked, sec.Pinned) // in the order the admin gave
	} else {
		for _, e := range es {
			if sectionHas(sec, e, now) {
				picked = append(picked, e)
			}
		}
		picked = rankEntries(picked, counts, nil, sectionSort(sec), now)
		if !anyScore(sec.Rule, picked, counts, now) {
			return shelf{}, false // nothing to rank by yet: a shelf of name order says nothing
		}
	}
	if len(picked) == 0 {
		return shelf{}, false
	}
	id := strconv.FormatInt(sec.ID, 10)
	sh := shelf{ID: id, Label: sec.Label, Sub: shelfSub(sec.Rule), Href: frontFilter{section: id}.href(1)}
	for _, e := range picked[:min(shelfSize, len(picked))] {
		sh.Cards = append(sh.Cards, s.frontCardOf(e, nil, now))
	}
	return sh, true
}

// anyScore reports whether any entry scores above 0 for the shelf's own
// measure: the weekly score for hot, the install total for used. Other
// rules have no such measure and always count.
func anyScore(rule string, es []*catalog.Entry, counts map[string]MarketCounts, now time.Time) bool {
	if rule != "hot" && rule != "used" {
		return true
	}
	for _, e := range es {
		c := counts[entryKey(e.Kind, e.Name)]
		if (rule == "hot" && hotScore(c, e, now) > 0) || (rule == "used" && c.Total > 0) {
			return true
		}
	}
	return false
}

// marketplacePage is GET /marketplace, and with ?partial=grid only the
// rail and the grid.
func (s *Server) marketplacePage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	v := s.frontOf(r, s.now())
	if r.URL.Query().Get("partial") == "grid" {
		s.frontPartial(w, r, st, v)
		return
	}
	p := page{Title: "Marketplace", Market: v, Wide: true, OwnHead: true, Next: "/marketplace",
		Description: "Apps, ready-made setups and building blocks for Hatchyard. Find one and import it into your workspace.",
		Canonical:   s.publicURL + "/marketplace"}
	s.publicRender(w, r, st, "marketplace", p)
}

// frontPartial answers with the grid template alone.
func (s *Server) frontPartial(w http.ResponseWriter, r *http.Request, st *reqState, v *frontView) {
	w.Header().Add("Vary", "Cookie")
	var buf bytes.Buffer
	if err := s.pages["marketplace"].ExecuteTemplate(&buf, "grid", v); err != nil {
		s.log.ErrorContext(logCtx(w), "the marketplace grid could not be drawn", "err", err)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "Something went wrong on our side. Try again in a moment.\n")
		return
	}
	if st.session == nil && w.Header().Get("Set-Cookie") == "" {
		w.Header().Set("Cache-Control", "public, max-age=300")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(buf.Bytes())
}
