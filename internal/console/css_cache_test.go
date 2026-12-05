package console

import (
	"net/http"
	"net/http/httptest"
	"regexp"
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
