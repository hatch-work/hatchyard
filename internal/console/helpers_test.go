package console

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/catalog"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

const testPublicURL = "https://console.example.test"

// fakeClock is the injectable clock the tests move by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type testEnv struct {
	t     *testing.T
	srv   *Server
	store *Store
	clock *fakeClock
	log   *bytes.Buffer
	h     http.Handler
}

// cheapParams keep the tests fast; TestPasswordHashArgon2idParams checks the
// real ones. 64 KiB: each hash allocates its memory cost, and at 8 MiB the
// run's sign-ins allocated about 14 GB.
var cheapParams = argonParams{time: 1, memory: 64, threads: 1, saltLen: 16, keyLen: 32}

func newEnv(t *testing.T, adminEmail string) *testEnv {
	t.Helper()
	return newEnvWith(t, adminEmail, nil)
}

// newEnvWith is newEnv with tweak applied to the console's Config.
func newEnvWith(t *testing.T, adminEmail string, tweak func(*Config)) *testEnv {
	t.Helper()
	st, err := OpenStore(freshStorePath(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sealer, err := NewSealer(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{t: time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)}
	log := &bytes.Buffer{}
	cfg := Config{
		Store:      st,
		Sealer:     sealer,
		PublicURL:  testPublicURL,
		AdminEmail: adminEmail,
		Now:        clock.Now,
		Log:        log,
		// Each console gets its own copy of the shipped entries, loaded once
		// for the run; a tweak may set Entries to nil to load them in New.
		Entries: slices.Clone(shippedEntries(t)),
	}
	if tweak != nil {
		tweak(&cfg)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.params = cheapParams
	// A connection to an address where nothing answers, such as an ordered
	// server's 203.0.113.7, fails after this instead of gatewayTimeout. Each
	// register pushes the sign-in issuer to its new server, so without it
	// every named-workspace test waited 20 seconds. A fake gateway on
	// 127.0.0.1 connects at once, so this is far more than it needs.
	srv.gatewayDialTimeout = 500 * time.Millisecond
	// The fake gateways never check in: they run the release with the
	// private network and acting (the later of minNetworkGatewayVersion and
	// minActingGatewayVersion), unless a test says otherwise (gatewayAt,
	// networkAt, or setting this).
	srv.uncheckedGatewayVersion = minNetworkGatewayVersion
	if !versionAtLeast(minNetworkGatewayVersion, minActingGatewayVersion) {
		srv.uncheckedGatewayVersion = minActingGatewayVersion
	}
	// A reset mail still being sent must finish before the store closes.
	t.Cleanup(srv.resets.wait)
	return &testEnv{t: t, srv: srv, store: st, clock: clock, log: log, h: srv.Handler()}
}

// storeTemplate is an empty console database with every migration applied,
// made once per run. Each test's database starts as a copy of it, so the
// migrations run once rather than once per test.
var storeTemplate struct {
	once sync.Once
	dir  string
	data []byte
	err  error
}

// freshStorePath is the path of a new, fully migrated, empty console
// database in the test's own temporary directory.
func freshStorePath(t *testing.T) string {
	t.Helper()
	storeTemplate.once.Do(func() {
		dir, err := os.MkdirTemp("", "console-store-template-")
		if err != nil {
			storeTemplate.err = err
			return
		}
		storeTemplate.dir = dir
		path := filepath.Join(dir, "console.db")
		st, err := OpenStore(path)
		if err != nil {
			storeTemplate.err = err
			return
		}
		// Closing checkpoints the write-ahead log into the file.
		if err := st.Close(); err != nil {
			storeTemplate.err = err
			return
		}
		storeTemplate.data, storeTemplate.err = os.ReadFile(path)
	})
	if storeTemplate.err != nil {
		t.Fatalf("the template database: %v", storeTemplate.err)
	}
	path := filepath.Join(t.TempDir(), "console.db")
	if err := os.WriteFile(path, storeTemplate.data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// removeStoreTemplate deletes the template database's directory, at the end
// of the run.
func removeStoreTemplate() {
	if storeTemplate.dir != "" {
		os.RemoveAll(storeTemplate.dir)
	}
}

// shippedEntries are the catalog entries New loads, loaded once per run.
// Servers only read them (Server.entries), and each test's console gets its
// own copy of the slice.
var shippedOnce = sync.OnceValues(func() ([]catalog.Entry, error) {
	return catalog.LoadShipped(recipes.BuiltinTypes)
})

func shippedEntries(t *testing.T) []catalog.Entry {
	t.Helper()
	entries, err := shippedOnce()
	if err != nil {
		t.Fatalf("catalog: %v", err)
	}
	return entries
}

// addAccount creates an account directly in the store.
func (e *testEnv) addAccount(email, password string, admin bool) int64 {
	e.t.Helper()
	hash, err := hashPasswordWith(context.Background(), cheapParams, password)
	if err != nil {
		e.t.Fatal(err)
	}
	id, err := e.store.CreateAccount(email, hash, admin, e.clock.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

// browser carries cookies between requests like a browser would, and sends
// requests from one IP address.
type browser struct {
	e       *testEnv
	ip      string
	header  http.Header
	cookies map[string]*http.Cookie
	last    *httptest.ResponseRecorder
}

func (e *testEnv) browser(ip string) *browser {
	return &browser{e: e, ip: ip, header: http.Header{}, cookies: map[string]*http.Cookie{}}
}

func (b *browser) do(method, path string, form url.Values) *httptest.ResponseRecorder {
	b.e.t.Helper()
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, testPublicURL+path, body)
	req.RemoteAddr = b.ip + ":40000"
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	// A browser clicking through the console's own pages; a test sets
	// another Sec-Fetch-Site in b.header for a request from another site.
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	for k, v := range b.header {
		req.Header[k] = v
	}
	for _, c := range b.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	rec := httptest.NewRecorder()
	b.e.h.ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge < 0 || c.Value == "" {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c
		}
	}
	b.last = rec
	return rec
}

var csrfField = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// csrf fetches path and returns the CSRF token in its form.
func (b *browser) csrf(path string) string {
	b.e.t.Helper()
	rec := b.do("GET", path, nil)
	m := csrfField.FindStringSubmatch(rec.Body.String())
	if m == nil {
		b.e.t.Fatalf("no csrf field on %s (status %d): %s", path, rec.Code, rec.Body.String())
	}
	return m[1]
}

// signIn signs in through the form and returns the response.
func (b *browser) signIn(email, password string) *httptest.ResponseRecorder {
	b.e.t.Helper()
	tok := b.csrf("/signin")
	return b.do("POST", "/signin", url.Values{"csrf": {tok}, "email": {email}, "password": {password}})
}

func (b *browser) mustSignIn(email, password string) {
	b.e.t.Helper()
	rec := b.signIn(email, password)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		b.e.t.Fatalf("sign in: status %d location %q body %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if b.cookies[sessionCookie] == nil {
		b.e.t.Fatal("sign in set no session cookie")
	}
}

// signedIn reports whether GET / shows the signed-in page rather than the
// public homepage.
func (b *browser) signedIn() bool {
	b.e.t.Helper()
	rec := b.do("GET", "/workspaces", nil)
	switch rec.Code {
	case http.StatusOK:
		return !strings.Contains(rec.Body.String(), `<body class="site">`)
	case http.StatusSeeOther:
		if !strings.HasPrefix(rec.Header().Get("Location"), "/signin") {
			b.e.t.Fatalf("GET / redirected to %q", rec.Header().Get("Location"))
		}
		return false
	}
	b.e.t.Fatalf("GET / status %d", rec.Code)
	return false
}
