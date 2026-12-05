package console

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The homepage's demo clip and poster are served from the binary to anyone,
// with their types, a day's caching, and Range support for the video.
func TestDemoMediaServed(t *testing.T) {
	e := newEnv(t, "admin@example.com")
	for path, ctype := range map[string]string{
		"/static/hatchyard-demo.webm": "video/webm",
		"/static/hatchyard-demo.jpg":  "image/jpeg",
	} {
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, testPublicURL+path, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != ctype {
			t.Fatalf("%s: %d %q", path, rec.Code, rec.Header().Get("Content-Type"))
		}
		if rec.Header().Get("Cache-Control") != "public, max-age=86400" {
			t.Fatalf("%s: Cache-Control %q", path, rec.Header().Get("Cache-Control"))
		}
		if rec.Body.Len() < 1000 {
			t.Fatalf("%s: only %d bytes", path, rec.Body.Len())
		}
	}

	req := httptest.NewRequest(http.MethodGet, testPublicURL+"/static/hatchyard-demo.webm", nil)
	req.Header.Set("Range", "bytes=0-99")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 100 {
		t.Fatalf("range request: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if cr := rec.Header().Get("Content-Range"); !strings.HasPrefix(cr, "bytes 0-99/") {
		t.Fatalf("Content-Range %q", cr)
	}
	if rec.Header().Get("Content-Type") != "video/webm" {
		t.Fatalf("range Content-Type %q", rec.Header().Get("Content-Type"))
	}
}
