package console

import (
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// fakeGateway is an httptest gateway with the routes the console reads. It
// accepts only its own operator key.
type fakeGateway struct {
	t         *testing.T
	srv       *httptest.Server
	key       string
	installID string
	bundles   []gateway.Bundle
	requests  []gateway.InstallRequest
	hits      atomic.Int64
	mu        sync.Mutex
	authSeen  []string // Authorization headers seen, for redirect tests
	paths     []string
}

func newFakeGateway(t *testing.T, key, installID string) *fakeGateway {
	g := &fakeGateway{t: t, key: key, installID: installID}
	g.bundles = []gateway.Bundle{{Name: "gitea", Revision: 3}, {Name: "plane", Revision: 1}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok\n")) })
	authed := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+g.key {
				w.WriteHeader(http.StatusUnauthorized)
				json.NewEncoder(w).Encode(map[string]string{"error": "that key is not valid"})
				return
			}
			h(w, r)
		}
	}
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /api/install", authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"id": g.installID})
	}))
	mux.HandleFunc("GET /api/bundles", authed(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, g.bundles) }))
	mux.HandleFunc("GET /api/installs", authed(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("limit") != "20" {
			t.Errorf("the overview asked for limit %q, want 20", r.URL.Query().Get("limit"))
		}
		out := g.requests
		if out == nil {
			out = []gateway.InstallRequest{}
		}
		writeJSON(w, out)
	}))
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.hits.Add(1)
		g.mu.Lock()
		g.authSeen = append(g.authSeen, r.Header.Get("Authorization"))
		g.paths = append(g.paths, r.URL.Path)
		g.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGateway) URL() string { return g.srv.URL }

const (
	gwKeyA      = "hy_op_generated_test_key_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	gwKeyB      = "hy_op_generated_test_key_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	gwInstallID = "0123456789abcdef0123456789abcdef"
)

// newInstallEnv is a console whose gateway client may talk plain http to
// 127.0.0.1 (the httptest servers), which only tests can turn on.
func newInstallEnv(t *testing.T) *testEnv {
	e := newEnv(t, "")
	e.srv.allowLoopbackHTTP = true
	// The default client refuses to dial loopback; the test servers live there.
	e.srv.gatewayHTTP = newGatewayHTTPClient(&http.Client{})
	return e
}

// signedInBrowser makes an account and signs a browser in as it.
func (e *testEnv) signedInBrowser(email, ip string) (*browser, int64) {
	e.t.Helper()
	id := e.addAccount(email, "a long test password", false)
	b := e.browser(ip)
	b.mustSignIn(email, "a long test password")
	return b, id
}

var installLink = regexp.MustCompile(`^/installs/([0-9a-f]{32})$`)

// addInstall posts the add form and returns the response.
func (b *browser) addInstall(name, gwURL, key string) *httptest.ResponseRecorder {
	b.e.t.Helper()
	tok := b.csrf("/installs/new")
	return b.do("POST", "/installs", url.Values{"csrf": {tok}, "name": {name}, "url": {gwURL}, "key": {key}})
}

// mustAddInstall adds an install and returns its console id.
func (b *browser) mustAddInstall(name, gwURL, key string) string {
	b.e.t.Helper()
	rec := b.addInstall(name, gwURL, key)
	m := installLink.FindStringSubmatch(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || m == nil {
		b.e.t.Fatalf("add install: status %d location %q body %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	return m[1]
}

func countInstalls(t *testing.T, e *testEnv) int {
	t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM installs`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAddInstallChecksAndSeals(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	now := e.clock.Now()
	g.requests = []gateway.InstallRequest{
		{ID: "r3", Action: "add", Bundle: "plane", State: "pending", CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute)},
		{ID: "r2", Action: "add", Bundle: "gitea", State: "done", CreatedAt: now.Add(-3 * time.Hour), UpdatedAt: now.Add(-2 * time.Hour)},
		{ID: "r1", Action: "upgrade", Bundle: "gitea", State: "failed", Message: "the box ran out of disk", CreatedAt: now.Add(-5 * time.Hour), UpdatedAt: now.Add(-4 * time.Hour)},
	}
	b, acct := e.signedInBrowser("a@example.test", "192.0.2.10")

	id := b.mustAddInstall("Home box", g.URL()+"/", gwKeyA)
	got := strings.Join(g.paths, " ")
	for _, p := range []string{"/healthz", "/api/install", "/api/bundles"} {
		if !strings.Contains(got, p) {
			t.Errorf("the check did not call %s (called %s)", p, got)
		}
	}

	inst, err := e.store.Install(acct, id)
	if err != nil {
		t.Fatal(err)
	}
	if inst.Name != "Home box" || inst.URL != g.URL() || inst.InstallID != gwInstallID || inst.AccountID != acct {
		t.Fatalf("stored install = %+v", inst)
	}
	if strings.Contains(string(inst.SealedKey), gwKeyA) {
		t.Fatal("the operator key is stored in the clear")
	}
	key, err := e.srv.sealer.Open(id, inst.SealedKey)
	if err != nil || string(key) != gwKeyA {
		t.Fatalf("the sealed key does not open with its row id: %v", err)
	}
	if _, err := e.srv.sealer.Open("ffffffffffffffffffffffffffffffff", inst.SealedKey); err == nil {
		t.Fatal("the sealed key opens with another row's id")
	}

	// The list shows it; the overview shows bundles, requests and last contact.
	if body := b.do("GET", "/", nil).Body.String(); !strings.Contains(body, "Home box") || !strings.Contains(body, "/installs/"+id) {
		t.Fatalf("the install list does not show the install: %s", body)
	}
	rec := b.do("GET", "/installs/"+id, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview status %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"Home box", "gitea", "plane", "the box ran out of disk", "pending", "done", "failed",
		day(now.Add(-2 * time.Hour))} {
		if !strings.Contains(body, want) {
			t.Errorf("overview lacks %q", want)
		}
	}
	if strings.Contains(body, "No agent has picked up a request yet") {
		t.Error("overview says no agent although requests were handled")
	}
	if !strings.Contains(strings.Join(g.authSeen, " "), "Bearer "+gwKeyA) {
		t.Fatal("the overview did not use the stored key")
	}

	// An install with only pending requests (or none) says so plainly.
	g.requests = nil
	if body := b.do("GET", "/installs/"+id, nil).Body.String(); !strings.Contains(body, "No agent has picked up a request yet") {
		t.Fatalf("overview with no requests: %s", body)
	}

	// Adding was audited, without the key.
	var detail string
	if err := e.store.db.QueryRow(`SELECT detail FROM audit WHERE action = 'install_added' AND account_id = ?`, acct).Scan(&detail); err != nil {
		t.Fatalf("no audit row: %v", err)
	}
	if strings.Contains(detail, gwKeyA) {
		t.Fatal("the audit row holds the key")
	}
}

func TestAddInstallRejectsHTTP(t *testing.T) {
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	for _, tc := range []struct {
		name     string
		loopback bool
		url      string
	}{
		{"plain http", true, "http://gateway.example.test"},
		{"http to localhost by name", true, "http://localhost:1"},
		{"http to 127.0.0.1 without the test option", false, g.URL()},
		{"no scheme", true, "gateway.example.test"},
		{"another scheme", true, "ftp://gateway.example.test"},
		{"user info", true, "https://user:pass@gateway.example.test"},
		{"query", true, "https://gateway.example.test/?a=b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "")
			e.srv.allowLoopbackHTTP = tc.loopback
			b, _ := e.signedInBrowser("a@example.test", "192.0.2.11")
			before := g.hits.Load()
			rec := b.addInstall("Box", tc.url, gwKeyA)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "https://") {
				t.Fatalf("the refusal does not say what to use: %s", rec.Body.String())
			}
			if g.hits.Load() != before {
				t.Fatal("the console contacted the gateway before refusing the address")
			}
			if n := countInstalls(t, e); n != 0 {
				t.Fatalf("%d installs stored", n)
			}
		})
	}
}

func TestAddInstallBadKeyNotStored(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	b, _ := e.signedInBrowser("a@example.test", "192.0.2.12")
	wrong := "hy_op_generated_wrong_key_zzzzzzzzzzzzzzzzzzzzzzzzzzzzz"
	rec := b.addInstall("Box", g.URL(), wrong)
	if rec.Code == http.StatusSeeOther || rec.Code == http.StatusOK {
		t.Fatalf("a wrong key was accepted: %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "operator key") {
		t.Fatalf("the refusal does not name the key: %s", body)
	}
	if strings.Contains(body, wrong) {
		t.Fatal("the form came back with the key in it")
	}
	if !strings.Contains(body, `value="Box"`) || !strings.Contains(body, `value="`+g.URL()+`"`) {
		t.Fatal("the form did not keep the name and address")
	}
	if n := countInstalls(t, e); n != 0 {
		t.Fatalf("%d installs stored", n)
	}

	// A gateway that is down, or that is not a gateway, is not stored either.
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	if rec := b.addInstall("Box", down.URL, gwKeyA); rec.Code != http.StatusBadGateway {
		t.Fatalf("unreachable gateway: status %d", rec.Code)
	}
	g.installID = "not an install id"
	if rec := b.addInstall("Box", g.URL(), gwKeyA); rec.Code != http.StatusBadGateway {
		t.Fatalf("bad install id: status %d", rec.Code)
	}
	if n := countInstalls(t, e); n != 0 {
		t.Fatalf("%d installs stored", n)
	}
}

func TestAddInstallForm(t *testing.T) {
	e := newInstallEnv(t)
	b, _ := e.signedInBrowser("a@example.test", "192.0.2.13")
	body := b.do("GET", "/installs/new", nil).Body.String()
	if !regexp.MustCompile(`<input[^>]*name="key"[^>]*type="password"[^>]*autocomplete="off"`).MatchString(body) {
		t.Fatalf("the key field is not a password field with autocomplete off: %s", body)
	}
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	for _, tc := range []struct{ name, url, key string }{
		{"", g.URL(), gwKeyA},
		{strings.Repeat("x", 101), g.URL(), gwKeyA},
		{"Box", g.URL(), ""},
		{"Box", "", gwKeyA},
	} {
		if rec := b.addInstall(tc.name, tc.url, tc.key); rec.Code != http.StatusBadRequest {
			t.Errorf("%+v: status %d", tc, rec.Code)
		}
	}
	if n := countInstalls(t, e); n != 0 {
		t.Fatalf("%d installs stored", n)
	}
}

func TestDuplicateInstall(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	a, _ := e.signedInBrowser("a@example.test", "192.0.2.14")
	a.mustAddInstall("Box", g.URL(), gwKeyA)
	rec := a.addInstall("Box again", g.URL(), gwKeyA)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already added") {
		t.Fatalf("second add by one account: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), gwKeyA) {
		t.Fatal("the refusal holds the key")
	}
	// Another account holds its own key to the same install.
	b, _ := e.signedInBrowser("b@example.test", "192.0.2.15")
	b.mustAddInstall("Shared box", g.URL(), gwKeyA)
	if n := countInstalls(t, e); n != 2 {
		t.Fatalf("%d installs stored, want 2", n)
	}
}

func TestEditAndRemoveInstall(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	a, acct := e.signedInBrowser("a@example.test", "192.0.2.16")
	id := a.mustAddInstall("Box", g.URL(), gwKeyA)

	tok := a.csrf("/installs/" + id + "/edit")
	if rec := a.do("POST", "/installs/"+id+"/edit", url.Values{"csrf": {tok}, "name": {"Renamed box"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body.String())
	}
	if inst, _ := e.store.Install(acct, id); inst.Name != "Renamed box" {
		t.Fatalf("name = %q", inst.Name)
	}
	if rec := a.do("POST", "/installs/"+id+"/edit", url.Values{"csrf": {tok}, "name": {""}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty name: %d", rec.Code)
	}

	// Removing asks first, then deletes only the console's row.
	confirm := a.do("GET", "/installs/"+id+"/remove", nil)
	if confirm.Code != http.StatusOK || !strings.Contains(confirm.Body.String(), "Renamed box") {
		t.Fatalf("confirm page: %d", confirm.Code)
	}
	if n := countInstalls(t, e); n != 1 {
		t.Fatal("the confirm page removed the install")
	}
	before := g.hits.Load()
	tok = csrfField.FindStringSubmatch(confirm.Body.String())[1]
	if rec := a.do("POST", "/installs/"+id+"/remove", url.Values{"csrf": {tok}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	if n := countInstalls(t, e); n != 0 {
		t.Fatal("the install is still stored")
	}
	if g.hits.Load() != before {
		t.Fatal("removing from the console contacted the gateway")
	}
	if rec := a.do("GET", "/installs/"+id, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("removed install: %d", rec.Code)
	}
}

// Every route that takes an install id, hit by another signed-in account,
// answers the same 404 as an unknown id and changes nothing.
func TestInstallIsolation(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	a, acctA := e.signedInBrowser("a@example.test", "192.0.2.20")
	id := a.mustAddInstall("A's box", g.URL(), gwKeyA)
	b, acctB := e.signedInBrowser("b@example.test", "192.0.2.21")
	bOwn := b.mustAddInstall("B's box", g.URL(), gwKeyA)
	csrfB := b.csrf("/")
	unknown := "ffffffffffffffffffffffffffffffff"

	routes := installRoutes(e.srv)
	if len(routes) < 4 {
		t.Fatalf("only %d install routes", len(routes))
	}
	hitsBefore := g.hits.Load()
	for _, rt := range routes {
		method, path, _ := strings.Cut(rt.pattern, " ")
		var form url.Values
		if method == "POST" {
			form = url.Values{"csrf": {csrfB}, "name": {"taken over"}}
		}
		foreign := b.do(method, strings.Replace(path, "{id}", id, 1), form)
		missing := b.do(method, strings.Replace(path, "{id}", unknown, 1), form)
		if foreign.Code != http.StatusNotFound {
			t.Errorf("%s on another account's install: status %d", rt.pattern, foreign.Code)
		}
		if foreign.Body.String() != missing.Body.String() || missing.Code != http.StatusNotFound {
			t.Errorf("%s: another account's install does not look like an unknown one", rt.pattern)
		}
		// A malformed id is the same 404 too.
		if rec := b.do(method, strings.Replace(path, "{id}", "1", 1), form); rec.Code != http.StatusNotFound {
			t.Errorf("%s with a malformed id: %d", rt.pattern, rec.Code)
		}
	}
	if g.hits.Load() != hitsBefore {
		t.Fatal("another account's request reached A's gateway")
	}
	inst, err := e.store.Install(acctA, id)
	if err != nil || inst.Name != "A's box" {
		t.Fatalf("A's install changed: %+v %v", inst, err)
	}
	if _, err := e.store.Install(acctB, id); err != ErrNotFound {
		t.Fatalf("the store loads A's install for B: %v", err)
	}
	if body := b.do("GET", "/", nil).Body.String(); strings.Contains(body, id) || strings.Contains(body, "A's box") {
		t.Fatal("B's list shows A's install")
	}
	// B's own install still works through the same routes.
	if rec := b.do("GET", "/installs/"+bOwn, nil); rec.Code != http.StatusOK {
		t.Fatalf("B's own install: %d", rec.Code)
	}
	// Signed out, every install route goes to sign-in.
	anon := e.browser("192.0.2.22")
	for _, rt := range routes {
		method, path, _ := strings.Cut(rt.pattern, " ")
		if method != "GET" {
			continue
		}
		if rec := anon.do(method, strings.Replace(path, "{id}", id, 1), nil); rec.Code != http.StatusSeeOther {
			t.Errorf("%s signed out: %d", rt.pattern, rec.Code)
		}
	}
}

// Every response the install pages produce, and the log, is free of the
// operator key and of the sealed value.
func TestSealedKeyNeverRendered(t *testing.T) {
	e := newInstallEnv(t)
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	g.requests = []gateway.InstallRequest{{ID: "r1", Action: "add", Bundle: "gitea", State: "running", CreatedAt: e.clock.Now(), UpdatedAt: e.clock.Now()}}
	a, acct := e.signedInBrowser("a@example.test", "192.0.2.30")
	var bodies []string
	keep := func(rec *httptest.ResponseRecorder) {
		bodies = append(bodies, rec.Body.String())
		for k, vs := range rec.Header() {
			bodies = append(bodies, k+": "+strings.Join(vs, ","))
		}
	}
	keep(a.addInstall("Box", g.URL(), gwKeyB))         // wrong key
	keep(a.addInstall("Box", "http://x.test", gwKeyA)) // refused address
	keep(a.addInstall("", g.URL(), gwKeyA))            // missing name
	keep(a.addInstall("Box", g.URL(), gwKeyA))         // added
	id := installLink.FindStringSubmatch(a.last.Header().Get("Location"))[1]
	keep(a.addInstall("Box", g.URL(), gwKeyA)) // duplicate
	for _, p := range []string{"/", "/installs", "/installs/new", "/installs/" + id, "/installs/" + id + "/edit", "/installs/" + id + "/remove"} {
		keep(a.do("GET", p, nil))
	}
	tok := a.csrf("/installs/" + id + "/edit")
	keep(a.do("POST", "/installs/"+id+"/edit", url.Values{"csrf": {tok}, "name": {"Renamed"}}))
	g.srv.Close() // the overview with the gateway down
	keep(a.do("GET", "/installs/"+id, nil))

	inst, err := e.store.Install(acct, id)
	if err != nil {
		t.Fatal(err)
	}
	sealed := []string{string(inst.SealedKey), hex.EncodeToString(inst.SealedKey)}
	for i, body := range bodies {
		for _, secret := range append([]string{gwKeyA, gwKeyB}, sealed...) {
			if strings.Contains(body, secret) {
				t.Fatalf("response %d holds key material: %s", i, body)
			}
		}
	}
	for _, secret := range []string{gwKeyA, gwKeyB} {
		if strings.Contains(e.log.String(), secret) {
			t.Fatal("the log holds a key")
		}
	}
}

// The console's gateway client never follows a redirect, so a gateway cannot
// send the operator key to another host.
func TestGatewayRedirectRefused(t *testing.T) {
	e := newInstallEnv(t)
	other := newFakeGateway(t, gwKeyA, gwInstallID)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Write([]byte("ok\n"))
			return
		}
		http.Redirect(w, r, other.URL()+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)
	a, _ := e.signedInBrowser("a@example.test", "192.0.2.40")
	rec := a.addInstall("Box", redirect.URL, gwKeyA)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if other.hits.Load() != 0 {
		t.Fatal("the console followed the gateway's redirect")
	}
	if n := countInstalls(t, e); n != 0 {
		t.Fatal("stored")
	}
}

// The default gateway client refuses to dial loopback, link-local (cloud
// metadata) and unspecified addresses.
func TestGatewayDialRefusesInternalAddresses(t *testing.T) {
	for _, tc := range []struct {
		addr string
		ok   bool
	}{
		{"127.0.0.1:443", false},
		{"[::1]:443", false},
		{"169.254.169.254:443", false},
		{"[fe80::1]:443", false},
		{"0.0.0.0:443", false},
		{"224.0.0.1:443", false},
		{"203.0.113.7:443", true},
		{"[2001:db8::1]:443", true},
	} {
		err := refuseInternal("tcp", tc.addr, nil)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", tc.addr, err)
		}
	}
	c := newGatewayHTTPClient(nil)
	if c.Timeout != gatewayTimeout || c.CheckRedirect == nil {
		t.Fatal("the default gateway client has no timeout or follows redirects")
	}
	// The test servers are on 127.0.0.1, so the real client refuses them.
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	host, _, _ := net.SplitHostPort(strings.TrimPrefix(g.URL(), "http://"))
	if host != "127.0.0.1" {
		t.Skip("httptest is not on 127.0.0.1")
	}
	if _, err := c.Get(g.URL() + "/healthz"); err == nil {
		t.Fatal("the default client reached a loopback address")
	}
}
