package gateway

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/ports"
)

// ipSetup is a gateway in IP mode whose setup proxy has its own listener on
// 127.0.0.1, reached through PROXY lines as the port forwarder sends them.
type ipSetup struct {
	*setupHarness
	addr string // the setup listener
	id   string // a waiting manual app
}

const ipSetupDoor = "127.0.0.1:8081"

func newIPSetup(t *testing.T) *ipSetup {
	t.Helper()
	h := newSetupHarness(t)
	// The app is made first: IP mode refuses new apps for now.
	id := h.waiting(t, "status")
	h.g.opts.Domain, h.g.opts.IP, h.g.opts.SetupURL = "", "203.0.113.10", "http://"+ipSetupDoor
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h.g.SetupHandler(), ReadHeaderTimeout: 5 * time.Second}
	go srv.Serve(ports.NewProxyListener(ln, ports.ProxyOptions{HeaderTimeout: 2 * time.Second}))
	t.Cleanup(func() { srv.Close() })
	return &ipSetup{setupHarness: h, addr: ln.Addr().String(), id: id}
}

// from sends a request to the setup listener as if from the client address
// src, the way the forwarder hands it on.
func (s *ipSetup) from(t *testing.T, src, method, host, path, cookie string, hdr map[string]string) *http.Response {
	t.Helper()
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, s.addr)
		if err != nil {
			return nil, err
		}
		line := ports.ProxyHeader(&net.TCPAddr{IP: net.ParseIP(src), Port: 40000}, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8081})
		if _, err := c.Write([]byte(line)); err != nil {
			c.Close()
			return nil, err
		}
		return c, nil
	}}
	req, _ := http.NewRequest(method, "http://"+host+path, nil)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := (&http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// enterFrom opens a new session's entry link from src (with hdr, as a
// reverse proxy on the server would add) and returns the handoff path.
func (s *ipSetup) entryFrom(t *testing.T, src, host string, hdr map[string]string) string {
	t.Helper()
	entry := s.session(t, s.id)
	u, err := url.Parse(entry)
	if err != nil || u.Scheme != "http" || u.Host != ipSetupDoor {
		t.Fatalf("entry %q", entry)
	}
	resp := s.from(t, src, "GET", host, u.Path, "", hdr)
	m := handoffRe.FindStringSubmatch(body(t, resp))
	if resp.StatusCode != 200 || m == nil {
		t.Fatalf("entry: %d", resp.StatusCode)
	}
	return m[1]
}

func sessionCookie(t *testing.T, resp *http.Response) *http.Cookie {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == setupCookieIP {
			return c
		}
		if c.Name == setupCookie {
			t.Fatalf("IP mode set the __Host- cookie: %v", resp.Header.Values("Set-Cookie"))
		}
	}
	t.Fatalf("no session cookie: %d %v", resp.StatusCode, resp.Header)
	return nil
}

// Over plain http on the bare port (or an SSH tunnel): the cookie is
// hatchyard-setup, not Secure, HttpOnly, SameSite=Strict, and only the
// address that entered may use the handoff and the cookie.
func TestIPModeSetupProxyOnItsOwnPort(t *testing.T) {
	s := newIPSetup(t)
	const me, other = "127.0.0.1", "198.51.100.7"
	handoff := s.entryFrom(t, me, ipSetupDoor, nil)

	// The handoff from another address is refused and stays usable.
	if resp := s.from(t, other, "GET", ipSetupDoor, handoff, "", nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("handoff from another address: %d", resp.StatusCode)
	}
	resp := s.from(t, me, "GET", ipSetupDoor, handoff, "", nil)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("handoff: %d", resp.StatusCode)
	}
	c := sessionCookie(t, resp)
	if c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" || c.MaxAge <= 0 {
		t.Fatalf("session cookie %+v", c)
	}
	cookie := c.Name + "=" + c.Value

	// The app is served; it hears plain http and never sees the cookie.
	resp = s.from(t, me, "GET", ipSetupDoor, "/echo", cookie+"; lang=en", nil)
	if resp.StatusCode != 200 {
		t.Fatalf("echo: %d", resp.StatusCode)
	}
	var got map[string]string
	json.NewDecoder(resp.Body).Decode(&got)
	if got["proto"] != "http" || got["host"] != ipSetupDoor || strings.Contains(got["cookie"], "hatchyard") {
		t.Fatalf("app got %v", got)
	}
	// Its cookies cannot be Secure over http, or the browser drops them.
	resp = s.from(t, me, "GET", ipSetupDoor, "/cookies", cookie, nil)
	for _, ck := range resp.Cookies() {
		if ck.Secure || ck.Name == setupCookieIP || ck.Name == setupCookie {
			t.Fatalf("app cookie %+v", ck)
		}
	}

	// The same cookie from another address (another app's server that
	// was sent it, since every port shares one cookie jar) is refused.
	if resp := s.from(t, other, "GET", ipSetupDoor, "/echo", cookie, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("replayed cookie: %d", resp.StatusCode)
	}
	// X-Forwarded-For from a peer off the server is not believed.
	if resp := s.from(t, other, "GET", ipSetupDoor, "/echo", cookie, map[string]string{"X-Forwarded-For": me}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("forged X-Forwarded-For: %d", resp.StatusCode)
	}

	// Origin: the scheme and the request's own host, nothing else.
	for origin, want := range map[string]int{
		"http://" + ipSetupDoor:     200,
		"https://" + ipSetupDoor:    200,
		"http://127.0.0.1:9000":     http.StatusForbidden, // another app's port
		"http://127.0.0.1:8080":     http.StatusForbidden, // the gateway's door
		"https://setup.example.com": http.StatusForbidden,
		"null":                      http.StatusForbidden,
	} {
		if resp := s.from(t, me, "POST", ipSetupDoor, "/echo", cookie, map[string]string{"Origin": origin}); resp.StatusCode != want {
			t.Errorf("origin %s: %d, want %d", origin, resp.StatusCode, want)
		}
	}
	// The setup listener serves nothing but the setup proxy.
	if resp := s.from(t, me, "GET", ipSetupDoor, "/api/apps", "", map[string]string{"Authorization": "Bearer " + s.operator}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("the operator API answered on the setup port: %d", resp.StatusCode)
	}
}

// Behind a reverse proxy with TLS on the server itself: the browser's
// address comes from X-Forwarded-For, the cookie is Secure, and the
// origin is the proxy's name.
func TestIPModeSetupProxyBehindAReverseProxy(t *testing.T) {
	s := newIPSetup(t)
	const proxy, browser = "127.0.0.1", "203.0.113.50"
	const name = "setup.example.com"
	via := func(client string) map[string]string {
		return map[string]string{"X-Forwarded-For": client, "X-Forwarded-Proto": "https"}
	}
	handoff := s.entryFrom(t, proxy, name, via(browser))
	if resp := s.from(t, proxy, "GET", name, handoff, "", via("203.0.113.99")); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("handoff for another browser: %d", resp.StatusCode)
	}
	resp := s.from(t, proxy, "GET", name, handoff, "", via(browser))
	c := sessionCookie(t, resp)
	if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie over https: %+v", c)
	}
	cookie := c.Name + "=" + c.Value
	hdr := via(browser)
	hdr["Origin"] = "https://" + name
	resp = s.from(t, proxy, "POST", name, "/echo", cookie, hdr)
	if resp.StatusCode != 200 {
		t.Fatalf("echo: %d", resp.StatusCode)
	}
	var got map[string]string
	json.NewDecoder(resp.Body).Decode(&got)
	if got["proto"] != "https" || got["host"] != name {
		t.Fatalf("app got %v", got)
	}
	if resp := s.from(t, proxy, "GET", name, "/echo", cookie, via("203.0.113.99")); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("another browser's request: %d", resp.StatusCode)
	}
}

// In IP mode the gateway's own port routes nothing by host name, and new
// apps, templates and building blocks are refused plainly for now.
func TestIPModeGatewayRefusesWhatIsNotReady(t *testing.T) {
	s := newIPSetup(t)
	srv := httptest.NewServer(s.g.Handler())
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/echo", nil)
	req.Host = "hatchyard-setup."
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode == 200 {
		t.Fatal("the gateway's port served the setup proxy")
	}

	code, _, raw := s.do(t, s.operator, "POST", "/api/apps", map[string]any{"name": "blog", "recipe": "uptime-kuma", "size": "small"})
	if code != http.StatusConflict || !strings.Contains(raw, "Deploying an app is not yet in IP mode; it is coming next") {
		t.Fatalf("create app: %d %s", code, raw)
	}
	ctx := context.Background()
	if _, err := s.g.CreateApp(ctx, "ops", AppInput{Name: "site", Template: "blog"}); err == nil || !strings.Contains(err.Error(), "Deploying a template is not yet in IP mode") {
		t.Fatalf("template: %v", err)
	}
	for kind, want := range map[string]string{"bundle": "Adding a building block", "": "Adding a building block", "recipe": "Deploying an app", "template": "Deploying a template"} {
		_, err := s.g.QueueInstall(ctx, "ops", InstallInput{Kind: kind, Action: "add", Bundle: "gitea", App: s.id})
		if err == nil || !strings.Contains(err.Error(), want+" is not yet in IP mode") {
			t.Errorf("queue %q: %v", kind, err)
		}
		if err != nil && strings.Contains(strings.ToLower(err.Error()), "bundle") {
			t.Errorf("queue %q says bundle: %v", kind, err)
		}
	}
}

func TestNewRefusesMixedModes(t *testing.T) {
	st := newTestGateway(t).store
	for name, o := range map[string]Options{
		"both":        {Domain: "example.com", IP: "203.0.113.10"},
		"not an ip":   {IP: "example.com"},
		"bad url":     {IP: "203.0.113.10", SetupURL: "ftp://127.0.0.1:8081"},
		"url path":    {IP: "203.0.113.10", SetupURL: "http://127.0.0.1:8081/x"},
		"url no host": {IP: "203.0.113.10", SetupURL: "http://"},
	} {
		if _, err := New(st, o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
