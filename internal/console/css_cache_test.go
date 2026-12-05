package console

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// Pages link the stylesheet by a hash of its bytes, and only that address
// may be cached for long, so a new build never shows with an old stylesheet.
func TestStylesheetAddressChangesWithItsBytes(t *testing.T) {
	e := newEnv(t, "admin@example.com")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testPublicURL+"/", nil))
	m := regexp.MustCompile(`href="(/static/app\.css\?v=[0-9a-f]{12})"`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("home page does not link a hashed stylesheet:\n%s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testPublicURL+m[1], nil))
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("hashed stylesheet: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testPublicURL+"/static/app.css", nil))
	if rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("plain stylesheet address is cached: %q", rec.Header().Get("Cache-Control"))
	}
}

// The sidebar's items follow Hatch's: the accent background on hover with
// a short transition that stops under reduced motion, the current page
// highlighted, and a clear focus ring. The stylesheet colours nothing but
// status and charts: no blue badge.
func TestStylesheetSidebarStates(t *testing.T) {
	e := newEnv(t, "admin@example.com")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testPublicURL+"/static/app.css", nil))
	css := rec.Body.String()
	for _, want := range []string{
		`.nav a:hover { background: var(--sidebar-accent);`,
		`.nav a[aria-current="page"] { background: var(--sidebar-accent);`,
		`transition: background-color var(--duration-fast)`,
		`.nav a:focus-visible { outline: 2px solid var(--foreground); outline-offset: -2px;`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("the stylesheet lacks %q", want)
		}
	}
	motion := regexp.MustCompile(`(?s)@media \(prefers-reduced-motion: reduce\) \{[^@]*?\*, \*::before, \*::after \{ transition: none !important; \}`)
	if !motion.MatchString(css) {
		t.Error("transitions keep running under prefers-reduced-motion")
	}
	for _, rule := range []string{".badge-verified {", ".pill-info::before {"} {
		_, rest, found := strings.Cut(css, rule)
		block, closed := "", false
		if found {
			block, _, closed = strings.Cut(rest, "}")
		}
		if !closed {
			t.Errorf("the stylesheet lacks a whole %q rule", rule)
			continue
		}
		if strings.Contains(block, "--info") {
			t.Errorf("%s is coloured blue", rule)
		}
	}
}
