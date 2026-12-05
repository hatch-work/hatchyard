package console

import (
	"strings"
	"testing"
)

// The tab icon is the same for everyone, so it needs no session.
func TestFavicon(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	if err := e.srv.PrepareSetup(); err != nil {
		t.Fatal(err)
	}
	e.addAccount("a@example.test", "password-for-a-1", false)
	anon := e.browser("192.0.2.60")
	signed := e.browser("192.0.2.61")
	signed.mustSignIn("a@example.test", "password-for-a-1")

	rec := anon.do("GET", "/favicon.svg", nil)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/svg+xml" ||
		rec.Header().Get("Cache-Control") != "public, max-age=86400" ||
		rec.Header().Get("Content-Security-Policy") != assetCSP ||
		!strings.Contains(rec.Body.String(), "<svg") {
		t.Fatalf("/favicon.svg: %d %v %q", rec.Code, rec.Header(), rec.Body.String())
	}
	rec = anon.do("GET", "/favicon.ico", nil)
	if rec.Code != 301 || rec.Header().Get("Location") != "/favicon.svg" {
		t.Fatalf("/favicon.ico: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	const link = `<link rel="icon" href="/favicon.svg" type="image/svg+xml">`
	for name, b := range map[string]*browser{"sign-in page": anon, "signed-in page": signed} {
		path := "/signin"
		if b == signed {
			path = "/account"
		}
		if body := b.do("GET", path, nil).Body.String(); !strings.Contains(body, link) {
			t.Errorf("%s has no tab icon link", name)
		}
	}
}
