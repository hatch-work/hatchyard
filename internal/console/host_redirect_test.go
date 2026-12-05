package console

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A request under any name but the public address goes to the same path on
// the public address; health checks and ordered servers' /api/ calls are
// served under any name.
func TestOtherHostRedirectsToPublicAddress(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	for _, c := range []struct {
		method, url string
		code        int
		loc         string
	}{
		{"GET", "https://old.example.test/marketplace?q=git", http.StatusMovedPermanently, testPublicURL + "/marketplace?q=git"},
		{"GET", "https://old.example.test//evil.example/x", http.StatusMovedPermanently, testPublicURL + "//evil.example/x"},
		{"HEAD", "https://OLD.example.test/", http.StatusMovedPermanently, testPublicURL + "/"},
		{"POST", "https://old.example.test/signin", http.StatusPermanentRedirect, testPublicURL + "/signin"},
		{"GET", "https://CONSOLE.example.test/healthz", http.StatusOK, ""},
		{"GET", "http://10.0.0.5:8080/healthz", http.StatusOK, ""},
	} {
		req := httptest.NewRequest(c.method, c.url, nil)
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, req)
		if rec.Code != c.code || rec.Header().Get("Location") != c.loc {
			t.Errorf("%s %s: %d %q, want %d %q", c.method, c.url, rec.Code, rec.Header().Get("Location"), c.code, c.loc)
		}
		if rec.Header().Get("Content-Security-Policy") != wantCSP {
			t.Errorf("%s %s: the security headers are missing", c.method, c.url)
		}
	}
	// Ordered servers call /api/ at the address they were given; they are
	// answered there, not redirected.
	req := httptest.NewRequest("POST", "https://old.example.test/api/register", nil)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code == http.StatusMovedPermanently || rec.Code == http.StatusPermanentRedirect {
		t.Errorf("POST /api/register under an old name was redirected (%d)", rec.Code)
	}
	// The public address itself, any letter case, is served.
	req = httptest.NewRequest("GET", "https://Console.Example.Test/signin", nil)
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("GET /signin on the public address: %d", rec.Code)
	}
}
