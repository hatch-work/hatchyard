package console

import (
	"net/http"
	"strings"
	"testing"
)

func TestAbusePageWithEmail(t *testing.T) {
	e := newEnvWith(t, "", func(c *Config) { c.AbuseEmail = "abuse@example.com" })
	b := e.browser("192.0.2.93")
	rec := b.do("GET", "/abuse", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /abuse: %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("content type %q", ct)
	}
	if len(b.cookies) != 0 {
		t.Errorf("the page set %d cookies", len(b.cookies))
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<a href="mailto:abuse@example.com">abuse@example.com</a>`,
		"Phishing", "Malware", "Spam", "Copyright",
		"full address", "Screenshots", "headers",
		"We aim to review every report within two working days.",
		"suspend the workspace",
		"Do not send passwords",
		`href="/.well-known/security.txt"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if strings.Contains(body, "isn't set up") {
		t.Error("the page says reporting is not set up, but it is")
	}
}

func TestAbusePageWithoutEmail(t *testing.T) {
	e := newEnv(t, "")
	rec := e.browser("192.0.2.94").do("GET", "/abuse", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /abuse without an address: %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Abuse reporting isn't set up on this console yet.") {
		t.Error("the page does not say reporting is not set up")
	}
	for _, gone := range []string{"mailto:", `href="/.well-known/security.txt"`} {
		if strings.Contains(body, gone) {
			t.Errorf("the page has %q with no address set", gone)
		}
	}
}

// The address is escaped in the link and the text. Config refuses an
// address with markup in it; this sets one directly to check the template.
func TestAbusePageEscapesEmail(t *testing.T) {
	e := newEnv(t, "")
	e.srv.abuseEmail = `a"b<x>@example.com`
	body := e.browser("192.0.2.95").do("GET", "/abuse", nil).Body.String()
	if strings.Contains(body, `a"b<x>`) || strings.Contains(body, "<x>") {
		t.Fatal("the address is not escaped")
	}
	if !strings.Contains(body, `href="mailto:a%22b%3cx%3e@example.com"`) || !strings.Contains(body, "a&#34;b&lt;x&gt;@example.com") {
		t.Errorf("escaped address not found in:\n%s", body)
	}
}

func TestAbusePageHead(t *testing.T) {
	e := newEnvWith(t, "", func(c *Config) { c.AbuseEmail = "abuse@example.com" })
	rec := e.browser("192.0.2.96").do("HEAD", "/abuse", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD /abuse: %d", rec.Code)
	}
}

func TestAbusePageNoInlineStyleOrScript(t *testing.T) {
	for _, email := range []string{"abuse@example.com", ""} {
		e := newEnvWith(t, "", func(c *Config) { c.AbuseEmail = email })
		body := e.browser("192.0.2.97").do("GET", "/abuse", nil).Body.String()
		for _, bad := range []string{"style=", "<style", "<script", "onclick", "onload", "onerror", "javascript:"} {
			if strings.Contains(body, bad) {
				t.Errorf("%q: the page has %s", email, bad)
			}
		}
	}
}

// The footer links to /abuse on the public pages that have it.
func TestFooterLinksAbuse(t *testing.T) {
	e := newEnvWith(t, "", func(c *Config) { c.AbuseEmail = "abuse@example.com" })
	b := e.browser("192.0.2.98")
	for _, path := range []string{"/", "/marketplace", "/abuse"} {
		body := b.do("GET", path, nil).Body.String()
		i := strings.Index(body, `<footer class="site-foot">`)
		if i < 0 {
			t.Errorf("%s: no site footer", path)
			continue
		}
		if !strings.Contains(body[i:], `<a href="/abuse">Abuse</a>`) {
			t.Errorf("%s: the footer has no Abuse link", path)
		}
	}
}

// Signed in, the page is the same public page: no account, no session data.
func TestAbusePageShowsNoAccount(t *testing.T) {
	e := newEnvWith(t, "", func(c *Config) { c.AbuseEmail = "abuse@example.com" })
	e.addAccount("member@example.test", "a long enough password", false)
	b := e.browser("192.0.2.99")
	b.mustSignIn("member@example.test", "a long enough password")
	rec := b.do("GET", "/abuse", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("signed in: %d", rec.Code)
	}
	body := rec.Body.String()
	for _, gone := range []string{"member@example.test", `name="csrf"`, "/signout", "sidebar"} {
		if strings.Contains(body, gone) {
			t.Errorf("signed in, the page shows %q", gone)
		}
	}
}
