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
	"strings"
	"sync"
	"testing"
	"time"
)

const setupTestHost = "hatchyard-setup.example.com"

// setupHarness is a gateway for example.com whose setup proxy reaches a
// fake app, with a clock the test moves.
type setupHarness struct {
	appsHarness
	app     *httptest.Server
	mu      sync.Mutex
	now     time.Time
	targets []string // namespace/service:port the proxy was sent to
	nsOK    func(ns, id string) error
}

func newSetupHarness(t *testing.T) *setupHarness {
	t.Helper()
	g := gatewayWithSecrets(t)
	h := &setupHarness{now: time.Now()}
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

// waiting makes an Uptime Kuma app that waits for its manual setup.
func (h *setupHarness) waiting(t *testing.T, name string) string {
	t.Helper()
	id := h.createApp(t, name, "uptime-kuma")
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+id+"/status", map[string]any{"state": "needs-setup", "message": "finish the setup"}); code != 200 {
		t.Fatalf("needs-setup: %d %s", code, raw)
	}
	return id
}

// session asks for a setup session and returns its entry URL.
func (h *setupHarness) session(t *testing.T, id string) string {
	t.Helper()
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps/"+id+"/setup-session", map[string]string{"by": "ann@example.test"})
	if code != http.StatusCreated {
		t.Fatalf("setup session: %d %s", code, raw)
	}
	return m["url"].(string)
}

// get sends a request to the gateway as the browser would on host.
func (h *setupHarness) get(t *testing.T, host, path, cookie string, hdr map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("GET", h.srv.URL+path, nil)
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

// enter opens the entry URL and returns the session cookie it sets.
func (h *setupHarness) enter(t *testing.T, entry string) string {
	t.Helper()
	u, err := url.Parse(entry)
	if err != nil || u.Scheme != "https" || u.Host != setupTestHost {
		t.Fatalf("entry URL %q", entry)
	}
	resp := h.get(t, u.Host, u.Path, "", nil)
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("enter: %d %v", resp.StatusCode, resp.Header)
	}
	for _, c := range resp.Cookies() {
		if c.Name == setupCookie {
			if !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" || c.MaxAge <= 0 || c.MaxAge > int(SetupTTL.Seconds()) {
				t.Fatalf("session cookie %+v", c)
			}
			return c.Name + "=" + c.Value
		}
	}
	t.Fatalf("no session cookie: %v", resp.Header)
	return ""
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

	resp := h.get(t, setupTestHost, "/echo?x=1", cookie+"; theme=dark", map[string]string{"Authorization": "Bearer " + h.operator})
	if resp.StatusCode != 200 {
		t.Fatalf("echo: %d", resp.StatusCode)
	}
	var got map[string]string
	json.NewDecoder(resp.Body).Decode(&got)
	if got["path"] != "/echo" || got["query"] != "x=1" || got["host"] != setupTestHost || got["proto"] != "https" {
		t.Fatalf("app got %v", got)
	}
	if got["auth"] != "" || strings.Contains(got["cookie"], setupCookie) || got["cookie"] != "theme=dark" {
		t.Fatalf("the gateway's headers reached the app: %v", got)
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Content-Security-Policy") != "default-src 'self'" {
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

	// Cookies: host-only, Path=/, Secure; the session cookie cannot be
	// set by the app; no Clear-Site-Data.
	resp = h.get(t, setupTestHost, "/cookies", cookie, nil)
	if resp.Header.Get("Clear-Site-Data") != "" {
		t.Fatal("the app's Clear-Site-Data went through")
	}
	names := map[string]*http.Cookie{}
	for _, c := range resp.Cookies() {
		names[c.Name] = c
	}
	if names[setupCookie] != nil || names["sid"] == nil || names["lang"] == nil {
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
	// yard.
	if resp := h.get(t, setupTestHost, "/api/apps", "", map[string]string{"Authorization": "Bearer " + h.operator}); resp.StatusCode != http.StatusNotFound || strings.Contains(body(t, resp), id) {
		t.Fatalf("the operator API answered on the setup host: %d", resp.StatusCode)
	}
	if resp := h.get(t, "yard.example.com", "/echo", cookie, nil); resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("yard host served the app: %d", resp.StatusCode)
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
	notFound("token as cookie of another name", h.get(t, setupTestHost, "/echo", "x="+token, nil))
	notFound("another app's id", h.get(t, setupTestHost, "/_hatchyard/setup/"+other+"/"+token, "", nil))
	notFound("wrong token", h.get(t, setupTestHost, "/_hatchyard/setup/"+id+"/hys_"+strings.Repeat("B", 43), "", nil))
	notFound("other gateway path", h.get(t, setupTestHost, "/_hatchyard/other", "", nil))
	// The token works on the setup host only.
	if resp := h.get(t, "yard.example.com", u.Path, "", nil); resp.StatusCode == http.StatusSeeOther {
		t.Fatal("the yard host entered a session")
	}

	cookie := h.enter(t, entry)
	if resp := h.get(t, setupTestHost, "/echo", cookie, nil); resp.StatusCode != 200 {
		t.Fatalf("live session: %d", resp.StatusCode)
	}
	// The entry link works once, and the token is not the cookie.
	notFound("second entry", h.get(t, setupTestHost, u.Path, "", nil))
	notFound("entry token as cookie", h.get(t, setupTestHost, "/echo", setupCookie+"="+token, nil))
	if strings.Contains(cookie, token) {
		t.Fatal("the cookie holds the entry token")
	}
	// A new session ends the one before.
	entry2 := h.session(t, id)
	notFound("replaced session", h.get(t, setupTestHost, "/echo", cookie, nil))
	notFound("replaced entry", h.get(t, setupTestHost, u.Path, "", nil))
	cookie2 := h.enter(t, entry2)
	// Publishing ends it.
	if code, _, raw := h.do(t, h.operator, "POST", "/api/installs", map[string]any{"kind": "recipe", "action": "publish", "app": id}); code != http.StatusCreated {
		t.Fatalf("publish: %d %s", code, raw)
	}
	notFound("after publish", h.get(t, setupTestHost, "/echo", cookie2, nil))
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
	// The sweep drops sessions past their time.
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
// own app namespace, by an operator key.
func TestSetupSessionOnlyForAWaitingManualApp(t *testing.T) {
	h := newSetupHarness(t)
	fresh := h.createApp(t, "fresh", "uptime-kuma")
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps/"+fresh+"/setup-session", map[string]string{}); code != http.StatusConflict || !strings.Contains(raw, "waiting for its setup") {
		t.Fatalf("new app: %d %s", code, raw)
	}
	chat := h.createApp(t, "chat", "open-webui")
	h.do(t, h.agent, "POST", "/api/apps/"+chat+"/status", map[string]any{"state": "needs-setup", "message": "bootstrap failed"})
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps/"+chat+"/setup-session", map[string]string{}); code != http.StatusConflict || !strings.Contains(raw, "sets itself up") {
		t.Fatalf("automatic setup: %d %s", code, raw)
	}
	id := h.waiting(t, "status")
	h.nsOK = func(ns, appID string) error {
		return errors.New("namespace " + ns + " is not this app's")
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps/"+id+"/setup-session", map[string]string{}); code != http.StatusConflict || !strings.Contains(raw, "not this app's") {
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
	if code, _, _ := h.do(t, h.agent, "POST", "/api/apps/"+id+"/setup-session", map[string]string{}); code != http.StatusForbidden {
		t.Fatalf("agent key: %d", code)
	}
	if code, _, _ := h.do(t, h.operator, "POST", "/api/apps/"+strings.Repeat("0", 32)+"/setup-session", map[string]string{}); code != http.StatusNotFound {
		t.Fatalf("unknown app: %d", code)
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
	if made != 1 || refused < 3 {
		t.Fatalf("audit: %d made, %d refused", made, refused)
	}
	// Without the stack's domain there is no setup host.
	h.g.opts.Domain = ""
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps/"+id+"/setup-session", map[string]string{}); code != http.StatusServiceUnavailable {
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
	fmt.Fprintf(conn, "GET /socket.io/?EIO=4&transport=websocket HTTP/1.1\r\nHost: %s\r\nCookie: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n", setupTestHost, cookie)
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

// Refusals are rate limited per address.
func TestSetupRefusalsAreRateLimited(t *testing.T) {
	h := newSetupHarness(t)
	var last int
	for i := 0; i < setupMissPerMin+5; i++ {
		last = h.get(t, setupTestHost, "/", "", map[string]string{"X-Forwarded-For": "198.51.100.9"}).StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("after %d refusals: %d", setupMissPerMin+5, last)
	}
	// Another address is not held back.
	if code := h.get(t, setupTestHost, "/", "", map[string]string{"X-Forwarded-For": "198.51.100.10"}).StatusCode; code != http.StatusNotFound {
		t.Fatalf("other address: %d", code)
	}
}
