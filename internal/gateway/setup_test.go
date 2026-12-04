package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

const setupTestHost = "hatchyard-setup.example.com"

// setupHarness is a gateway for example.com whose setup proxy reaches a
// fake app, with a clock the test moves.
type setupHarness struct {
	appsHarness
	app     *httptest.Server
	mu      sync.Mutex
	now     time.Time
	targets []string          // namespace/service:port the proxy was sent to
	tokens  map[string]string // setup token by app id, from the create answer
	nsOK    func(ns, id string) error
}

func newSetupHarness(t *testing.T) *setupHarness {
	t.Helper()
	g := gatewayWithSecrets(t)
	h := &setupHarness{now: time.Now(), tokens: map[string]string{}}
	h.app = httptest.NewServer(fakeSetupApp(t))
	t.Cleanup(h.app.Close)
	g.opts.Domain = "example.com"
	g.opts.Now = func() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.now }
	g.opts.SetupTarget = func(ns, svc string, port int) string {
		h.mu.Lock()
		h.targets = append(h.targets, fmt.Sprintf("%s/%s:%d", ns, svc, port))
		h.mu.Unlock()
		return h.app.Listener.Addr().String()
	}
	g.SetSetupNamespaceCheck(func(_ context.Context, ns, id string) error {
		if h.nsOK != nil {
			return h.nsOK(ns, id)
		}
		return nil
	})
	ctx := context.Background()
	operator, _, err := g.CreateKey(ctx, "ops", []string{OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	agent, hash := NewKey()
	if err := g.BootstrapAgentKey(ctx, hash); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	h.appsHarness = appsHarness{apiHarness: apiHarness{g: g, srv: srv, operator: operator}, agent: agent}
	return h
}

func (h *setupHarness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

// create makes an app and keeps the setup token its create answer carries.
func (h *setupHarness) create(t *testing.T, name, recipe string) string {
	t.Helper()
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": name, "recipe": recipe, "size": "small"})
	if code != http.StatusCreated {
		t.Fatalf("create %s: %d %s", name, code, raw)
	}
	id := m["id"].(string)
	tok, _ := m["setup_token"].(string)
	if len(tok) != 64 {
		t.Fatalf("setup token %q", tok)
	}
	h.tokens[id] = tok
	// Only the create answer carries it.
	if _, got, _ := h.do(t, h.operator, "GET", "/api/apps/"+id, nil); got["setup_token"] != nil {
		t.Fatal("the record shows the setup token")
	}
	return id
}

// waiting makes an Uptime Kuma app that waits for its manual setup.
func (h *setupHarness) waiting(t *testing.T, name string) string {
	t.Helper()
	id := h.create(t, name, "uptime-kuma")
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "needs-setup", "message": "finish the setup"}); code != 200 {
		t.Fatalf("needs-setup: %d %s", code, raw)
	}
	return id
}

// ask asks for a setup session with token.
func (h *setupHarness) ask(t *testing.T, id, token string) (int, map[string]any, string) {
	t.Helper()
	return h.do(t, h.operator, "POST", "/api/apps/"+id+"/setup-session", map[string]string{"by": "ann@example.test", "token": token})
}

// session asks for a setup session and returns its entry URL.
func (h *setupHarness) session(t *testing.T, id string) string {
	t.Helper()
	code, m, raw := h.ask(t, id, h.tokens[id])
	if code != http.StatusCreated {
		t.Fatalf("setup session: %d %s", code, raw)
	}
	return m["url"].(string)
}

// send sends a request to the gateway as a browser would, on host.
func (h *setupHarness) send(t *testing.T, method, host, path, cookie string, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, h.srv.URL+path, nil)
	req.Host = host
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (h *setupHarness) get(t *testing.T, host, path, cookie string, hdr map[string]string) *http.Response {
	t.Helper()
	return h.send(t, "GET", host, path, cookie, hdr)
}

// A top-level navigation from another site (the console), as a browser
// sends it.
var crossSiteNavigation = map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"}

var handoffRe = regexp.MustCompile(`content="0;url=(/_hatchyard/continue/hys_[A-Za-z0-9_-]{43})"`)

// entryPage opens the entry link as the browser does and returns the
// handoff path its page moves on to.
func (h *setupHarness) entryPage(t *testing.T, entry string) string {
	t.Helper()
	u, err := url.Parse(entry)
	if err != nil || u.Scheme != "https" || u.Host != setupTestHost {
		t.Fatalf("entry URL %q", entry)
	}
	resp := h.get(t, u.Host, u.Path, "", crossSiteNavigation)
	b := body(t, resp)
	if resp.StatusCode != 200 || resp.Header.Get("Clear-Site-Data") != `"cache", "storage"` || len(resp.Cookies()) != 0 {
		t.Fatalf("entry: %d %v %s", resp.StatusCode, resp.Header, b)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("entry CSP %q", resp.Header.Get("Content-Security-Policy"))
	}
	m := handoffRe.FindStringSubmatch(b)
	if m == nil {
		t.Fatalf("entry page has no handoff: %s", b)
	}
	return m[1]
}

// handoff follows the entry page's handoff, same-origin as the page's own
// navigation is, and returns the session cookie.
func (h *setupHarness) handoff(t *testing.T, path string) string {
	t.Helper()
	resp := h.get(t, setupTestHost, path, "", map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("handoff: %d %v", resp.StatusCode, resp.Header)
	}
	for _, c := range resp.Cookies() {
		if c.Name == setupCookie {
			if !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" || c.SameSite != http.SameSiteStrictMode || c.MaxAge <= 0 || c.MaxAge > int(SetupTTL.Seconds()) {
				t.Fatalf("session cookie %+v", c)
			}
			return c.Name + "=" + c.Value
		}
	}
	t.Fatalf("no session cookie: %v", resp.Header)
	return ""
}

// enter opens the entry link and follows its handoff.
func (h *setupHarness) enter(t *testing.T, entry string) string {
	t.Helper()
	return h.handoff(t, h.entryPage(t, entry))
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// fakeSetupApp is an app's setup page: it echoes what it got, redirects,
// sets cookies and speaks a tiny upgraded protocol on /socket.io/.
func fakeSetupApp(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		w.Header().Set("Cache-Control", "public, max-age=3600")
		w.Header().Set("Service-Worker-Allowed", "/")
		json.NewEncoder(w).Encode(map[string]string{
			"path": r.URL.Path, "query": r.URL.RawQuery, "host": r.Host, "auth": r.Header.Get("Authorization"),
			"cookie": r.Header.Get("Cookie"), "proto": r.Header.Get("X-Forwarded-Proto"),
		})
	})
	mux.HandleFunc("/to-internal", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+r.Context().Value(http.LocalAddrContextKey).(net.Addr).String()+"/setup?step=2", http.StatusFound)
	})
	mux.HandleFunc("/to-public", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+r.Host+"/dashboard", http.StatusFound)
	})
	mux.HandleFunc("/to-elsewhere", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://github.com/louislam/uptime-kuma", http.StatusFound)
	})
	mux.HandleFunc("/relative", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/setup", http.StatusFound)
	})
	mux.HandleFunc("/cookies", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "sid=abc; Domain=example.com; Path=/app; HttpOnly")
		w.Header().Add("Set-Cookie", setupCookie+"=stolen; Path=/; Secure")
		w.Header().Add("Set-Cookie", "hatchyard-x=1")
		w.Header().Add("Set-Cookie", "lang=en")
		w.Header().Set("Clear-Site-Data", `"cookies"`)
		io.WriteString(w, "ok")
	})
	mux.HandleFunc("/socket.io/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "websocket" {
			http.Error(w, "no upgrade", 400)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		rw.Flush()
		buf := make([]byte, 64)
		for {
			n, err := rw.Read(buf)
			if err != nil {
				return
			}
			rw.Write(buf[:n])
			rw.Flush()
		}
	})
	return mux
}

// The whole path: a session for a waiting manual app, entered once, then
// the app's own pages at the root of the setup host, with the gateway's
// headers kept from it and its answers cleaned.
func TestSetupProxyServesTheAppAtTheRootOfItsHost(t *testing.T) {
	h := newSetupHarness(t)
	id := h.waiting(t, "status")
	entry := h.session(t, id)
	if !strings.HasPrefix(entry, "https://"+setupTestHost+"/_hatchyard/setup/"+id+"/hys_") {
		t.Fatalf("entry %s", entry)
	}
	cookie := h.enter(t, entry)
	if len(h.targets) == 0 || h.targets[0] != "app-status/status:3001" {
		t.Fatalf("targets %v", h.targets)
	}

	// Only cookies the app set in this session reach it.
	h.get(t, setupTestHost, "/cookies", cookie, nil)
	resp := h.get(t, setupTestHost, "/echo?x=1", cookie+"; lang=en; theme=dark; __Host-other=1; hatchyard_s=2; sid=abc", map[string]string{"Authorization": "Bearer " + h.operator, "Sec-Fetch-Site": "same-origin"})
	if resp.StatusCode != 200 {
		t.Fatalf("echo: %d", resp.StatusCode)
	}
	var got map[string]string
	json.NewDecoder(resp.Body).Decode(&got)
	if got["path"] != "/echo" || got["query"] != "x=1" || got["host"] != setupTestHost || got["proto"] != "https" {
		t.Fatalf("app got %v", got)
	}
	if got["auth"] != "" || got["cookie"] != "lang=en; sid=abc" {
		t.Fatalf("the gateway's headers or cookies reached the app: %v", got)
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Content-Security-Policy") != "default-src 'self'" || resp.Header.Get("Service-Worker-Allowed") != "" {
		t.Fatalf("headers %v", resp.Header)
	}

	// Redirects: the app's internal address and the setup host become
	// paths; another site and relative paths stay as they are.
	for path, want := range map[string]string{
		"/to-internal": "/setup?step=2", "/to-public": "/dashboard",
		"/to-elsewhere": "https://github.com/louislam/uptime-kuma", "/relative": "/setup",
	} {
		if loc := h.get(t, setupTestHost, path, cookie, nil).Header.Get("Location"); loc != want {
			t.Errorf("%s: Location %q, want %q", path, loc, want)
		}
	}

	// Cookies: host-only, Path=/, Secure; the gateway's names cannot be
	// set by the app; no Clear-Site-Data.
	resp = h.get(t, setupTestHost, "/cookies", cookie, nil)
	if resp.Header.Get("Clear-Site-Data") != "" {
		t.Fatal("the app's Clear-Site-Data went through")
	}
	names := map[string]*http.Cookie{}
	for _, c := range resp.Cookies() {
		names[c.Name] = c
	}
	if names[setupCookie] != nil || names["hatchyard-x"] != nil || names["sid"] == nil || names["lang"] == nil {
		t.Fatalf("cookies %v", resp.Header.Values("Set-Cookie"))
	}
	for _, c := range []*http.Cookie{names["sid"], names["lang"]} {
		if c.Domain != "" || c.Path != "/" || !c.Secure {
			t.Fatalf("cookie %s: %v", c.Name, resp.Header.Values("Set-Cookie"))
		}
	}
	if !names["sid"].HttpOnly {
		t.Fatal("HttpOnly was dropped")
	}

	// The gateway's API is not on the setup host, nor the setup proxy on
	// yard; a trailing dot or a port does not change that.
	for _, host := range []string{setupTestHost, setupTestHost + ".", "HATCHYARD-SETUP.example.com.:443", setupTestHost + ":443"} {
		if resp := h.get(t, host, "/api/apps", "", map[string]string{"Authorization": "Bearer " + h.operator}); resp.StatusCode != http.StatusNotFound || strings.Contains(body(t, resp), id) {
			t.Fatalf("%s: the operator API answered on the setup host: %d", host, resp.StatusCode)
		}
	}
	if resp := h.get(t, setupTestHost+".:443", "/echo", cookie, nil); resp.StatusCode != 200 {
		t.Fatalf("setup host with a dot and a port: %d", resp.StatusCode)
	}
	if resp := h.get(t, "yard.example.com", "/echo", cookie, nil); resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("yard host served the app: %d", resp.StatusCode)
	}
}

// Only the setup page itself may drive the session: another site (or
// another app on the stack's domain) cannot post to it, open its socket,
// register a service worker or upgrade to anything but a WebSocket.
func TestSetupProxyRefusesRequestsFromElsewhere(t *testing.T) {
	h := newSetupHarness(t)
	id := h.waiting(t, "status")
	cookie := h.enter(t, h.session(t, id))
	refused := func(what, method string, hdr map[string]string) {
		t.Helper()
		if resp := h.send(t, method, setupTestHost, "/echo", cookie, hdr); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: %d", what, resp.StatusCode)
		}
	}
	refused("another app's origin", "POST", map[string]string{"Origin": "https://wiki.example.com"})
	refused("yard's origin", "POST", map[string]string{"Origin": "https://yard.example.com"})
	refused("http origin", "GET", map[string]string{"Origin": "http://" + setupTestHost})
	refused("null origin", "POST", map[string]string{"Origin": "null"})
	refused("same-site fetch", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty"})
	refused("cross-site form post", "POST", map[string]string{"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"})
	refused("same-site frame", "GET", map[string]string{"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "iframe"})
	refused("service worker", "GET", map[string]string{"Service-Worker": "script", "Sec-Fetch-Site": "same-origin"})
	refused("h2c upgrade", "GET", map[string]string{"Connection": "Upgrade, HTTP2-Settings", "Upgrade": "h2c"})

	// The page's own requests, and a top-level navigation, go through.
	for what, hdr := range map[string]map[string]string{
		"same-origin post": {"Origin": "https://" + setupTestHost, "Sec-Fetch-Site": "same-origin"},
		"navigation":       {"Sec-Fetch-Site": "same-site", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"},
		"no metadata":      {},
	} {
		method := "GET"
		if strings.HasSuffix(what, "post") {
			method = "POST"
		}
		if resp := h.send(t, method, setupTestHost, "/echo", cookie, hdr); resp.StatusCode != 200 {
			t.Fatalf("%s: %d", what, resp.StatusCode)
		}
	}

	// A WebSocket from another origin is refused before it reaches the app.
	conn, err := net.Dial("tcp", h.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /socket.io/?transport=websocket HTTP/1.1\r\nHost: %s\r\nCookie: %s\r\nOrigin: https://wiki.example.com\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", setupTestHost, cookie)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin socket: %v %v", resp, err)
	}
}

// Nothing on the setup host is reachable without a live session for that
// app: no cookie, a wrong token, another app's id, a used-up or ended
// session all get the same 404.
func TestSetupProxyRefusesEverythingElse(t *testing.T) {
	h := newSetupHarness(t)
	id := h.waiting(t, "status")
	other := h.waiting(t, "other")
	entry := h.session(t, id)
	u, _ := url.Parse(entry)
	token := u.Path[strings.LastIndex(u.Path, "/")+1:]

	notFound := func(what string, resp *http.Response) {
		t.Helper()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: %d", what, resp.StatusCode)
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: headers %v", what, resp.Header)
		}
	}
	notFound("no cookie", h.get(t, setupTestHost, "/echo", "", nil))
	notFound("forged cookie", h.get(t, setupTestHost, "/echo", setupCookie+"=hys_"+strings.Repeat("A", 43), nil))
	notFound("entry token as cookie", h.get(t, setupTestHost, "/echo", setupCookie+"="+token, nil))
	notFound("another app's id", h.get(t, setupTestHost, "/_hatchyard/setup/"+other+"/"+token, "", nil))
	notFound("wrong token", h.get(t, setupTestHost, "/_hatchyard/setup/"+id+"/hys_"+strings.Repeat("B", 43), "", nil))
	notFound("other gateway path", h.get(t, setupTestHost, "/_hatchyard/other", "", nil))
	notFound("handoff before entry", h.get(t, setupTestHost, "/_hatchyard/continue/"+token, "", nil))
	// The token works on the setup host only.
	if resp := h.get(t, "yard.example.com", u.Path, "", nil); resp.StatusCode == http.StatusOK {
		t.Fatal("the yard host entered a session")
	}
	// HEAD (a link checker) does not use the entry link up.
	if resp := h.send(t, "HEAD", setupTestHost, u.Path, "", nil); resp.StatusCode != 200 || len(resp.Cookies()) != 0 || resp.Header.Get("Clear-Site-Data") != "" {
		t.Fatalf("HEAD: %d %v", resp.StatusCode, resp.Header)
	}

	next := h.entryPage(t, entry)
	// The entry link works once.
	notFound("second entry", h.get(t, setupTestHost, u.Path, "", nil))
	// The handoff is only for the entry page's own navigation.
	if resp := h.get(t, setupTestHost, next, "", crossSiteNavigation); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site handoff: %d", resp.StatusCode)
	}
	cookie := h.handoff(t, next)
	notFound("second handoff", h.get(t, setupTestHost, next, "", nil))
	if strings.Contains(cookie, token) || strings.Contains(cookie, next[strings.LastIndex(next, "/")+1:]) {
		t.Fatal("the cookie holds the entry token or the handoff code")
	}
	if resp := h.get(t, setupTestHost, "/echo", cookie, nil); resp.StatusCode != 200 {
		t.Fatalf("live session: %d", resp.StatusCode)
	}
	// A new session ends the one before.
	entry2 := h.session(t, id)
	notFound("replaced session", h.get(t, setupTestHost, "/echo", cookie, nil))
	cookie2 := h.enter(t, entry2)
	// Publishing ends it.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "publish", "app": id}); code != http.StatusCreated {
		t.Fatalf("publish: %d %s", code, raw)
	}
	notFound("after publish", h.get(t, setupTestHost, "/echo", cookie2, nil))
}

// A stack has one setup session at a time, for any app: opening one ends
// the other app's, and says so.
func TestOneSetupSessionPerStack(t *testing.T) {
	h := newSetupHarness(t)
	a := h.waiting(t, "status")
	b := h.waiting(t, "status2")
	if code, _, _ := h.do(t, h.operator, "GET", "/api/setup-session", nil); code != http.StatusNotFound {
		t.Fatalf("no session yet: %d", code)
	}
	cookieA := h.enter(t, h.session(t, a))
	code, m, _ := h.do(t, h.operator, "GET", "/api/setup-session", nil)
	if code != 200 || m["app_id"] != a || m["app_name"] != "status" || m["url"] != nil {
		t.Fatalf("live session: %d %v", code, m)
	}
	code, m, raw := h.ask(t, b, h.tokens[b])
	if code != http.StatusCreated || m["ended"] != "status" || m["app_name"] != "status2" {
		t.Fatalf("second app: %d %s", code, raw)
	}
	if resp := h.get(t, setupTestHost, "/echo", cookieA, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("the first app's session lives on: %d", resp.StatusCode)
	}
	if _, m, _ := h.do(t, h.operator, "GET", "/api/setup-session", nil); m["app_id"] != b {
		t.Fatalf("live session %v", m)
	}
	// Two asked at once leave one live session.
	var wg sync.WaitGroup
	for _, id := range []string{a, b, a, b} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			h.ask(t, id, h.tokens[id])
		}(id)
	}
	wg.Wait()
	h.g.setup.mu.Lock()
	cur := h.g.setup.cur
	h.g.setup.mu.Unlock()
	if cur == nil || cur.ctx.Err() != nil {
		t.Fatal("no live session after concurrent asks")
	}
}

// A session lasts SetupTTL, and only while the app waits for its setup.
func TestSetupSessionEndsWithTheTTLAndTheState(t *testing.T) {
	h := newSetupHarness(t)
	id := h.waiting(t, "status")
	cookie := h.enter(t, h.session(t, id))
	h.advance(SetupTTL - time.Minute)
	if resp := h.get(t, setupTestHost, "/echo", cookie, nil); resp.StatusCode != 200 {
		t.Fatalf("before the TTL: %d", resp.StatusCode)
	}
	h.advance(2 * time.Minute)
	if resp := h.get(t, setupTestHost, "/echo", cookie, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("after the TTL: %d", resp.StatusCode)
	}
	// An entry link past its time does not enter either.
	entry := h.session(t, id)
	h.advance(SetupTTL)
	u, _ := url.Parse(entry)
	if resp := h.get(t, setupTestHost, u.Path, "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("late entry: %d", resp.StatusCode)
	}
	// A handoff code lasts minutes, not the session.
	next := h.entryPage(t, h.session(t, id))
	h.advance(setupHandoffTTL + time.Second)
	if resp := h.get(t, setupTestHost, next, "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("late handoff: %d", resp.StatusCode)
	}
	// The sweep drops a session past its time.
	h.session(t, id)
	h.advance(SetupTTL + time.Second)
	if n := h.g.SweepSetupSessions(); n != 1 {
		t.Fatalf("swept %d", n)
	}

	// An app that leaves needs-setup (published, removed) ends its session.
	cookie = h.enter(t, h.session(t, id))
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "running", "message": "ready", "hosts": []string{"status.example.com"}}); code != 200 {
		t.Fatalf("running: %d %s", code, raw)
	}
	if resp := h.get(t, setupTestHost, "/echo", cookie, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("running app: %d", resp.StatusCode)
	}
}

// A session is made only for a manual app waiting for its setup, in its
// own app namespace, by the console that holds the app's setup token.
func TestSetupSessionOnlyForAWaitingManualApp(t *testing.T) {
	h := newSetupHarness(t)
	fresh := h.create(t, "fresh", "uptime-kuma")
	if code, _, raw := h.ask(t, fresh, h.tokens[fresh]); code != http.StatusConflict || !strings.Contains(raw, "waiting for its setup") {
		t.Fatalf("new app: %d %s", code, raw)
	}
	chat := h.create(t, "chat", "open-webui")
	h.do(t, h.agent, "POST", "/api/apps/"+chat+"/status", map[string]any{"state": "needs-setup", "message": "bootstrap failed"})
	if code, _, raw := h.ask(t, chat, h.tokens[chat]); code != http.StatusConflict || !strings.Contains(raw, "sets itself up") {
		t.Fatalf("automatic setup: %d %s", code, raw)
	}
	id := h.waiting(t, "status")
	// An operator key alone is not enough: the app's setup token is needed.
	other := h.waiting(t, "other")
	for _, tok := range []string{"", strings.Repeat("0", 64), h.tokens[other]} {
		if code, _, raw := h.ask(t, id, tok); code != http.StatusForbidden || !strings.Contains(raw, "console that installed") {
			t.Fatalf("token %q: %d %s", tok, code, raw)
		}
	}
	h.nsOK = func(ns, appID string) error {
		return errors.New("namespace " + ns + " is not this app's")
	}
	if code, _, raw := h.ask(t, id, h.tokens[id]); code != http.StatusConflict || !strings.Contains(raw, "not this app's") {
		t.Fatalf("foreign namespace: %d %s", code, raw)
	}
	// A namespace that stops being the app's also stops a session at entry.
	h.nsOK = nil
	entry := h.session(t, id)
	h.nsOK = func(string, string) error { return errors.New("relabelled") }
	u, _ := url.Parse(entry)
	if resp := h.get(t, setupTestHost, u.Path, "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("entry into a foreign namespace: %d", resp.StatusCode)
	}
	h.nsOK = nil
	if code, _, _ := h.do(t, h.agent, "POST", "/api/apps/"+id+"/setup-session", map[string]string{"token": h.tokens[id]}); code != http.StatusForbidden {
		t.Fatalf("agent key: %d", code)
	}
	if code, _, _ := h.ask(t, strings.Repeat("0", 32), ""); code != http.StatusNotFound {
		t.Fatalf("unknown app: %d", code)
	}
	// An app made before setup tokens existed has none: refused, with
	// what to do.
	if err := h.g.store.DeleteSecret(store.AppSecretScope(other), appSetupToken); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := h.ask(t, other, h.tokens[other]); code != http.StatusConflict || !strings.Contains(raw, "install it again") {
		t.Fatalf("app without a setup token: %d %s", code, raw)
	}
	// Audited: made and refused.
	calls, err := h.g.Calls(context.Background(), CallFilter{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	var made, refused int
	for _, c := range calls {
		if c.Tool == "apps.setup_session" {
			if c.Status == StatusOK {
				made++
			} else {
				refused++
			}
		}
	}
	if made != 1 || refused < 6 {
		t.Fatalf("audit: %d made, %d refused", made, refused)
	}
	// Without the stack's domain there is no setup host.
	h.g.opts.Domain = ""
	if code, _, raw := h.ask(t, id, h.tokens[id]); code != http.StatusServiceUnavailable {
		t.Fatalf("no domain: %d %s", code, raw)
	}
}

// Socket.io upgrades to a WebSocket: the upgrade goes through, bytes flow
// both ways, and ending the session closes the connection.
func TestSetupProxyCarriesWebSocketsAndClosesThemAtTheEnd(t *testing.T) {
	h := newSetupHarness(t)
	id := h.waiting(t, "status")
	cookie := h.enter(t, h.session(t, id))
	conn, err := net.Dial("tcp", h.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /socket.io/?EIO=4&transport=websocket HTTP/1.1\r\nHost: %s\r\nCookie: %s\r\nOrigin: https://%s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", setupTestHost, cookie, setupTestHost)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %d", resp.StatusCode)
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(conn, "2probe")
	buf := make([]byte, 6)
	if _, err := io.ReadFull(br, buf); err != nil || string(buf) != "2probe" {
		t.Fatalf("echo %q %v", buf, err)
	}
	h.g.EndSetupSessions(context.Background(), id, "test")
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("the WebSocket stayed open after the session ended")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("the WebSocket was not closed when the session ended")
	}
}

// Refusals are rate limited per address; a live session from that address
// is not.
func TestSetupRefusalsAreRateLimited(t *testing.T) {
	h := newSetupHarness(t)
	id := h.waiting(t, "status")
	cookie := h.enter(t, h.session(t, id))
	from := map[string]string{"X-Forwarded-For": "198.51.100.9"}
	var last int
	for i := 0; i < setupMissPerMin+5; i++ {
		last = h.get(t, setupTestHost, "/", "", from).StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("after %d refusals: %d", setupMissPerMin+5, last)
	}
	if code := h.get(t, setupTestHost, "/echo", cookie, from).StatusCode; code != 200 {
		t.Fatalf("the live session from a busy address: %d", code)
	}
	// Another address is not held back.
	if code := h.get(t, setupTestHost, "/", "", map[string]string{"X-Forwarded-For": "198.51.100.10"}).StatusCode; code != http.StatusNotFound {
		t.Fatalf("other address: %d", code)
	}
}

// The handoff expires every cookie an earlier setup left on the setup host
// (all but the platform's own), and a new session does not forward a
// cookie its app did not set.
func TestHandoffExpiresCookiesAnEarlierSetupLeft(t *testing.T) {
	h := newSetupHarness(t)
	a := h.waiting(t, "status")
	b := h.waiting(t, "status2")
	cookieA := h.enter(t, h.session(t, a))
	h.get(t, setupTestHost, "/cookies", cookieA, nil) // app A sets sid and lang
	next := h.entryPage(t, h.session(t, b))
	left := cookieA + "; sid=abc; lang=en"
	resp := h.get(t, setupTestHost, next, left, map[string]string{"Sec-Fetch-Site": "same-origin", "Sec-Fetch-Mode": "navigate", "Sec-Fetch-Dest": "document"})
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("handoff: %d", resp.StatusCode)
	}
	expired := map[string]bool{}
	var cookieB string
	for _, c := range resp.Cookies() {
		switch {
		case c.Name == setupCookie:
			cookieB = c.Name + "=" + c.Value
		case c.MaxAge < 0 && c.Path == "/" && c.Value == "" && c.Domain == "":
			expired[c.Name] = true
		default:
			t.Fatalf("handoff cookie %+v", c)
		}
	}
	if !expired["sid"] || !expired["lang"] || len(expired) != 2 || cookieB == "" {
		t.Fatalf("expired %v, session %q: %v", expired, cookieB, resp.Header.Values("Set-Cookie"))
	}
	for _, line := range resp.Header.Values("Set-Cookie") {
		if strings.HasPrefix(line, "sid=") && !strings.Contains(line, "Max-Age=0") {
			t.Fatalf("not expired: %s", line)
		}
	}
	// Even if the browser still sends A's cookies, app B does not get them.
	r := h.get(t, setupTestHost, "/echo", cookieB+"; sid=abc; lang=en", nil)
	var got map[string]string
	json.NewDecoder(r.Body).Decode(&got)
	if r.StatusCode != 200 || got["cookie"] != "" {
		t.Fatalf("app B got %d %v", r.StatusCode, got)
	}
}
