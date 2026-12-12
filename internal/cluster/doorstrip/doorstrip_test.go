package doorstrip

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newStrip(t *testing.T, c *Config, next http.Handler) http.Handler {
	t.Helper()
	out = io.Discard
	h, err := New(context.Background(), next, c, "test")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// At the entry point: a visitor's X-Hatchyard-* never get through, in any
// case of the name; other headers and the kept one do.
func TestForgedHeadersAreRemoved(t *testing.T) {
	var seen http.Header
	h := newStrip(t, &Config{HeaderPrefix: "X-Hatchyard-", Keep: []string{"X-Hatchyard-Passive"}}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
	}))
	req := httptest.NewRequest("GET", "https://wiki.example.com/", nil)
	req.Header.Set("X-Hatchyard-User", "ceo@example.com")
	req.Header["x-hatchyard-role"] = []string{"admin"}
	req.Header["X-HATCHYARD-USER"] = []string{"ceo@example.com"}
	req.Header["X-Hatchyard_User"] = []string{"ceo@example.com"}
	req.Header["x_hatchyard_role"] = []string{"admin"}
	req.Header["X-Hatchyard_Passive"] = []string{"1"}
	req.Header.Set("X-Hatchyard-Passive", "1")
	req.Header.Set("X-Other", "kept")
	h.ServeHTTP(httptest.NewRecorder(), req)
	for k := range seen {
		if lk := strings.ReplaceAll(strings.ToLower(k), "_", "-"); strings.HasPrefix(lk, "x-hatchyard-") && lk != "x-hatchyard-passive" {
			t.Fatalf("%s reached the app: %v", k, seen)
		}
	}
	if seen.Get("X-Other") != "kept" || seen.Get("X-Hatchyard-Passive") != "1" {
		t.Fatalf("other headers: %v", seen)
	}
}

// On a private app's router: the door's cookies never reach the app, the
// app's own do, and the app cannot set the door's.
func TestDoorCookiesNeverReachTheApp(t *testing.T) {
	var seen []string
	h := newStrip(t, &Config{CookiePrefix: "__Host-hatchyard-door"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Values("Cookie")
		w.Header().Add("Set-Cookie", "__Host-hatchyard-door=fixed; Path=/; Secure")
		w.Header().Add("Set-Cookie", "__host-HATCHYARD-door-state=x; Path=/")
		w.Header().Add("Set-Cookie", "session=app; Path=/")
		w.Write([]byte("ok"))
	}))
	req := httptest.NewRequest("GET", "https://wiki.example.com/", nil)
	req.Header.Add("Cookie", "a=1; __Host-hatchyard-door=SECRET; b=2")
	req.Header.Add("Cookie", "__Host-hatchyard-door-state=S2")
	req.Header.Add("Cookie", " __HOST-hatchyard-door=SECRET3 ")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if strings.Contains(strings.Join(seen, "|"), "SECRET") || strings.Contains(strings.Join(seen, "|"), "S2") {
		t.Fatalf("the door's cookie reached the app: %q", seen)
	}
	if strings.Join(seen, "|") != "a=1; b=2" {
		t.Fatalf("the app's own cookies: %q", seen)
	}
	sc := rec.Result().Header.Values("Set-Cookie")
	if len(sc) != 1 || sc[0] != "session=app; Path=/" {
		t.Fatalf("Set-Cookie: %q", sc)
	}
	// A request with only the door's cookie has no Cookie header left.
	req = httptest.NewRequest("GET", "https://wiki.example.com/", nil)
	req.Header.Set("Cookie", "__Host-hatchyard-door=SECRET")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if seen != nil {
		t.Fatalf("an empty Cookie header was kept: %q", seen)
	}
}

// A WebSocket upgrade is stripped too, its answer passes.
func TestUpgradeIsStripped(t *testing.T) {
	var seen string
	h := newStrip(t, &Config{CookiePrefix: "__Host-hatchyard-door"}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Cookie")
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	req := httptest.NewRequest("GET", "https://wiki.example.com/ws", nil)
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Cookie", "__Host-hatchyard-door=SECRET; x=1")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if seen != "x=1" {
		t.Fatalf("upgrade cookie: %q", seen)
	}
}

func TestNoSettingsPassesThrough(t *testing.T) {
	next := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	out = io.Discard
	h, err := New(context.Background(), next, CreateConfig(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := h.(*Strip); ok {
		t.Fatal("empty settings built a strip")
	}
}

func TestFilesAndHash(t *testing.T) {
	f := Files()
	if !strings.Contains(f["doorstrip.go"], "package doorstrip") || !strings.Contains(f[".traefik.yml"], ModuleName) {
		t.Fatalf("files: %v", len(f))
	}
	if len(Hash()) != 16 {
		t.Fatal("hash")
	}
	if strings.Contains(f["doorstrip.go"], "\"embed\"") {
		t.Fatal("the plugin Traefik runs imports embed")
	}
}
