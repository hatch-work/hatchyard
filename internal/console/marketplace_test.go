package console

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/listing"
)

// publicPaths are one page of each kind, and the catalog.
var publicPaths = []string{"/marketplace", "/marketplace/templates/website", "/marketplace/templates/web-app-postgres",
	"/marketplace/apps/open-webui", "/marketplace/apps/postgres", "/marketplace/tools/argocd", "/marketplace/tools/gitea", "/marketplace/tools/rollouts"}

// The marketplace is open to anyone, in the public site's frame, with the
// console's security headers and nothing about any session in it.
func TestPublicMarketplaceSignedOut(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	anon := e.browser("192.0.2.80")
	for _, p := range publicPaths {
		rec := anon.do("GET", p, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("signed out GET %s: %d", p, rec.Code)
		}
		h := rec.Header()
		if h.Get("Content-Security-Policy") != wantCSP || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s: headers %v", p, h)
		}
		if h.Get("Cache-Control") != "public, max-age=300" || !strings.Contains(h.Get("Vary"), "Cookie") {
			t.Errorf("%s: Cache-Control %q Vary %q", p, h.Get("Cache-Control"), h.Get("Vary"))
		}
		body := rec.Body.String()
		for _, want := range []string{`<body class="site">`, `class="site-head"`, `class="site-foot"`, "Create account", `<meta name="description"`,
			`<link rel="canonical" href="` + testPublicURL + strings.SplitN(p, "?", 2)[0] + `">`, `<meta property="og:title"`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q", p, want)
			}
		}
		checkNoSessionContent(t, p, body)
	}
}

// checkNoSessionContent fails when a page shows anything that depends on
// who asks: an account, a CSRF token, a stack, a sign-out form, a team.
func checkNoSessionContent(t *testing.T, name, body string) {
	t.Helper()
	lower := strings.ToLower(strings.ReplaceAll(body, `xmlns="http://www.w3.org/2000/svg"`, ""))
	if !allowedScriptTag(body) {
		t.Errorf("%s: the public page has a script other than the first-party scripts", name)
	}
	for _, bad := range []string{`name="csrf"`, "/signout", "/installs/", `class="sidebar"`, "who-email", "@example.test",
		"/credentials", "/team", " style=", "<form method=\"post\"", "<iframe", "http://"} {
		if strings.Contains(lower, strings.ToLower(bad)) {
			t.Errorf("%s: the public page has %q", name, bad)
		}
	}
}

// Someone signed in sees the same listing inside the console, never cached
// for anyone else.
func TestPublicMarketplaceSignedIn(t *testing.T) {
	_, a, _, id := marketSetup(t)
	for _, p := range publicPaths {
		rec := a.do("GET", p, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("signed in GET %s: %d", p, rec.Code)
		}
		if rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Header().Get("Vary"), "Cookie") {
			t.Errorf("%s: Cache-Control %q Vary %q", p, rec.Header().Get("Cache-Control"), rec.Header().Get("Vary"))
		}
		body := rec.Body.String()
		if !strings.Contains(body, `class="sidebar"`) || strings.Contains(body, `class="site-head"`) {
			t.Errorf("%s is not drawn inside the console", p)
		}
	}
	body := a.do("GET", "/marketplace/apps/postgres", nil).Body.String()
	if !strings.Contains(body, `href="/marketplace/apps/postgres/import"`) {
		t.Error("the signed-in listing does not import")
	}
	// One stack: import goes straight to its install flow.
	rec := a.do("GET", "/marketplace/apps/postgres/import", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/installs/"+id+"/apps/new?recipe=postgres" {
		t.Errorf("import: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = a.do("GET", "/marketplace/templates/website/import", nil)
	if rec.Header().Get("Location") != "/installs/"+id+"/market/templates/website/install" {
		t.Errorf("template import: %q", rec.Header().Get("Location"))
	}
	if rec := a.do("GET", "/marketplace/tools/nope/import", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown import: %d", rec.Code)
	}
}

// Signed out, Import is sign-in with the listing to come back to, and
// sign-in goes back there afterwards.
func TestImportSignsInAndComesBack(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("bo@example.test", "a long test password", false)
	anon := e.browser("192.0.2.81")
	body := anon.do("GET", "/marketplace/tools/argocd", nil).Body.String()
	if !strings.Contains(body, `href="/signin?next=%2fmarketplace%2ftools%2fargocd"`) {
		t.Fatalf("the Import link does not sign in with next")
	}
	rec := anon.do("GET", "/marketplace/tools/argocd/import", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/signin?next=%2Fmarketplace%2Ftools%2Fargocd" {
		t.Fatalf("signed-out import: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	form := anon.do("GET", "/signin?next=%2Fmarketplace%2Ftools%2Fargocd", nil).Body.String()
	if !strings.Contains(form, `name="next" value="/marketplace/tools/argocd"`) {
		t.Fatal("the sign-in form does not carry next")
	}
	tok := anon.csrf("/signin")
	rec = anon.do("POST", "/signin", url.Values{"csrf": {tok}, "email": {"bo@example.test"}, "password": {"a long test password"}, "next": {"/marketplace/tools/argocd"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/marketplace/tools/argocd" {
		t.Fatalf("sign in with next: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	// A next that leaves the console is dropped.
	b := e.browser("192.0.2.82")
	for _, bad := range []string{"https://evil.example/", "//evil.example/x", "/\\evil.example", "javascript:alert(1)", "/a\r\nSet-Cookie: x=1"} {
		tok := b.csrf("/signin")
		rec := b.do("POST", "/signin", url.Values{"csrf": {tok}, "email": {"bo@example.test"}, "password": {"a long test password"}, "next": {bad}})
		if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || loc != "/" {
			t.Errorf("next %q: %d %q", bad, rec.Code, loc)
		}
		b.do("POST", "/signout", url.Values{"csrf": {b.csrf("/account")}})
	}
}

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"/marketplace/tools/argocd":    "/marketplace/tools/argocd",
		"/marketplace?kind=apps&q=db":  "/marketplace?kind=apps&q=db",
		"/":                            "/",
		"":                             "",
		"marketplace":                  "",
		"//evil.example":               "",
		"/\\evil.example":              "",
		"/x\\y":                        "",
		"https://evil.example/":        "",
		"http:/evil":                   "",
		"javascript:alert(1)":          "",
		"/a\r\nLocation: x":            "",
		"/a\x00":                       "",
		"/signin":                      "",
		"/signout":                     "",
		"/" + strings.Repeat("a", 600): "",
	} {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

// Every tool the shipped manifests give the AI is on its bundle's page: its
// full name as plain text and a one-line description, inside a closed group.
// The inputs and example calls are in the item's doc, not on the page.
func TestEveryShippedToolOnItsPage(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.83")
	total := 0
	for _, n := range e.srv.catalog.Names() {
		_, scopes, err := e.srv.bundleToolDefs(n)
		if err != nil {
			t.Fatal(err)
		}
		body := anon.do("GET", "/marketplace/tools/"+n, nil).Body.String()
		if strings.Contains(body, "<details class=\"mkt-group\" open") {
			t.Errorf("%s: a tool group is open on arrival", n)
		}
		for _, tools := range scopes {
			for _, tn := range tools {
				total++
				full := n + "." + tn
				i := strings.Index(body, `data-tool="`+full+`"`)
				if i < 0 {
					t.Errorf("%s is not on the %s page", full, n)
					continue
				}
				row := body[i:]
				row = row[:strings.Index(row, "</li>")]
				if !strings.Contains(row, `<span class="mkt-tool-name">`+full+`</span>`) {
					t.Errorf("%s: its name is not plain text: %s", full, row)
				}
				for _, bad := range []string{"<code>", "<a ", "<table", "tools/call"} {
					if strings.Contains(row, bad) {
						t.Errorf("%s: the row has %q", full, bad)
					}
				}
			}
		}
	}
	if total < 50 {
		t.Errorf("only %d tools listed", total)
	}
	// The argocd page adds them up in one line, one closed group per right.
	body := anon.do("GET", "/marketplace/tools/argocd", nil).Body.String()
	for _, want := range []string{"11 tools: 3 read, 8 write", `<details class="mkt-group">`, `<span class="mkt-count">`} {
		if !strings.Contains(body, want) {
			t.Errorf("the argocd page lacks %q", want)
		}
	}
	for _, bad := range []string{"needs <code>", `href="#tool-`, "<code>timeout_seconds</code>", "Helm chart", "#readme", "Your AI reaches these"} {
		if strings.Contains(body, bad) {
			t.Errorf("the argocd page still has %q", bad)
		}
	}
}

// A template's tools are the union of its groups' tools, listed compactly,
// with no word about the template's own key: that is in the doc.
func TestTemplatePageToolsAndKey(t *testing.T) {
	e := newEnv(t, "")
	body := e.browser("192.0.2.84").do("GET", "/marketplace/templates/website", nil).Body.String()
	for _, want := range []string{`data-tool="gitea.repo_change_files"`, `data-tool="jenkins.build_wait"`, `data-tool="argocd.deploy_and_wait"`,
		`data-tool="apps.install"`, "What it sets up", `class="map"`, "comes with every workspace", "What you get", "Automatic",
		"Missing platform tools are installed first."} {
		if !strings.Contains(body, want) {
			t.Errorf("the website page lacks %q", want)
		}
	}
	for _, bad := range []string{"template key", "Least privilege", "<code>argocd:deploy</code>"} {
		if strings.Contains(body, bad) {
			t.Errorf("the website page still has %q", bad)
		}
	}
	if strings.Contains(body, "already here</text>") {
		t.Error("the public preview claims something is on a stack")
	}
}

// Every item page has exactly one way back: the breadcrumb on the public
// listing, signed in or out, and a link to the workspace's marketplace on
// a workspace's own listing.
func TestItemPageHasWayBack(t *testing.T) {
	_, a, _, id := marketSetup(t)
	anon := a.e.browser("192.0.2.91")
	crumbs := func(kind, label, title string) string {
		return `<nav class="crumbs" aria-label="Breadcrumb"><ol><li><a href="/marketplace">Marketplace</a></li><li><a href="/marketplace?kind=` + kind + `">` + label +
			`</a></li><li><span aria-current="page">` + title + `</span></li></ol></nav>`
	}
	stackBack := `<a class="back mkt-back" href="/installs/` + id + `/market"><span aria-hidden="true">&larr;</span> Home box marketplace</a>`
	for _, tc := range []struct {
		name  string
		b     *browser
		path  string
		want  string
		stack bool
	}{
		{"signed in", a, "/marketplace/templates/web-app-postgres", crumbs("templates", "Templates", "Web app with a database"), false},
		{"signed out", anon, "/marketplace/templates/web-app-postgres", crumbs("templates", "Templates", "Web app with a database"), false},
		{"signed out tool", anon, "/marketplace/tools/gitea", crumbs("tools", "Platform tools", "Gitea"), false},
		{"signed in app", a, "/marketplace/apps/postgres", crumbs("apps", "Apps", "PostgreSQL"), false},
		{"stack", a, "/installs/" + id + "/market/templates/web-app-postgres", stackBack, true},
		{"stack app", a, "/installs/" + id + "/market/postgres", stackBack, true},
	} {
		body := tc.b.do("GET", tc.path, nil).Body.String()
		if !strings.Contains(body, tc.want) {
			t.Errorf("%s %s: no way back %q", tc.name, tc.path, tc.want)
		}
		backs, trails := strings.Count(body, `class="back`), strings.Count(body, `aria-label="Breadcrumb"`)
		if tc.stack && (backs != 1 || trails != 0) || !tc.stack && (backs != 0 || trails != 1) {
			t.Errorf("%s %s: %d back links and %d breadcrumbs, want exactly one way back", tc.name, tc.path, backs, trails)
		}
	}
}

// Signed out, the action card asks to sign in or create an account; there
// is no Import button to press first.
func TestItemPageSignedOutAsksToSignIn(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.92")
	for _, tc := range []struct{ path, kind string }{
		{"/marketplace/templates/web-app-postgres", "template"}, {"/marketplace/apps/postgres", "app"}, {"/marketplace/tools/gitea", "platform tool"},
	} {
		body := anon.do("GET", tc.path, nil).Body.String()
		card := between(body, `<section class="mkt-import"`, `</section>`)
		next := `/signin?next=` + strings.ToLower(url.QueryEscape(tc.path))
		for _, want := range []string{">Use this " + tc.kind + "</h2>", "Sign in or create a free account, then pick a workspace and Hatchyard sets it up.",
			`href="` + next + `">Sign in</a>`, `href="/#create-account">Create account</a>`} {
			if !strings.Contains(card, want) {
				t.Errorf("%s: the action card lacks %q: %s", tc.path, want, card)
			}
		}
		if strings.Contains(body, ">Import</a>") || strings.Contains(body, "/import\"") {
			t.Errorf("%s: a signed-out page offers Import", tc.path)
		}
	}
}

// The page says enough to get started and leaves the rest to the doc.
func TestItemPageIsShort(t *testing.T) {
	e := newEnv(t, "")
	body := e.browser("192.0.2.93").do("GET", "/marketplace/templates/web-app-postgres", nil).Body.String()
	for _, bad := range []string{"What it can access", "Security", "Example call", "Prefer to run it yourself", "<table", "template key"} {
		if strings.Contains(body, bad) {
			t.Errorf("the page still has %q", bad)
		}
	}
	// The item itself, without the site's frame (whose footer links the
	// project's source code): no source link, no extra characters, no code
	// styling, no pills but Verified and read/write.
	// The stack map is the same canvas the Map page draws, so it is left out.
	item := between(body, `<div class="mkt-item"`, `</main>`)
	if m := between(item, `<section class="mkt-band"`, `</section>`); m != "" {
		item = strings.Replace(item, m, "", 1)
	}
	for _, bad := range []string{"Source code", "On this page", "No screenshots", "Template version", "Use this when", "pill", "·", "<code>", "mono"} {
		if strings.Contains(item, bad) {
			t.Errorf("the item still has %q", bad)
		}
	}
	doc := `href="` + marketDocsBase + `templates/web-app-postgres.md"`
	if !strings.Contains(body, doc) || !strings.Contains(body, ">Docs</a>") {
		t.Errorf("the page lacks the Docs link %s", doc)
	}
	for _, want := range []string{"What you get", "Setup", "Tools your AI gets", "What it sets up"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	setup := between(body, `aria-labelledby="setup-h">`, `</section>`)
	if n := strings.Count(setup, "<li"); n == 0 || n > 3 {
		t.Errorf("setup has %d lines, want 1 to 3: %s", n, setup)
	}
}

// The catalog has two sections: Templates, where it opens, and Building
// blocks (apps and platform tools, with those as a filter inside it). The
// old kind addresses still work; a search with no section asks everything.
func TestCatalogFiltersAndSearch(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.85")
	count := func(body string) int { return strings.Count(body, `class="mkt-card"`) }
	kinds := func(body string) map[string]int {
		out := map[string]int{}
		for _, k := range []string{"templates", "apps", "tools"} {
			out[k] = strings.Count(body, `class="mkt-card" data-kind="`+k+`"`)
		}
		return out
	}
	home := anon.do("GET", "/marketplace", nil).Body.String()
	if k := kinds(home); k["templates"] != len(e.srv.templates) || k["apps"]+k["tools"] != 0 || k["templates"] < 2 {
		t.Fatalf("/marketplace does not open on Templates: %v", k)
	}
	if !strings.Contains(home, `id="mkt-results-h">Templates</h2>`) || !strings.Contains(home, `class="mkt-grid"`) {
		t.Error("no Templates heading or card grid")
	}
	rail := between(home, `aria-labelledby="f-kind"`, `</nav>`)
	if !strings.Contains(rail, "<span>Templates</span>") || !strings.Contains(rail, "<span>Building blocks</span>") || strings.Contains(rail, "Everything") ||
		strings.Contains(rail, "mkt-facets-sub") {
		t.Errorf("the Kind list is not Templates and Building blocks alone: %s", rail)
	}
	if b := anon.do("GET", "/marketplace?kind=templates", nil).Body.String(); count(b) != len(e.srv.templates) {
		t.Error("kind=templates")
	}
	blocks := anon.do("GET", "/marketplace?kind=blocks", nil).Body.String()
	if k := kinds(blocks); k["templates"] != 0 || k["apps"] != len(e.srv.recipeNames) || k["tools"] != len(e.srv.catalog.Names()) {
		t.Errorf("kind=blocks: %v", k)
	}
	sub := between(blocks, `class="mkt-facets mkt-facets-sub"`, `</ul>`)
	for _, want := range []string{`href="/marketplace?kind=apps"`, `href="/marketplace?kind=tools"`, "<span>Apps</span>", "<span>Platform tools</span>"} {
		if !strings.Contains(sub, want) {
			t.Errorf("the Building blocks filter lacks %q", want)
		}
	}
	// Building blocks itself is the all view: no "All building blocks" row,
	// and the sub-filter sits inside its row.
	kindRail := between(blocks, `aria-labelledby="f-kind"`, `</nav>`)
	if strings.Contains(kindRail, "All building blocks") || strings.Count(kindRail, `aria-current="true"`) != 1 ||
		!strings.Contains(kindRail, `href="/marketplace?kind=blocks" aria-current="true"><span>Building blocks</span>`) ||
		strings.Index(kindRail, "mkt-facets-sub") < strings.Index(kindRail, "<span>Building blocks</span>") || !strings.Contains(kindRail, "</ul></li>") {
		t.Errorf("the Building blocks rail: %s", kindRail)
	}
	appsRail := between(anon.do("GET", "/marketplace?kind=apps", nil).Body.String(), `aria-labelledby="f-kind"`, `</nav>`)
	if strings.Count(appsRail, `aria-current="true"`) != 1 || !strings.Contains(appsRail, `href="/marketplace?kind=apps" aria-current="true"><span>Apps</span>`) {
		t.Errorf("on Apps, Apps alone is current: %s", appsRail)
	}
	tools := anon.do("GET", "/marketplace?kind=tools", nil).Body.String()
	if k := kinds(tools); k["tools"] != len(e.srv.catalog.Names()) || k["apps"]+k["templates"] != 0 || !strings.Contains(tools, `id="mkt-results-h">Building blocks</h2>`) {
		t.Errorf("kind=tools: %v", k)
	}
	if k := kinds(anon.do("GET", "/marketplace?kind=apps", nil).Body.String()); k["apps"] != len(e.srv.recipeNames) || k["tools"]+k["templates"] != 0 {
		t.Errorf("kind=apps: %v", k)
	}
	pg := anon.do("GET", "/marketplace?q=postgres", nil).Body.String()
	if !strings.Contains(pg, `data-name="postgres"`) || !strings.Contains(pg, `data-name="web-app-postgres"`) || strings.Contains(pg, `data-name="jenkins"`) {
		t.Error("a search for postgres does not search everything")
	}
	ver := anon.do("GET", "/marketplace?kind=blocks&verified=1", nil).Body.String()
	if strings.Contains(ver, `data-name="uptime-kuma"`) || !strings.Contains(ver, `data-name="postgres"`) {
		t.Error("verified filter")
	}
	none := anon.do("GET", "/marketplace?q=%3Cscript%3Enothing", nil).Body.String()
	if !strings.Contains(none, "Nothing matches") || strings.Contains(none, "<script>") || !strings.Contains(none, "&lt;script&gt;nothing") {
		t.Error("an empty search is not said plainly and escaped")
	}
	if b := anon.do("GET", "/marketplace?kind=bogus&category=nope&tag=x", nil).Body.String(); count(b) != len(e.srv.templates) {
		t.Error("unknown filters are not ignored")
	}
}

// guideItem is an item with a "use this when" line and tags.
type guideItem struct{ testTemplate }

func (guideItem) UseWhen() string { return "you want a page up today." }
func (guideItem) Tags() []string  { return []string{"static", "beginner"} }

// A card says what it is and no more: icon, title, publisher, the badge, a
// short summary and one footer line. Use-when and tags are only searched.
func TestCatalogCardsAreShort(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.86")
	e.srv.templates = append(e.srv.templates, guideItem{testTemplate{e.srv}})
	for _, p := range []string{"/marketplace", "/marketplace?kind=blocks"} {
		b := anon.do("GET", p, nil).Body.String()
		for _, bad := range []string{"Use this when", "mkt-tag", `id="f-tag"`, "?tag=", "Runs as root", "AI tools", `class="version"`, "Self-host instructions", "pill"} {
			if strings.Contains(b, bad) {
				t.Errorf("%s still has %q", p, bad)
			}
		}
	}
	b := anon.do("GET", "/marketplace", nil).Body.String()
	card := between(b, `data-name="web-app-postgres"`, `</article>`)
	for _, want := range []string{"by Hatch Work", "badge-verified", `class="mkt-card-sum"`, `<p class="mkt-card-foot">Template · sets up 8 parts</p>`} {
		if !strings.Contains(card, want) {
			t.Errorf("the web-app-postgres card lacks %q: %s", want, card)
		}
	}
	b = anon.do("GET", "/marketplace?kind=blocks", nil).Body.String()
	if !strings.Contains(between(b, `data-name="postgres"`, `</article>`), `<p class="mkt-card-foot">App</p>`) ||
		!strings.Contains(between(b, `data-name="gitea"`, `</article>`), `<p class="mkt-card-foot">Platform tool</p>`) {
		t.Error("a building block's footer does not say what it is")
	}
	// Use-when and tags are still searched.
	if b := anon.do("GET", "/marketplace?q=beginner", nil).Body.String(); strings.Count(b, `class="mkt-card"`) != 1 {
		t.Error("a search does not find a tag")
	}
}

func TestRobots(t *testing.T) {
	e := newEnv(t, "")
	rec := e.browser("192.0.2.87").do("GET", "/robots.txt", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Allow: /marketplace") || !strings.Contains(body, "Disallow: /\n") {
		t.Errorf("robots.txt: %d %q", rec.Code, body)
	}
	home := e.browser("192.0.2.88").do("GET", "/", nil).Body.String()
	if !strings.Contains(home, `href="/marketplace"`) {
		t.Error("the homepage does not link the marketplace")
	}
}

// Manifest text is escaped: a listing cannot put markup on the page.
func TestMarketplaceEscapesManifestText(t *testing.T) {
	e := newEnv(t, "")
	evil := evilTemplate{testTemplate{e.srv}}
	e.srv.templates = []marketItem{evil}
	body := e.browser("192.0.2.89").do("GET", "/marketplace/templates/website", nil).Body.String()
	if strings.Contains(body, "<b>bold</b>") || !strings.Contains(body, "&lt;b&gt;bold&lt;/b&gt;") {
		t.Error("manifest text is not escaped")
	}
}

type evilTemplate struct{ testTemplate }

func (evilTemplate) Summary() string { return "<b>bold</b>" }
func (evilTemplate) Listing() *listing.Listing {
	return &listing.Listing{Publisher: listing.Link{Name: "<i>x</i>", URL: "javascript:alert(1)"}}
}

// emptyIconRe is an icon box with nothing in it: no image and no letter.
var emptyIconRe = regexp.MustCompile(`<span class="app-icon[^"]*"[^>]*>\s*</span>`)

// No card or page draws an empty icon box: an item without an icon shows
// its initial, and every icon it links is served.
func TestNoEmptyIconBox(t *testing.T) {
	_, a, _, id := marketSetup(t)
	anon := a.e.browser("192.0.2.94")
	pages := []string{"/marketplace", "/marketplace?kind=blocks", "/marketplace?kind=apps", "/marketplace?kind=tools"}
	for _, it := range a.e.srv.allItems() {
		pages = append(pages, publicHref(it))
	}
	srcRe := regexp.MustCompile(`<img class="app-icon[^"]*" src="([^"]+)"`)
	seen := map[string]bool{}
	check := func(b *browser, p string) {
		body := b.do("GET", p, nil).Body.String()
		if m := emptyIconRe.FindString(body); m != "" {
			t.Errorf("%s has an empty icon box: %s", p, m)
		}
		for _, m := range srcRe.FindAllStringSubmatch(body, -1) {
			src := html.UnescapeString(m[1])
			if seen[src] {
				continue
			}
			seen[src] = true
			if rec := anon.do("GET", src, nil); rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/svg+xml" || rec.Body.Len() == 0 {
				t.Errorf("%s: icon %s: %d %s", p, src, rec.Code, rec.Header().Get("Content-Type"))
			}
		}
	}
	for _, p := range pages {
		check(anon, p)
	}
	for _, p := range []string{"/installs/" + id + "/market", "/installs/" + id + "/market/templates/website", "/installs/" + id + "/market/open-webui"} {
		check(a, p)
	}
	// The template's own parts have no icon: they show their initial.
	body := anon.do("GET", "/marketplace/templates/web-app-postgres", nil).Body.String()
	if !strings.Contains(body, `<span class="app-icon app-icon-letter" aria-hidden="true">S</span>`) {
		t.Error("the starter repository has no initial tile")
	}
	if iconInitial("argocd") != "A" || iconInitial("  9lives") != "9" || iconInitial("") != "?" {
		t.Error("iconInitial")
	}
}

// A template's "What you get" keeps its own parts apart from the building
// blocks it uses, and each building block links to its own page.
func TestTemplatePageListsBuildingBlocks(t *testing.T) {
	_, a, _, id := marketSetup(t)
	anon := a.e.browser("192.0.2.95")
	body := anon.do("GET", "/marketplace/templates/web-app-postgres", nil).Body.String()
	parts := between(body, `data-group="parts"`, `</ul>`)
	blocks := between(body, `data-group="blocks"`, `</ul>`)
	if !strings.Contains(body, ">Parts of this template</h3>") || !strings.Contains(body, ">Building blocks</h3>") {
		t.Fatal("no Parts of this template or Building blocks heading")
	}
	for _, want := range []string{"<strong>Starter repository</strong>", "<strong>Your app</strong>"} {
		if !strings.Contains(parts, want) {
			t.Errorf("the template's parts lack %q", want)
		}
	}
	if strings.Contains(parts, "<a ") {
		t.Error("a part of the template links away as if it were a building block")
	}
	for _, want := range []string{`href="/marketplace/apps/postgres">PostgreSQL</a>`, `href="/marketplace/tools/gitea">Gitea</a>`,
		`href="/marketplace/tools/jenkins">Jenkins</a>`, `href="/marketplace/tools/argocd">ArgoCD</a>`, `href="/marketplace/tools/rollouts">Argo Rollouts</a>`} {
		if !strings.Contains(blocks, want) {
			t.Errorf("the building blocks lack %q", want)
		}
	}
	// Inside a workspace they link to the workspace's own marketplace.
	body = a.do("GET", "/installs/"+id+"/market/templates/web-app-postgres", nil).Body.String()
	blocks = between(body, `data-group="blocks"`, `</ul>`)
	for _, want := range []string{`href="/installs/` + id + `/market/postgres">PostgreSQL</a>`, `href="/installs/` + id + `/market#tool-gitea">Gitea</a>`} {
		if !strings.Contains(blocks, want) {
			t.Errorf("in a workspace, the building blocks lack %q", want)
		}
	}
	if !strings.Contains(a.do("GET", "/installs/"+id+"/market", nil).Body.String(), `id="tool-gitea"`) {
		t.Error("the workspace marketplace has no #tool-gitea to land on")
	}
}

// A template's map carries the template's short notes on its boxes and a
// README note that links to the template's doc, with no legend or long
// hint, and the same parts as a list for narrow screens.
func TestTemplateMapNotesAndReadme(t *testing.T) {
	_, a, _, id := marketSetup(t)
	anon := a.e.browser("192.0.2.96")
	for _, b := range []struct {
		br   *browser
		path string
	}{{anon, "/marketplace/templates/web-app-postgres"}, {a, "/installs/" + id + "/market/templates/web-app-postgres"}} {
		body := b.br.do("GET", b.path, nil).Body.String()
		band := between(body, `<section class="mkt-band"`, `</section>`)
		svg := between(band, `<svg class="map"`, `</svg>`)
		for _, want := range []string{`<text class="map-memo"`, ">your code lives here</text>", ">builds every push</text>", ">releases blue/green</text>", ">your data</text>",
			`<a class="map-readme" href="` + marketDocsBase + `templates/web-app-postgres.md"`, ">README</text>"} {
			if !strings.Contains(svg, want) {
				t.Errorf("%s: the map lacks %q", b.path, want)
			}
		}
		for _, bad := range []string{"map-legend", "The gateway your AI connects to", "what Install adds", "<script", " style="} {
			if strings.Contains(band, bad) {
				t.Errorf("%s: the map still has %q", b.path, bad)
			}
		}
		list := between(band, `<ul class="map-alt">`, `</ul>`)
		if !strings.Contains(list, "<strong>Gitea</strong><span class=\"muted\">your code lives here</span>") || !strings.Contains(list, `>README</a>`) {
			t.Errorf("%s: no list of the parts for narrow screens: %s", b.path, list)
		}
	}
	// The Map page keeps its legend and has no README.
	body := a.do("GET", "/installs/"+id+"/map", nil).Body.String()
	if strings.Contains(body, "map-readme") || strings.Contains(body, "map-alt") {
		t.Error("the Map page draws a template's notes")
	}
}

// Every platform tool drawn on a template's map is one of its building
// blocks, is counted on its card and is in its doc; every box reads the
// same, with no leftover kind label.
func TestTemplateMapAndPartsAgree(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.97")
	boxRe := regexp.MustCompile(`<g class="map-node map-node-platform">\s*<title>[^<]*</title>\s*<rect[^>]*/>\s*<text class="map-name"[^>]*>([^<]+)</text>`)
	catalog := anon.do("GET", "/marketplace", nil).Body.String()
	for _, it := range e.srv.templates {
		ti := it.(templateItem)
		if ti.t.AppStack() {
			continue // ready-made apps only: no platform tools on its map
		}
		body := anon.do("GET", publicHref(it), nil).Body.String()
		svg := between(body, `<svg class="map"`, `</svg>`)
		blocks := between(body, `data-group="blocks"`, `</ul>`)
		doc := e.srv.marketDoc(it)
		boxes := boxRe.FindAllStringSubmatch(svg, -1)
		if len(boxes) == 0 {
			t.Fatalf("%s: no platform boxes found on the map", it.Name())
		}
		for _, b := range boxes {
			name := html.UnescapeString(b[1])
			if !strings.Contains(blocks, ">"+name+"</a>") {
				t.Errorf("%s: %s is on the map but not in Building blocks", it.Name(), name)
			}
			if !strings.Contains(doc, "["+name+"](../tools/") {
				t.Errorf("%s: %s is on the map but not in the doc", it.Name(), name)
			}
		}
		parts := len(ti.Components()) + len(boxes)
		card := between(catalog, `data-name="`+it.Name()+`"`, `</article>`)
		if !strings.Contains(card, fmt.Sprintf("Template · sets up %d parts", parts)) {
			t.Errorf("%s: the card does not count %d parts: %s", it.Name(), parts, card)
		}
		if strings.Contains(svg, "PLATFORM ·") || strings.Contains(svg, "SERVICE ·") || strings.Contains(svg, "APP ·") {
			t.Errorf("%s: a box still has a kind label", it.Name())
		}
		if !strings.Contains(svg, ">stores your built images</text>") {
			t.Errorf("%s: the registry has no note", it.Name())
		}
	}
}

// One part is "1 part".
func TestCardSaysOnePart(t *testing.T) {
	e := newEnv(t, "")
	e.srv.templates = []marketItem{testTemplate{e.srv}}
	b := e.browser("192.0.2.98").do("GET", "/marketplace", nil).Body.String()
	if strings.Contains(b, "sets up 1 parts") {
		t.Error("the card says 1 parts")
	}
	if got := plainCount(1, "part", "parts"); got != "1 part" {
		t.Errorf("plainCount(1) = %q", got)
	}
}

// The template's map is not one image: its README note is a link a screen
// reader and the keyboard can reach, and the lines are hidden from readers.
// The workspace Map page keeps its single labelled image.
func TestTemplateMapReadmeIsReachable(t *testing.T) {
	_, a, _, id := marketSetup(t)
	body := a.e.browser("192.0.2.99").do("GET", "/marketplace/templates/website", nil).Body.String()
	svg := between(body, `<svg class="map"`, `>`)
	if strings.Contains(svg, `role="img"`) || !strings.Contains(svg, `aria-label="What the`) {
		t.Errorf("the template map is still one image, or lost its label: %s", svg)
	}
	if !strings.Contains(body, `<g class="map-edges" aria-hidden="true">`) || !strings.Contains(body, `<g class="map-tags" aria-hidden="true">`) {
		t.Error("the map's lines are read out")
	}
	readme := between(body, `<a class="map-readme"`, `>`)
	if strings.Contains(readme, "aria-hidden") || strings.Contains(readme, "tabindex") {
		t.Errorf("the README link cannot be reached: %s", readme)
	}
	m := a.do("GET", "/installs/"+id+"/map", nil).Body.String()
	if !strings.Contains(between(m, `<svg class="map"`, `>`), `role="img"`) {
		t.Error("the Map page's diagram is no longer one labelled image")
	}
}

// An empty search with no section clears the search; inside a section it
// shows the whole section.
func TestEmptySearchWayOut(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.100")
	b := anon.do("GET", "/marketplace?q=zzzz", nil).Body.String()
	if !strings.Contains(b, `href="/marketplace">Clear the search</a>`) || strings.Contains(b, "Show everything here") {
		t.Error("an empty search with no section does not offer to clear it")
	}
	b = anon.do("GET", "/marketplace?q=zzzz&kind=tools", nil).Body.String()
	if !strings.Contains(b, `href="/marketplace?kind=tools">Show everything here</a>`) {
		t.Error("an empty search in a section does not offer the whole section")
	}
}
