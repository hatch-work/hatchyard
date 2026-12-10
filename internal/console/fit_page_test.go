package console

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// threeApps gives the fake gateway three shown apps with no wires: crm
// running at its own domain, blog waiting on its setup, stats setting up.
func threeApps(f *appTeam) {
	f.g.mu.Lock()
	defer f.g.mu.Unlock()
	f.g.apps = []gateway.App{
		{ID: hex32("1"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}},
		{ID: hex32("2"), Name: "blog", Recipe: "ghost", State: "needs-setup", Message: "Create the owner account."},
		{ID: hex32("3"), Name: "stats", Recipe: "umami", State: "installing"},
	}
	f.g.keys = []gateway.Key{{Name: "anas-laptop", Grants: []string{"apps:read"}}, {Name: "ci", Grants: []string{"apps:read"}}}
}

// linkedApps gives the fake gateway a recorded wire with words: crm (a
// Twenty) takes a value from lists (a listmonk).
func linkedApps(f *appTeam) {
	threeApps(f)
	f.g.mu.Lock()
	f.g.apps[0].Wires = []gateway.AppWire{{To: "settings.email_key", From: hex32("4"), Value: "api_token"}}
	f.g.apps = append(f.g.apps, gateway.App{ID: hex32("4"), Name: "lists", Recipe: "listmonk", State: "running"})
	f.g.mu.Unlock()
	f.e.srv.wireWords = map[wireKey]templates.WireSays{{Taker: "twenty", Giver: "listmonk"}: {Uses: "sends email through", UsedBy: "sends the email for"}}
}

func TestFitViewOnAppsPage(t *testing.T) {
	f := newAppTeam(t)
	threeApps(f)
	rec := f.dev.do("GET", "/installs/"+f.devIn+"/apps?view=fit", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("fit view: %d", rec.Code)
	}
	assertCustomerPage(t, "fit", body, "How it fits together", "List", "left to right by flow",
		"Every app in Boss box, left to right by flow. Anything you add to Boss box shows here.",
		"Visitors", "MCP clients", "Your apps don't use each other yet.",
		"Running", "Setting up", "Needs your input", "Uses (arrow points to the app used)", "Visitors reach it", "MCP clients call its tools",
		"How it is laid out", "The same, in words", "Visitors reach crm at crm.example.com.")
	if strings.Contains(body, "style=") {
		t.Error("inline style")
	}
	svg := between(body, `<svg class="fit"`, `</svg>`)
	if svg == "" {
		t.Fatal("no picture")
	}
	for _, gone := range []string{"Gateway", "PostgreSQL", "Gitea"} {
		if strings.Contains(svg, gone) {
			t.Errorf("the picture draws %q", gone)
		}
	}
	for _, want := range []string{`role="img"`, `aria-labelledby="fit-title"`, `<title id="fit-title">`, `viewBox="0 0 `,
		`class="e-visit"`, `class="e-mcp"`, `href="/installs/` + f.devIn + `/apps/` + hex32("1") + `" aria-label="Open crm"`,
		">crm.example.com</text>", ">Running</text>", ">Setting up</text>", ">Needs your input</text>"} {
		if !strings.Contains(svg, want) {
			t.Errorf("the picture lacks %s", want)
		}
	}
	if strings.Contains(svg, "<rect") {
		t.Error("the picture draws boxes")
	}
	// The view switch: two links, the chosen one marked.
	sw := between(body, `class="viewsw"`, `</nav>`)
	if !strings.Contains(sw, `href="/installs/`+f.devIn+`/apps?view=list"`) || !strings.Contains(sw, `href="/installs/`+f.devIn+`/apps?view=fit#fit"`) {
		t.Errorf("the view switch: %s", sw)
	}
	if !strings.Contains(body, `<div class="fit-pic" tabindex="0" role="region" aria-label="How it fits together, scrolls sideways">`) {
		t.Error("the picture's scroll area is not a labelled region the keyboard can reach")
	}
	if !regexp.MustCompile(`<a[^>]*aria-current="page"[^>]*>How it fits together</a>`).MatchString(sw) {
		t.Errorf("the fit view is not the chosen one: %s", sw)
	}
	// The narrow-width list holds every app with its address.
	list := between(body, `<ol class="fit-list"`, `</ol>`)
	for _, want := range []string{"crm", "blog", "stats", "crm.example.com", "Address soon", "Private until its setup is done"} {
		if !strings.Contains(list, want) {
			t.Errorf("the narrow list lacks %q", want)
		}
	}
	assertOrder(t, body, `id="fit"`, `<svg class="fit"`, "Your apps don&#39;t use each other yet.", `class="fkey"`, `class="fitabout"`, "How it is laid out", "The same, in words")
}

// The list view is still the default, with the switch on List.
func TestAppsListViewSwitch(t *testing.T) {
	f := newAppTeam(t)
	threeApps(f)
	for _, p := range []string{"/apps", "/apps?view=list", "/apps?view=other"} {
		body := f.dev.do("GET", "/installs/"+f.devIn+p, nil).Body.String()
		sw := between(body, `class="viewsw"`, `</nav>`)
		if !regexp.MustCompile(`<a[^>]*aria-current="page"[^>]*>List</a>`).MatchString(sw) {
			t.Errorf("%s: List is not the chosen view: %s", p, sw)
		}
		if strings.Contains(body, `<svg class="fit"`) {
			t.Errorf("%s draws the picture", p)
		}
	}
}

// A recorded wire with words is drawn: a line with an arrow and its label,
// the sentence in words and "Uses …" in the narrow list.
func TestFitViewDrawsLinks(t *testing.T) {
	f := newAppTeam(t)
	linkedApps(f)
	body := f.dev.do("GET", "/installs/"+f.devIn+"/apps?view=fit", nil).Body.String()
	assertCustomerPage(t, "fit", body, "crm sends email through lists.", "Uses lists")
	svg := between(body, `<svg class="fit"`, `</svg>`)
	for _, want := range []string{`<path class="e-uses"`, `marker-end="url(#fit-arrow)"`, `<marker id="fit-arrow"`,
		`text-anchor="start">sends email through</text>`} {
		if !strings.Contains(svg, want) {
			t.Errorf("the picture lacks %s", want)
		}
	}
	if strings.Contains(body, "Your apps don&#39;t use each other yet.") {
		t.Error("the no-links sentence shows with a link")
	}
}

func TestMapRedirects(t *testing.T) {
	f := newAppTeam(t)
	rec := f.dev.do("GET", "/installs/"+f.devIn+"/map", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/installs/"+f.devIn+"/apps?view=fit#fit" {
		t.Fatal(rec.Code, rec.Header())
	}
	if rec := f.dev.do("GET", "/map", nil); rec.Code != http.StatusSeeOther {
		t.Fatal(rec.Code)
	}
}

// The Overview ends its main column with the small picture: no addresses,
// a link to the full one, in its own live region.
func TestOverviewHasSmallFit(t *testing.T) {
	f := newAppTeam(t)
	threeApps(f)
	body := f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "How it fits together",
		"Left to right by flow: visitors and MCP clients, the apps they reach, then the apps those use.", "See the full picture")
	if !strings.Contains(body, `href="/installs/`+f.devIn+`/apps?view=fit#fit"`) {
		t.Error("no link to the full picture")
	}
	assertOrder(t, body, `id="h-calls"`, `id="h-fit"`, `data-live id="fit"`, `<svg class="fit"`, `class="rail"`)
	if strings.Contains(body, `class="fit-pic" tabindex`) {
		t.Error("the Overview's small picture is a scroll region")
	}
	svg := between(body, `<svg class="fit"`, `</svg>`)
	if svg == "" || strings.Contains(svg, "crm.example.com") {
		t.Errorf("the small picture: %s", svg)
	}
	if strings.Contains(body, "style=") {
		t.Error("inline style")
	}
}

// More than three private apps with no link leave the small picture, and
// the Overview counts them.
func TestOverviewCountsAppsOnTheirOwn(t *testing.T) {
	f := newAppTeam(t)
	linkedApps(f)
	f.g.mu.Lock()
	for i, n := range []string{"wiki", "files", "chat", "plan"} {
		f.g.apps = append(f.g.apps, gateway.App{ID: hex32(string(rune('5' + i))), Name: n, Recipe: "uptime-kuma", State: "running"})
	}
	f.g.mu.Unlock()
	body := f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String()
	assertCustomerPage(t, "overview", body, "6 more apps work on their own")
	if svg := between(body, `<svg class="fit"`, `</svg>`); strings.Contains(svg, ">wiki<") {
		t.Error("the small picture draws an app on its own")
	}
	full := f.dev.do("GET", "/installs/"+f.devIn+"/apps?view=fit", nil).Body.String()
	assertCustomerPage(t, "fit", full, "On their own", "wiki", "plan")
}

// An app that uses one app to its right has its link's label at the start
// of the line, level with itself; two links into one app from the same
// row would otherwise put two labels on one spot.
func TestFitLabelAtLineStart(t *testing.T) {
	v := buildFit(fiveApps())
	for _, e := range edgesOf(v, "uses") {
		if e.Anchor != "start" {
			t.Errorf("label %q is anchored %q", e.Label, e.Anchor)
		}
	}
	// Website's line climbs to Umami: its label sits under the line.
	site := fitNodeNamed(v, "Website")
	for _, e := range edgesOf(v, "uses") {
		if strings.HasPrefix(e.Path, "M "+strconv.Itoa(site.X+fitNodeW)+" "+strconv.Itoa(site.Y+fitMarkMid)+" ") && e.LY != site.Y+fitMarkMid+fitLabelDown {
			t.Errorf("Website's label at y %d, want under its line", e.LY)
		}
	}
	twenty := fitNodeNamed(v, "Twenty")
	for _, e := range edgesOf(v, "uses") {
		if e.Label == "sends email through" && (e.LX != twenty.X+fitNodeW+fitLabelIn || e.LY != twenty.Y+fitMarkMid-fitLabelUp) {
			t.Errorf("Twenty's label at %d,%d", e.LX, e.LY)
		}
	}
	// Two links out of one app keep their labels in the middle.
	in := fiveApps()
	in.Apps[1].Wires = append(in.Apps[1].Wires, gateway.AppWire{From: "stats", To: "settings.k"})
	in.Says[wireKey{Taker: "twenty", Giver: "umami"}] = saysVisits
	two := buildFit(in)
	tw := fitNodeNamed(two, "Twenty")
	from, n := "M "+strconv.Itoa(tw.X+fitNodeW)+" "+strconv.Itoa(tw.Y+fitMarkMid)+" ", 0
	for _, e := range edgesOf(two, "uses") {
		if strings.HasPrefix(e.Path, from) {
			n++
			if e.Anchor != "middle" {
				t.Errorf("a label of two links out of Twenty is anchored %q", e.Anchor)
			}
		}
	}
	if n != 2 {
		t.Errorf("%d links out of Twenty, want 2", n)
	}
}

// The Apps page reads no API keys only to count them: its MCP clients
// entry has no count. The Overview, which reads them anyway, counts them,
// and says no number when they cannot be read.
func TestFitKeyCountOnlyWhenKnown(t *testing.T) {
	f := newAppTeam(t)
	threeApps(f)
	f.g.mu.Lock()
	f.g.paths = nil
	f.g.mu.Unlock()
	body := f.dev.do("GET", "/installs/"+f.devIn+"/apps?view=fit", nil).Body.String()
	if strings.Contains(body, "MCP clients ·") || strings.Contains(body, "API key") {
		t.Error("the Apps page counts the API keys")
	}
	f.g.mu.Lock()
	for _, p := range f.g.paths {
		if strings.Contains(p, "/api/keys") {
			t.Errorf("the fit view reads %s", p)
		}
	}
	f.g.mu.Unlock()
	fit := func() string {
		return between(f.dev.do("GET", "/installs/"+f.devIn, nil).Body.String(), `data-live id="fit"`, `</ol>`)
	}
	if got := fit(); !strings.Contains(got, "MCP clients · 2 API keys") {
		t.Errorf("the Overview does not count the keys: %s", got)
	}
	f.g.mu.Lock()
	f.g.keysFail = http.StatusBadGateway
	f.g.mu.Unlock()
	got := fit()
	if !strings.Contains(got, "<b>MCP clients</b>") || strings.Contains(got, "API key") {
		t.Errorf("unknown keys are counted: %s", got)
	}
}

// The entries' lines are buses: one trunk per entry left of column 2, a
// straight stub into each column-2 app, and a later app gets only a short
// stub with the entry's small mark.
func TestFitEntryBuses(t *testing.T) {
	v := buildFit(fiveApps())
	col2 := fitPad + fitEntryColW
	trunks := map[string]map[string]bool{"visit": {}, "mcp": {}}
	for _, e := range v.Edges {
		if e.Kind != "visit" && e.Kind != "mcp" {
			continue
		}
		nums := fitNumRe.FindAllString(e.Path, -1)
		if strings.Contains(e.Path, "C") {
			t.Errorf("%s line is a curve: %s", e.Kind, e.Path)
		}
		switch len(nums) {
		case 8: // entry, trunk top, trunk bottom, app
			if nums[2] != nums[4] || nums[6] != strconv.Itoa(col2) || nums[5] != nums[7] || nums[1] != nums[3] {
				t.Errorf("%s bus %s", e.Kind, e.Path)
			}
			trunks[e.Kind][nums[2]] = true
		case 4: // a short stub into a later column
			if nums[1] != nums[3] {
				t.Errorf("%s stub %s", e.Kind, e.Path)
			}
		default:
			t.Errorf("%s line %s", e.Kind, e.Path)
		}
	}
	if len(trunks["visit"]) != 1 || len(trunks["mcp"]) != 1 || !trunks["visit"][strconv.Itoa(col2-fitTrunkVisit)] || !trunks["mcp"][strconv.Itoa(col2-fitTrunkMCP)] {
		t.Errorf("trunks %v", trunks)
	}
	if n := fitNodeNamed(v, "listmonk"); n == nil || !n.MCPIn || n.VisitIn {
		t.Errorf("listmonk, running in column 3: %+v", n)
	}
	if n := fitNodeNamed(v, "Website"); n.MCPIn || n.VisitIn {
		t.Error("a column-2 app is drawn with a short stub")
	}
}

// The Apps page's picture is never shrunk (it scrolls); the Overview's
// small one scales to fit its column.
func TestFitCSSSizes(t *testing.T) {
	b, _ := templateFS.ReadFile("templates/app.css")
	css := string(b)
	for _, rule := range []string{
		".fit-pic { overflow-x: auto;",
		"svg.fit { display: block; max-width: none;",
		".fit-small svg.fit { max-width: 100%; height: auto; }",
	} {
		if !strings.Contains(css, rule) {
			t.Errorf("app.css lacks %q", rule)
		}
	}
}
