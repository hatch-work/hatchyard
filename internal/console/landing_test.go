package console

import (
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/bundles"
)

func TestHomepageSignedOut(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	anon := e.browser("192.0.2.70")
	rec := anon.do("GET", "/", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("signed out GET /: status %d, want 200", rec.Code)
	}
	checkHeaders(t, "signed out GET /", rec.Header(), false)
	if got := rec.Header().Get("Content-Security-Policy"); got != wantCSP {
		t.Fatalf("the homepage changed the CSP: %q", got)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<body class="site">`,
		"<title>" + landingTitle + " · Hatchyard</title>",
		`<meta name="description" content="`,
		`<meta property="og:title" content="` + landingTitle + ` · Hatchyard">`,
		`<meta property="og:description" content="`,
		`href="/signin"`,         // sign in
		`href="#create-account"`, // create an account: accounts are by invite
		`id="create-account"`,
		"invite",
		`href="https://github.com/hatch-work/hatchyard"`,
		// The hero's story is in the page as text, not only in the motion.
		`id="diagram-caption"`,
		"deploy_and_wait",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the homepage lacks %q", want)
		}
	}
	lower := strings.ToLower(body)
	for _, bad := range []string{"<script", "<img", "<form", "<iframe", "http://", "fonts.googleapis", "ai-powered"} {
		if strings.Contains(lower, bad) {
			t.Errorf("the homepage has %q", bad)
		}
	}
	// Nothing on it is about anyone in particular.
	if strings.Contains(body, "admin@example.test") || strings.Contains(body, "/signout") {
		t.Error("the signed-out homepage shows account details")
	}
	// The sign-in page it links to is there, and still works signed out.
	if rec := anon.do("GET", "/signin", nil); rec.Code != http.StatusOK {
		t.Fatalf("GET /signin: %d", rec.Code)
	}
}

func TestHomepageSignedInIsTheDashboard(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	e.addAccount("a@example.test", "password-for-a-1", false)
	b := e.browser("192.0.2.71")
	b.mustSignIn("a@example.test", "password-for-a-1")
	rec := b.do("GET", "/", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("signed in GET /: status %d, want 200", rec.Code)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != wantCSP {
		t.Fatalf("signed in GET /: CSP %q", got)
	}
	body := rec.Body.String()
	if strings.Contains(body, `<body class="site">`) || strings.Contains(body, `id="create-account"`) {
		t.Fatal("a signed-in visitor got the public homepage")
	}
	if !strings.Contains(body, `action="/signout"`) {
		t.Fatal("signed in GET / is not the dashboard: it has no sign-out form")
	}
}

// Pages other than the homepage keep their plain head: no description for
// pages that are not meant to be found.
func TestOnlyHomepageHasDescription(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	anon := e.browser("192.0.2.72")
	if body := anon.do("GET", "/signin", nil).Body.String(); strings.Contains(body, `name="description"`) || strings.Contains(body, "og:title") {
		t.Fatal("the sign-in page has the homepage's description")
	}
}

// The hero animation stops for anyone who asks for less motion: the
// stylesheet turns every animation in the diagram off.
func TestHomepageRespectsReducedMotion(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	rec := e.browser("192.0.2.73").do("GET", "/static/app.css", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /static/app.css: %d", rec.Code)
	}
	css := rec.Body.String()
	i := strings.Index(css, "@media (prefers-reduced-motion: reduce)")
	if i < 0 {
		t.Fatal("app.css has no prefers-reduced-motion: reduce query")
	}
	if !strings.Contains(css[i:], ".site-diagram *, .site-diagram *::before { animation: none !important; }") {
		t.Fatal("the reduced-motion query does not stop the hero animation")
	}
	if !strings.Contains(css, "@keyframes site-") {
		t.Fatal("app.css has no hero keyframes")
	}
}

// See it work shows the demo video, served by the console itself in a box
// its own shape, only when the video is built into the binary.
func TestLandingDemoOnlyWithVideo(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	body := e.browser("192.0.2.71").do("GET", "/", nil).Body.String()
	has := strings.Contains(body, `id="demo"`)
	if has != hasDemoVideo() {
		t.Fatalf("demo section shown=%v, video built in=%v", has, hasDemoVideo())
	}
	if has {
		for _, want := range []string{
			`<video src="/static/hatchyard-demo.webm" poster="/static/hatchyard-demo.jpg"`,
			`width="1280" height="720" muted autoplay loop playsinline`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("demo section lacks %s", want)
			}
		}
	}
}

// sectionOf is the HTML of the homepage section with the given id.
func sectionOf(t *testing.T, body, id string) string {
	t.Helper()
	start := strings.Index(body, `id="`+id+`"`)
	if start < 0 {
		t.Errorf("the homepage has no %s section", id)
		return ""
	}
	end := strings.Index(body[start:], "</section>")
	if end < 0 {
		t.Fatalf("section %s is not closed", id)
	}
	return body[start : start+end]
}

// Every section but See it work has its own small animation, each with its
// story in text for screen readers and its drawing hidden from them.
func TestHomepageSectionAnimations(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	b := e.browser("192.0.2.74")
	body := b.do("GET", "/", nil).Body.String()
	for _, sec := range []struct{ id, anim string }{
		{"templates", "site-anim-tpl"},
		{"server", "site-anim-server"},
		{"ai", "site-ai"},
		{"safety", "site-anim-backup"},
		{"teams", "site-anim-team"},
		{"create-account", "site-anim-invite"},
	} {
		s := sectionOf(t, body, sec.id)
		if !strings.Contains(s, `<figure class="site-anim `+sec.anim+`" aria-labelledby="cap-`) {
			t.Errorf("section %s has no %s animation", sec.id, sec.anim)
		}
		if !strings.Contains(s, `aria-hidden="true"`) || !strings.Contains(s, `<figcaption id="cap-`) || !strings.Contains(s, `class="sr-only"`) {
			t.Errorf("section %s: the drawing is not hidden from screen readers, or its story is not in text", sec.id)
		}
	}
	if hasDemoVideo() && strings.Contains(sectionOf(t, body, "demo"), "site-anim") {
		t.Error("See it work has the video; it should not have an animation too")
	}

	css := b.do("GET", "/static/app.css", nil).Body.String()
	i := strings.Index(css, "@media (prefers-reduced-motion: reduce)")
	if i < 0 || !strings.Contains(css[i:], ".site-anim *, .site-anim *::before, .site-anim *::after { animation: none !important; }") {
		t.Fatal("the reduced-motion query does not stop the section animations")
	}
	// Every step class the page uses has its keyframes.
	for _, m := range regexp.MustCompile(`site-(?:in|out|lit|dim|gx|gy)-\d+`).FindAllString(body, -1) {
		if !strings.Contains(css, "@keyframes "+m+" ") {
			t.Errorf("app.css has no keyframes for %s", m)
		}
	}
}

// The owner's second round: the Open source section is gone and its
// message lives with hosting, backups say nothing about how often, and the
// team picture shows people.
func TestHomepageRoundTwo(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	body := e.browser("192.0.2.76").do("GET", "/", nil).Body.String()
	if strings.Contains(body, `id="source"`) || strings.Contains(body, `href="#source"`) || strings.Contains(body, "site-anim-git") {
		t.Error("the Open source section is still on the homepage")
	}
	server := sectionOf(t, body, "server")
	for _, want := range []string{"Free to self-host", "Install Hatchyard on your own machine. All the code is public.", `href="https://github.com/hatch-work/hatchyard"`} {
		if !strings.Contains(server, want) {
			t.Errorf("the server section lacks %q", want)
		}
	}
	// The footer keeps its link to the code.
	if foot := body[strings.Index(body, "<footer"):]; !strings.Contains(foot, `href="https://github.com/hatch-work/hatchyard"`) {
		t.Error("the footer lost its source link")
	}
	safety := strings.ToLower(sectionOf(t, body, "safety"))
	if strings.Contains(safety, "hour") || regexp.MustCompile(`\d\d:\d\d`).MatchString(safety) {
		t.Error("the backups section says how often backups run")
	}
	if !strings.Contains(safety, "backup, then upgrade") {
		t.Error("the backups picture lost its upgrade marker")
	}
	teams := sectionOf(t, body, "teams")
	for _, want := range []string{"Maya Chen", "Admin", "Sam Ortiz", "Developer", "Priya N.", "Contributor", "access ends in 30 days", "site-countdown", "90 days"} {
		if !strings.Contains(teams, want) {
			t.Errorf("the teams section lacks %q", want)
		}
	}
}

// The hero's background wave: a layer of small symbols, hidden from screen
// readers and the pointer, a reasonable number of them, moving only
// opacity and transform, and still for anyone who asks for less motion.
func TestHomepageBackgroundWave(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	b := e.browser("192.0.2.77")
	body := b.do("GET", "/", nil).Body.String()
	start := strings.Index(body, `<section class="site-hero"`)
	if start < 0 {
		t.Fatal("the homepage has no hero")
	}
	hero := body[start : start+strings.Index(body[start:], "</section>")]
	if !strings.Contains(hero, `<div class="site-wave" aria-hidden="true">`) {
		t.Fatal("the hero has no background layer hidden from screen readers")
	}
	n := strings.Count(hero, `class="site-wave-g `)
	if n < 60 || n > 250 {
		t.Errorf("the background has %d symbols, want 60 to 250", n)
	}
	for _, m := range regexp.MustCompile(`<use href="#(site-g-[a-z]+)"/>`).FindAllStringSubmatch(hero, -1) {
		if !strings.Contains(hero, `<symbol id="`+m[1]+`"`) {
			t.Errorf("the background uses %s, which is not defined", m[1])
		}
	}

	css := b.do("GET", "/static/app.css", nil).Body.String()
	for _, m := range regexp.MustCompile(`site-wave-r\d+`).FindAllString(hero, -1) {
		if !strings.Contains(css, "."+m+" { animation-delay:") {
			t.Errorf("app.css has no delay for %s", m)
		}
	}
	i := strings.Index(css, ".site-wave {")
	if i < 0 {
		t.Fatal("app.css has no .site-wave rule")
	}
	if rule := css[i : i+strings.Index(css[i:], "}")]; !strings.Contains(rule, "pointer-events: none") {
		t.Error("the background layer takes the pointer")
	}
	for _, name := range []string{"site-wave", "site-wave-soft"} {
		i := strings.Index(css, "@keyframes "+name+" {")
		if i < 0 {
			t.Fatalf("app.css has no keyframes %s", name)
		}
		block := css[i : i+strings.Index(css[i:], "\n}")]
		for _, prop := range regexp.MustCompile(`([a-z-]+):`).FindAllStringSubmatch(block, -1) {
			if prop[1] != "opacity" && prop[1] != "transform" {
				t.Errorf("keyframes %s animate %s; only opacity and transform should move", name, prop[1])
			}
		}
	}
	i = strings.Index(css, "@media (prefers-reduced-motion: reduce)")
	if i < 0 || !strings.Contains(css[i:i+strings.Index(css[i:], "\n}")], ".site-wave * { animation: none !important; }") {
		t.Error("the reduced-motion query does not stop the background wave")
	}
}

// The gateway picture names real tools: every name it shows, and every call
// it sends, is in a bundle manifest's scopes.
func TestHomepageAIToolsAreReal(t *testing.T) {
	known := map[string]bool{}
	dirs, err := fs.ReadDir(bundles.FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		data, err := fs.ReadFile(bundles.FS, d.Name()+"/hatchyard.yaml")
		if err != nil {
			continue
		}
		var m struct {
			Scopes map[string][]string `yaml:"scopes"`
		}
		if err := yaml.Unmarshal(data, &m); err != nil {
			t.Fatalf("%s: %v", d.Name(), err)
		}
		for _, tools := range m.Scopes {
			for _, tool := range tools {
				known[tool] = true
			}
		}
	}
	if len(known) == 0 {
		t.Fatal("no tools found in the bundle manifests")
	}

	e := newEnv(t, "admin@example.test")
	body := e.browser("192.0.2.75").do("GET", "/", nil).Body.String()
	start := strings.Index(body, `<figure class="site-anim site-ai"`)
	if start < 0 {
		t.Fatal("the homepage has no gateway picture")
	}
	fig := body[start : start+strings.Index(body[start:], "</figure>")]
	shown := regexp.MustCompile(`<code>([a-z0-9_]+)</code>`).FindAllStringSubmatch(fig, -1)
	if len(shown) < 6 {
		t.Fatalf("the gateway picture shows %d tool names, want at least 2 for each of 3 tools", len(shown))
	}
	for _, s := range shown {
		if !known[s[1]] {
			t.Errorf("the gateway picture shows %q, which no bundle manifest lists", s[1])
		}
	}
	calls := regexp.MustCompile(`<span class="site-ai-k site-ai-c\d">([a-z0-9_]+) <b>`).FindAllStringSubmatch(fig, -1)
	if len(calls) != 3 {
		t.Fatalf("the gateway picture sends %d calls, want 3", len(calls))
	}
	for _, c := range calls {
		if !known[c[1]] {
			t.Errorf("the gateway picture calls %q, which no bundle manifest lists", c[1])
		}
	}
	for _, want := range []string{"Gitea", "Jenkins", "Argo CD", "Your apps", "key: only the rights you grant", `id="cap-ai"`, "deploy_and_wait"} {
		if !strings.Contains(fig, want) {
			t.Errorf("the gateway picture lacks %q", want)
		}
	}
}

// The homepage names the shipped templates from the templates themselves,
// each linked to its public marketplace page, so the line cannot go stale.
func TestHomepageListsTheShippedTemplates(t *testing.T) {
	e := newEnv(t, "")
	body := e.browser("192.0.2.91").do("GET", "/", nil).Body.String()
	if strings.Contains(body, "Two today") {
		t.Error("the homepage still has the hand-written template line")
	}
	want := "Today: "
	for i, it := range e.srv.templates {
		if i > 0 {
			want += ", "
		}
		want += `<a href="` + publicHref(it) + `">` + it.Title() + `</a>`
	}
	want += "."
	if len(e.srv.templates) < 2 || !strings.Contains(body, want) {
		t.Errorf("the homepage lacks %q", want)
	}
	if !strings.Contains(body, `<a href="/marketplace/templates/website">Website with a build</a>`) {
		t.Error("the website template is not linked by its title")
	}
}

// The redesign's words: pricing comes from the billing catalogue, and the
// page uses the customer words only.
func TestHomepagePricingAndWords(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	body := e.browser("192.0.2.78").do("GET", "/", nil).Body.String()
	pricing := sectionOf(t, body, "pricing")
	for _, want := range []string{"Standard", "$19", "$190", "Plus", "$49", "$490", "Enterprise", "Talk to us", "Paid up front"} {
		if !strings.Contains(pricing, want) {
			t.Errorf("the pricing section lacks %q", want)
		}
	}
	for _, p := range billingPlans {
		for _, line := range p.Lines {
			if !strings.Contains(pricing, line) {
				t.Errorf("the pricing section lacks %s's line %q", p.Name, line)
			}
		}
	}
	// Sizes, CPU and memory are only ever named for Enterprise, never as numbers.
	if regexp.MustCompile(`(?i)\d+\s*(gb|mb|vcpu)\b`).MatchString(body) {
		t.Error("the homepage shows a size")
	}
	lower := strings.ToLower(body)
	for _, bad := range []string{"droplet", "bundle", "sleeping", "digitalocean"} {
		if strings.Contains(lower, bad) {
			t.Errorf("the homepage says %q", bad)
		}
	}
	if regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b`).MatchString(body) {
		t.Error("the homepage shows an IP address")
	}
	if !strings.Contains(body, `href="#pricing"`) && !strings.Contains(body, `href="/#pricing"`) {
		t.Error("the navigation does not link to pricing")
	}
}
