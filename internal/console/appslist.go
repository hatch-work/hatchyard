package console

// The Apps page's list: every shown app as a row, with search, a filter by
// state and a sort. All of it is GET parameters, checked against an
// allowlist, so the page works without a script; console.js only submits
// the form for the person as they type or choose. Rows are filtered from
// the apps the page already read: filtering makes no read of its own.

import (
	"context"
	"html"
	"html/template"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// appsQueryMax is the most runes of a search that are used.
const appsQueryMax = 100

// appsQuery is what the person asked the list for. State is "" (all),
// "needs-input", "setting-up", "running" or "stopped"; Sort is "input" (needs input
// first, the default), "used" or "name".
type appsQuery struct{ Q, State, Sort string }

// parseAppsQuery reads the list's parameters. A value that is not one of
// the allowed ones is ignored; the search is trimmed and cut to
// appsQueryMax runes.
func parseAppsQuery(v url.Values) appsQuery {
	q := appsQuery{Sort: "input"}
	switch s := v.Get("state"); s {
	case shownNeedsInput, shownSettingUp, shownRunning, shownStopped:
		q.State = s
	}
	switch s := v.Get("sort"); s {
	case "used", "name":
		q.Sort = s
	}
	text := strings.TrimSpace(v.Get("q"))
	if !utf8.ValidString(text) {
		text = strings.ToValidUTF8(text, "")
	}
	if r := []rune(text); len(r) > appsQueryMax {
		text = strings.TrimSpace(string(r[:appsQueryMax]))
	}
	q.Q = text
	return q
}

// href is the list's address with q's parameters, the defaults left out.
func (q appsQuery) href(base string) string {
	v := url.Values{}
	if q.Q != "" {
		v.Set("q", q.Q)
	}
	if q.State != "" {
		v.Set("state", q.State)
	}
	if q.Sort != "" && q.Sort != "input" {
		v.Set("sort", q.Sort)
	}
	if len(v) == 0 {
		return base
	}
	return base + "?" + v.Encode()
}

// listRow is one app in the list. The HTML fields are the text with
// the search's matches marked (markMatch).
type listRow struct {
	appTile
	NameHTML, KindHTML, AddressHTML template.HTML
	// WorksWith is the app's links, from recorded wires only.
	WorksWith []string
	// NotInCatalog is an app whose recipe is no longer in the catalog.
	NotInCatalog bool
	// LastUsed is "3 minutes ago" or "Not used yet"; LastBuild is the
	// last build of the repository the app is built from, on a workspace
	// that builds code.
	LastUsed, LastBuild string
	// Private is the badge of an app reached only through the team's
	// private network, shown only while it is on (network.go).
	Private string
}

// stateTab is one filter above the list.
type stateTab struct {
	State, Word, Href string
	Count             int
	Current           bool
}

// appsList is the list the Apps page draws.
type appsList struct {
	Query appsQuery
	Rows  []listRow
	Tabs  []stateTab
	// Showing of Total apps are listed.
	Showing, Total int
	// Count is "Showing 2 of 4 apps".
	Count      string
	BuildsCode bool
	// Base is the page's address, Clear where "Clear the search" goes and
	// AddHref the marketplace.
	Base, Clear, AddHref string
	// CanDeploy shows Finish setup and Add an app: a contributor reads
	// the list only.
	CanDeploy bool
	// Workspace is the workspace's name; None is the empty line when a
	// state filter alone finds nothing.
	Workspace, None string
}

// markMatch is s, escaped, with each case-insensitive literal match of q
// wrapped in <mark>. q is never a pattern.
func markMatch(s, q string) template.HTML {
	if q == "" {
		return template.HTML(html.EscapeString(s))
	}
	rs := []rune(s)
	var b strings.Builder
	at := 0
	for _, sp := range matchSpans(s, q) {
		b.WriteString(html.EscapeString(string(rs[at:sp[0]])) + "<mark>" + html.EscapeString(string(rs[sp[0]:sp[1]])) + "</mark>")
		at = sp[1]
	}
	b.WriteString(html.EscapeString(string(rs[at:])))
	return template.HTML(b.String())
}

// matchSpans is where q is in s, as [from, to) rune positions that do not
// overlap: a literal match without regard to case. Search and highlight
// both use it, so a row is found exactly when something in it is marked.
func matchSpans(s, q string) [][2]int {
	n := utf8.RuneCountInString(q)
	if n == 0 {
		return nil
	}
	rs := []rune(s)
	var out [][2]int
	for i := 0; i+n <= len(rs); {
		if strings.EqualFold(string(rs[i:i+n]), q) {
			out = append(out, [2]int{i, i + n})
			i += n
			continue
		}
		i++
	}
	return out
}

// matches reports whether q's text is in the row's name, kind or address,
// literally and without regard to case.
func (r listRow) matches(q string) bool {
	if q == "" {
		return true
	}
	for _, f := range []string{r.Name, r.Kind, r.Address} {
		if len(matchSpans(f, q)) > 0 {
			return true
		}
	}
	return false
}

// filterTiles is the rows whose name, kind or address has q's text and,
// when q names a state, that state, in their order.
func filterTiles(rows []listRow, q appsQuery) []listRow {
	var out []listRow
	for _, r := range rows {
		if (q.State == "" || r.State == q.State) && r.matches(q.Q) {
			out = append(out, r)
		}
	}
	return out
}

// sortRows orders the rows by q.Sort: needs input first (sortTiles), the
// most recently used first, or by name.
func sortRows(rows []listRow, q appsQuery) {
	byName := func(a, b listRow) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	}
	switch q.Sort {
	case "name":
		slices.SortStableFunc(rows, byName)
	case "used":
		slices.SortStableFunc(rows, func(a, b listRow) int {
			if c := b.lastUsed.Compare(a.lastUsed); c != 0 {
				return c
			}
			return byName(a, b)
		})
	default:
		tiles := make([]appTile, len(rows))
		for i, r := range rows {
			tiles[i] = r.appTile
		}
		sortTiles(tiles)
		order := map[string]int{}
		for i, t := range tiles {
			order[t.ID] = i
		}
		slices.SortStableFunc(rows, func(a, b listRow) int { return order[a.ID] - order[b.ID] })
	}
}

// buildWord is a build's state in the customer's words.
func buildWord(b snapBuild, now time.Time) string {
	word := "Passed"
	switch b.State {
	case "passed":
	case "running":
		return "Building now"
	default:
		word = "Stopped by a check"
	}
	if b.At.IsZero() {
		return word
	}
	return word + " · " + agoText(now, b.At)
}

// lastBuildOf is the newest build of app a's repository in sn, "No build
// yet" when there is none, and "" when a is not built from Git.
func (s *Server) lastBuildOf(a gateway.App, sn *stackSnap, now time.Time) string {
	rec, ok := s.recipes[a.Recipe]
	if !ok || rec.Source.Build == nil {
		return ""
	}
	repo := repoOf(rec.Source.Build.Git)
	var last *snapBuild
	if sn != nil && repo != "" {
		for i := range sn.Builds {
			b := &sn.Builds[i]
			if strings.EqualFold(b.Repo, repo) && (last == nil || b.At.After(last.At)) {
				last = b
			}
		}
	}
	if last == nil {
		return "No build yet"
	}
	return buildWord(*last, now)
}

// appsListOf draws the list of the shown apps for q.
func (s *Server) appsListOf(ctx context.Context, in *Install, apps []gateway.App, q appsQuery, now time.Time, buildsCode bool) *appsList {
	base := "/installs/" + in.ID + "/apps"
	shown := shownApps(apps)
	tiles := make([]appTile, 0, len(shown))
	for _, a := range shown {
		tiles = append(tiles, s.appTileOf(in, a, now))
	}
	// Links between apps come from the same picture as How it fits together.
	with := map[string][]string{}
	for _, n := range buildFit(s.fitInputOf(in, apps, fitReads{Tiles: tiles, BuildsCode: buildsCode})).Nodes {
		with[n.ID] = n.WorksWith
	}
	var sn *stackSnap
	if buildsCode {
		if c, err := s.store.OverviewCache(in.ID); err == nil {
			sn = decodeSnap(c.Body)
		}
	}
	rows := make([]listRow, 0, len(tiles))
	netOn := s.networkShown(ctx, in)
	for i, t := range tiles {
		r := listRow{appTile: t, WorksWith: with[t.ID], NotInCatalog: shown[i].NotInCatalog, LastUsed: "Not used yet"}
		if netOn && shown[i].AllowMode == client.AllowTunnel {
			r.Private = netPrivateBadge
		}
		if !shown[i].LastRequest.IsZero() {
			r.LastUsed = agoText(now, shown[i].LastRequest)
		}
		if buildsCode {
			r.LastBuild = s.lastBuildOf(shown[i], sn, now)
		}
		rows = append(rows, r)
	}
	l := &appsList{Query: q, Total: len(rows), BuildsCode: buildsCode, Workspace: in.Name, Base: base, AddHref: "/installs/" + in.ID + "/market"}
	// The tabs count what the search finds, whatever the state.
	found := filterTiles(rows, appsQuery{Q: q.Q})
	for _, t := range []struct{ state, word string }{{"", "All"}, {shownNeedsInput, "Needs your input"}, {shownSettingUp, "Setting up"}, {shownRunning, "Running"}, {shownStopped, "Stopped"}} {
		n := len(filterTiles(found, appsQuery{State: t.state}))
		if t.state == shownStopped && n == 0 && q.State != shownStopped {
			// Stopped is a tab only while an app is stopped.
			continue
		}
		tq := q
		tq.State = t.state
		l.Tabs = append(l.Tabs, stateTab{State: t.state, Word: t.word, Count: n, Href: tq.href(base), Current: q.State == t.state})
	}
	l.None = map[string]string{shownNeedsInput: "No apps need your input right now.", shownSettingUp: "No apps are setting up right now.",
		shownRunning: "No apps are running right now.", shownStopped: "No apps are stopped right now."}[q.State]
	cq := q
	cq.Q = ""
	l.Clear = cq.href(base)
	rows = filterTiles(rows, q)
	sortRows(rows, q)
	for i := range rows {
		r := &rows[i]
		r.NameHTML, r.KindHTML, r.AddressHTML = markMatch(r.Name, q.Q), markMatch(r.Kind, q.Q), markMatch(r.Address, q.Q)
	}
	l.Rows, l.Showing = rows, len(rows)
	l.Count = "Showing " + strconv.Itoa(l.Showing) + " of " + plainCount(l.Total, "app", "apps")
	return l
}
