package console

import (
	"html"
	"net/http"
	"net/url"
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
	for _, bad := range []string{`name="csrf"`, "/signout", "/installs/", `class="sidebar"`, "who-email", "@example.test",
		"/credentials", "/team", "<script", " style=", "<form method=\"post\"", "<iframe", "http://"} {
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

// Every tool the shipped manifests give the AI is on its bundle's page,
// with its full name, its right and every input of its schema.
func TestEveryShippedToolOnItsPage(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.83")
	total := 0
	for _, n := range e.srv.catalog.Names() {
		defs, scopes, err := e.srv.bundleToolDefs(n)
		if err != nil {
			t.Fatal(err)
		}
		byName := map[string]docTool{}
		for _, d := range defs {
			byName[d.Name] = d
		}
		body := anon.do("GET", "/marketplace/tools/"+n, nil).Body.String()
		for sc, tools := range scopes {
			for _, tn := range tools {
				d, ok := byName[tn]
				if !ok {
					t.Errorf("%s.%s is in scope %s but has no definition", n, tn, sc)
					continue
				}
				total++
				full := n + "." + tn
				i := strings.Index(body, `data-tool="`+full+`"`)
				if i < 0 {
					t.Errorf("%s is not on the %s page", full, n)
					continue
				}
				art := body[i:]
				art = art[:strings.Index(art, "</article>")]
				if !strings.Contains(art, "<code>"+full+"</code>") || !strings.Contains(body, `id="tool-`+strings.ReplaceAll(full, ".", "-")+`" data-tool="`+full+`"`) {
					t.Errorf("%s: no name or anchor", full)
				}
				if !strings.Contains(art, "&#34;tools/call&#34;") && !strings.Contains(art, "&quot;tools/call&quot;") {
					t.Errorf("%s: no example call", full)
				}
				root := parseSchema(d.InputSchema)
				for prop := range root.Properties {
					if !strings.Contains(art, "<td><code>"+html.EscapeString(prop)+"</code></td>") {
						t.Errorf("%s: input %s is not in its table", full, prop)
					}
				}
			}
		}
	}
	if total < 50 {
		t.Errorf("only %d tools documented", total)
	}
	// The argocd page groups by scope and adds them up.
	body := anon.do("GET", "/marketplace/tools/argocd", nil).Body.String()
	for _, want := range []string{"<strong>11 tools</strong>", "3 read", "8 write", "needs <code>argocd:deploy</code>",
		`href="#tool-argocd-deploy_and_wait"`, `id="tools-argocd-deploy"`, "<code>timeout_seconds</code>", "Internet-facing over HTTPS at <code>argocd.&lt;your domain&gt;</code>",
		"The <code>argo-cd</code> Helm chart", `href="https://github.com/hatch-work/hatchyard#readme"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the argocd page lacks %q", want)
		}
	}
}

// A template's tools are the union of its groups' tools, and each group
// says whether the template's own key holds its right.
func TestTemplatePageToolsAndKey(t *testing.T) {
	e := newEnv(t, "")
	body := e.browser("192.0.2.84").do("GET", "/marketplace/templates/website", nil).Body.String()
	for _, want := range []string{`data-tool="gitea.repo_change_files"`, `data-tool="jenkins.build_wait"`, `data-tool="argocd.deploy_and_wait"`,
		`data-tool="apps.install"`, "What it sets up", `class="map"`, "comes with every workspace", "Building blocks", "Automatic",
		`id="tools-argocd-deploy"`, "template key: yes", "template key: no", "<code>argocd:deploy</code>"} {
		if !strings.Contains(body, want) {
			t.Errorf("the website page lacks %q", want)
		}
	}
	// argocd:admin is not the template key's.
	i := strings.Index(body, `id="tools-argocd-admin"`)
	if i < 0 || !strings.Contains(body[i:i+800], "template key: no") {
		t.Error("argocd admin is not marked as outside the template's key")
	}
	if strings.Contains(body, "already here</text>") {
		t.Error("the public preview claims something is on a stack")
	}
}

func TestCatalogFiltersAndSearch(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.85")
	count := func(body string) int { return strings.Count(body, `class="mkt-card"`) }
	all := anon.do("GET", "/marketplace", nil).Body.String()
	n := count(all)
	if n != len(e.srv.allItems()) || n < 10 {
		t.Fatalf("%d cards", n)
	}
	if !strings.Contains(all, "repeat(auto-fill") && !strings.Contains(all, `class="mkt-grid"`) {
		t.Error("no card grid")
	}
	tools := anon.do("GET", "/marketplace?kind=tools", nil).Body.String()
	if count(tools) != len(e.srv.catalog.Names()) || strings.Contains(tools, `data-kind="apps"`) {
		t.Errorf("kind=tools: %d cards", count(tools))
	}
	pg := anon.do("GET", "/marketplace?q=postgres", nil).Body.String()
	if !strings.Contains(pg, `data-name="postgres"`) || strings.Contains(pg, `data-name="jenkins"`) {
		t.Error("search for postgres")
	}
	ver := anon.do("GET", "/marketplace?verified=1", nil).Body.String()
	if strings.Contains(ver, `data-name="uptime-kuma"`) || !strings.Contains(ver, `data-name="postgres"`) {
		t.Error("verified filter")
	}
	none := anon.do("GET", "/marketplace?q=%3Cscript%3Enothing", nil).Body.String()
	if !strings.Contains(none, "Nothing matches") || strings.Contains(none, "<script>") || !strings.Contains(none, "&lt;script&gt;nothing") {
		t.Error("an empty search is not said plainly and escaped")
	}
	if b := anon.do("GET", "/marketplace?kind=bogus&category=nope", nil).Body.String(); count(b) != n {
		t.Error("unknown filters are not ignored")
	}
}

// guideItem is an item with a "use this when" line and tags.
type guideItem struct{ testTemplate }

func (guideItem) UseWhen() string { return "you want a page up today." }
func (guideItem) Tags() []string  { return []string{"static", "beginner"} }

func TestUseWhenAndTagsShowWhenSet(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.86")
	// Items that say nothing about when to use them draw no line and no
	// tag filter.
	e.srv.templates = []marketItem{testTemplate{e.srv}}
	if b := anon.do("GET", "/marketplace", nil).Body.String(); strings.Contains(b, "Use this when") || strings.Contains(b, `id="f-tag"`) {
		t.Error("an empty use-when or tag list is drawn")
	}
	e.srv.templates = append(e.srv.templates, guideItem{testTemplate{e.srv}})
	b := anon.do("GET", "/marketplace", nil).Body.String()
	for _, want := range []string{"<strong>Use this when</strong> you want a page up today.", `<span class="mkt-tag">static</span>`, `id="f-tag"`, `href="/marketplace?tag=beginner"`} {
		if !strings.Contains(b, want) {
			t.Errorf("the catalog lacks %q", want)
		}
	}
	if b := anon.do("GET", "/marketplace?tag=static", nil).Body.String(); strings.Count(b, `class="mkt-card"`) != 1 {
		t.Error("the tag filter does not filter")
	}
}

// The shipped templates' use_when and tags reach their cards and pages.
func TestShippedTemplatesShowWhenToUseThem(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.90")
	want := "<strong>Use this when</strong> " + e.srv.tmpls["website"].UseWhen
	if b := anon.do("GET", "/marketplace", nil).Body.String(); !strings.Contains(b, want) || !strings.Contains(b, `<span class="mkt-tag">build-step</span>`) {
		t.Errorf("the website card lacks its use_when or tags")
	}
	if b := anon.do("GET", "/marketplace/templates/website", nil).Body.String(); !strings.Contains(b, e.srv.tmpls["website"].UseWhen) {
		t.Error("the website page lacks its use_when")
	}
	b := anon.do("GET", "/marketplace?tag=database", nil).Body.String()
	if !strings.Contains(b, `href="/marketplace/templates/web-app-postgres"`) || strings.Contains(b, `href="/marketplace/templates/website"`) {
		t.Error("the tag filter does not keep only web-app-postgres")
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
