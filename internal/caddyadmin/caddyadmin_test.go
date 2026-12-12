package caddyadmin

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const (
	appA = "0123456789abcdef0123456789abcdef"
	appB = "fedcba9876543210fedcba9876543210"
)

// fakeCaddy is the part of Caddy's admin API the client uses: the HTTP
// servers' routes, by config path and by @id. Like Caddy, it accepts only
// the Host values "", 127.0.0.1 and ::1 over its unix socket.
type fakeCaddy struct {
	mu      sync.Mutex
	servers map[string]*fakeServer
	calls   []string
}

type fakeServer struct {
	Listen []string          `json:"listen"`
	Routes []json.RawMessage `json:"routes,omitempty"`
	// hasRoutes tells a missing list from an empty one.
	hasRoutes bool
}

func (f *fakeCaddy) find(id string) (*fakeServer, int) {
	for _, s := range f.servers {
		for i, r := range s.Routes {
			var m struct {
				ID string `json:"@id"`
			}
			_ = json.Unmarshal(r, &m)
			if m.ID == id {
				return s, i
			}
		}
	}
	return nil, -1
}

func (f *fakeCaddy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if h := r.Host; h != "" && h != "127.0.0.1" && h != "::1" {
		http.Error(w, `{"error":"host not allowed: `+h+`"}`, http.StatusForbidden)
		return
	}
	body := func() json.RawMessage {
		var b json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&b)
		return b
	}
	p := r.URL.Path
	if id, ok := strings.CutPrefix(p, "/id/"); ok {
		s, i := f.find(id)
		if s == nil {
			http.Error(w, `{"error":"unknown object ID '`+id+`'"}`, http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodPatch:
			s.Routes[i] = body()
		case http.MethodDelete:
			s.Routes = append(s.Routes[:i], s.Routes[i+1:]...)
		}
		return
	}
	if p == "/config/apps/http/servers" && r.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(f.servers)
		return
	}
	rest, ok := strings.CutPrefix(p, "/config/apps/http/servers/")
	if !ok {
		http.Error(w, `{"error":"invalid traversal path at: `+p+`"}`, http.StatusBadRequest)
		return
	}
	parts := strings.Split(rest, "/")
	s := f.servers[parts[0]]
	if s == nil || len(parts) < 2 || parts[1] != "routes" {
		http.Error(w, `{"error":"invalid traversal path at: `+p+`"}`, http.StatusBadRequest)
		return
	}
	switch {
	case len(parts) == 2 && r.Method == http.MethodGet:
		if !s.hasRoutes {
			_, _ = w.Write([]byte("null\n"))
			return
		}
		_ = json.NewEncoder(w).Encode(s.Routes)
	case len(parts) == 2 && r.Method == http.MethodPut:
		if s.hasRoutes {
			http.Error(w, `{"error":"key already exists: routes"}`, http.StatusConflict)
			return
		}
		_ = json.Unmarshal(body(), &s.Routes)
		s.hasRoutes = true
	case len(parts) == 2 && r.Method == http.MethodPatch:
		_ = json.Unmarshal(body(), &s.Routes)
		s.hasRoutes = true
	case len(parts) == 3 && r.Method == http.MethodPut:
		i, err := strconv.Atoi(parts[2])
		if err != nil || i > len(s.Routes) {
			http.Error(w, `{"error":"bad index"}`, http.StatusBadRequest)
			return
		}
		s.Routes = append(s.Routes[:i], append([]json.RawMessage{body()}, s.Routes[i:]...)...)
	default:
		http.Error(w, `{"error":"unsupported"}`, http.StatusBadRequest)
	}
}

// newFake serves a fake Caddy on a unix socket and returns a client for it.
func newFake(t *testing.T, servers map[string]*fakeServer) (*fakeCaddy, *Client) {
	t.Helper()
	dir, err := os.MkdirTemp("", "hyc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "admin.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("no unix sockets here: %v", err)
	}
	f := &fakeCaddy{servers: servers}
	srv := httptest.NewUnstartedServer(f)
	srv.Listener = l
	srv.Start()
	t.Cleanup(srv.Close)
	return f, New(sock)
}

// starting is what the Caddyfile in compose.yaml makes: one server, with
// the console and gateway route.
func starting(listen string) map[string]*fakeServer {
	console := json.RawMessage(`{"match":[{"host":["console.example.com","yard.example.com"]}],"handle":[{"handler":"subroute"}],"terminal":true}`)
	return map[string]*fakeServer{"srv0": {Listen: []string{listen}, Routes: []json.RawMessage{console}, hasRoutes: true}}
}

func TestRoutes(t *testing.T) {
	f, c := newFake(t, starting(":443"))
	ctx := context.Background()
	a := Route{App: appA, Host: "status.example.com", Upstream: "hy-" + appA + ":3001"}
	if err := c.PutRoute(ctx, a); err != nil {
		t.Fatal(err)
	}
	b := Route{App: appB, Host: "stats.example.com", Upstream: "hy-" + appB + ":3000"}
	if err := c.PutRoute(ctx, b); err != nil {
		t.Fatal(err)
	}
	got, err := c.Routes(ctx)
	if err != nil || len(got) != 2 || !got[0].equal(b) || !got[1].equal(a) {
		t.Fatalf("routes %+v %v", got, err)
	}
	// The console route stays last, untouched.
	if n := len(f.servers["srv0"].Routes); n != 3 || !strings.Contains(string(f.servers["srv0"].Routes[2]), "console.example.com") {
		t.Fatalf("server routes %d", n)
	}
	var first caddyRoute
	_ = json.Unmarshal(f.servers["srv0"].Routes[0], &first)
	if first.ID != "hy-route_"+appB+"_stats.example.com" || !first.Terminal || first.Handle[0]["handler"] != "reverse_proxy" {
		t.Errorf("route JSON %+v", first)
	}

	// The same route again changes nothing; a new upstream replaces it in place.
	n := len(f.calls)
	if err := c.PutRoute(ctx, a); err != nil {
		t.Fatal(err)
	}
	for _, call := range f.calls[n:] {
		if !strings.HasPrefix(call, "GET ") {
			t.Errorf("putting the same route again called %s", call)
		}
	}
	a.Upstream = "hy-" + appA + ":8080"
	if err := c.PutRoute(ctx, a); err != nil {
		t.Fatal(err)
	}
	got, _ = c.Routes(ctx)
	if len(got) != 2 || !got[1].equal(a) {
		t.Fatalf("after replace %+v", got)
	}

	// One host, one app.
	if err := c.PutRoute(ctx, Route{App: appB, Host: "status.example.com", Upstream: "hy-" + appB + ":1"}); err == nil {
		t.Error("an app took another app's host")
	}

	if ok, err := c.RouteHosts(ctx, "status.example.com"); !ok || err != nil {
		t.Errorf("RouteHosts %v %v", ok, err)
	}
	if err := c.RemoveApp(ctx, appA); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveRoute(ctx, appA, "status.example.com"); err != nil {
		t.Errorf("removing a route that is gone: %v", err)
	}
	got, _ = c.Routes(ctx)
	if len(got) != 1 || !got[0].equal(b) {
		t.Fatalf("after remove %+v", got)
	}
	if ok, _ := c.RouteHosts(ctx, "status.example.com"); ok {
		t.Error("a removed host is still approved")
	}
}

func TestRoutesOnEmptyServer(t *testing.T) {
	servers := map[string]*fakeServer{"srv0": {Listen: []string{":8080"}}}
	f, c := newFake(t, servers)
	ctx := context.Background()
	r := Route{App: appA, Host: "status.localhost", Upstream: "hy-" + appA + ":3001"}
	if err := c.PutRoute(ctx, r); err != nil {
		t.Fatal(err)
	}
	// An empty list (not a missing one) is replaced.
	f.servers["srv0"].Routes = []json.RawMessage{}
	if err := c.PutRoute(ctx, r); err != nil {
		t.Fatal(err)
	}
	if got, _ := c.Routes(ctx); len(got) != 1 {
		t.Fatalf("routes %+v", got)
	}
}

func TestServerChoice(t *testing.T) {
	servers := starting(":443")
	servers["srv1"] = &fakeServer{Listen: []string{":80"}}
	_, c := newFake(t, servers)
	if s, err := c.server(context.Background()); err != nil || s != "srv0" {
		t.Errorf("%q %v", s, err)
	}
	servers["srv2"] = &fakeServer{Listen: []string{":8443", ":443"}}
	if _, err := c.server(context.Background()); err == nil {
		t.Error("two :443 servers and no choice made")
	}
	c.Server = "srv2"
	if s, err := c.server(context.Background()); err != nil || s != "srv2" {
		t.Errorf("%q %v", s, err)
	}
	c.Server = "../x"
	if _, err := c.server(context.Background()); err == nil {
		t.Error("a path as a server name")
	}
}

func TestRouteChecks(t *testing.T) {
	_, c := newFake(t, starting(":443"))
	for _, r := range []Route{
		{App: "x", Host: "a.example.com", Upstream: "hy-a:1"},
		{App: appA, Host: "A.example.com", Upstream: "hy-a:1"},
		{App: appA, Host: "a.example.com/../", Upstream: "hy-a:1"},
		{App: appA, Host: "a_b.example.com", Upstream: "hy-a:1"},
		{App: appA, Host: "a.example.com", Upstream: "192.0.2.1:22"},
		{App: appA, Host: "a.example.com", Upstream: "hy-a:0"},
		{App: appA, Host: "a.example.com", Upstream: "hy-a"},
		{App: appA, Host: "a.example.com", Upstream: "hy-a:1", Allow: []string{"192.0.2.0/24"}},
		{App: appA, Host: "a.example.com", Upstream: "hy-a:1", Restricted: true, Allow: []string{"0.0.0.0/0"}},
		{App: appA, Host: "a.example.com", Upstream: "hy-a:1", Restricted: true, Allow: []string{"192.0.2.7/24"}},
		{App: appA, Host: "a.example.com", Upstream: "hy-a:1", Restricted: true, Allow: []string{"head office"}},
	} {
		if err := c.PutRoute(context.Background(), r); err == nil {
			t.Errorf("%+v was put", r)
		}
	}
}

// TestAllowList: a restricted route lets only its ranges through, by the
// connection's address, and answers everyone else 403; restricted with
// no ranges answers everyone 403. Both read back as they were put, and
// opening the app again turns the route back into a plain proxy.
func TestAllowList(t *testing.T) {
	f, c := newFake(t, starting(":443"))
	ctx := context.Background()
	a := Route{App: appA, Host: "status.example.com", Upstream: "hy-" + appA + ":3001", Restricted: true, Allow: []string{"192.0.2.0/24", "2001:db8::/48"}}
	if err := c.PutRoute(ctx, a); err != nil {
		t.Fatal(err)
	}
	raw := string(f.servers["srv0"].Routes[0])
	for _, want := range []string{`"handler":"subroute"`, `"remote_ip":{"ranges":["192.0.2.0/24","2001:db8::/48"]}`, `"status_code":403`, `"dial":"hy-` + appA + `:3001"`} {
		if !strings.Contains(raw, want) {
			t.Errorf("route JSON lacks %s: %s", want, raw)
		}
	}
	if strings.Contains(raw, "client_ip") || strings.Contains(raw, "X-Forwarded-For") {
		t.Errorf("the allow list must match the connection's address: %s", raw)
	}
	got, _ := c.Routes(ctx)
	if len(got) != 1 || !got[0].equal(a) {
		t.Fatalf("read back %+v", got)
	}

	// This server's own ranges get 403 before the list is read: Docker's
	// port forwarding shows its own address for a client it proxies.
	a.Refuse = []string{"10.200.0.0/13", "172.16.0.0/12", "fc00::/7"}
	if err := c.PutRoute(ctx, a); err != nil {
		t.Fatal(err)
	}
	raw = string(f.servers["srv0"].Routes[0])
	deny := strings.Index(raw, `"remote_ip":{"ranges":["10.200.0.0/13","172.16.0.0/12","fc00::/7"]}`)
	allow := strings.Index(raw, `"remote_ip":{"ranges":["192.0.2.0/24","2001:db8::/48"]}`)
	if deny < 0 || allow < 0 || deny > allow || strings.Count(raw, `"status_code":403`) != 2 {
		t.Errorf("the refused ranges are not matched first: %s", raw)
	}
	if got, _ := c.Routes(ctx); len(got) != 1 || !got[0].equal(a) || !slices.Equal(got[0].Allow, a.Allow) || got[0].Upstream != a.Upstream {
		t.Fatalf("read back %+v", got)
	}
	// A listed network inside them is refused, in plain words.
	bad := a
	bad.Allow = []string{"192.0.2.0/24", "172.17.0.0/16"}
	if err := c.PutRoute(ctx, bad); err == nil || !strings.Contains(err.Error(), "172.17.0.0/16 overlaps 172.16.0.0/12, a range inside this server") {
		t.Errorf("overlap: %v", err)
	}

	locked := Route{App: appA, Host: "status.example.com", Upstream: a.Upstream, Restricted: true}
	if err := c.PutRoute(ctx, locked); err != nil {
		t.Fatal(err)
	}
	raw = string(f.servers["srv0"].Routes[0])
	if strings.Contains(raw, "reverse_proxy") || !strings.Contains(raw, `"status_code":403`) {
		t.Errorf("a locked app with no networks must reach nobody: %s", raw)
	}
	if got, _ := c.Routes(ctx); len(got) != 1 || !got[0].equal(locked) {
		t.Fatalf("read back %+v", got)
	}

	open := Route{App: appA, Host: "status.example.com", Upstream: a.Upstream}
	if err := c.PutRoute(ctx, open); err != nil {
		t.Fatal(err)
	}
	raw = string(f.servers["srv0"].Routes[0])
	if strings.Contains(raw, "subroute") || strings.Contains(raw, "403") {
		t.Errorf("an open app is still restricted: %s", raw)
	}
}

func TestErrors(t *testing.T) {
	c := New(filepath.Join(os.TempDir(), "no-such-caddy.sock"))
	if _, err := c.Routes(context.Background()); err == nil || !strings.Contains(err.Error(), "could not reach") {
		t.Errorf("%v", err)
	}
	e := &apiError{Status: 404}
	if !errors.Is(e, ErrNotFound) {
		t.Error("404 is not ErrNotFound")
	}
}

func TestAskHandler(t *testing.T) {
	set := HostSet{
		Fixed: []string{"console.example.com", "yard.example.com"},
		More: func(_ context.Context, h string) (bool, error) {
			if h == "broken.example.com" {
				return false, errors.New("no answer")
			}
			return h == "status.example.com", nil
		},
	}
	h := AskHandler(set.Allowed)
	for _, c := range []struct {
		method, domain string
		want           int
	}{
		{"GET", "console.example.com", 200},
		{"GET", "yard.example.com", 200},
		{"GET", "status.example.com", 200},
		{"GET", "Status.Example.com.", 200},
		{"GET", "other.example.com", 404},
		{"GET", "", 404},
		{"GET", "localhost", 404},
		{"GET", "a b.example.com", 404},
		{"GET", "192.0.2.1", 404},
		{"GET", "broken.example.com", 503},
		{"POST", "status.example.com", 405},
	} {
		req := httptest.NewRequest(c.method, "/internal/tls-ask?domain="+strings.ReplaceAll(c.domain, " ", "%20"), nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != c.want {
			t.Errorf("%s %q: %d, want %d", c.method, c.domain, w.Code, c.want)
		}
	}
	if ok, _ := (HostSet{}).Allowed(context.Background(), "x.example.com"); ok {
		t.Error("an empty set allowed a host")
	}
}
