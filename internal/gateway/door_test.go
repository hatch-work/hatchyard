package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// fakeConsole is the console's side of the door: a token endpoint that
// takes codes the test made and rotates refresh tokens (a reused one is
// refused, as the console's reuse detection does), the ID-token keys, and
// the team's members.
type fakeConsole struct {
	t      *testing.T
	srv    *httptest.Server
	key    *ecdsa.PrivateKey
	secret string

	mu       sync.Mutex
	codes    map[string]fakeGrant // code -> grant
	refresh  map[string]fakeGrant // live refresh token -> grant
	used     map[string]bool      // refresh tokens rotated away
	revoked  map[string]bool      // subs whose grants were revoked
	down     bool
	noIDTok  bool // refreshes answer without an ID token
	refreshN atomic.Int32
	reused   atomic.Int32
	hosts    []string
	delay    time.Duration
	members  []DoorMember
	now      func() time.Time
}

type fakeGrant struct {
	sub, team, role, email string
	nonce, challenge       string
}

const doorTestTeam = "41"

func newFakeConsole(t *testing.T) *fakeConsole {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeConsole{t: t, key: key, secret: strings.Repeat("s", 40), codes: map[string]fakeGrant{}, refresh: map[string]fakeGrant{},
		used: map[string]bool{}, revoked: map[string]bool{}, now: time.Now}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/oauth/token", f.token)
	mux.HandleFunc("GET /api/oauth/jwks", func(w http.ResponseWriter, r *http.Request) {
		set := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &f.key.PublicKey, KeyID: "id-1", Algorithm: "ES256", Use: "sig"}}}
		json.NewEncoder(w).Encode(set)
	})
	mux.HandleFunc("GET /api/door/members", func(w http.ResponseWriter, r *http.Request) {
		if !f.client(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"members": f.members})
	})
	mux.HandleFunc("PUT /api/door/hosts", func(w http.ResponseWriter, r *http.Request) {
		if !f.client(r) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var in struct{ Hosts []string }
		json.NewDecoder(r.Body).Decode(&in)
		f.mu.Lock()
		f.hosts = in.Hosts
		f.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	f.srv = httptest.NewTLSServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeConsole) client(r *http.Request) bool {
	id, secret, ok := r.BasicAuth()
	return ok && id == "gw-7" && secret == f.secret
}

// idToken signs an ID token for g.
func (f *fakeConsole) idToken(g fakeGrant, nonce string, mod func(map[string]any)) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: f.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "id-1"))
	if err != nil {
		f.t.Fatal(err)
	}
	now := f.now()
	c := map[string]any{"iss": f.srv.URL, "sub": g.sub, "aud": "gw-7", "azp": "gw-7", "exp": now.Add(5 * time.Minute).Unix(),
		"iat": now.Unix(), "email": g.email, "team_id": g.team, "role": g.role, "site_admin": false}
	if g.team == "" {
		c["team_id"], c["role"] = nil, nil
	}
	if nonce != "" {
		c["nonce"] = nonce
	}
	if mod != nil {
		mod(c)
	}
	b, _ := json.Marshal(c)
	sig, err := signer.Sign(b)
	if err != nil {
		f.t.Fatal(err)
	}
	s, _ := sig.CompactSerialize()
	return s
}

func (f *fakeConsole) token(w http.ResponseWriter, r *http.Request) {
	if !f.client(r) {
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
		return
	}
	f.mu.Lock()
	down, delay := f.down, f.delay
	f.mu.Unlock()
	if down {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	r.ParseForm()
	fail := func() {
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
	}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		f.mu.Lock()
		g, ok := f.codes[r.PostForm.Get("code")]
		delete(f.codes, r.PostForm.Get("code"))
		f.mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge || !strings.HasSuffix(r.PostForm.Get("redirect_uri"), "/.hatchyard/door/callback") {
			fail()
			return
		}
		rt := doorRandom(16)
		f.mu.Lock()
		f.refresh[rt] = g
		f.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]any{"id_token": f.idToken(g, g.nonce, nil), "refresh_token": rt, "access_token": "at", "token_type": "Bearer"})
	case "refresh_token":
		f.refreshN.Add(1)
		time.Sleep(delay)
		old := r.PostForm.Get("refresh_token")
		f.mu.Lock()
		g, ok := f.refresh[old]
		if f.used[old] {
			f.reused.Add(1)
		}
		if !ok || f.revoked[g.sub] {
			f.mu.Unlock()
			fail()
			return
		}
		delete(f.refresh, old)
		f.used[old] = true
		rt := doorRandom(16)
		f.refresh[rt] = g
		f.mu.Unlock()
		f.mu.Lock()
		noID := f.noIDTok
		f.mu.Unlock()
		if noID {
			json.NewEncoder(w).Encode(map[string]any{"refresh_token": rt, "token_type": "Bearer"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"id_token": f.idToken(g, "", nil), "refresh_token": rt, "token_type": "Bearer"})
	default:
		fail()
	}
}

// doorHarness is the sleep harness with a fake console as the door
// client's, and the app "chat" (chat.example.com) private.
type doorHarness struct {
	*sleepHarness
	console  *fakeConsole
	nofollow *http.Client
}

func newDoorHarness(t *testing.T) *doorHarness {
	t.Helper()
	h := &doorHarness{sleepHarness: newSleepHarness(t), console: newFakeConsole(t),
		nofollow: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	h.g.tokenHTTP = h.console.srv.Client()
	h.console.now = h.clock.Now
	code, _, raw := h.do(t, h.operator, "PUT", "/api/admin/door-client", map[string]any{
		"client_id": "gw-7", "client_secret": h.console.secret, "issuer": h.console.srv.URL, "team_id": doorTestTeam, "install_id": 7})
	if code != http.StatusOK || strings.Contains(raw, h.console.secret) {
		t.Fatalf("door client: %d %s", code, raw)
	}
	h.bindOpenAI(t)
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"access": "members"}); code != http.StatusOK {
		t.Fatalf("private: %d %s", code, raw)
	}
	h.settle(t)
	return h
}

// settle has the agent finish every open request.
func (h *doorHarness) settle(t *testing.T) {
	t.Helper()
	reqs, _ := h.g.store.OpenInstallRequests()
	for _, r := range reqs {
		h.take(t, r.ID)
		if _, err := h.g.ReportInstall(context.Background(), AgentKeyName, r.ID, InstallUpdate{State: "done"}); err != nil {
			t.Fatal(err)
		}
	}
}

// get sends a request to the gateway as Traefik would pass it on.
func (h *doorHarness) get(t *testing.T, method, host, path string, hdr map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, h.srv.URL+path, nil)
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := h.nofollow.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(b)
}

// check is Traefik's forwardAuth call for a request to host and uri.
func (h *doorHarness) check(t *testing.T, host, uri, cookie, accept string) (*http.Response, string) {
	t.Helper()
	hdr := map[string]string{"X-Forwarded-Host": host, "X-Forwarded-Uri": uri, "X-Forwarded-Method": "GET", "X-Forwarded-Proto": "https", "X-Forwarded-For": "203.0.113.5"}
	if accept != "" {
		hdr["Accept"] = accept
	}
	if cookie != "" {
		hdr["Cookie"] = DoorCookie + "=" + cookie
	}
	return h.get(t, "GET", model.DoorCheckHost, DoorCheckPath, hdr)
}

// started is a sign-in begun at host's door.
type started struct {
	state, nonce, challenge, stateCookie string
	authorize                            *url.URL
}

func (h *doorHarness) start(t *testing.T, host, to string) started {
	t.Helper()
	resp, body := h.get(t, "GET", host, "/.hatchyard/door/start?to="+url.QueryEscape(to), map[string]string{"Accept": "text/html", "X-Forwarded-For": "203.0.113.5"})
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("start: %d %s", resp.StatusCode, body)
	}
	u, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || !strings.HasPrefix(u.String(), h.console.srv.URL+"/oauth/authorize?") {
		t.Fatalf("start went to %q", resp.Header.Get("Location"))
	}
	q := u.Query()
	if q.Get("client_id") != "gw-7" || q.Get("redirect_uri") != "https://"+host+"/.hatchyard/door/callback" || q.Get("code_challenge_method") != "S256" ||
		q.Get("scope") != "openid email hatchyard:team" || q.Get("response_type") != "code" {
		t.Fatalf("authorize request: %s", u)
	}
	var sc string
	for _, c := range resp.Cookies() {
		if c.Name == DoorStateCookie {
			if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" {
				t.Fatalf("state cookie: %+v", c)
			}
			sc = c.Value
		}
	}
	if sc == "" {
		t.Fatal("no state cookie")
	}
	return started{state: q.Get("state"), nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), stateCookie: sc, authorize: u}
}

// finish gives the console a code for g and sends the browser back.
func (h *doorHarness) finish(t *testing.T, host string, s started, g fakeGrant, stateCookie string) (*http.Response, string) {
	t.Helper()
	g.nonce, g.challenge = s.nonce, s.challenge
	code := doorRandom(16)
	h.console.mu.Lock()
	h.console.codes[code] = g
	h.console.mu.Unlock()
	hdr := map[string]string{"Accept": "text/html", "X-Forwarded-For": "203.0.113.5"}
	if stateCookie != "" {
		hdr["Cookie"] = DoorStateCookie + "=" + stateCookie
	}
	return h.get(t, "GET", host, "/.hatchyard/door/callback?code="+code+"&state="+url.QueryEscape(s.state)+"&iss="+url.QueryEscape(h.console.srv.URL), hdr)
}

// signIn signs g in to host and returns the session cookie.
func (h *doorHarness) signIn(t *testing.T, host string, g fakeGrant) string {
	t.Helper()
	s := h.start(t, host, "/page?x=1")
	resp, body := h.finish(t, host, s, g, s.stateCookie)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/page?x=1" {
		t.Fatalf("callback: %d %q %s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == DoorCookie {
			if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Domain != "" || len(c.Value) != 43 {
				t.Fatalf("session cookie: %+v", c)
			}
			return c.Value
		}
	}
	t.Fatal("no session cookie")
	return ""
}

var (
	pat   = fakeGrant{sub: "5", team: doorTestTeam, role: "developer", email: "pat@example.com"}
	admin = fakeGrant{sub: "7", team: doorTestTeam, role: "admin", email: "ada@example.com"}
)

func TestDoorSignInRoundTrip(t *testing.T) {
	h := newDoorHarness(t)
	// Not signed in: a browser goes to the sign-in, anything else gets 401.
	resp, _ := h.check(t, "chat.example.com", "/page?x=1", "", "text/html")
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "https://chat.example.com/.hatchyard/door/start?to=%2Fpage%3Fx%3D1" {
		t.Fatalf("signed out, browser: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, body := h.check(t, "chat.example.com", "/api/x", "", "application/json")
	if resp.StatusCode != http.StatusUnauthorized || strings.Contains(body, "chat") {
		t.Fatalf("signed out, API: %d %s", resp.StatusCode, body)
	}
	cookie := h.signIn(t, "chat.example.com", pat)
	resp, _ = h.check(t, "chat.example.com", "/page", cookie, "text/html")
	if resp.StatusCode != http.StatusOK || resp.Header.Get(DoorUserHeader) != "pat@example.com" || resp.Header.Get(DoorRoleHeader) != "developer" {
		t.Fatalf("signed in: %d %v", resp.StatusCode, resp.Header)
	}
	// The cookie is kept only as its hash.
	if _, err := h.g.store.GetDoorSession(cookie); err == nil {
		t.Fatal("the cookie itself is a key in the store")
	}
	// Only these people: pat is not on the list; an admin always passes.
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"member_scope": "listed", "members": []int64{99}}); code != http.StatusOK {
		t.Fatalf("people: %d %s", code, raw)
	}
	resp, body = h.check(t, "chat.example.com", "/page", cookie, "text/html")
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "Ask a team admin to add you.") || !strings.Contains(body, "Request access") {
		t.Fatalf("not on the list: %d %s", resp.StatusCode, body)
	}
	resp, body = h.check(t, "chat.example.com", "/api", cookie, "application/json")
	if resp.StatusCode != http.StatusForbidden || strings.TrimSpace(body) != DoorNoAccessText {
		t.Fatalf("not on the list, API: %d %s", resp.StatusCode, body)
	}
	ada := h.signIn(t, "chat.example.com", admin)
	if resp, _ = h.check(t, "chat.example.com", "/", ada, "text/html"); resp.StatusCode != http.StatusOK || resp.Header.Get(DoorRoleHeader) != "admin" {
		t.Fatalf("admin: %d", resp.StatusCode)
	}
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"members": []int64{5}}); code != http.StatusOK {
		t.Fatalf("people: %d %s", code, raw)
	}
	if resp, _ = h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("added to the list: %d", resp.StatusCode)
	}
	// Someone of another team is refused at the callback and gets no session.
	s := h.start(t, "chat.example.com", "/")
	resp, body = h.finish(t, "chat.example.com", s, fakeGrant{sub: "8", team: "42", role: "admin", email: "eve@example.com"}, s.stateCookie)
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "invite you") || strings.Contains(body, "Request access") {
		t.Fatalf("other team: %d %s", resp.StatusCode, body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == DoorCookie && c.MaxAge >= 0 {
			t.Fatal("another team's person got a session")
		}
	}
	// Hatchyard staff on no team.
	s = h.start(t, "chat.example.com", "/")
	if resp, _ = h.finish(t, "chat.example.com", s, fakeGrant{sub: "9", role: "", email: "staff@example.com"}, s.stateCookie); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no team: %d", resp.StatusCode)
	}
	// Anyone again: no sign-in at all.
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"access": "anyone"}); code != http.StatusOK {
		t.Fatalf("anyone: %d %s", code, raw)
	}
	if resp, _ = h.check(t, "chat.example.com", "/", "", "text/html"); resp.StatusCode != http.StatusOK || resp.Header.Get(DoorUserHeader) != "" {
		t.Fatalf("anyone: %d", resp.StatusCode)
	}
}

// A sign-in finishes only in the browser that started it, once, on the
// address it started on: no login CSRF, no fixation.
func TestDoorCallbackNeedsItsStateCookie(t *testing.T) {
	h := newDoorHarness(t)
	h.report(t, h.createApp(t, "notes", "uptime-kuma"), "running", "notes.example.com")
	noSession := func(what string, resp *http.Response) {
		t.Helper()
		for _, c := range resp.Cookies() {
			if c.Name == DoorCookie && c.Value != "" {
				t.Fatalf("%s: a session was made", what)
			}
		}
		if resp.StatusCode == http.StatusFound {
			t.Fatalf("%s: the sign-in finished", what)
		}
	}
	s := h.start(t, "chat.example.com", "/")
	resp, _ := h.finish(t, "chat.example.com", s, pat, "")
	noSession("no state cookie", resp)
	s = h.start(t, "chat.example.com", "/")
	resp, _ = h.finish(t, "chat.example.com", s, pat, doorRandom(32))
	noSession("another browser's state cookie", resp)
	// The state is gone after one try, even a failed one.
	resp, _ = h.finish(t, "chat.example.com", s, pat, s.stateCookie)
	noSession("a state used twice", resp)
	// A state started on one app's address does not finish on another's.
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.appID(t, "notes"), map[string]any{"access": "members"}); code != http.StatusOK {
		t.Fatalf("notes private: %d %s", code, raw)
	}
	s = h.start(t, "chat.example.com", "/")
	resp, _ = h.finish(t, "notes.example.com", s, pat, s.stateCookie)
	noSession("another app's address", resp)
	// Past ten minutes.
	s = h.start(t, "chat.example.com", "/")
	h.clock.add(11 * time.Minute)
	resp, _ = h.finish(t, "chat.example.com", s, pat, s.stateCookie)
	noSession("an old state", resp)
	// A nonce that is not the sign-in's.
	s = h.start(t, "chat.example.com", "/")
	code := doorRandom(16)
	g := pat
	g.nonce, g.challenge = "other", s.challenge
	h.console.mu.Lock()
	h.console.codes[code] = g
	h.console.mu.Unlock()
	resp, _ = h.get(t, "GET", "chat.example.com", "/.hatchyard/door/callback?code="+code+"&state="+url.QueryEscape(s.state),
		map[string]string{"Cookie": DoorStateCookie + "=" + s.stateCookie, "Accept": "text/html", "X-Forwarded-For": "203.0.113.5"})
	noSession("another nonce", resp)
}

func (h *doorHarness) appID(t *testing.T, name string) string {
	t.Helper()
	a, err := h.g.store.AppByName(name)
	if err != nil {
		t.Fatal(err)
	}
	return a.ID
}

// Where the sign-in sends the browser back is a path on the same address,
// kept with the state: never another site, never read from the callback.
func TestDoorNoOpenRedirect(t *testing.T) {
	h := newDoorHarness(t)
	for _, to := range []string{"//evil.example/x", "https://evil.example/", "/\\evil.example", "\\\\evil.example", "evil.example", "/.hatchyard/door/start", "/%0d%0aSet-Cookie:x"} {
		s := h.start(t, "chat.example.com", to)
		g := pat
		g.nonce, g.challenge = s.nonce, s.challenge
		code := doorRandom(16)
		h.console.mu.Lock()
		h.console.codes[code] = g
		h.console.mu.Unlock()
		resp, body := h.get(t, "GET", "chat.example.com", "/.hatchyard/door/callback?code="+code+"&state="+url.QueryEscape(s.state)+"&to=%2F%2Fevil.example",
			map[string]string{"Cookie": DoorStateCookie + "=" + s.stateCookie, "Accept": "text/html", "X-Forwarded-For": "203.0.113.5"})
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/") || strings.HasPrefix(loc, "//") || strings.Contains(loc, "\\") || strings.Contains(loc, "evil") && loc != "/%0d%0aSet-Cookie:x" {
			t.Fatalf("to %q: %d %q %s", to, resp.StatusCode, loc, body)
		}
		if strings.ContainsAny(loc, "\r\n") {
			t.Fatalf("to %q: a header split: %q", to, loc)
		}
	}
	// The check's own redirect carries the path only.
	resp, _ := h.check(t, "chat.example.com", "//evil.example/x", "", "text/html")
	if loc := resp.Header.Get("Location"); loc != "https://chat.example.com/.hatchyard/door/start?to=%2F" {
		t.Fatalf("check with //: %q", loc)
	}
}

// A session is one app's: its cookie sent to another app's address is
// someone not signed in there.
func TestDoorCookieOfAnotherAppIsRefused(t *testing.T) {
	h := newDoorHarness(t)
	notes := h.createApp(t, "notes", "uptime-kuma")
	h.report(t, notes, "running", "notes.example.com")
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+notes, map[string]any{"access": "members"}); code != http.StatusOK {
		t.Fatalf("notes private: %d %s", code, raw)
	}
	cookie := h.signIn(t, "chat.example.com", pat)
	if resp, _ := h.check(t, "notes.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusFound {
		t.Fatalf("chat's cookie on notes: %d", resp.StatusCode)
	}
	if resp, _ := h.check(t, "chat.example.com", "/", "not-a-cookie", "text/html"); resp.StatusCode != http.StatusFound {
		t.Fatalf("a made-up cookie: %d", resp.StatusCode)
	}
}

// A revoked grant locks the visitor out at the next ten-minute check.
func TestDoorRevokedRefreshLocksOut(t *testing.T) {
	h := newDoorHarness(t)
	cookie := h.signIn(t, "chat.example.com", pat)
	h.clock.add(9 * time.Minute)
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusOK || h.console.refreshN.Load() != 0 {
		t.Fatalf("within ten minutes: %d, %d refreshes", resp.StatusCode, h.console.refreshN.Load())
	}
	h.clock.add(2 * time.Minute)
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusOK || h.console.refreshN.Load() != 1 {
		t.Fatalf("refreshed: %d, %d refreshes", resp.StatusCode, h.console.refreshN.Load())
	}
	h.console.mu.Lock()
	h.console.revoked["5"] = true
	h.console.mu.Unlock()
	h.clock.add(11 * time.Minute)
	resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html")
	if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "/.hatchyard/door/start") {
		t.Fatalf("revoked: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if _, err := h.g.store.GetDoorSession(doorHash(cookie)); err == nil {
		t.Fatal("a revoked session was kept")
	}
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "application/json"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked, again: %d", resp.StatusCode)
	}
}

// The console out of reach: the session keeps working for the grace,
// then the visitor gets 503 until the console answers again.
func TestDoorGraceThenCantCheck(t *testing.T) {
	h := newDoorHarness(t)
	cookie := h.signIn(t, "chat.example.com", pat)
	h.console.mu.Lock()
	h.console.down = true
	h.console.mu.Unlock()
	h.clock.add(11 * time.Minute)
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("console down, within the grace: %d", resp.StatusCode)
	}
	h.clock.add(18 * time.Minute) // 29 minutes since the last check
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("console down, end of the grace: %d", resp.StatusCode)
	}
	h.clock.add(2 * time.Minute) // 31 minutes
	resp, body := h.check(t, "chat.example.com", "/", cookie, "text/html")
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "check your sign-in right now.") || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("past the grace: %d %s", resp.StatusCode, body)
	}
	resp, body = h.check(t, "chat.example.com", "/", cookie, "application/json")
	if resp.StatusCode != http.StatusServiceUnavailable || strings.TrimSpace(body) != DoorCantCheckText {
		t.Fatalf("past the grace, API: %d %s", resp.StatusCode, body)
	}
	h.console.mu.Lock()
	h.console.down = false
	h.console.mu.Unlock()
	h.clock.add(doorRetryEvery)
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("console back: %d", resp.StatusCode)
	}
}

// A refresh answered without an ID token does not check the team or the
// role: it counts as a failed check (the grace, then 503), and the
// rotated refresh token is kept, so the next good answer passes.
func TestDoorRefreshWithoutIDTokenIsNotACheck(t *testing.T) {
	h := newDoorHarness(t)
	cookie := h.signIn(t, "chat.example.com", pat)
	h.console.mu.Lock()
	h.console.noIDTok = true
	h.console.mu.Unlock()
	h.clock.add(11 * time.Minute)
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("within the grace: %d", resp.StatusCode)
	}
	s, err := h.g.store.GetDoorSession(doorHash(cookie))
	if err != nil || h.clock.Now().Sub(s.CheckedAt) < 11*time.Minute {
		t.Fatalf("an answer without an ID token counted as a check: %v %v", s.CheckedAt, err)
	}
	h.clock.add(20 * time.Minute)
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("past the grace: %d", resp.StatusCode)
	}
	h.console.mu.Lock()
	h.console.noIDTok = false
	h.console.mu.Unlock()
	h.clock.add(doorRetryEvery)
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusOK || h.console.reused.Load() != 0 {
		t.Fatalf("console answers again: %d, %d reused", resp.StatusCode, h.console.reused.Load())
	}
}

// Many requests at the ten-minute mark make one refresh: the console's
// rotation would take a second use of the same refresh token as theft.
func TestDoorOneRefreshAtATime(t *testing.T) {
	h := newDoorHarness(t)
	cookie := h.signIn(t, "chat.example.com", pat)
	h.console.mu.Lock()
	h.console.delay = 50 * time.Millisecond
	h.console.mu.Unlock()
	h.clock.add(11 * time.Minute)
	var wg sync.WaitGroup
	codes := make([]int, 20)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req, _ := http.NewRequest("GET", h.srv.URL+DoorCheckPath, nil)
			req.Host = model.DoorCheckHost
			req.Header.Set("X-Forwarded-Host", "chat.example.com")
			req.Header.Set("X-Forwarded-Uri", "/")
			req.Header.Set("Cookie", DoorCookie+"="+cookie)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			resp.Body.Close()
			codes[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()
	if n := h.console.refreshN.Load(); n != 1 {
		t.Fatalf("%d refreshes, want 1", n)
	}
	if h.console.reused.Load() != 0 {
		t.Fatal("a refresh token was used twice")
	}
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("request %d: %d", i, c)
		}
	}
}

// An open path is reachable without a sign-in; path tricks are not.
func TestDoorOpenPaths(t *testing.T) {
	h := newDoorHarness(t)
	kuma := h.createApp(t, "status", "uptime-kuma")
	h.report(t, kuma, "running", "status.example.com")
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+kuma, map[string]any{"access": "members"}); code != http.StatusOK {
		t.Fatalf("status private: %d %s", code, raw)
	}
	for uri, want := range map[string]int{
		"/api/push/abc?status=up":      http.StatusOK,
		"/status/main":                 http.StatusOK,
		"/":                            http.StatusFound,
		"/dashboard":                   http.StatusFound,
		"/api/push/../../dashboard":    http.StatusFound,
		"/api/push/%2e%2e/dashboard":   http.StatusFound,
		"/api/push/%2E%2E%2Fdashboard": http.StatusFound,
		"//api/push/x":                 http.StatusFound,
		"/api//push/x":                 http.StatusFound,
		"/api/push/x;/../../dashboard": http.StatusFound,
		"/api/pushx":                   http.StatusFound,
		"/status/../settings":          http.StatusFound,
	} {
		resp, _ := h.check(t, "status.example.com", uri, "", "text/html")
		if resp.StatusCode != want {
			t.Errorf("%s: %d, want %d", uri, resp.StatusCode, want)
		}
		if resp.StatusCode == http.StatusOK && resp.Header.Get(DoorUserHeader) != "" {
			t.Errorf("%s: an open path carries a person", uri)
		}
	}
	// chat (open-webui) has no open paths.
	if resp, _ := h.check(t, "chat.example.com", "/api/push/abc", "", "text/html"); resp.StatusCode != http.StatusFound {
		t.Fatalf("another app's open path: %d", resp.StatusCode)
	}
}

// The check answers only on the gateway's in-cluster name: on any public
// address it is the API, which wants a key.
func TestDoorCheckOnlyInCluster(t *testing.T) {
	h := newDoorHarness(t)
	cookie := h.signIn(t, "chat.example.com", pat)
	for _, host := range []string{"gateway.example.com", "hatchyard.example.com", "127.0.0.1"} {
		resp, _ := h.get(t, "GET", host, DoorCheckPath, map[string]string{"X-Forwarded-Host": "chat.example.com", "X-Forwarded-Uri": "/", "Cookie": DoorCookie + "=" + cookie})
		if resp.StatusCode == http.StatusOK || resp.Header.Get(DoorUserHeader) != "" {
			t.Fatalf("check on %s: %d %v", host, resp.StatusCode, resp.Header)
		}
	}
}

// A sleeping private app is not woken for someone who is not signed in.
func TestDoorWakerDoesNotWakeTheSignedOut(t *testing.T) {
	h := newDoorHarness(t)
	ctx := context.Background()
	h.g.SleepTick(ctx)
	h.idle(31 * time.Minute)
	if a := h.app(t); a.State != "sleeping" {
		t.Fatalf("not asleep: %s", a.State)
	}
	resp, _ := h.get(t, "GET", "chat.example.com", "/page", map[string]string{"Accept": "text/html", "X-Forwarded-For": "203.0.113.5"})
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "https://chat.example.com/.hatchyard/door/start") {
		t.Fatalf("signed out on the waker: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	resp, _ = h.get(t, "POST", "chat.example.com", "/api/chat", map[string]string{"X-Forwarded-For": "203.0.113.5"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("signed out API on the waker: %d", resp.StatusCode)
	}
	time.Sleep(50 * time.Millisecond)
	if got := h.cluster.replicas("app-chat"); !slices.Equal(got, []int32{0, 0}) {
		t.Fatalf("a signed-out visit woke the app: %v", got)
	}
	// The door's own pages answer on the waker's addresses too.
	cookie := h.signIn(t, "chat.example.com", pat)
	resp, body := h.get(t, "GET", "chat.example.com", "/page", map[string]string{"Accept": "text/html", "X-Forwarded-For": "203.0.113.5", "Cookie": DoorCookie + "=" + cookie})
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(body, "Starting chat") {
		t.Fatalf("signed in on the waker: %d %s", resp.StatusCode, body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Equal(h.cluster.replicas("app-chat"), []int32{1, 1}) {
		if time.Now().After(deadline) {
			t.Fatalf("a signed-in visit did not wake the app: %v", h.cluster.replicas("app-chat"))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Sign-out takes a POST from the app's own page only.
func TestDoorSignout(t *testing.T) {
	h := newDoorHarness(t)
	cookie := h.signIn(t, "chat.example.com", pat)
	hdr := map[string]string{"Cookie": DoorCookie + "=" + cookie, "X-Forwarded-For": "203.0.113.5"}
	if resp, _ := h.get(t, "GET", "chat.example.com", "/.hatchyard/door/signout", hdr); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET signout: %d", resp.StatusCode)
	}
	for _, origin := range []string{"", "https://evil.example.com", "https://other.example.com", "null"} {
		hdr["Origin"] = origin
		if resp, _ := h.get(t, "POST", "chat.example.com", "/.hatchyard/door/signout", hdr); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("signout from %q: %d", origin, resp.StatusCode)
		}
	}
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("still signed in: %d", resp.StatusCode)
	}
	hdr["Origin"] = "https://chat.example.com"
	if resp, _ := h.get(t, "POST", "chat.example.com", "/.hatchyard/door/signout", hdr); resp.StatusCode != http.StatusOK {
		t.Fatalf("signout: %d", resp.StatusCode)
	}
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusFound {
		t.Fatalf("after signout: %d", resp.StatusCode)
	}
}

// The door's pages check the network too: the door Ingress has no
// ipAllowList of its own.
func TestDoorPagesCheckTheNetwork(t *testing.T) {
	h := newDoorHarness(t)
	h.setApp(t, h.id, func(a *App) { a.AllowMode, a.AllowFrom = AllowNetworks, []AllowEntry{{CIDR: "198.51.100.0/24"}} })
	h.g.invalidateDoorTable()
	resp, _ := h.get(t, "GET", "chat.example.com", "/.hatchyard/door/start?to=/", map[string]string{"Accept": "text/html", "X-Forwarded-For": "203.0.113.5"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("start from outside the networks: %d", resp.StatusCode)
	}
}

// The door client: checked, its secret never shown, and the sessions end
// when it goes or names another team.
func TestDoorClientAPI(t *testing.T) {
	h := newDoorHarness(t)
	cookie := h.signIn(t, "chat.example.com", pat)
	code, m, raw := h.do(t, h.operator, "GET", "/api/admin/door-client", nil)
	if code != http.StatusOK || m["set"] != true || m["client_id"] != "gw-7" || strings.Contains(raw, h.console.secret) || strings.Contains(raw, "secret") {
		t.Fatalf("read: %d %s", code, raw)
	}
	stored, _ := h.g.store.DoorClient()
	if strings.Contains(stored, h.console.secret) {
		t.Fatal("the secret is stored in the clear")
	}
	for _, bad := range []map[string]any{
		{"client_id": "other", "client_secret": h.console.secret, "issuer": h.console.srv.URL, "team_id": "41", "install_id": 7},
		{"client_id": "gw-7", "client_secret": "short", "issuer": h.console.srv.URL, "team_id": "41", "install_id": 7},
		{"client_id": "gw-7", "client_secret": h.console.secret, "issuer": "http://console.example.com", "team_id": "41", "install_id": 7},
		{"client_id": "gw-7", "client_secret": h.console.secret, "issuer": h.console.srv.URL + "/", "team_id": "41", "install_id": 7},
		{"client_id": "gw-7", "client_secret": h.console.secret, "issuer": h.console.srv.URL, "team_id": "x", "install_id": 7},
		{"client_id": "gw-7", "client_secret": h.console.secret, "issuer": h.console.srv.URL, "team_id": "41", "install_id": 0},
	} {
		if code, _, raw := h.do(t, h.operator, "PUT", "/api/admin/door-client", bad); code != http.StatusBadRequest || strings.Contains(raw, h.console.secret) {
			t.Fatalf("bad client %v: %d %s", bad, code, raw)
		}
	}
	// The reader key may not touch it.
	if code, _, _ := h.do(t, h.reader, "GET", "/api/admin/door-client", nil); code != http.StatusForbidden {
		t.Fatalf("reader: %d", code)
	}
	// A new secret keeps the sessions.
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/admin/door-client", map[string]any{
		"client_id": "gw-7", "client_secret": h.console.secret, "issuer": h.console.srv.URL, "team_id": doorTestTeam, "install_id": 7}); code != http.StatusOK {
		t.Fatalf("again: %d %s", code, raw)
	}
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("after the same client again: %d", resp.StatusCode)
	}
	// Cleared: every session ends, and private apps refuse.
	if code, _, raw := h.do(t, h.operator, "DELETE", "/api/admin/door-client", nil); code != http.StatusNoContent {
		t.Fatalf("clear: %d %s", code, raw)
	}
	resp, body := h.check(t, "chat.example.com", "/", cookie, "text/html")
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "set up yet") {
		t.Fatalf("no client: %d %s", resp.StatusCode, body)
	}
	if _, err := h.g.store.GetDoorSession(doorHash(cookie)); err == nil {
		t.Fatal("a session outlived its client")
	}
	// Members can't be chosen without it; the people may still change.
	if code, m, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"members": []int64{3}}); code != http.StatusOK {
		t.Fatalf("people without a client: %d %v %s", code, m, raw)
	}
	notes := h.createApp(t, "notes", "open-webui")
	if code, m, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+notes, map[string]any{"access": "members"}); code != http.StatusConflict || m["reason"] != ReasonNoDoor {
		t.Fatalf("members without a client: %d %s", code, raw)
	}
	if _, m, _ := h.do(t, h.operator, "GET", "/api/apps/"+notes, nil); m["access"] != "anyone" || m["access_fixed"] != true {
		t.Fatalf("a new app without a client: %v", m)
	}
}

// Changing who may open an app: access deploys the app again and is
// refused while it is stopped; the people alone apply at once, stopped
// or not; both are recorded.
func TestSetAppAccessRules(t *testing.T) {
	h := newDoorHarness(t)
	reqs, _ := h.g.store.ListInstallRequests(10)
	if len(reqs) != 1 || reqs[0].App != h.id || !strings.Contains(reqs[0].RequestedBy, "who can reach it") {
		t.Fatalf("access queued a deploy: %+v", reqs)
	}
	h.setApp(t, h.id, func(a *App) { a.State, a.Stopped = "stopped", &AppStopped{} })
	code, m, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"members": []int64{4, 4, 2}})
	if code != http.StatusOK || !strings.Contains(raw, `"members":[2,4]`) || m["applies"] != "now" {
		t.Fatalf("people on a stopped app: %d %s", code, raw)
	}
	if code, m, raw = h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"access": "anyone"}); code != http.StatusConflict || m["reason"] != ReasonAppStopped {
		t.Fatalf("access on a stopped app: %d %s", code, raw)
	}
	if code, _, raw = h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"access": "nobody"}); code != http.StatusBadRequest {
		t.Fatalf("a bad choice: %d %s", code, raw)
	}
	rows := h.audited(t, "apps.access")
	if len(rows) < 2 {
		t.Fatalf("history rows: %d", len(rows))
	}
	for _, c := range rows {
		if !strings.Contains(c.ArgsSummary, `"was_access"`) {
			t.Fatalf("history: %s", c.ArgsSummary)
		}
	}
	// A new app takes the recipe's default once sign-in is on.
	blog := h.createApp(t, "blog", "ghost")
	notes := h.createApp(t, "notes", "open-webui")
	for id, want := range map[string]string{blog: "anyone", notes: "members"} {
		if _, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+id, nil); m["access"] != want {
			t.Errorf("new app %s: %s", id, raw)
		}
	}
}

// apps.access names people by email, through the console's member list.
func TestAppsAccessTool(t *testing.T) {
	h := newDoorHarness(t)
	h.console.mu.Lock()
	h.console.members = []DoorMember{{ID: 5, Name: "Pat", Email: "pat@example.com", Role: "developer"}, {ID: 7, Name: "Ada", Email: "ada@example.com", Role: "admin"}}
	h.console.mu.Unlock()
	read := appsSession(t, h.appsHarness, "apps:read")
	text, isErr := callText(t, read, "apps.access", map[string]any{"name": "chat"})
	if isErr || !strings.Contains(text, `"access":"members"`) || !strings.Contains(text, "everyone on the team") {
		t.Fatalf("read: %q", text)
	}
	if text, isErr := callText(t, read, "apps.access", map[string]any{"name": "chat", "members": []string{"pat@example.com"}}); !isErr || !strings.Contains(text, "only a team admin") {
		t.Fatalf("a reader changed it: %q", text)
	}
	admin := appsSession(t, h.appsHarness, "apps:admin")
	text, isErr = callText(t, admin, "apps.access", map[string]any{"name": "chat", "member_scope": "listed", "members": []string{"PAT@example.com"}})
	if isErr || !strings.Contains(text, "pat@example.com") || !strings.Contains(text, `"member_scope":"listed"`) {
		t.Fatalf("set: %q", text)
	}
	if a := h.app(t); !slices.Equal(a.Members, []int64{5}) || a.MemberScope != MemberScopeListed {
		t.Fatalf("saved: %q %v", a.MemberScope, a.Members)
	}
	// The last person off the list: admins only, never the whole team.
	text, isErr = callText(t, admin, "apps.access", map[string]any{"name": "chat", "members": []string{}})
	if isErr || !strings.Contains(text, "team admins only") {
		t.Fatalf("emptied: %q", text)
	}
	if text, isErr := callText(t, admin, "apps.access", map[string]any{"name": "chat", "member_scope": "everyone"}); !isErr || !strings.Contains(text, "team or listed") {
		t.Fatalf("a bad scope: %q", text)
	}
	text, isErr = callText(t, admin, "apps.access", map[string]any{"name": "chat", "members_add": []string{"ada@example.com", "pat@example.com"}, "members_remove": []string{"pat@example.com"}})
	if isErr || !strings.Contains(text, "ada@example.com") || strings.Contains(text, "pat@example.com") {
		t.Fatalf("add and remove: %q", text)
	}
	if text, isErr := callText(t, admin, "apps.access", map[string]any{"name": "chat", "members": []string{}, "members_add": []string{"ada@example.com"}}); !isErr || !strings.Contains(text, "not both") {
		t.Fatalf("both: %q", text)
	}
	if text, isErr := callText(t, admin, "apps.access", map[string]any{"name": "chat", "members": []string{"nobody@example.com"}}); !isErr || !strings.Contains(text, "not a member of the team") {
		t.Fatalf("unknown person: %q", text)
	}
}

// The door Ingress routes exactly the private apps' addresses, and the
// console is told them.
func TestDoorTickRoutesPrivateHosts(t *testing.T) {
	h := newDoorHarness(t)
	f := &fakeDoorCluster{}
	h.g.SetDoorCluster(f)
	h.g.DoorTick(context.Background())
	if got := f.get(); !slices.Equal(got, []string{"chat.example.com"}) {
		t.Fatalf("door hosts: %v", got)
	}
	h.console.mu.Lock()
	pushed := slices.Clone(h.console.hosts)
	h.console.mu.Unlock()
	if !slices.Equal(pushed, []string{"chat.example.com"}) {
		t.Fatalf("console told: %v", pushed)
	}
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"access": "anyone"}); code != http.StatusOK {
		t.Fatalf("anyone: %d %s", code, raw)
	}
	h.g.DoorTick(context.Background())
	if got := f.get(); len(got) != 0 {
		t.Fatalf("door hosts after anyone: %v", got)
	}
}

// A members-only app reached only through the private network has its
// door path on the door's tunnel Ingress, for the gateway's workspace,
// never on the public door; the console still gets its address.
func TestDoorTickRoutesTunnelHostsOnTheTunnel(t *testing.T) {
	h := newDoorHarness(t)
	f := &fakeDoorCluster{}
	h.g.SetDoorCluster(f)
	if _, err := h.g.store.UpdateApp(h.id, func(a *App) error { a.AllowMode = AllowTunnel; return nil }); err != nil {
		t.Fatal(err)
	}
	h.g.SetNetworkTunnel(&fakeTunnel{}, "team-a")
	h.g.DoorTick(context.Background())
	f.mu.Lock()
	public, tunnel, ws := slices.Clone(f.hosts), slices.Clone(f.tunnel), f.tunnelWS
	f.mu.Unlock()
	if len(public) != 0 {
		t.Fatalf("a tunnel app on the public door: %v", public)
	}
	if !slices.Equal(tunnel, []string{"chat.example.com"}) || ws != "team-a" {
		t.Fatalf("tunnel door %v for %q", tunnel, ws)
	}
	h.console.mu.Lock()
	pushed := slices.Clone(h.console.hosts)
	h.console.mu.Unlock()
	if !slices.Equal(pushed, []string{"chat.example.com"}) {
		t.Fatalf("console told: %v", pushed)
	}
	// Without the tunnel: on neither.
	h.g.SetNetworkTunnel(nil, "")
	h.g.DoorTick(context.Background())
	f.mu.Lock()
	public, tunnel = slices.Clone(f.hosts), slices.Clone(f.tunnel)
	f.mu.Unlock()
	if len(public) != 0 || len(tunnel) != 0 {
		t.Fatalf("without the tunnel: public %v, tunnel %v", public, tunnel)
	}
}

type fakeDoorCluster struct {
	mu    sync.Mutex
	hosts []string
	// tunnel and tunnelWS are the door's tunnel Ingress.
	tunnel   []string
	tunnelWS string
}

func (f *fakeDoorCluster) TunnelDoorHosts(context.Context) ([]string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.tunnel), f.tunnelWS, nil
}

func (f *fakeDoorCluster) SetTunnelDoorHosts(_ context.Context, ws string, hosts []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tunnel, f.tunnelWS = slices.Clone(hosts), ws
	return nil
}

func (f *fakeDoorCluster) DoorHosts(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.hosts), nil
}

func (f *fakeDoorCluster) SetDoorHosts(_ context.Context, hosts []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hosts = slices.Clone(hosts)
	return nil
}

func (f *fakeDoorCluster) get() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.hosts)
}

// Only the people listed, with nobody listed, lets in team admins only;
// taking the last person off the list (as the console's expiry sweep
// does, with members alone) never opens the app to the whole team.
func TestDoorListedNobodyIsAdminsOnly(t *testing.T) {
	h := newDoorHarness(t)
	pc := h.signIn(t, "chat.example.com", pat)
	ac := h.signIn(t, "chat.example.com", admin)
	if code, m, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"member_scope": "listed", "members": []int64{}}); code != http.StatusOK || m["member_scope"] != "listed" {
		t.Fatalf("listed, nobody: %d %s", code, raw)
	}
	if resp, _ := h.check(t, "chat.example.com", "/", pc, "text/html"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a developer with nobody listed: %d", resp.StatusCode)
	}
	if resp, _ := h.check(t, "chat.example.com", "/", ac, "text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("an admin with nobody listed: %d", resp.StatusCode)
	}
	// Pat added, then removed again by members alone.
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"members": []int64{5}}); code != http.StatusOK {
		t.Fatalf("add: %d %s", code, raw)
	}
	if resp, _ := h.check(t, "chat.example.com", "/", pc, "text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("listed: %d", resp.StatusCode)
	}
	code, m, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"members": []int64{}})
	if code != http.StatusOK || m["member_scope"] != "listed" {
		t.Fatalf("expiry: %d %s", code, raw)
	}
	if resp, _ := h.check(t, "chat.example.com", "/", pc, "text/html"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("the last person removed opened the app: %d", resp.StatusCode)
	}
	// The whole team again, by scope only; the list is kept.
	if code, m, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"member_scope": "team"}); code != http.StatusOK || m["member_scope"] != "team" {
		t.Fatalf("team: %d %s", code, raw)
	}
	if resp, _ := h.check(t, "chat.example.com", "/", pc, "text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("team scope: %d", resp.StatusCode)
	}
	rows := h.audited(t, "apps.access")
	if !strings.Contains(rows[0].ArgsSummary, `"member_scope":"team"`) || !strings.Contains(rows[0].ArgsSummary, `"was_member_scope":"listed"`) {
		t.Fatalf("history: %s", rows[0].ArgsSummary)
	}
}

// Opening an app to anyone, or removing it, ends its sign-ins: going
// private again asks everyone to sign in again.
func TestDoorSessionsEndWithTheApp(t *testing.T) {
	h := newDoorHarness(t)
	cookie := h.signIn(t, "chat.example.com", pat)
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"access": "anyone"}); code != http.StatusOK {
		t.Fatalf("anyone: %d %s", code, raw)
	}
	if _, err := h.g.store.GetDoorSession(doorHash(cookie)); err == nil {
		t.Fatal("a session outlived access anyone")
	}
	h.settle(t)
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"access": "members"}); code != http.StatusOK {
		t.Fatalf("members: %d %s", code, raw)
	}
	h.settle(t)
	if resp, _ := h.check(t, "chat.example.com", "/", cookie, "text/html"); resp.StatusCode != http.StatusFound {
		t.Fatalf("an old session opened the app again: %d", resp.StatusCode)
	}
	cookie = h.signIn(t, "chat.example.com", pat)
	h.report(t, h.id, "removed")
	if _, err := h.g.store.GetDoorSession(doorHash(cookie)); err == nil {
		t.Fatal("a session outlived the app's removal")
	}
}

// One client address may hold only so many sign-ins in progress; others
// still start theirs.
func TestDoorPendingPerAddress(t *testing.T) {
	h := newDoorHarness(t)
	start := func(addr string) int {
		resp, _ := h.get(t, "GET", "chat.example.com", "/.hatchyard/door/start?to=%2F", map[string]string{"Accept": "text/html", "X-Forwarded-For": addr})
		return resp.StatusCode
	}
	for i := 0; i < doorMaxPendingPerAddr; i++ {
		if code := start("203.0.113.9"); code != http.StatusFound {
			t.Fatalf("start %d: %d", i, code)
		}
	}
	if code := start("203.0.113.9"); code != http.StatusServiceUnavailable {
		t.Fatalf("one address past its share: %d", code)
	}
	if code := start("198.51.100.4"); code != http.StatusFound {
		t.Fatalf("another address: %d", code)
	}
	h.clock.add(doorStateTTL + time.Minute)
	if code := start("203.0.113.9"); code != http.StatusFound {
		t.Fatalf("after the old ones ended: %d", code)
	}
}

// Requests for hosts no app has read the records again at most once a
// second, however many there are.
func TestDoorUnknownHostsRereadOncePerSecond(t *testing.T) {
	h := newDoorHarness(t)
	h.g.doorEntryFor("chat.example.com")
	h.clock.add(2 * time.Second)
	if _, ok := h.g.doorEntryFor("nobody-1.example.com"); ok {
		t.Fatal("an unknown host was found")
	}
	first := h.g.door.table.Load()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			h.g.doorEntryFor(fmt.Sprintf("nobody-%d.example.com", i+2))
		}(i)
	}
	wg.Wait()
	if h.g.door.table.Load() != first {
		t.Fatal("unknown hosts read the records again within the second")
	}
	h.clock.add(2 * time.Second)
	h.g.doorEntryFor("nobody-x.example.com")
	if h.g.door.table.Load() == first {
		t.Fatal("the records were not read again after a second")
	}
}

// members_add and members_remove change the list as it is when saved: two
// changes at once both survive, and neither may come with a whole list.
func TestDoorMembersAddRemoveAreAtomic(t *testing.T) {
	h := newDoorHarness(t)
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"member_scope": "listed", "members": []int64{1, 2, 3, 4}}); code != http.StatusOK {
		t.Fatalf("list: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"members": []int64{1}, "members_add": []int64{2}}); code != http.StatusBadRequest || !strings.Contains(raw, "not both") {
		t.Fatalf("both: %d %s", code, raw)
	}
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		add, drop := []int64{int64(100 + i)}, []int64{int64(1 + i%4)}
		go func() {
			defer wg.Done()
			if _, err := h.g.SetAppAccess(ctx, "ops", h.id, AccessChange{MembersAdd: &add}); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := h.g.SetAppAccess(ctx, "ops", h.id, AccessChange{MembersRemove: &drop}); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	a := h.app(t)
	want := []int64{}
	for i := 0; i < 20; i++ {
		want = append(want, int64(100+i))
	}
	if !slices.Equal(a.Members, want) || a.MemberScope != MemberScopeListed {
		t.Fatalf("after adds and removes at once: %q %v", a.MemberScope, a.Members)
	}
	// Off the list one by one: the last leaves team admins only.
	for _, id := range want {
		if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"members_remove": []int64{id}}); code != http.StatusOK {
			t.Fatalf("remove %d: %d %s", id, code, raw)
		}
	}
	pc := h.signIn(t, "chat.example.com", pat)
	if a := h.app(t); len(a.Members) != 0 || a.MemberScope != MemberScopeListed {
		t.Fatalf("emptied: %q %v", a.MemberScope, a.Members)
	}
	if resp, _ := h.check(t, "chat.example.com", "/", pc, "text/html"); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("the last removal opened the app: %d", resp.StatusCode)
	}
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"members_add": []int64{5}}); code != http.StatusOK {
		t.Fatalf("add pat: %d %s", code, raw)
	}
	if resp, _ := h.check(t, "chat.example.com", "/", pc, "text/html"); resp.StatusCode != http.StatusOK {
		t.Fatalf("added: %d", resp.StatusCode)
	}
}

// Pending sign-ins from one IPv6 /64 count as one address.
func TestDoorPendingPerAddressIPv6By64(t *testing.T) {
	h := newDoorHarness(t)
	start := func(addr string) int {
		resp, _ := h.get(t, "GET", "chat.example.com", "/.hatchyard/door/start?to=%2F", map[string]string{"Accept": "text/html", "X-Forwarded-For": addr})
		return resp.StatusCode
	}
	for i := 0; i < doorMaxPendingPerAddr; i++ {
		if code := start(fmt.Sprintf("2001:db8:1:2::%x", i+1)); code != http.StatusFound {
			t.Fatalf("start %d: %d", i, code)
		}
	}
	if code := start("2001:db8:1:2:ffff::1"); code != http.StatusServiceUnavailable {
		t.Fatalf("the same /64 past its share: %d", code)
	}
	if code := start("2001:db8:1:3::1"); code != http.StatusFound {
		t.Fatalf("another /64: %d", code)
	}
	for in, want := range map[string]string{
		"203.0.113.9":          "203.0.113.9",
		"::ffff:203.0.113.9":   "203.0.113.9",
		"2001:db8:1:2:a:b:c:d": "2001:db8:1:2::/64",
		"fe80::1%eth0":         "fe80::/64",
		"not an address":       "not an address",
	} {
		if got := doorAddrKey(in); got != want {
			t.Errorf("doorAddrKey(%q) = %q, want %q", in, got, want)
		}
	}
}

// An edit to the list is never "nothing changed", even when it changes
// nothing as read: it is made against the list as saved then.
func TestDoorMembersEditIsNeverUnchanged(t *testing.T) {
	h := newDoorHarness(t)
	if code, _, raw := h.do(t, h.operator, "PATCH", "/api/apps/"+h.id, map[string]any{"member_scope": "listed", "members": []int64{1, 2}}); code != http.StatusOK {
		t.Fatalf("list: %d %s", code, raw)
	}
	ctx := context.Background()
	add := []int64{1}
	p, err := h.g.planAccess(ctx, "ops", h.id, AccessChange{MembersAdd: &add})
	if err != nil || p.unchanged {
		t.Fatalf("adding a listed member planned as unchanged: %v", err)
	}
	// Someone takes 1 off between the plan and the save.
	if _, err := h.g.store.UpdateApp(h.id, func(a *App) error { a.Members = []int64{2}; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.applyAccess(ctx, p, true); err != nil {
		t.Fatal(err)
	}
	if a := h.app(t); !slices.Equal(a.Members, []int64{1, 2}) {
		t.Fatalf("the add was lost: %v", a.Members)
	}
	same := []int64{1, 2}
	if p, err = h.g.planAccess(ctx, "ops", h.id, AccessChange{Members: &same}); err != nil || !p.unchanged {
		t.Fatalf("the same whole list is unchanged: %v %v", p.unchanged, err)
	}
}
