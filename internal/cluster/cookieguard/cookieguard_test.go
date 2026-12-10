package cookieguard

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func newGuard(t *testing.T, next http.Handler, zone string, domains ...string) http.Handler {
	t.Helper()
	if next == nil {
		next = http.NotFoundHandler()
	}
	h, err := New(context.Background(), next, &Config{Zone: zone, Domains: domains}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestKeep(t *testing.T) {
	g := newGuard(t, nil, "example.com", "acme.example.com").(*Guard)
	cases := []struct {
		name, cookie, host string
		keep               bool
	}{
		{"no Domain", "sid=1; Path=/; HttpOnly", "blog.acme.example.com", true},
		{"no attributes", "sid=1", "blog.acme.example.com", true},
		{"the zone", "sid=1; Domain=example.com; Path=/", "blog.acme.example.com", false},
		{"parent of the zone", "sid=1; Domain=com", "blog.acme.example.com", false},
		{"sibling workspace", "sid=1; Domain=bank.example.com", "blog.acme.example.com", false},
		{"app of a sibling workspace", "sid=1; Domain=app.bank.example.com", "blog.acme.example.com", false},
		{"own workspace", "sid=1; Domain=acme.example.com", "blog.acme.example.com", true},
		{"own app", "sid=1; Domain=blog.acme.example.com", "blog.acme.example.com", true},
		{"under an own app", "sid=1; Domain=x.blog.acme.example.com", "x.blog.acme.example.com", true},
		{"leading dot on the zone", "sid=1; Domain=.example.com", "blog.acme.example.com", false},
		{"leading dot on own", "sid=1; Domain=.acme.example.com", "blog.acme.example.com", true},
		{"upper case zone", "sid=1; Domain=EXAMPLE.COM", "blog.acme.example.com", false},
		{"mixed case attribute name", "sid=1; dOmAiN=Example.Com", "blog.acme.example.com", false},
		{"spaces around", "sid=1;   Domain =  example.com  ;Secure", "blog.acme.example.com", false},
		{"trailing dot", "sid=1; Domain=example.com.", "blog.acme.example.com", false},
		{"empty Domain is host-only", "sid=1; Domain=", "blog.acme.example.com", true},
		{"a lone dot is host-only", "sid=1; Domain=.", "blog.acme.example.com", true},
		{"cookie named Domain", "Domain=example.com; Path=/", "blog.acme.example.com", true},
		{"value that looks like an attribute", "sid=Domain=example.com", "blog.acme.example.com", true},
		{"two Domains, last bad", "sid=1; Domain=acme.example.com; Domain=example.com", "blog.acme.example.com", false},
		{"two Domains, first bad", "sid=1; Domain=example.com; Domain=acme.example.com", "blog.acme.example.com", false},
		{"unrelated domain on own host", "sid=1; Domain=other.test", "blog.acme.example.com", false},
		{"custom domain, host-only", "sid=1", "shop.test", true},
		{"custom domain, itself", "sid=1; Domain=shop.test", "shop.test", true},
		{"custom domain, its parent", "sid=1; Domain=shop.test", "www.shop.test", true},
		{"custom domain, the zone", "sid=1; Domain=example.com", "shop.test", false},
		{"custom domain, parent of the zone", "sid=1; Domain=com", "shop.test", false},
		{"custom domain, a sibling workspace", "sid=1; Domain=bank.example.com", "shop.test", false},
		{"custom domain, own workspace", "sid=1; Domain=acme.example.com", "shop.test", true},
		{"custom domain, not its parent", "sid=1; Domain=other.test", "shop.test", false},
		{"custom domain, a child of the host", "sid=1; Domain=a.shop.test", "shop.test", false},
		{"custom domain under the zone, itself", "sid=1; Domain=shop.example.com", "shop.example.com", true},
		{"custom domain under the zone, the zone", "sid=1; Domain=example.com", "shop.example.com", false},
		{"suffix that is not a parent", "sid=1; Domain=ample.com", "blog.acme.example.com", false},
		{"zone as a suffix of another name", "sid=1; Domain=notexample.com", "notexample.com", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := g.Keep(c.cookie, c.host); got != c.keep {
				t.Fatalf("Keep(%q, %q) = %v, want %v", c.cookie, c.host, got, c.keep)
			}
		})
	}
}

func TestMovingServerKeepsBothDomains(t *testing.T) {
	g := newGuard(t, nil, "example.com", "old.example.com", "new.example.com").(*Guard)
	for _, d := range []string{"old.example.com", "new.example.com"} {
		if !g.Keep("a=1; Domain="+d, "app.old.example.com") {
			t.Errorf("dropped Domain=%s", d)
		}
	}
	if g.Keep("a=1; Domain=example.com", "app.new.example.com") {
		t.Error("kept the zone")
	}
}

func TestDomainsOutsideTheZoneAreIgnored(t *testing.T) {
	g := newGuard(t, nil, "example.com", "acme.example.com", "example.com", "com", "other.test").(*Guard)
	if !reflect.DeepEqual(g.domains, []string{"acme.example.com"}) {
		t.Fatalf("domains = %q", g.domains)
	}
}

func TestNoZonePassesThrough(t *testing.T) {
	next := http.NotFoundHandler()
	for _, z := range []string{"", "  ", "com", "."} {
		h, err := New(context.Background(), next, &Config{Zone: z}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := h.(*Guard); ok {
			t.Errorf("zone %q: got a guard, want next itself", z)
		}
	}
}

// New says on Traefik's log, once per process, that it built the filter:
// Hatchyard waits for that line before it keeps the filter on.
func TestNewAnnouncesOnce(t *testing.T) {
	var buf strings.Builder
	old := out
	out = &buf
	defer func() { out = old }()
	for i := 0; i < 3; i++ {
		if _, err := New(context.Background(), http.NotFoundHandler(), &Config{Zone: "announce.example.com", Domains: []string{"acme.announce.example.com"}}, "kube-system-cookieguard@kubernetescrd"); err != nil {
			t.Fatal(err)
		}
	}
	want := "cookieguard kube-system-cookieguard@kubernetescrd" + OnLine("announce.example.com") + " workspace domains acme.announce.example.com\n"
	if buf.String() != want {
		t.Fatalf("log = %q, want %q", buf.String(), want)
	}
}

func serve(t *testing.T, h http.Handler, host string, hdr http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
	for k, v := range hdr {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestServeHTTPFiltersSetCookie(t *testing.T) {
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Add("Set-Cookie", "a=1; Domain=example.com; Path=/")
		h.Add("Set-Cookie", "b=2; Path=/; HttpOnly")
		h.Add("Set-Cookie", "c=3; Domain=bank.example.com")
		h.Add("Set-Cookie", "d=4; Domain=.acme.example.com; Secure")
		h.Set("X-Other", "kept")
		w.WriteHeader(http.StatusCreated)
		w.Write([]byte("ok"))
	})
	rec := serve(t, newGuard(t, app, "example.com", "acme.example.com"), "blog.acme.example.com:443", nil)
	want := []string{"b=2; Path=/; HttpOnly", "d=4; Domain=.acme.example.com; Secure"}
	if got := rec.Result().Header["Set-Cookie"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("Set-Cookie = %q, want %q", got, want)
	}
	if rec.Code != http.StatusCreated || rec.Body.String() != "ok" || rec.Result().Header.Get("X-Other") != "kept" {
		t.Fatalf("response changed: %d %q %v", rec.Code, rec.Body.String(), rec.Result().Header)
	}
}

func TestServeHTTPDropsTheHeaderWhenNothingIsLeft(t *testing.T) {
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "a=1; Domain=example.com")
		w.Write([]byte("body without WriteHeader"))
	})
	rec := serve(t, newGuard(t, app, "example.com", "acme.example.com"), "blog.acme.example.com", nil)
	if _, ok := rec.Result().Header["Set-Cookie"]; ok {
		t.Fatalf("Set-Cookie still there: %q", rec.Result().Header["Set-Cookie"])
	}
	if rec.Code != http.StatusOK || rec.Body.String() != "body without WriteHeader" {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
}

func TestServeHTTPFiltersOnFlushFirst(t *testing.T) {
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "a=1; Domain=example.com")
		w.Header().Add("Set-Cookie", "b=2")
		w.(http.Flusher).Flush()
	})
	rec := serve(t, newGuard(t, app, "example.com", "acme.example.com"), "blog.acme.example.com", nil)
	if got := rec.Result().Header["Set-Cookie"]; !reflect.DeepEqual(got, []string{"b=2"}) {
		t.Fatalf("Set-Cookie = %q", got)
	}
	if !rec.Flushed {
		t.Fatal("the flush did not reach Traefik's writer")
	}
}

// A header map written directly, not through Header.Add, can hold the key
// in any case, and Go sends it as it is.
func TestServeHTTPFiltersNonCanonicalKey(t *testing.T) {
	lower := strings.ToLower("Set-Cookie")
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header()[lower] = []string{"a=1; Domain=example.com", "b=2"}
		w.WriteHeader(http.StatusOK)
	})
	rec := serve(t, newGuard(t, app, "example.com", "acme.example.com"), "blog.acme.example.com", nil)
	if got := rec.Result().Header[lower]; !reflect.DeepEqual(got, []string{"b=2"}) {
		t.Fatalf("set-cookie = %q", got)
	}
}

// countingFlusher is Traefik's writer, counting flushes.
type countingFlusher struct {
	*httptest.ResponseRecorder
	flushes int
}

func (c *countingFlusher) Flush() { c.flushes++; c.ResponseRecorder.Flush() }

func TestStreamsAreFlushedOnEveryWrite(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		want    int
	}{
		{"event stream", map[string]string{"Content-Type": "text/event-stream", "Content-Length": "6"}, 3},
		{"no length", map[string]string{"Content-Type": "application/json"}, 3},
		{"fixed length", map[string]string{"Content-Type": "text/html", "Content-Length": "6"}, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for k, v := range c.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(http.StatusOK)
				w.Write([]byte("ab"))
				w.Write([]byte("cd"))
				w.Write([]byte("ef"))
			})
			cf := &countingFlusher{ResponseRecorder: httptest.NewRecorder()}
			req := httptest.NewRequest(http.MethodGet, "http://blog.acme.example.com/", nil)
			newGuard(t, app, "example.com", "acme.example.com").ServeHTTP(cf, req)
			if cf.flushes != c.want || cf.Body.String() != "abcdef" {
				t.Fatalf("flushes = %d (want %d), body %q", cf.flushes, c.want, cf.Body.String())
			}
		})
	}
}

// hijackRecorder is Traefik's writer for a WebSocket request.
type hijackRecorder struct {
	*httptest.ResponseRecorder
}

func (hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) { return nil, nil, nil }

func TestUpgradeRequestsGetTraefiksWriter(t *testing.T) {
	var got http.ResponseWriter
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = w })
	rw := hijackRecorder{httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodGet, "http://blog.acme.example.com/ws", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	newGuard(t, app, "example.com", "acme.example.com").ServeHTTP(rw, req)
	if _, ok := got.(http.Hijacker); !ok {
		t.Fatalf("the app got %T, which cannot hijack the connection", got)
	}
}

// headerLog is Traefik's writer, noting the Set-Cookie values each
// WriteHeader sends.
type headerLog struct {
	h    http.Header
	sent map[int][]string
}

func (l *headerLog) Header() http.Header         { return l.h }
func (l *headerLog) Write(b []byte) (int, error) { return len(b), nil }
func (l *headerLog) WriteHeader(code int) {
	l.sent[code] = append([]string(nil), l.h["Set-Cookie"]...)
}

func TestInformationalResponsesAreFilteredToo(t *testing.T) {
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "a=1; Domain=example.com")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Add("Set-Cookie", "b=2; Domain=com")
		w.Header().Add("Set-Cookie", "c=3")
		w.WriteHeader(http.StatusOK)
	})
	l := &headerLog{h: http.Header{}, sent: map[int][]string{}}
	req := httptest.NewRequest(http.MethodGet, "http://blog.acme.example.com/", nil)
	newGuard(t, app, "example.com", "acme.example.com").ServeHTTP(l, req)
	if got := l.sent[http.StatusEarlyHints]; len(got) != 0 {
		t.Errorf("103 sent Set-Cookie %q", got)
	}
	if got := l.sent[http.StatusOK]; !reflect.DeepEqual(got, []string{"c=3"}) {
		t.Errorf("200 sent Set-Cookie %q", got)
	}
}

func TestManifestMatchesThePackage(t *testing.T) {
	// Traefik evaluates <basePkg>.New and <basePkg>.CreateConfig, where
	// basePkg is the last element of the manifest's import.
	if !strings.HasSuffix(ModuleName, "/cookieguard") {
		t.Fatalf("ModuleName %q does not end in the package name", ModuleName)
	}
}

func TestFilesAreThePluginAndItsManifest(t *testing.T) {
	files := Files()
	if len(files) != 2 || !strings.Contains(files["cookieguard.go"], "func New(") {
		t.Fatalf("files = %v", keys(files))
	}
	if !strings.Contains(files[".traefik.yml"], "\nimport: "+ModuleName+"\n") {
		t.Fatalf(".traefik.yml does not import %s:\n%s", ModuleName, files[".traefik.yml"])
	}
	// Yaegi interprets cookieguard.go on its own: the standard library only.
	for _, imp := range []string{"embed", "unsafe", "github.com/", "golang.org/"} {
		if strings.Contains(files["cookieguard.go"], "\""+imp) {
			t.Errorf("cookieguard.go imports %s", imp)
		}
	}
	if h1, h2 := Hash(), Hash(); len(h1) != 16 || h1 != h2 {
		t.Fatalf("Hash() = %q, then %q", h1, h2)
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
