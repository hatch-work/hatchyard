package console

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Sign-in for MCP clients, end to end and in one process: a console, and
// two real gateways (A and B) on 127.0.0.1 over TLS. Each gateway fetches
// the console's token keys through handlerTransport, straight into the
// console's handler.

// bearerRT adds a bearer token to every request over base.
type bearerRT struct {
	base http.RoundTripper
	tok  string
}

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.tok)
	return b.base.RoundTrip(r)
}

// realGateway is a gateway served on 127.0.0.1 over TLS, with its install
// row in the console.
type realGateway struct {
	g   *gateway.Gateway
	srv *httptest.Server
	row string
}

type mcpFix struct {
	e                *testEnv
	tls              *http.Client
	admin, dev, con  *browser
	adminID, conID   int64
	team             int64
	a, b             *realGateway
	redirect, client string
}

const (
	mcpRedirect = "https://claude.example.test/api/mcp/auth_callback"
	mcpVerifier = "a-test-verifier-that-is-long-enough-0123456789abcdef"
	mcpState    = "mcp-state-0123456789"
)

func pkceChallenge(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func toolsBundle(name string, scopes ...string) gateway.Bundle {
	b := gateway.Bundle{Name: name, Scopes: map[string][]string{}}
	for _, sc := range scopes {
		tool := name + "." + sc
		b.Tools = append(b.Tools, gateway.Tool{Name: tool, Description: tool, InputSchema: json.RawMessage(`{"type":"object"}`),
			Handler: func(_ gateway.HandlerContext, args json.RawMessage) (json.RawMessage, error) {
				return json.RawMessage(`{"ok":true}`), nil
			}})
		b.Scopes[sc] = []string{tool}
	}
	return b
}

// newRealGateway starts a gateway with the apps, templates and gitea test
// building blocks, stores it as a hosted server of the team, and returns it.
func (f *mcpFix) newRealGateway(t *testing.T, name, orderID string) *realGateway {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	g, err := gateway.New(st, gateway.Options{Now: f.e.clock.Now, TokenHTTP: handlerClient(f.e.h)})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, b := range []gateway.Bundle{toolsBundle("apps", "read", "deploy", "admin"), toolsBundle("templates", "read", "deploy"),
		toolsBundle("gitea", "read", "propose", "write", "admin")} {
		if err := g.RegisterBundle(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	op, _, err := g.CreateKey(ctx, "ops", []string{gateway.OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTLSServer(g.Handler())
	t.Cleanup(srv.Close)
	id, err := newRowID()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := f.e.srv.sealer.Seal(id, []byte(op))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.store.CreateInstall(Install{ID: id, TeamID: f.team, AccountID: f.adminID, Name: name, URL: srv.URL,
		InstallID: strings.Repeat(orderID[:1], 32), SealedKey: sealed, CreatedAt: f.e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	now := ts(f.e.clock.Now())
	if _, err := f.e.store.db.Exec(`INSERT INTO orders (id, account_id, team_id, name, state, token_expires_at, region, size, image, install_row, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'ready', ?, 'nyc3', 's-2vcpu-4gb', 'ubuntu-24-04-x64', ?, ?, ?)`,
		orderID, f.adminID, f.team, name, now, id, now, now); err != nil {
		t.Fatal(err)
	}
	return &realGateway{g: g, srv: srv, row: id}
}

func newMCPFix(t *testing.T) *mcpFix {
	t.Helper()
	probe := httptest.NewTLSServer(http.NotFoundHandler())
	tlsClient := probe.Client()
	probe.Close()
	e := newEnvWith(t, "", func(c *Config) { c.GatewayHTTP = tlsClient })
	e.srv.allowLoopbackHTTP = true
	f := &mcpFix{e: e, tls: tlsClient}
	f.admin, f.adminID = e.signedInBrowser("boss@example.test", "192.0.2.130")
	f.dev, _ = joinTeam(t, f.admin, "dev@example.test", "developer", "", "192.0.2.131")
	f.con, f.conID = joinTeam(t, f.admin, "con@example.test", "contributor", "30", "192.0.2.132")
	f.team = teamOf(t, e, f.adminID)
	f.a = f.newRealGateway(t, "Server A", strings.Repeat("a", 32))
	f.b = f.newRealGateway(t, "Server B", strings.Repeat("b", 32))
	e.srv.SweepIssuers(context.Background())
	for _, g := range []*realGateway{f.a, f.b} {
		if p := g.g.TrustedIssuerPolicy(); p == nil || p.Audience != g.srv.URL || p.Issuer != testPublicURL || p.KidPrefix != "at-" {
			t.Fatalf("the sweep did not set the trusted issuer: %+v", p)
		}
	}
	f.redirect = mcpRedirect
	f.client = f.register(t, map[string]any{"client_name": "Claude", "redirect_uris": []string{mcpRedirect, "http://localhost:33418/callback"},
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}})
	return f
}

// register registers a client and returns its id.
func (f *mcpFix) register(t *testing.T, body any) string {
	t.Helper()
	rec := f.registerRaw(body, "192.0.2.140")
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	m := jsonMap(t, rec)
	id, _ := m["client_id"].(string)
	if !isDynClientID(id) || m["token_endpoint_auth_method"] != "none" || m["client_secret"] != nil {
		t.Fatalf("register answer %v", m)
	}
	return id
}

func (f *mcpFix) registerRaw(body any, ip string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", testPublicURL+mcpRegisterPath, strings.NewReader(string(raw)))
	req.RemoteAddr = ip + ":40000"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.e.h.ServeHTTP(rec, req)
	return rec
}

// authorizeURL is a good authorize request for f.client, changed by mod.
func (f *mcpFix) authorizeURL(resource string, mod func(url.Values)) string {
	q := url.Values{"response_type": {"code"}, "client_id": {f.client}, "redirect_uri": {f.redirect}, "state": {mcpState},
		"code_challenge": {pkceChallenge(mcpVerifier)}, "code_challenge_method": {"S256"}, "resource": {resource + "/mcp"},
		"scope": {gateway.GatewayScope}}
	if mod != nil {
		mod(q)
	}
	return "/oauth/authorize?" + q.Encode()
}

// consent drives authorize, then the consent page, then Allow, and
// returns the client's answer (the redirect's query) and the grants shown.
func (f *mcpFix) consent(t *testing.T, b *browser, resource string, mod func(url.Values)) (url.Values, string) {
	t.Helper()
	rec := b.do("GET", f.authorizeURL(resource, mod), nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != consentPath {
		t.Fatalf("authorize: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	page := b.do("GET", consentPath, nil)
	if page.Code != http.StatusOK {
		t.Fatalf("consent page: %d %s", page.Code, page.Body.String())
	}
	body := page.Body.String()
	if !strings.Contains(body, "Self-registered") || !strings.Contains(body, "returns to "+strings.TrimPrefix(strings.TrimPrefix(originOf(f.redirect), "https://"), "http://")) {
		t.Fatalf("the consent page does not say who the app is:\n%s", body)
	}
	if csp := page.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' "+originOf(f.redirect)) {
		t.Fatalf("consent CSP %q", csp)
	}
	scope := hiddenField(t, body, "scope")
	csrf := csrfField.FindStringSubmatch(body)[1]
	ans := b.do("POST", consentPath, url.Values{"csrf": {csrf}, "scope": {scope}, "request": {hiddenField(t, body, "request")}, "decision": {"allow"}})
	return clientRedirect(t, ans, f.redirect), scope
}

func hiddenField(t *testing.T, body, name string) string {
	t.Helper()
	i := strings.Index(body, `name="`+name+`" value="`)
	if i < 0 {
		t.Fatalf("no %s field", name)
	}
	rest := body[i+len(`name="`+name+`" value="`):]
	return rest[:strings.Index(rest, `"`)]
}

var backHref = regexp.MustCompile(`<a class="btn" href="([^"]+)">Back to ([^<]+)</a>`)

// refusedBack checks rec is a refusal page (never a redirect: anyone can
// register a client) whose Back link goes to redirect, and returns the
// query that link carries.
func refusedBack(t *testing.T, rec *httptest.ResponseRecorder, redirect string) url.Values {
	t.Helper()
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Fatalf("not a refusal page: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	m := backHref.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("no link back to the app:\n%s", rec.Body.String())
	}
	u, err := url.Parse(html.UnescapeString(m[1]))
	if err != nil || u.Scheme+"://"+u.Host+u.Path != redirect {
		t.Fatalf("back link %q", m[1])
	}
	q := u.Query()
	if q.Get("iss") != testPublicURL || q.Get("state") != mcpState {
		t.Fatalf("answer %v", q)
	}
	return q
}

// clientRedirect checks rec sends the browser to redirect and returns the
// query it carries.
func clientRedirect(t *testing.T, rec *httptest.ResponseRecorder, redirect string) url.Values {
	t.Helper()
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, redirect+"?") {
		t.Fatalf("not sent back to the client: %d %q %s", rec.Code, loc, rec.Body.String())
	}
	u, _ := url.Parse(loc)
	q := u.Query()
	if q.Get("iss") != testPublicURL || q.Get("state") != mcpState {
		t.Fatalf("answer %v", q)
	}
	return q
}

type mcpTokens struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

func (f *mcpFix) codeForm(code, resource string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "client_id": {f.client}, "code": {code}, "redirect_uri": {f.redirect},
		"code_verifier": {mcpVerifier}, "resource": {resource + "/mcp"}}
}

func mustMCPTokens(t *testing.T, rec *httptest.ResponseRecorder) mcpTokens {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("token: %d %s", rec.Code, rec.Body.String())
	}
	var tk mcpTokens
	if err := json.Unmarshal(rec.Body.Bytes(), &tk); err != nil {
		t.Fatal(err)
	}
	if tk.TokenType != "Bearer" || tk.ExpiresIn != 600 || !strings.HasPrefix(tk.RefreshToken, refreshPrefix) || strings.Count(tk.AccessToken, ".") != 2 {
		t.Fatalf("tokens %+v", tk)
	}
	return tk
}

// tools lists the tools the gateway at gw shows for tok, or the error.
func (f *mcpFix) tools(gw *realGateway, tok string) ([]string, error) {
	tr := f.tls.Transport
	c := mcp.NewClient(&mcp.Implementation{Name: "claude-test", Version: "0"}, nil)
	cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: gw.srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearerRT{base: tr, tok: tok}}}, nil)
	if err != nil {
		return nil, err
	}
	defer cs.Close()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, tl := range res.Tools {
		out = append(out, tl.Name)
	}
	slices.Sort(out)
	return out, nil
}

// TestMCPSignInEndToEnd: register, authorize, consent, token, a gateway MCP
// call, refresh, revoke, refused.
func TestMCPSignInEndToEnd(t *testing.T) {
	f := newMCPFix(t)
	e := f.e

	// The gateway says where to sign in.
	resp, err := f.tls.Get(f.a.srv.URL + "/.well-known/oauth-protected-resource")
	if err != nil {
		t.Fatal(err)
	}
	var prm map[string]any
	json.NewDecoder(resp.Body).Decode(&prm)
	resp.Body.Close()
	if prm["resource"] != f.a.srv.URL || prm["authorization_servers"].([]any)[0] != testPublicURL {
		t.Fatalf("protected resource metadata %v", prm)
	}
	// And the console's metadata names the endpoints.
	md := jsonMap(t, f.admin.do("GET", "/.well-known/oauth-authorization-server", nil))
	if md["issuer"] != testPublicURL || md["registration_endpoint"] != testPublicURL+mcpRegisterPath ||
		md["code_challenge_methods_supported"].([]any)[0] != "S256" {
		t.Fatalf("metadata %v", md)
	}

	ans, shown := f.consent(t, f.admin, f.a.srv.URL, nil)
	if shown != "apps:read apps:deploy apps:admin gitea:read gitea:propose gitea:write gitea:admin templates:read templates:deploy" {
		t.Fatalf("an admin was offered %q", shown)
	}
	tk := mustMCPTokens(t, e.postToken(f.codeForm(ans.Get("code"), f.a.srv.URL), "", ""))
	if tk.Scope != shown {
		t.Fatalf("token scope %q", tk.Scope)
	}
	// The token's claims.
	parts := strings.Split(tk.AccessToken, ".")
	hdr, _ := base64.RawURLEncoding.DecodeString(parts[0])
	if !strings.Contains(string(hdr), `"typ":"at+jwt"`) || !strings.Contains(string(hdr), `"kid":"at-`) {
		t.Fatalf("header %s", hdr)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	json.Unmarshal(payload, &claims)
	if claims["aud"] != f.a.srv.URL || claims["iss"] != testPublicURL || claims["client_id"] != f.client || claims["role"] != "admin" ||
		claims["team_id"] != float64(f.team) || claims["exp"].(float64)-claims["iat"].(float64) != 600 {
		t.Fatalf("claims %v", claims)
	}
	if e.audited(t, "mcp_token_issued") != 1 || strings.Contains(e.log.String(), tk.AccessToken) || strings.Contains(e.log.String(), tk.RefreshToken) {
		t.Fatal("the token was not audited, or was logged")
	}

	// The gateway takes it.
	names, err := f.tools(f.a, tk.AccessToken)
	if err != nil || !slices.Contains(names, "apps.admin") || !slices.Contains(names, "templates.deploy") {
		t.Fatalf("MCP with the token: %v %v", names, err)
	}
	// Server B does not: the audience and install are A's.
	if _, err := f.tools(f.b, tk.AccessToken); err == nil {
		t.Fatal("server B took server A's token")
	}

	// Refresh: a new pair, the old refresh token spent.
	e.clock.Advance(5 * time.Minute)
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {f.client}, "refresh_token": {tk.RefreshToken}, "resource": {f.a.srv.URL}}
	tk2 := mustMCPTokens(t, e.postToken(refresh, "", ""))
	if tk2.RefreshToken == tk.RefreshToken || tk2.AccessToken == tk.AccessToken {
		t.Fatal("the refresh did not rotate")
	}
	if _, err := f.tools(f.a, tk2.AccessToken); err != nil {
		t.Fatalf("MCP with the refreshed token: %v", err)
	}
	// The member sees it on Connect your AI.
	keys := f.admin.do("GET", "/installs/"+f.a.row+"/keys", nil).Body.String()
	if !strings.Contains(keys, "Connect with sign-in") || !strings.Contains(keys, "Claude") || !strings.Contains(keys, "Disconnect") {
		t.Fatalf("the keys page does not list the connected app:\n%s", keys)
	}

	// Revoke (RFC 7009) the refresh token: the grant ends.
	rv := httptest.NewRequest("POST", testPublicURL+"/api/oauth/revoke", strings.NewReader(url.Values{"client_id": {f.client}, "token": {tk2.RefreshToken}}.Encode()))
	rv.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rv.RemoteAddr = tokenAddr + ":40000"
	rrec := httptest.NewRecorder()
	e.h.ServeHTTP(rrec, rv)
	if rrec.Code != http.StatusOK {
		t.Fatalf("revoke: %d %s", rrec.Code, rrec.Body.String())
	}
	refresh.Set("refresh_token", tk2.RefreshToken)
	wantOAuthError(t, "refresh after revoke", e.postToken(refresh, "", ""), http.StatusBadRequest, "invalid_grant")
	// The last access token ends on its own time: refused once it is past.
	e.clock.Advance(gatewayTokenLife + 2*time.Minute)
	if _, err := f.tools(f.a, tk2.AccessToken); err == nil {
		t.Fatal("an expired token was taken")
	}
	if strings.Contains(f.admin.do("GET", "/installs/"+f.a.row+"/keys", nil).Body.String(), "Disconnect") {
		t.Fatal("a revoked app is still listed")
	}
}

// A contributor gets read and propose only: never templates:deploy or
// apps:admin, even when the client asks for them.
func TestMCPContributorScopes(t *testing.T) {
	f := newMCPFix(t)
	_, shown := f.consent(t, f.con, f.a.srv.URL, func(q url.Values) { q.Set("scope", "templates:deploy apps:admin apps:read gitea:propose") })
	if shown != "apps:read gitea:propose" {
		t.Fatalf("a contributor was offered %q", shown)
	}
	ans, shown := f.consent(t, f.con, f.a.srv.URL, nil)
	if shown != "apps:read gitea:read gitea:propose templates:read" {
		t.Fatalf("a contributor was offered %q", shown)
	}
	tk := mustMCPTokens(t, f.e.postToken(f.codeForm(ans.Get("code"), f.a.srv.URL), "", ""))
	names, err := f.tools(f.a, tk.AccessToken)
	if err != nil || slices.Contains(names, "templates.deploy") || slices.Contains(names, "apps.admin") || !slices.Contains(names, "apps.read") {
		t.Fatalf("contributor tools %v %v", names, err)
	}
	// Only deploy asked: nothing the role allows, so invalid_scope.
	rec := f.con.do("GET", f.authorizeURL(f.a.srv.URL, func(q url.Values) { q.Set("scope", "templates:deploy") }), nil)
	if rec.Header().Get("Location") != consentPath {
		t.Fatalf("authorize: %d", rec.Code)
	}
	if q := refusedBack(t, f.con.do("GET", consentPath, nil), f.redirect); q.Get("error") != "invalid_scope" {
		t.Fatalf("answer %v", q)
	}
	// A developer gets everything but admin scopes.
	_, shown = f.consent(t, f.dev, f.a.srv.URL, nil)
	if strings.Contains(shown, ":admin") || !strings.Contains(shown, "templates:deploy") {
		t.Fatalf("a developer was offered %q", shown)
	}
}

// Wrong resource, redirect and verifier; code reuse.
func TestMCPRefusals(t *testing.T) {
	f := newMCPFix(t)
	e := f.e

	// A resource that is no gateway of the team: invalid_target, back to
	// the (checked) client.
	rec := f.admin.do("GET", f.authorizeURL("https://elsewhere.example.test", nil), nil)
	if rec.Header().Get("Location") != consentPath {
		t.Fatalf("authorize: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if q := refusedBack(t, f.admin.do("GET", consentPath, nil), f.redirect); q.Get("error") != "invalid_target" {
		t.Fatalf("wrong resource: %v", q)
	}
	// Not a URL at all: refused at once.
	if q := refusedBack(t, f.admin.do("GET", f.authorizeURL("", func(q url.Values) { q.Set("resource", "not a url") }), nil), f.redirect); q.Get("error") != "invalid_target" {
		t.Fatalf("bad resource: %v", q)
	}

	// A redirect address the client did not register: a page, never a
	// redirect.
	for _, bad := range []string{"https://evil.example.test/cb", mcpRedirect + "x", "http://localhost:33418/other"} {
		rec := f.admin.do("GET", f.authorizeURL(f.a.srv.URL, func(q url.Values) { q.Set("redirect_uri", bad) }), nil)
		if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
			t.Fatalf("redirect %s: %d %q", bad, rec.Code, rec.Header().Get("Location"))
		}
	}
	// A loopback address on another port is the same address (RFC 8252).
	f.redirect = "http://localhost:51234/callback"
	ans, _ := f.consent(t, f.admin, f.a.srv.URL, nil)
	mustMCPTokens(t, e.postToken(f.codeForm(ans.Get("code"), f.a.srv.URL), "", ""))
	f.redirect = mcpRedirect

	// A wrong verifier: invalid_grant, and the grant is gone.
	ans, _ = f.consent(t, f.admin, f.a.srv.URL, nil)
	form := f.codeForm(ans.Get("code"), f.a.srv.URL)
	form.Set("code_verifier", "another-verifier-that-is-long-enough-0123456789abcdef")
	wantOAuthError(t, "wrong verifier", e.postToken(form, "", ""), http.StatusBadRequest, "invalid_grant")
	wantOAuthError(t, "after a wrong verifier", e.postToken(f.codeForm(ans.Get("code"), f.a.srv.URL), "", ""), http.StatusBadRequest, "invalid_grant")

	// A wrong redirect at the token endpoint.
	ans, _ = f.consent(t, f.admin, f.a.srv.URL, nil)
	form = f.codeForm(ans.Get("code"), f.a.srv.URL)
	form.Set("redirect_uri", "http://localhost:33418/callback")
	wantOAuthError(t, "wrong redirect", e.postToken(form, "", ""), http.StatusBadRequest, "invalid_grant")

	// A code for A presented for B: refused, and its grant ends.
	ans, _ = f.consent(t, f.admin, f.a.srv.URL, nil)
	wantOAuthError(t, "code for A at B", e.postToken(f.codeForm(ans.Get("code"), f.b.srv.URL), "", ""), http.StatusBadRequest, "invalid_target")
	wantOAuthError(t, "code for A, again at A", e.postToken(f.codeForm(ans.Get("code"), f.a.srv.URL), "", ""), http.StatusBadRequest, "invalid_grant")

	// Code reuse: the second use is refused and ends the first one's grant.
	ans, _ = f.consent(t, f.admin, f.a.srv.URL, nil)
	tk := mustMCPTokens(t, e.postToken(f.codeForm(ans.Get("code"), f.a.srv.URL), "", ""))
	wantOAuthError(t, "code reuse", e.postToken(f.codeForm(ans.Get("code"), f.a.srv.URL), "", ""), http.StatusBadRequest, "invalid_grant")
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {f.client}, "refresh_token": {tk.RefreshToken}}
	wantOAuthError(t, "refresh after code reuse", e.postToken(refresh, "", ""), http.StatusBadRequest, "invalid_grant")

	// Another client's code.
	other := f.register(t, map[string]any{"client_name": "Other", "redirect_uris": []string{mcpRedirect}})
	ans, _ = f.consent(t, f.admin, f.a.srv.URL, nil)
	form = f.codeForm(ans.Get("code"), f.a.srv.URL)
	form.Set("client_id", other)
	wantOAuthError(t, "another client's code", e.postToken(form, "", ""), http.StatusBadRequest, "invalid_grant")
	// An unknown client.
	form.Set("client_id", "dyn-aaaaaaaaaaaaaaaaaaaaaaaaaa")
	wantOAuthError(t, "unknown client", e.postToken(form, "", ""), http.StatusUnauthorized, "invalid_client")

	// Denied on the consent page: access_denied.
	rec = f.admin.do("GET", f.authorizeURL(f.a.srv.URL, nil), nil)
	page := f.admin.do("GET", consentPath, nil).Body.String()
	q := clientRedirect(t, f.admin.do("POST", consentPath, url.Values{"csrf": {csrfField.FindStringSubmatch(page)[1]},
		"request": {hiddenField(t, page, "request")}, "decision": {"deny"}}), f.redirect)
	if q.Get("error") != "access_denied" || rec.Code != http.StatusSeeOther {
		t.Fatalf("deny: %v", q)
	}
}

// A member removed from the team, or whose role changed, can no longer
// refresh.
func TestMCPRefreshEndsWithMembership(t *testing.T) {
	f := newMCPFix(t)
	e := f.e
	ans, _ := f.consent(t, f.con, f.a.srv.URL, nil)
	tk := mustMCPTokens(t, e.postToken(f.codeForm(ans.Get("code"), f.a.srv.URL), "", ""))
	if err := e.store.SetRole(f.team, f.conID, RoleDeveloper, time.Time{}, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {f.client}, "refresh_token": {tk.RefreshToken}}
	wantOAuthError(t, "after a role change", e.postToken(refresh, "", ""), http.StatusBadRequest, "invalid_grant")

	ans, _ = f.consent(t, f.dev, f.a.srv.URL, nil)
	tk = mustMCPTokens(t, e.postToken(f.codeForm(ans.Get("code"), f.a.srv.URL), "", ""))
	dev, _ := e.store.AccountByEmail("dev@example.test")
	if _, err := e.store.RemoveMember(f.team, dev.ID, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	refresh.Set("refresh_token", tk.RefreshToken)
	wantOAuthError(t, "after removal", e.postToken(refresh, "", ""), http.StatusBadRequest, "invalid_grant")
}

// Hatch: a person's access token with hatchyard:gateway, exchanged with
// resource for a gateway token.
func TestMCPHatchExchange(t *testing.T) {
	f := newMCPFix(t)
	e := f.e
	secret := e.addClient(oidcHatch)
	oe := &oidcEnv{testEnv: e, acct: f.adminID}
	code := oe.mustCode(f.admin, func(q url.Values) { q.Set("scope", "openid "+gateway.GatewayScope) }).Get("code")
	person := mustTokens(t, e.postToken(codeForm(code), "hatch", secret)).AccessToken

	form := url.Values{"grant_type": {grantTokenExchange}, "subject_token": {person}, "subject_token_type": {tokenTypeAccess},
		"resource": {f.a.srv.URL}, "scope": {"apps:read gitea:write"}}
	rec := e.postToken(form, "hatch", secret)
	m := jsonMap(t, rec)
	if rec.Code != http.StatusOK || m["scope"] != "apps:read gitea:write" || m["issued_token_type"] != tokenTypeAccess || m["refresh_token"] != nil {
		t.Fatalf("exchange: %d %v", rec.Code, m)
	}
	tok := m["access_token"].(string)
	names, err := f.tools(f.a, tok)
	if err != nil || !slices.Equal(names, []string{"apps.read", "gitea.write"}) {
		t.Fatalf("tools %v %v", names, err)
	}
	if _, err := f.tools(f.b, tok); err == nil {
		t.Fatal("B took A's token")
	}
	// Another team's gateway, or none: invalid_target.
	form.Set("resource", "https://elsewhere.example.test")
	wantOAuthError(t, "unknown resource", e.postToken(form, "hatch", secret), http.StatusBadRequest, "invalid_target")
	// A token without hatchyard:gateway: invalid_scope.
	code = oe.mustCode(f.admin, func(q url.Values) { q.Set("scope", "openid") }).Get("code")
	plain := mustTokens(t, e.postToken(codeForm(code), "hatch", secret)).AccessToken
	form.Set("resource", f.a.srv.URL)
	form.Set("subject_token", plain)
	wantOAuthError(t, "no gateway scope", e.postToken(form, "hatch", secret), http.StatusBadRequest, "invalid_scope")
	// A pre-registered app may not ask authorize for a resource.
	rec = f.admin.do("GET", authorizeQuery(func(q url.Values) { q.Set("resource", f.a.srv.URL) }), nil)
	if loc := rec.Header().Get("Location"); !strings.Contains(loc, "error=invalid_target") {
		t.Fatalf("authorize with resource: %d %q", rec.Code, loc)
	}
}

// Registration: public clients only, checked addresses, a rate limit, and
// clients nobody allowed go after a day.
func TestMCPRegistration(t *testing.T) {
	f := newMCPFix(t)
	for name, body := range map[string]map[string]any{
		"no redirect":    {"client_name": "x"},
		"http elsewhere": {"redirect_uris": []string{"http://evil.example.test/cb"}},
		"custom scheme":  {"redirect_uris": []string{"myapp://cb"}},
		"fragment":       {"redirect_uris": []string{"https://a.example.test/cb#x"}},
		"wildcard":       {"redirect_uris": []string{"https://*.example.test/cb"}},
		"implicit":       {"redirect_uris": []string{mcpRedirect}, "grant_types": []string{"implicit"}},
		"jwt auth":       {"redirect_uris": []string{mcpRedirect}, "token_endpoint_auth_method": "private_key_jwt"},
		"control name":   {"redirect_uris": []string{mcpRedirect}, "client_name": "a\u202eb"},
	} {
		if rec := f.registerRaw(body, "192.0.2.141"); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	// A client asking for a secret gets none.
	id := f.register(t, map[string]any{"redirect_uris": []string{"http://127.0.0.1:9999/cb"}, "token_endpoint_auth_method": "client_secret_post"})
	c, err := f.e.store.mcpClient(id)
	if err != nil || c.Name != unnamedClient {
		t.Fatalf("client %+v %v", c, err)
	}
	// The rate limit.
	limited := false
	for i := 0; i < mcpRegistersPerHour+1; i++ {
		if rec := f.registerRaw(map[string]any{"redirect_uris": []string{mcpRedirect}}, "192.0.2.150"); rec.Code == http.StatusTooManyRequests {
			limited = true
		}
	}
	if !limited {
		t.Fatal("no rate limit on registration")
	}
	// A day later the never-allowed clients are gone; the one a member
	// allowed (f.client, once allowed) stays.
	f.consent(t, f.admin, f.a.srv.URL, nil)
	f.e.clock.Advance(mcpUnusedClientLife + time.Minute)
	if err := f.e.store.PruneMCP(f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.store.mcpClient(id); err == nil {
		t.Fatal("an unused client was kept")
	}
	if _, err := f.e.store.mcpClient(f.client); err != nil {
		t.Fatal("an allowed client was removed")
	}
}

// The issuer sweep is idempotent, leaves self-hosted gateways alone, and
// does not change a policy already right.
func TestIssuerSweepIdempotent(t *testing.T) {
	f := newMCPFix(t)
	before := f.e.audited(t, "gateway_issuer_set")
	f.e.srv.SweepIssuers(context.Background())
	if f.e.audited(t, "gateway_issuer_set") != before {
		t.Fatal("a sweep set a policy that was already right")
	}
	// A hand-added gateway is never told.
	st, err := store.Open(filepath.Join(t.TempDir(), "self.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	g, _ := gateway.New(st, gateway.Options{})
	op, _, _ := g.CreateKey(context.Background(), "ops", []string{gateway.OperatorGrant})
	srv := httptest.NewTLSServer(g.Handler())
	defer srv.Close()
	id, _ := newRowID()
	sealed, _ := f.e.srv.sealer.Seal(id, []byte(op))
	if err := f.e.store.CreateInstall(Install{ID: id, TeamID: f.team, AccountID: f.adminID, Name: "Home lab", URL: srv.URL,
		InstallID: strings.Repeat("c", 32), SealedKey: sealed, CreatedAt: f.e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	f.e.srv.SweepIssuers(context.Background())
	if g.TrustedIssuerPolicy() != nil {
		t.Fatal("a self-hosted gateway was told to trust the console")
	}
}
