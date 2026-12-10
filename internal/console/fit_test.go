package console

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// fitOf is a shown app for the fit tests: its words follow its state, and
// public apps have a domain.
func fitOf(id, name, recipe, state string, public bool, from ...string) fitApp {
	a := fitApp{ID: id, Name: name, Kind: "App", State: state, Word: stateLabel(map[string]string{
		shownRunning: "running", shownSettingUp: "installing", shownNeedsInput: "needs-setup",
	}[state]), Href: "/installs/w/apps/" + id, Recipe: recipe, Address: "Address soon"}
	if public {
		a.Address = id + ".example.com"
	}
	for _, f := range from {
		a.Wires = append(a.Wires, gateway.AppWire{To: "settings.key_" + f, From: f, Value: "api_token"})
	}
	return a
}

var (
	saysEmail  = templates.WireSays{Uses: "sends email through", UsedBy: "sends the email for"}
	saysVisits = templates.WireSays{Uses: "counts visits with", UsedBy: "counts the visits to"}
)

// fiveApps is the mockup's workspace: Website (public, uses Umami), Twenty
// (uses listmonk), Ghost (needs input, uses Umami), listmonk, Umami
// (setting up), with words for the three links.
func fiveApps() fitInput {
	return fitInput{
		Workspace: "Hatch", Keys: 2, KeysKnown: true,
		Apps: []fitApp{
			fitOf("site", "Website", "site", shownRunning, true, "stats"),
			fitOf("crm", "Twenty", "twenty", shownRunning, false, "lists"),
			fitOf("blog", "Ghost", "ghost", shownNeedsInput, false, "stats"),
			fitOf("lists", "listmonk", "listmonk", shownRunning, false),
			fitOf("stats", "Umami", "umami", shownSettingUp, false),
		},
		Says: map[wireKey]templates.WireSays{
			{Taker: "twenty", Giver: "listmonk"}: saysEmail,
			{Taker: "ghost", Giver: "umami"}:     saysVisits,
			{Taker: "site", Giver: "umami"}:      saysVisits,
		},
	}
}

func fitNodeNamed(v *fitView, name string) *fitNode {
	for i := range v.Nodes {
		if v.Nodes[i].Name == name {
			return &v.Nodes[i]
		}
	}
	return nil
}

func edgesOf(v *fitView, kind string) []fitEdge {
	var out []fitEdge
	for _, e := range v.Edges {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func TestFitColumnsAndWords(t *testing.T) {
	v := buildFit(fiveApps())
	col := map[string]int{}
	for _, n := range v.Nodes {
		col[n.Name] = n.Col
	}
	if col["Twenty"] != 2 || col["Ghost"] != 2 || col["Website"] != 2 || col["listmonk"] != 3 || col["Umami"] != 3 {
		t.Fatalf("columns %v", col)
	}
	if !slices.Contains(v.Words, "Twenty sends email through listmonk.") {
		t.Errorf("words %v", v.Words)
	}
	if v.Note != "" {
		t.Errorf("note %q with links", v.Note)
	}
	again := fiveApps()
	slices.Reverse(again.Apps)
	for i := range again.Apps {
		slices.Reverse(again.Apps[i].Wires)
	}
	if !reflect.DeepEqual(v, buildFit(again)) {
		t.Error("layout depends on input order")
	}

	// Rows: column 2 by state (needs input, setting up, running), then
	// name; column 3 by the smallest row of its takers.
	order := func(c int) []string {
		var out []string
		for _, n := range v.Nodes {
			if n.Col == c {
				out = append(out, n.Name)
			}
		}
		return out
	}
	if got := order(2); !slices.Equal(got, []string{"Ghost", "Twenty", "Website"}) {
		t.Errorf("column 2 %v", got)
	}
	if got := order(3); !slices.Equal(got, []string{"Umami", "listmonk"}) {
		t.Errorf("column 3 %v", got)
	}
	for _, n := range v.Nodes {
		x := fitPad
		if n.Col > 1 {
			x += fitEntryColW + (n.Col-2)*fitColW
		}
		if n.X != x || n.Y != fitPad+(n.Row-1)*fitRowH {
			t.Errorf("%s at %d,%d (col %d row %d)", n.Name, n.X, n.Y, n.Col, n.Row)
		}
		if n.X+fitNodeW > v.W || n.Y+fitNodeH > v.H {
			t.Errorf("%s outside the view %dx%d", n.Name, v.W, v.H)
		}
	}

	// The three links, labelled, as curves from the taker's right edge.
	uses := edgesOf(v, "uses")
	if len(uses) != 3 {
		t.Fatalf("uses edges %+v", uses)
	}
	twenty := fitNodeNamed(v, "Twenty")
	want := fmt.Sprintf("M %d %d C ", twenty.X+fitNodeW, twenty.Y+fitMarkMid)
	if !slices.ContainsFunc(uses, func(e fitEdge) bool { return e.Label == "sends email through" && strings.HasPrefix(e.Path, want) }) {
		t.Errorf("no curve from Twenty's right edge (%s): %+v", want, uses)
	}

	// Entries: Visitors to the one public app, MCP clients to the running
	// apps, no code group.
	var names []string
	for _, e := range v.Entries {
		names = append(names, e.Name)
	}
	if !slices.Equal(names, []string{"Visitors", "MCP clients · 2 API keys"}) {
		t.Errorf("entries %v", names)
	}
	if n := len(edgesOf(v, "visit")); n != 1 {
		t.Errorf("%d visit edges", n)
	}
	if n := len(edgesOf(v, "mcp")); n != 3 { // Website, Twenty, listmonk
		t.Errorf("%d mcp edges", n)
	}
	if n := len(edgesOf(v, "code")); n != 0 {
		t.Errorf("%d code edges", n)
	}

	wantWords := []string{
		"Ghost counts visits with Umami.",
		"Twenty sends email through listmonk.",
		"Website counts visits with Umami.",
		"Visitors reach Website at site.example.com.",
		"MCP clients can call tools in every running app.",
	}
	if !slices.Equal(v.Words, wantWords) {
		t.Errorf("words\n%q\nwant\n%q", v.Words, wantWords)
	}
	if got := fitNodeNamed(v, "Twenty").UsesWords; !slices.Equal(got, []string{"Uses listmonk"}) {
		t.Errorf("Twenty uses %v", got)
	}
	if got := fitNodeNamed(v, "listmonk").WorksWith; !slices.Equal(got, []string{"Sends the email for Twenty"}) {
		t.Errorf("listmonk works with %v", got)
	}
	if got := fitNodeNamed(v, "Twenty").WorksWith; !slices.Equal(got, []string{"Sends email through listmonk"}) {
		t.Errorf("Twenty works with %v", got)
	}
	if got := fitNodeNamed(v, "Umami").WorksWith; !slices.Equal(got, []string{"Counts the visits to Ghost", "Counts the visits to Website"}) {
		t.Errorf("Umami works with %v", got)
	}

	// A link with no words is never drawn.
	in := fiveApps()
	delete(in.Says, wireKey{Taker: "twenty", Giver: "listmonk"})
	v = buildFit(in)
	if n := len(edgesOf(v, "uses")); n != 2 || fitNodeNamed(v, "listmonk").Col != 2 {
		t.Errorf("a link without says: %d uses edges, listmonk in column %d", n, fitNodeNamed(v, "listmonk").Col)
	}
}

func TestFitCodeEntries(t *testing.T) {
	in := fiveApps()
	in.BuildsCode = true
	in.Repos = []string{"hatch/zeta", "hatch/site"}
	in.BuildsFrom = map[string]string{"site": "hatch/site"}
	v := buildFit(in)
	var names []string
	for _, e := range v.Entries {
		names = append(names, e.Name)
	}
	if !slices.Equal(names, []string{"Visitors", "hatch/site", "hatch/zeta", "MCP clients · 2 API keys"}) {
		t.Errorf("entries %v", names)
	}
	if n := len(edgesOf(v, "code")); n != 1 {
		t.Errorf("%d code edges", n)
	}
	in.BuildsCode = false
	if v := buildFit(in); len(v.Entries) != 2 || len(edgesOf(v, "code")) != 0 {
		t.Errorf("code shown on a workspace that builds none: %+v", v.Entries)
	}
}

func TestFitOneAppAndNoLinks(t *testing.T) {
	if v := buildFit(fitInput{Workspace: "Hatch"}); v.Note != "" || len(v.Nodes) != 0 || len(v.Entries) != 0 {
		t.Errorf("no apps: %+v", v)
	}

	// One app: the one-app sentence, one node in column 2, Visitors to it.
	v := buildFit(fitInput{Workspace: "Hatch", Keys: 1, KeysKnown: true, Apps: []fitApp{fitOf("crm", "Twenty", "twenty", shownRunning, true)}})
	if v.Note != "One app so far. When you add an app that works with it, the link shows here." {
		t.Errorf("note %q", v.Note)
	}
	if len(v.Nodes) != 1 || v.Nodes[0].Col != 2 {
		t.Fatalf("nodes %+v", v.Nodes)
	}
	if len(edgesOf(v, "visit")) != 1 || len(edgesOf(v, "mcp")) != 1 {
		t.Errorf("edges %+v", v.Edges)
	}
	if v.Entries[len(v.Entries)-1].Name != "MCP clients · 1 API key" {
		t.Errorf("entries %+v", v.Entries)
	}
	if v.W <= 0 || v.H <= 0 {
		t.Errorf("view %dx%d", v.W, v.H)
	}

	// Two apps with a wire but no words: the no-links sentence, both in
	// column 2, no uses edge.
	v = buildFit(fitInput{Workspace: "Hatch", Apps: []fitApp{
		fitOf("crm", "Twenty", "twenty", shownRunning, false, "lists"),
		fitOf("lists", "listmonk", "listmonk", shownRunning, false),
	}})
	if v.Note != "Your apps don't use each other yet. Each one works on its own, and MCP clients can call tools in all of them." {
		t.Errorf("note %q", v.Note)
	}
	if len(v.Nodes) != 2 || v.Nodes[0].Col != 2 || v.Nodes[1].Col != 2 || len(edgesOf(v, "uses")) != 0 {
		t.Errorf("nodes %+v edges %+v", v.Nodes, v.Edges)
	}

	// 23 apps, 18 with no link: they leave the flow.
	in := fiveApps()
	for i := range 18 {
		id := fmt.Sprintf("more%02d", i)
		in.Apps = append(in.Apps, fitOf(id, "More "+id, "r"+id, shownRunning, false))
	}
	v = buildFit(in)
	if len(v.Lone) != 18 || len(v.Nodes) != 5 || v.MoreLone != 0 {
		t.Fatalf("lone %d, nodes %d, more %d", len(v.Lone), len(v.Nodes), v.MoreLone)
	}
	if last := v.Words[len(v.Words)-1]; !strings.HasPrefix(last, "On their own: More more00, More more01, ") || !strings.HasSuffix(last, "More more17.") {
		t.Errorf("last words %q", last)
	}
	in.Small = true
	v = buildFit(in)
	if v.MoreLone != 18 || len(v.Lone) != 0 || len(v.Nodes) != 5 {
		t.Errorf("small: lone %d, more %d, nodes %d", len(v.Lone), v.MoreLone, len(v.Nodes))
	}

	// Three apps with no link stay in the flow, in column 2.
	in = fiveApps()
	in.Apps = append(in.Apps, fitOf("a", "Alpha", "alpha", shownRunning, false), fitOf("b", "Beta", "beta", shownRunning, false))
	v = buildFit(in)
	if len(v.Lone) != 0 || len(v.Nodes) != 7 || fitNodeNamed(v, "Alpha").Col != 2 {
		t.Errorf("few lone apps: lone %d, nodes %d", len(v.Lone), len(v.Nodes))
	}
}

func TestFitDanglingAndCyclicWires(t *testing.T) {
	in := fitInput{Workspace: "Hatch", Apps: []fitApp{
		fitOf("a", "Alpha", "alpha", shownRunning, false, "b", "gone"),
		fitOf("b", "Beta", "beta", shownRunning, false, "a"),
		fitOf("c", "Gamma", "gamma", shownRunning, false, "c", "removed-app"),
	}, Says: map[wireKey]templates.WireSays{
		{Taker: "alpha", Giver: "beta"}:  saysEmail,
		{Taker: "beta", Giver: "alpha"}:  saysVisits,
		{Taker: "gamma", Giver: "gamma"}: saysEmail,
	}}
	v := buildFit(in)
	if n := len(edgesOf(v, "uses")); n != 2 {
		t.Errorf("%d uses edges: %+v", n, edgesOf(v, "uses"))
	}
	for _, n := range v.Nodes {
		if n.Col < 2 || n.Row < 1 {
			t.Errorf("%s at column %d row %d", n.Name, n.Col, n.Row)
		}
	}
	if g := fitNodeNamed(v, "Gamma"); g == nil || g.Col != 2 || len(g.WorksWith) != 0 {
		t.Errorf("Gamma %+v", g)
	}
	again := in
	again.Apps = slices.Clone(in.Apps)
	slices.Reverse(again.Apps)
	if !reflect.DeepEqual(v, buildFit(again)) {
		t.Error("cycle layout depends on input order")
	}

	// A longer cycle and a chain hanging off it: still every node placed.
	in = fitInput{Workspace: "Hatch", Apps: []fitApp{
		fitOf("a", "A", "ra", shownRunning, false, "b"),
		fitOf("b", "B", "rb", shownRunning, false, "c"),
		fitOf("c", "C", "rc", shownRunning, false, "a", "d"),
		fitOf("d", "D", "rd", shownRunning, false),
	}, Says: map[wireKey]templates.WireSays{
		{Taker: "ra", Giver: "rb"}: saysEmail, {Taker: "rb", Giver: "rc"}: saysEmail,
		{Taker: "rc", Giver: "ra"}: saysEmail, {Taker: "rc", Giver: "rd"}: saysEmail,
	}}
	v = buildFit(in)
	if len(v.Nodes) != 4 || len(edgesOf(v, "uses")) != 4 {
		t.Fatalf("nodes %d, uses %d", len(v.Nodes), len(edgesOf(v, "uses")))
	}
	for _, n := range v.Nodes {
		if n.Col < 2 {
			t.Errorf("%s at column %d", n.Name, n.Col)
		}
	}
	if d, c := fitNodeNamed(v, "D"), fitNodeNamed(v, "C"); d.Col <= c.Col {
		t.Errorf("D (column %d) is not right of C (column %d), which uses it", d.Col, c.Col)
	}
}

func TestWireWordsIndex(t *testing.T) {
	stack := func(says string) *templates.Template {
		return &templates.Template{Kind: templates.KindAppStack, Components: []templates.Component{
			{Name: "mail", Recipe: "listmonk"},
			{Name: "crm", Recipe: "twenty", Wire: map[string]string{"email.api_key": "mail.api_token"},
				Says: map[string]templates.WireSays{"mail": {Uses: says, UsedBy: "sends the email for"}}},
		}}
	}
	got := wireWordsIndex(map[string]*templates.Template{"b-kit": stack("mails through"), "a-kit": stack("sends email through"), "none": {}})
	want := map[wireKey]templates.WireSays{{Taker: "twenty", Giver: "listmonk"}: saysEmail}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("index %v", got)
	}
}

// fitInputOf reads the shown apps only, with the tile's words.
func TestFitInputOf(t *testing.T) {
	e := newInstallEnv(t)
	in := &Install{ID: hex32("a"), Name: "Hatch", InstallID: gwInstallID}
	apps := []gateway.App{
		{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}, Wires: []gateway.AppWire{{From: hex32("2")}}},
		{ID: hex32("2"), Name: "lists", Recipe: "listmonk", State: "sleeping"},
		{ID: hex32("3"), Name: "old", Recipe: "ghost", State: "removed"},
	}
	fi := e.srv.fitInputOf(in, apps, fitReads{Keys: 3, KeysKnown: true, Small: true})
	if fi.Workspace != "Hatch" || fi.Keys != 3 || !fi.KeysKnown || !fi.Small || len(fi.Apps) != 2 {
		t.Fatalf("input %+v", fi)
	}
	a := fi.Apps[0]
	if a.Recipe != "twenty" || a.State != shownRunning || a.Word != "Running" || a.Address != "crm.example.com" || len(a.Wires) != 1 || a.Href == "" {
		t.Errorf("app %+v", a)
	}
	if fi.Apps[1].Word != "Running" {
		t.Errorf("a sleeping app reads %q", fi.Apps[1].Word)
	}
}

// With no links at all, every app stays in the flow, in column 2.
func TestFitNoLinksKeepsEveryApp(t *testing.T) {
	in := fitInput{Workspace: "Hatch", Keys: 1, KeysKnown: true}
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		in.Apps = append(in.Apps, fitOf(n, "App "+n, "r"+n, shownRunning, false))
	}
	v := buildFit(in)
	if len(v.Nodes) != 5 || len(v.Lone) != 0 || v.Note != fitNoteNoLinks {
		t.Fatalf("nodes %d, lone %d, note %q", len(v.Nodes), len(v.Lone), v.Note)
	}
	for _, n := range v.Nodes {
		if n.Col != 2 {
			t.Errorf("%s in column %d", n.Name, n.Col)
		}
	}
	in.Small = true
	if v := buildFit(in); v.MoreLone != 0 || len(v.Nodes) != 5 {
		t.Errorf("small: more %d, nodes %d", v.MoreLone, len(v.Nodes))
	}
}

// An app visitors reach never leaves the flow; only the private apps with
// no link count against the limit.
func TestFitPublicAppsStayInFlow(t *testing.T) {
	in := fiveApps()
	in.Apps = append(in.Apps,
		fitOf("p1", "Public one", "rp1", shownRunning, true), fitOf("p2", "Public two", "rp2", shownRunning, true),
		fitOf("q1", "Quiet one", "rq1", shownRunning, false), fitOf("q2", "Quiet two", "rq2", shownRunning, false),
		fitOf("q3", "Quiet three", "rq3", shownRunning, false))
	v := buildFit(in)
	if len(v.Lone) != 0 || len(v.Nodes) != 10 {
		t.Errorf("three private: lone %d, nodes %d", len(v.Lone), len(v.Nodes))
	}
	in.Apps = append(in.Apps, fitOf("q4", "Quiet four", "rq4", shownRunning, false))
	v = buildFit(in)
	var lone []string
	for _, n := range v.Lone {
		lone = append(lone, n.Name)
	}
	if !slices.Equal(lone, []string{"Quiet four", "Quiet one", "Quiet three", "Quiet two"}) || len(v.Nodes) != 7 {
		t.Errorf("lone %v, nodes %d", lone, len(v.Nodes))
	}
	for _, name := range []string{"Public one", "Public two"} {
		if n := fitNodeNamed(v, name); n == nil || n.Col != 2 {
			t.Errorf("%s not in column 2: %+v", name, n)
		}
	}
	if n := len(edgesOf(v, "visit")); n != 3 {
		t.Errorf("%d visit edges", n)
	}
}

// MCP clients are drawn only when an app in the picture is running.
func TestFitMCPOnlyWithRunningApps(t *testing.T) {
	v := buildFit(fitInput{Workspace: "Hatch", Keys: 2, KeysKnown: true, Apps: []fitApp{
		fitOf("a", "Alpha", "ra", shownSettingUp, false), fitOf("b", "Beta", "rb", shownNeedsInput, false),
	}})
	if len(v.Entries) != 0 || len(edgesOf(v, "mcp")) != 0 || slices.Contains(v.Words, fitWordsMCP) {
		t.Errorf("entries %+v words %q", v.Entries, v.Words)
	}
}

// A long name is clipped to the node; the words keep it whole.
func TestFitClipsLongNames(t *testing.T) {
	long := "A rather long application name"
	v := buildFit(fitInput{Workspace: "Hatch", Apps: []fitApp{fitOf("a", long, "ra", shownRunning, true)}})
	s := v.Nodes[0].Short
	if utf8.RuneCountInString(s) > fitNameMax || !strings.HasSuffix(s, "…") || v.Nodes[0].Name != long {
		t.Errorf("short %q name %q", s, v.Nodes[0].Name)
	}
	if !slices.Contains(v.Words, "Visitors reach "+long+" at a.example.com.") {
		t.Errorf("words %q", v.Words)
	}
	if got := fitClip("listmonk"); got != "listmonk" {
		t.Errorf("short name clipped: %q", got)
	}
}

var fitNumRe = regexp.MustCompile(`-?\d+`)

// 40 apps with chains, a cycle and lone apps: everything inside the view
// box, labels clear of the nodes, the same in any order.
func TestFitManyAppsInsideTheView(t *testing.T) {
	in := fitInput{Workspace: "Hatch", Keys: 3, KeysKnown: true, BuildsCode: true, Repos: []string{"hatch/app07"},
		BuildsFrom: map[string]string{"app07": "hatch/app07"}, Says: map[wireKey]templates.WireSays{}}
	states := []string{shownRunning, shownSettingUp, shownNeedsInput}
	long := templates.WireSays{Uses: strings.Repeat("w", templates.MaxSays), UsedBy: "is used by"}
	for i := range 40 {
		id := fmt.Sprintf("app%02d", i)
		var from []string
		switch {
		case i < 20 && i%4 != 3: // chains of four: 0 uses 1 uses 2 uses 3
			from = []string{fmt.Sprintf("app%02d", i+1)}
		case i == 23: // a cycle with 22
			from = []string{"app22"}
		case i == 22:
			from = []string{"app23", "app19"}
		}
		in.Apps = append(in.Apps, fitOf(id, "App number "+id+" with a long name", "r"+id, states[i%3], i%5 == 0, from...))
		for _, f := range from {
			in.Says[wireKey{Taker: "r" + id, Giver: "r" + f}] = long
		}
	}
	v := buildFit(in)
	inside := func(what string, x, y int) {
		if x < 0 || y < 0 || x > v.W || y > v.H {
			t.Errorf("%s at %d,%d outside %dx%d", what, x, y, v.W, v.H)
		}
	}
	for _, n := range append(slices.Clone(v.Entries), v.Nodes...) {
		inside(n.Name, n.X, n.Y)
		inside(n.Name, n.X+fitNodeW, n.Y+fitNodeH)
		if utf8.RuneCountInString(n.Short) > fitNameMax {
			t.Errorf("%s drawn as %q", n.Name, n.Short)
		}
	}
	for _, e := range v.Edges {
		nums := fitNumRe.FindAllString(e.Path, -1)
		for k := 0; k+1 < len(nums); k += 2 {
			x, _ := strconv.Atoi(nums[k])
			y, _ := strconv.Atoi(nums[k+1])
			inside(e.Kind+" path", x, y)
		}
		inside(e.Kind+" label", e.LX, e.LY)
		if e.Kind == "uses" && !e.Bow {
			// The whole label, MaxSays characters at about 5.5 units
			// each, stays in one gap between columns: from its start
			// (anchor start) or either side of its centre (middle).
			w := templates.MaxSays * 11 / 2
			from, to := e.LX-w/2, e.LX+w/2
			if e.Anchor == "start" {
				from, to = e.LX, e.LX+w
			}
			// Gap k is after column k+2; column 1's gap holds no label.
			gap := (from - fitPad - fitEntryColW) / fitColW
			left, right := fitPad+fitEntryColW+gap*fitColW+fitNodeW, fitPad+fitEntryColW+(gap+1)*fitColW
			if from < left || to > right {
				t.Errorf("%s label %d..%d is outside the gap %d..%d", e.Anchor, from, to, left, right)
			}
		}
	}
	if len(v.Lone) == 0 || len(edgesOf(v, "uses")) == 0 || len(edgesOf(v, "code")) != 1 {
		t.Errorf("lone %d, uses %d, code %d", len(v.Lone), len(edgesOf(v, "uses")), len(edgesOf(v, "code")))
	}
	again := in
	again.Apps = slices.Clone(in.Apps)
	slices.Reverse(again.Apps)
	if !reflect.DeepEqual(v, buildFit(again)) {
		t.Error("layout depends on input order")
	}
	if fmt.Sprintf("%#v", v) != fmt.Sprintf("%#v", buildFit(in)) {
		t.Error("two runs differ")
	}
	if fitColW-fitNodeW < 200 {
		t.Errorf("gap %d is too narrow for a label", fitColW-fitNodeW)
	}
}
