package console

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// testTemplate is a stand-in stack template, so the marketplace's template
// section and page are exercised before the template format lands.
type testTemplate struct{ s *Server }

func stubTemplate(s *Server) marketItem { return testTemplate{s} }

func (t testTemplate) Kind() string  { return kindTemplate }
func (t testTemplate) Name() string  { return "website" }
func (t testTemplate) Title() string { return "Website" }
func (t testTemplate) Summary() string {
	return "A website with starter code, builds and blue/green deploys."
}
func (t testTemplate) Version() string  { return "1.0.0" }
func (t testTemplate) Category() string { return "web" }
func (t testTemplate) License() string  { return "MIT" }
func (t testTemplate) Homepage() string { return "" }
func (t testTemplate) Verified() bool   { return false }
func (t testTemplate) Listing() *listing.Listing {
	return &listing.Listing{Publisher: listing.Link{Name: "Template Maker"}}
}
func (t testTemplate) AssetPrefix() string { return "" }
func (t testTemplate) Tools() []string {
	return []string{"Commit, fork and deploy through the gateway."}
}
func (t testTemplate) InstallPath(id string) string {
	return "/installs/" + id + "/market/templates/website"
}
func (t testTemplate) Components() []component {
	return []component{
		{Name: "repo", Title: "Starter repository", Role: "repository", Note: "Starter code in your Gitea."},
		{Name: "open-webui", Title: "Open WebUI", Role: "app", Recipe: t.s.recipes["open-webui"]},
		{Name: "postgres", Title: "PostgreSQL", Role: "database", Recipe: t.s.recipes["postgres"]},
	}
}

func TestMarketplaceSectionsInOrder(t *testing.T) {
	e, a, _, id := marketSetup(t)
	e.srv.templates = nil // the empty list first; the shipped ones are in templates_test.go
	body := a.do("GET", "/installs/"+id+"/market", nil).Body.String()
	tpl, blocks, platform := strings.Index(body, ">Templates</h2>"), strings.Index(body, ">Building blocks</h2>"), strings.Index(body, ">Platform</h2>")
	if tpl < 0 || blocks < tpl || platform < blocks {
		t.Fatalf("want Templates, Building blocks, Platform in order (%d, %d, %d)", tpl, blocks, platform)
	}
	if !strings.Contains(body, "No templates yet") {
		t.Error("an empty template list is not said plainly")
	}
	e.srv.templates = []marketItem{stubTemplate(e.srv)}
	body = a.do("GET", "/installs/"+id+"/market", nil).Body.String()
	card := strings.Index(body, `data-template="website"`)
	if card < 0 || card > strings.Index(body, ">Building blocks</h2>") {
		t.Fatal("the template card is not in the Templates section")
	}
	for _, want := range []string{`href="/installs/` + id + `/market/templates/website"`, "by Template Maker", "Sets up Starter repository, Open WebUI, PostgreSQL"} {
		if !strings.Contains(body, want) {
			t.Errorf("the template card lacks %q", want)
		}
	}
}

func TestMarketplaceCardsShowListing(t *testing.T) {
	_, a, _, id := marketSetup(t)
	body := a.do("GET", "/installs/"+id+"/market", nil).Body.String()
	for _, want := range []string{
		`<img class="app-icon" src="/marketplace/assets/uptime-kuma/icon.svg?v=`,
		`<img class="app-icon" src="/marketplace/assets/tools/gitea/icon.svg?v=`,
		"by Hatch Work", `class="badge-verified"`, `href="/installs/` + id + `/market/postgres"`,
		"Logo: the Jenkins project, CC BY-SA 3.0",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the marketplace lacks %q", want)
		}
	}
	// The badge only on postgres's card: the others are not verified yet.
	// No shipped recipe runs as root any more.
	kuma := body[strings.Index(body, `data-app="uptime-kuma"`):]
	kuma = kuma[:strings.Index(kuma, "</article>")]
	if strings.Contains(kuma, "badge-verified") || strings.Contains(body, "Runs as root") {
		t.Errorf("uptime-kuma card: %s", kuma)
	}
	// No image comes from another site.
	if strings.Contains(body, `src="http`) || strings.Contains(body, `src="//`) {
		t.Error("an image is loaded from another site")
	}
}

// An app's page in a workspace says what you get, how it is set up and
// how to install it; what it can reach is in its doc.
func TestAppPageSaysWhatYouGet(t *testing.T) {
	_, a, _, id := marketSetup(t)
	rec := a.do("GET", "/installs/"+id+"/market/open-webui", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"What you get", `href="/installs/` + id + `/market/postgres">PostgreSQL</a>`, // installs with it
		"The PostgreSQL database, for apps that require one.",
		`href="/installs/` + id + `/apps/new?recipe=open-webui">Install Open WebUI</a>`, "None. It offers your AI no tools.",
		`href="` + marketDocsBase + `apps/open-webui.md">Docs</a>`, "At install it asks for a name, a size",
		`href="https://github.com/open-webui/open-webui" rel="noopener noreferrer">Code on GitHub</a>`, // the owner asked for it
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the open-webui page lacks %q", want)
		}
	}
	for _, bad := range []string{"What it can access", "Pinned by digest", "/app/backend/data"} {
		if strings.Contains(body, bad) {
			t.Errorf("the open-webui page still has %q", bad)
		}
	}
	// Postgres: verified, and no fallback line about screenshots.
	body = a.do("GET", "/installs/"+id+"/market/postgres", nil).Body.String()
	if !strings.Contains(body, "badge-verified") || strings.Contains(body, "has no screen of its own") || strings.Contains(body, "No screenshots") {
		t.Error("the postgres page: no badge, or a screenshot hint")
	}
	if rec := a.do("GET", "/installs/"+id+"/market/no-such-app", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown app: %d", rec.Code)
	}
}

func TestTemplatePageListsEveryComponent(t *testing.T) {
	e, a, _, id := marketSetup(t)
	e.srv.templates = nil
	if rec := a.do("GET", "/installs/"+id+"/market/templates/website", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("no templates yet: %d", rec.Code)
	}
	e.srv.templates = []marketItem{stubTemplate(e.srv)}
	body := a.do("GET", "/installs/"+id+"/market/templates/website", nil).Body.String()
	got := between(body, `aria-labelledby="get-h"`, `</section>`)
	for _, want := range []string{"Starter repository", "Starter code in your Gitea.", "Open WebUI", "PostgreSQL"} {
		if !strings.Contains(got, want) {
			t.Errorf("What you get lacks %q", want)
		}
	}
	if !strings.Contains(body, "Commit, fork and deploy through the gateway.") {
		t.Error("the template's tools in words are missing")
	}
	for _, bad := range []string{"Template version", "Pinned by digest", "OpenAI API key"} {
		if strings.Contains(body, bad) {
			t.Errorf("the template page still has %q", bad)
		}
	}
}

func TestMarketplaceAssets(t *testing.T) {
	_, a, _, _ := marketSetup(t)
	anon := a.e.browser("192.0.2.99")
	rec := anon.do("GET", "/marketplace/assets/uptime-kuma/icon.svg", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("icon: %d", rec.Code)
	}
	h := rec.Header()
	if h.Get("Content-Type") != "image/svg+xml" || h.Get("Content-Security-Policy") != assetCSP ||
		!strings.Contains(h.Get("Cache-Control"), "immutable") || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("ETag") == "" {
		t.Errorf("icon headers: %v", h)
	}
	if !strings.HasPrefix(rec.Body.String(), "<svg") {
		t.Error("icon body")
	}
	// Conditional request.
	anon.header.Set("If-None-Match", h.Get("ETag"))
	if rec2 := anon.do("GET", "/marketplace/assets/uptime-kuma/icon.svg", nil); rec2.Code != http.StatusNotModified {
		t.Errorf("If-None-Match: %d", rec2.Code)
	}
	anon.header.Del("If-None-Match")
	if rec := anon.do("GET", "/marketplace/assets/tools/jenkins/icon.svg", nil); rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/svg+xml" {
		t.Errorf("tool icon: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	for _, p := range []string{
		"/marketplace/assets/uptime-kuma/recipe.yaml",
		"/marketplace/assets/uptime-kuma/ASSETS.md",
		"/marketplace/assets/uptime-kuma/..%2Fpostgres%2Frecipe.yaml",
		"/marketplace/assets/uptime-kuma/%2e%2e",
		"/marketplace/assets/../recipes/embed.go",
		"/marketplace/assets/uptime-kuma/../../static/app.css",
		"/marketplace/assets/no-such/icon.svg",
		"/marketplace/assets/tools/gitea/hatchyard.yaml",
		"/marketplace/assets/tools/gitea/values.yaml",
		"/marketplace/assets/tools/nope/icon.svg",
		"/marketplace/assets/tools/gitea/..%2Fjenkins%2Fsecrets.yaml",
		"/marketplace/assets/uptime-kuma/icon.svg/x",
	} {
		// 404, or the mux's redirect to the cleaned path; never a file.
		rec := anon.do("GET", p, nil)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMovedPermanently && rec.Code != http.StatusTemporaryRedirect {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
}

func TestTemplateCardIcon(t *testing.T) {
	_, a, _, id := marketSetup(t)
	body := a.do("GET", "/installs/"+id+"/market", nil).Body.String()
	const prefix = `<img class="app-icon" src="/marketplace/assets/templates/website/icon.svg?v=`
	i := strings.Index(body, prefix)
	if i < 0 {
		t.Fatalf("the website card has no icon")
	}
	src := body[i+len(`<img class="app-icon" src="`):]
	src = src[:strings.Index(src, `"`)]
	rec := a.do("GET", src, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/svg+xml" {
		t.Errorf("icon: status %d, type %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	for _, p := range []string{"/marketplace/assets/templates/website/template.yaml", "/marketplace/assets/templates/nothing/icon.svg"} {
		if rec := a.do("GET", p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: status %d, want 404", p, rec.Code)
		}
	}
}

func TestTemplateCardParts(t *testing.T) {
	_, a, _, id := marketSetup(t)
	body := a.do("GET", "/installs/"+id+"/market", nil).Body.String()
	if want := "Sets up Starter repository, Your website, Gitea, Registry, ArgoCD, Argo Rollouts"; !strings.Contains(body, want) {
		t.Errorf("the website card lacks %q", want)
	}
}

// A recipe that runs as root says so on its card and in its doc. No
// shipped recipe does, so the example uptime-kuma (uid 0) stands in.
func TestRootRecipeSaysSo(t *testing.T) {
	e, a, _, id := marketSetup(t)
	ex, err := recipes.LoadAll(os.DirFS("../recipes/testdata/examples"), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	if !ex["uptime-kuma"].RunsAsRoot() {
		t.Fatal("the example uptime-kuma no longer runs as root")
	}
	e.srv.recipes["uptime-kuma"] = ex["uptime-kuma"]
	body := a.do("GET", "/installs/"+id+"/market", nil).Body.String()
	kuma := body[strings.Index(body, `data-app="uptime-kuma"`):]
	kuma = kuma[:strings.Index(kuma, "</article>")]
	if !strings.Contains(kuma, "Runs as root") {
		t.Errorf("root uptime-kuma card: %s", kuma)
	}
	it, _ := e.srv.marketItemAny(kindApp, "uptime-kuma")
	doc := e.srv.marketDoc(it)
	for _, want := range []string{"runs as root", "Not verified. Part of it runs as root"} {
		if !strings.Contains(doc, want) {
			t.Errorf("the root uptime-kuma doc lacks %q", want)
		}
	}
}
