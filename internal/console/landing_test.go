package console

import (
	"net/http"
	"strings"
	"testing"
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
