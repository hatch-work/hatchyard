package console

// How it fits together: the one picture of a workspace. Column 1 holds the
// entry points (Visitors, the repositories on a workspace that builds code,
// MCP clients); every app sits in the column of its depth along "uses"
// links: an app no other app uses is in column 2, an app a column-2 app
// uses is in column 3, and so on. A link between two apps is drawn only
// when the gateway recorded the wire (gateway.App.Wires) and the template
// that made it says in words what the link does (says: beside wire:).
// Nothing is guessed.
//
// buildFit is pure and deterministic: the same apps in any order give the
// same view, byte for byte. Every position is an integer SVG coordinate,
// since the CSP allows no style attributes.

import (
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// The picture's geometry, in SVG units. A node is its mark (24 square),
// with the name beside it and the state word under the name.
const (
	fitColW = 384 // one column: a node and the gap after it
	// fitEntryColW is column 1, the entry points, and the gap after it:
	// no label sits there, only the entries' trunks (fitBus).
	fitEntryColW = 264
	fitRowH      = 64  // one row
	fitNodeW     = 160 // a node's width: where edges leave and arrive
	fitNodeH     = 40  // a node's height: name and state word
	fitPad       = 16  // around the picture
	fitMarkMid   = 12  // edges meet a node level with its mark's middle
	fitBend      = 40  // how far a line between nodes of one column bows out
	// fitLabelUp lifts a link's label above its line. The gap between
	// columns (fitColW - fitNodeW, 224) holds a label of MaxSays (40)
	// characters, about 220 units at 11px.
	fitLabelUp = 6
	// fitLabelIn is how far into the gap a label at its line's start
	// begins: the gap then still holds MaxSays characters.
	fitLabelIn = 4
	// fitLabelDown is how far under its line a label sits when the line
	// climbs (its baseline, so the 11px text clears the line).
	fitLabelDown = 14
	// fitNameMax is the most characters of a name that fit beside the
	// mark (fitNodeW less the mark and its gap, about 7 units each); a
	// longer name is clipped with an ellipsis (Short).
	fitNameMax = 18
	// fitLoneMax is how many apps with no link stay in the flow; more
	// leave it for "On their own".
	fitLoneMax = 3
)

// wireKey names a link by the recipes at its ends: Taker takes a value
// from Giver.
type wireKey struct{ Taker, Giver string }

// wireWordsIndex is every link's words from the templates' says:, by the
// recipes at its ends. Templates are read in name order, so on a clash the
// first template by name wins.
func wireWordsIndex(ts map[string]*templates.Template) map[wireKey]templates.WireSays {
	out := map[wireKey]templates.WireSays{}
	names := make([]string, 0, len(ts))
	for n := range ts {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		t := ts[n]
		if t == nil {
			continue
		}
		recipe := map[string]string{}
		for _, c := range t.Components {
			recipe[c.Name] = c.Recipe
		}
		for _, c := range t.Components {
			givers := make([]string, 0, len(c.Says))
			for g := range c.Says {
				givers = append(givers, g)
			}
			slices.Sort(givers)
			for _, g := range givers {
				k := wireKey{Taker: c.Recipe, Giver: recipe[g]}
				if k.Taker == "" || k.Giver == "" {
					continue
				}
				if _, ok := out[k]; !ok {
					out[k] = c.Says[g]
				}
			}
		}
	}
	return out
}

// fitApp is one shown app, as its tile shows it (appTileOf).
type fitApp struct {
	ID, Name, Kind, State, Word, Address, Href, Mark, Recipe string
	Wires                                                    []gateway.AppWire
	// NotAnswering is the tile's: it needs input, yet it runs.
	NotAnswering bool
}

// live says the app runs, so MCP clients can call its tools: running,
// or running while its address is not answering.
func (a fitApp) live() bool { return a.State == shownRunning || a.NotAnswering }

// fitInput is what the picture is drawn from: stored records only.
type fitInput struct {
	Workspace string
	Apps      []fitApp
	// Keys is the API keys in use, shown only when KeysKnown.
	Keys      int
	KeysKnown bool
	// BuildsCode and Repos are the Code group: the repositories in the
	// cached read, on a workspace that builds code. BuildsFrom maps an
	// app's id to the repository it is built from.
	BuildsCode bool
	Repos      []string
	BuildsFrom map[string]string
	Says       map[wireKey]templates.WireSays
	// Small is the Overview's version: the apps on their own are counted,
	// not drawn.
	Small bool
}

// fitNode is one node of the picture: an entry point or an app.
type fitNode struct {
	fitApp
	// Col and Row place it, from 1 (column 1 is the entry points); X and
	// Y are its top left corner.
	Col, Row int
	X, Y     int
	// UsesWords is "Uses listmonk", for narrow widths. WorksWith is each
	// link from this app's side: "Sends email through listmonk", "Sends
	// the email for Twenty".
	UsesWords []string
	WorksWith []string
	// VisitIn and MCPIn mark an app beyond column 2 that visitors reach
	// or MCP clients call: a short line with the entry's mark at its left
	// edge stands for the line from the entry (fitBus).
	VisitIn, MCPIn bool
	// Short is the name as drawn: clipped to the node's width with an
	// ellipsis, since the page cannot measure text. Name stays whole for
	// the title and the words.
	Short string
}

// fitEdge is one line: Kind "uses" (solid, labelled), "visit" (grey),
// "mcp" (dashed) or "code". LX, LY is where its label goes.
type fitEdge struct {
	Kind, Label, Path string
	LX, LY            int
	// Anchor is the label's text-anchor: "middle" (LX is its centre) or
	// "start" (LX is where it begins).
	Anchor string
	// Bow is a line between two nodes of one column: its label would sit
	// on the nodes, so it is drawn without one (the words still say it).
	Bow bool
}

// fitView is How it fits together, ready to draw.
type fitView struct {
	Workspace string
	Entries   []fitNode
	Nodes     []fitNode
	Lone      []fitNode
	Edges     []fitEdge
	// Words is "The same, in words". Note is the one-app or no-links
	// sentence, else "".
	Words []string
	Note  string
	// MoreLone counts the apps on their own on the Small picture, which
	// does not draw them.
	MoreLone int
	// Small is the Overview's version: no addresses on the nodes.
	Small bool
	W, H  int
}

// The picture's sentences.
const (
	fitNoteOne     = "One app so far. When you add an app that works with it, the link shows here."
	fitNoteNoLinks = "Your apps don't use each other yet. Each one works on its own, and MCP clients can call tools in all of them."
	fitWordsMCP    = "MCP clients can call tools in every running app."
)

// fitPublic says whether the app has a domain visitors reach: its address
// is a name, not a stand-in such as "Address soon".
func fitPublic(a fitApp) bool {
	return strings.Contains(a.Address, ".") && !strings.ContainsAny(a.Address, " \t")
}

// fitLink is a kept link: apps[t] takes a value from apps[g].
type fitLink struct {
	t, g int
	says templates.WireSays
}

// buildFit lays the picture out.
func buildFit(in fitInput) *fitView {
	v := &fitView{Workspace: in.Workspace, Small: in.Small}
	apps := fitSorted(in.Apps)
	if len(apps) == 0 {
		return v
	}
	at := make(map[string]int, len(apps))
	for i, a := range apps {
		at[a.ID] = i
	}

	// 1. Links: a recorded wire between two shown apps, with words.
	var links []fitLink
	seen := map[[2]int]bool{}
	for t, a := range apps {
		for _, w := range a.Wires {
			g, ok := at[w.From]
			if !ok || g == t || seen[[2]int{t, g}] {
				continue
			}
			says, ok := in.Says[wireKey{Taker: a.Recipe, Giver: apps[g].Recipe}]
			if !ok {
				continue
			}
			seen[[2]int{t, g}] = true
			links = append(links, fitLink{t: t, g: g, says: says})
		}
	}
	slices.SortFunc(links, func(a, b fitLink) int {
		if a.t != b.t {
			return a.t - b.t
		}
		return a.g - b.g
	})
	takers := make([][]int, len(apps))
	linked := make([]bool, len(apps))
	for _, l := range links {
		takers[l.g] = append(takers[l.g], l.t)
		linked[l.t], linked[l.g] = true, true
	}

	// 2. Depth along "uses" links; an edge that closes a cycle is ignored.
	depth := fitDepths(takers)

	// 3. The apps on their own: in the flow when few, else apart. An app
	// built from a repository stays in the flow, beside its repository.
	repo := func(i int) string {
		if !in.BuildsCode {
			return ""
		}
		r := in.BuildsFrom[apps[i].ID]
		if !slices.Contains(in.Repos, r) {
			return ""
		}
		return r
	}
	// An app visitors reach stays in the flow too, and with no links at
	// all every app does: the picture is then the apps in column 2.
	var flow, lone []int
	for i := range apps {
		if linked[i] || repo(i) != "" || fitPublic(apps[i]) {
			flow = append(flow, i)
		} else {
			lone = append(lone, i)
		}
	}
	if len(lone) <= fitLoneMax || len(links) == 0 {
		flow = append(flow, lone...)
		lone = nil
	}

	// 4. Rows: column 2 by state, then name; later columns by the
	// smallest row of their takers, then name.
	row := map[int]int{}
	byCol := map[int][]int{}
	maxDepth := 0
	for _, i := range flow {
		byCol[depth[i]] = append(byCol[depth[i]], i)
		maxDepth = max(maxDepth, depth[i])
	}
	for d := 0; d <= maxDepth; d++ {
		col := byCol[d]
		key := func(i int) int {
			if d == 0 {
				return tileRank(apps[i].State)
			}
			k := len(apps) + 1
			for _, t := range takers[i] {
				if r, ok := row[t]; ok {
					k = min(k, r)
				}
			}
			return k
		}
		slices.SortStableFunc(col, func(a, b int) int {
			if d := key(a) - key(b); d != 0 {
				return d
			}
			return a - b // apps are in name order
		})
		for r, i := range col {
			row[i] = r + 1
		}
	}

	// The nodes, in column then row order.
	node := map[int]int{} // app -> index in v.Nodes
	for d := 0; d <= maxDepth; d++ {
		for _, i := range byCol[d] {
			n := fitNode{fitApp: apps[i], Col: 2 + d, Row: row[i], Short: fitClip(apps[i].Name)}
			n.X, n.Y = fitXY(n.Col, n.Row)
			node[i] = len(v.Nodes)
			v.Nodes = append(v.Nodes, n)
		}
	}
	for _, i := range lone {
		v.Lone = append(v.Lone, fitNode{fitApp: apps[i], Short: fitClip(apps[i].Name)})
	}

	// Each link's words, from both sides.
	worksWith := func(i int, s string) {
		if k, ok := node[i]; ok {
			v.Nodes[k].WorksWith = append(v.Nodes[k].WorksWith, s)
		}
	}
	for _, l := range links {
		if k, ok := node[l.t]; ok {
			v.Nodes[k].UsesWords = append(v.Nodes[k].UsesWords, "Uses "+apps[l.g].Name)
		}
		worksWith(l.t, fitCapital(l.says.Uses)+" "+apps[l.g].Name)
		worksWith(l.g, fitCapital(l.says.UsedBy)+" "+apps[l.t].Name)
	}

	// 6. Entries and their lines.
	entry := func(id, name, short, word, kind string) int {
		n := fitNode{fitApp: fitApp{ID: id, Name: name, Word: word, Kind: kind}, Col: 1, Row: len(v.Entries) + 1, Short: fitClip(short)}
		n.X, n.Y = fitXY(n.Col, n.Row)
		v.Entries = append(v.Entries, n)
		return len(v.Entries) - 1
	}
	if slices.ContainsFunc(v.Nodes, func(n fitNode) bool { return fitPublic(n.fitApp) }) {
		e := entry("visitors", "Visitors", "Visitors", "The internet", "visitors")
		for k, n := range v.Nodes {
			if fitPublic(n.fitApp) {
				v.Nodes[k].VisitIn = n.Col > 2
				v.Edges = append(v.Edges, fitBus("visit", v.Entries[e], n))
			}
		}
	}
	if in.BuildsCode {
		repos := slices.Clone(in.Repos)
		slices.Sort(repos)
		for _, r := range slices.Compact(repos) {
			if r == "" {
				continue
			}
			e := entry("repo:"+r, r, r, "Repository", "repo")
			for _, i := range flow {
				if repo(i) == r {
					v.Edges = append(v.Edges, fitLine("code", "", v.Entries[e], v.Nodes[node[i]]))
				}
			}
		}
	}
	if slices.ContainsFunc(v.Nodes, func(n fitNode) bool { return n.live() }) {
		// The count shows only when the keys were read: an unknown count
		// is not "0 API keys".
		name, word := "MCP clients", ""
		if in.KeysKnown {
			word = plural(in.Keys, "API key", "API keys")
			name += " · " + word
		}
		e := entry("mcp", name, "MCP clients", word, "mcp")
		for k, n := range v.Nodes {
			if n.live() {
				v.Nodes[k].MCPIn = n.Col > 2
				v.Edges = append(v.Edges, fitBus("mcp", v.Entries[e], n))
			}
		}
	}
	// A link's label sits in the middle of its gap, where two lines into
	// one app could put two labels on one spot; an app that uses just one
	// other app to its right has the label at the start of its line,
	// level with itself, as the mockup draws it.
	uses := map[int]int{}
	for _, l := range links {
		uses[l.t]++
	}
	for _, l := range links {
		a, b := v.Nodes[node[l.t]], v.Nodes[node[l.g]]
		e := fitLine("uses", l.says.Uses, a, b)
		if uses[l.t] == 1 && b.Col > a.Col {
			e.LX, e.LY, e.Anchor = a.X+fitNodeW+fitLabelIn, a.Y+fitMarkMid-fitLabelUp, "start"
			// A line that climbs to an app above would run through a
			// label over it: the label goes under the line instead.
			if b.Y < a.Y {
				e.LY = a.Y + fitMarkMid + fitLabelDown
			}
		}
		v.Edges = append(v.Edges, e)
	}

	// 7. The same, in words.
	for _, l := range links {
		v.Words = append(v.Words, apps[l.t].Name+" "+l.says.Uses+" "+apps[l.g].Name+".")
	}
	running := false
	for _, a := range apps {
		if fitPublic(a) {
			v.Words = append(v.Words, "Visitors reach "+a.Name+" at "+a.Address+".")
		}
		running = running || a.live()
	}
	if running {
		v.Words = append(v.Words, fitWordsMCP)
	}
	if len(lone) > 0 {
		names := make([]string, len(lone))
		for k, i := range lone {
			names[k] = apps[i].Name
		}
		v.Words = append(v.Words, "On their own: "+strings.Join(names, ", ")+".")
	}

	// 8. The note.
	switch {
	case len(apps) == 1:
		v.Note = fitNoteOne
	case len(links) == 0:
		v.Note = fitNoteNoLinks
	}

	if in.Small && len(v.Lone) > 0 {
		v.MoreLone, v.Lone = len(v.Lone), nil
	}

	// The view box holds every node.
	cols, rows := 1, len(v.Entries)
	for _, n := range v.Nodes {
		cols, rows = max(cols, n.Col), max(rows, n.Row)
	}
	right, _ := fitXY(cols, 1)
	v.W = right + fitNodeW + fitPad
	v.H = 2*fitPad + (max(rows, 1)-1)*fitRowH + fitNodeH
	return v
}

// fitSorted is the shown apps in name order (then id), each id once, with
// every app's wires in order too, so the layout never depends on the
// order they came in.
func fitSorted(in []fitApp) []fitApp {
	apps := make([]fitApp, 0, len(in))
	for _, a := range in {
		a.Wires = slices.Clone(a.Wires)
		slices.SortFunc(a.Wires, func(x, y gateway.AppWire) int {
			if c := strings.Compare(x.From, y.From); c != 0 {
				return c
			}
			return strings.Compare(x.To, y.To)
		})
		apps = append(apps, a)
	}
	slices.SortStableFunc(apps, func(a, b fitApp) int {
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	seen := map[string]bool{}
	return slices.DeleteFunc(apps, func(a fitApp) bool {
		dup := seen[a.ID]
		seen[a.ID] = true
		return dup
	})
}

// fitDepths is each app's depth: 0 when no app takes from it, else one more
// than the deepest app that does. takers[i] are the apps that take from i.
// A taker still being walked closes a cycle, and is skipped.
func fitDepths(takers [][]int) []int {
	const (
		unseen = iota
		walking
		done
	)
	depth := make([]int, len(takers))
	state := make([]int, len(takers))
	var walk func(i int) int
	walk = func(i int) int {
		if state[i] == done {
			return depth[i]
		}
		state[i] = walking
		d := 0
		for _, t := range takers[i] {
			if state[t] == walking {
				continue
			}
			d = max(d, walk(t)+1)
		}
		state[i], depth[i] = done, d
		return d
	}
	for i := range takers {
		walk(i)
	}
	return depth
}

// fitXY is the top left corner of the node at col and row.
func fitXY(col, row int) (x, y int) {
	y = fitPad + (row-1)*fitRowH
	if col <= 1 {
		return fitPad, y
	}
	return fitPad + fitEntryColW + (col-2)*fitColW, y
}

// fitLine is a line from node a to node b: a horizontal cubic curve from
// a's right edge to b's left edge, level with their marks, its label in
// the first gap. A line back to an earlier column leaves a's left edge for
// b's right edge; one within a column bows out to the left.
func fitLine(kind, label string, a, b fitNode) fitEdge {
	y1, y2 := a.Y+fitMarkMid, b.Y+fitMarkMid
	var x1, x2, c1, c2 int
	switch {
	case b.Col > a.Col:
		x1, x2 = a.X+fitNodeW, b.X
		c1 = (x1 + x2) / 2
		c2 = c1
	case b.Col < a.Col:
		x1, x2 = a.X, b.X+fitNodeW
		c1 = (x1 + x2) / 2
		c2 = c1
	default:
		x1, x2 = a.X, b.X
		c1, c2 = x1-fitBend, x2-fitBend
	}
	e := fitEdge{Kind: kind, Label: label, Path: fmt.Sprintf("M %d %d C %d %d, %d %d, %d %d", x1, y1, c1, y1, c2, y2, x2, y2), Bow: a.Col == b.Col, Anchor: "middle"}
	// The label sits above the line in the first gap it crosses, never
	// over a column of nodes: half a gap from where the line leaves (the
	// middle of a line that crosses one gap). Within a column, at the
	// middle of the bow.
	t := int64(fitHalf)
	if b.Col != a.Col {
		gap := fitColW - fitNodeW
		want := x1 + gap/2
		if x2 < x1 {
			want = x1 - gap/2
		}
		t = fitSolve(func(t int64) int64 { return fitCubic(t, x1, c1, c2, x2) }, int64(want), x2 > x1)
	}
	e.LX = int(fitCubic(t, x1, c1, c2, x2))
	e.LY = int(fitCubic(t, y1, y1, y2, y2)) - fitLabelUp
	return e
}

// A cubic's parameter t is counted in thousandths, in integers, so the
// same line always gives the same label position.
const (
	fitT    = 1000
	fitHalf = fitT / 2
)

// fitCubic is a cubic Bézier coordinate at t thousandths, rounded down.
func fitCubic(t int64, p0, p1, p2, p3 int) int64 {
	u := fitT - t
	sum := int64(p0)*u*u*u + 3*int64(p1)*t*u*u + 3*int64(p2)*t*t*u + int64(p3)*t*t*t
	return sum / (fitT * fitT * fitT)
}

// fitSolve finds the t where the monotonic f reaches want: rising says
// whether f grows with t.
func fitSolve(f func(int64) int64, want int64, rising bool) int64 {
	lo, hi := int64(0), int64(fitT)
	for lo < hi {
		mid := (lo + hi) / 2
		if (f(mid) < want) == rising {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// fitClip is name cut to fitNameMax characters, the last an ellipsis.
func fitClip(name string) string {
	r := []rune(name)
	if len(r) <= fitNameMax {
		return name
	}
	return strings.TrimRight(string(r[:fitNameMax-1]), " ") + "…"
}

// fitCapital is s with its first letter capital: "Sends email through".
func fitCapital(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

// fitReads is what the page already read that the picture uses, so the
// picture reads nothing twice: the shown apps' tiles (appTileOf), whether
// the workspace builds code (workspaceBuildsCode), and the API keys in use
// when the page read them.
type fitReads struct {
	Tiles      []appTile
	BuildsCode bool
	Keys       int
	KeysKnown  bool
	Small      bool
}

// fitInputOf is the picture's input for workspace in: the shown apps as
// their tiles show them, the API keys in use, the Code group from stored
// reads when the workspace builds code, and the links' words.
func (s *Server) fitInputOf(in *Install, apps []gateway.App, rd fitReads) fitInput {
	fi := fitInput{Workspace: in.Name, Keys: rd.Keys, KeysKnown: rd.KeysKnown, Says: s.wireWords, Small: rd.Small, BuildsCode: rd.BuildsCode}
	shown := shownApps(apps)
	tiles := make(map[string]appTile, len(rd.Tiles))
	for _, t := range rd.Tiles {
		tiles[t.ID] = t
	}
	now := s.now()
	if fi.BuildsCode {
		if c, err := s.store.OverviewCache(in.ID); err == nil {
			if sn := decodeSnap(c.Body); sn != nil {
				for _, r := range sn.Repos {
					fi.Repos = append(fi.Repos, r.Name)
				}
			}
		}
	}
	for _, a := range shown {
		t, ok := tiles[a.ID]
		if !ok {
			t = s.appTileOf(in, a, now)
		}
		fi.Apps = append(fi.Apps, fitApp{ID: a.ID, Name: t.Name, Kind: t.Kind, State: t.State, Word: t.Word,
			Address: t.Address, Href: t.Href, Mark: t.Mark, Recipe: a.Recipe, Wires: a.Wires, NotAnswering: t.NotAnswering})
		if r := s.buildRepoOf(a, fi.Repos); r != "" {
			if fi.BuildsFrom == nil {
				fi.BuildsFrom = map[string]string{}
			}
			fi.BuildsFrom[a.ID] = r
		}
	}
	return fi
}

// buildRepoOf is the repository of repos that app a is built from: the
// one its recipe builds from, or for a setup that brings its own code the
// one named after it. "" when none is.
func (s *Server) buildRepoOf(a gateway.App, repos []string) string {
	want := ""
	if rec, ok := s.recipes[a.Recipe]; ok && rec.Source.Build != nil {
		want = repoOf(rec.Source.Build.Git)
	}
	for _, r := range repos {
		switch {
		case want != "" && strings.EqualFold(r, want):
			return r
		case want == "" && a.Template != "" && strings.EqualFold(path.Base(r), a.Name):
			return r
		}
	}
	return ""
}

// Where a node's parts are drawn, from its top left corner: the mark (24
// square) at the corner, the name beside it, the state dot and word under
// the name, and on the Apps page the address under those.
const (
	fitMark  = 24
	fitTextX = 34 // the name, the word and the address
	fitNameY = 13
	fitDotX  = 37
	fitDotY  = 25
	fitWordX = 45
	fitWordY = 29
	fitAddrY = 45
)

// MarkX and MarkY are the mark's centre; IniY is its initial's baseline.
func (n fitNode) MarkX() int { return n.X + fitMark/2 }
func (n fitNode) MarkY() int { return n.Y + fitMark/2 }
func (n fitNode) IniY() int  { return n.Y + fitMark/2 + 4 }

// TextX is where the name, the word and the address start.
func (n fitNode) TextX() int { return n.X + fitTextX }
func (n fitNode) NameY() int { return n.Y + fitNameY }
func (n fitNode) DotX() int  { return n.X + fitDotX }
func (n fitNode) DotY() int  { return n.Y + fitDotY }
func (n fitNode) WordX() int { return n.X + fitWordX }
func (n fitNode) WordY() int { return n.Y + fitWordY }
func (n fitNode) AddrY() int { return n.Y + fitAddrY }

// Tone is the state dot's class: run, setup, input or off (stopped); ""
// for an entry.
func (n fitNode) Tone() string {
	switch n.State {
	case shownRunning:
		return "run"
	case shownNeedsInput:
		return "input"
	case shownSettingUp:
		return "setup"
	case shownStopped:
		return "off"
	}
	return ""
}

// The entries' lines run as buses: one vertical trunk per entry just left
// of column 2 (Visitors', then MCP clients' nearer the apps), a line from
// the entry to its trunk, and a short stub from the trunk to each app in
// column 2: visitors' level with the top of the mark, MCP clients' with
// its bottom. An app in a later column gets only a short stub at its left
// edge, with the entry's small mark (VisitIn, MCPIn), above and below the
// level where links from other apps arrive.
const (
	// The trunks sit well left of column 2, so a link that bows left
	// within column 2 (fitBend) never crosses them.
	fitTrunkVisit = 72
	fitTrunkMCP   = 56
	fitStubVisit  = 7 // where the stubs meet a column-2 app, from its top
	fitStubMCP    = 17
	fitDeepVisit  = 2 // where the short stubs meet a later app
	fitDeepMCP    = 22
	fitStubLen    = 20 // a short stub's length
	fitSmallMark  = 34 // a short stub's mark, left of the app
)

// fitBus is the line from entry e to app n: kind "visit" or "mcp".
func fitBus(kind string, e, n fitNode) fitEdge {
	trunk, stub, deep := fitTrunkVisit, fitStubVisit, fitDeepVisit
	if kind == "mcp" {
		trunk, stub, deep = fitTrunkMCP, fitStubMCP, fitDeepMCP
	}
	if n.Col > 2 {
		y := n.Y + deep
		return fitEdge{Kind: kind, Anchor: "middle", LX: n.X, LY: y, Path: fmt.Sprintf("M %d %d L %d %d", n.X-fitStubLen, y, n.X, y)}
	}
	ey, x, y := e.Y+fitMarkMid, n.X-trunk, n.Y+stub
	return fitEdge{Kind: kind, Anchor: "middle", LX: n.X, LY: y,
		Path: fmt.Sprintf("M %d %d L %d %d L %d %d L %d %d", e.X+fitNodeW, ey, x, ey, x, y, n.X, y)}
}

// SmallX is where a short stub's mark starts; VisitInY and MCPInY are the
// tops of the visitors' and MCP clients' small marks (12 square).
func (n fitNode) SmallX() int   { return n.X - fitSmallMark }
func (n fitNode) VisitInY() int { return n.Y + fitDeepVisit - 6 }
func (n fitNode) MCPInY() int   { return n.Y + fitDeepMCP - 6 }
