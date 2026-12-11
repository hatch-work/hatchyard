package gateway

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	testIssuer   = "https://console.example.test"
	testAudience = "https://gw.example.test"
)

// testJWKS is the console's key set, served on 127.0.0.1 over TLS.
type testJWKS struct {
	mu      sync.Mutex
	keys    map[string]*ecdsa.PrivateKey // kid -> key, published
	fetches atomic.Int32
	srv     *httptest.Server
}

func newTestJWKS(t *testing.T) *testJWKS {
	t.Helper()
	j := &testJWKS{keys: map[string]*ecdsa.PrivateKey{}}
	j.add(t, "at-1")
	j.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		j.fetches.Add(1)
		j.mu.Lock()
		defer j.mu.Unlock()
		var set jose.JSONWebKeySet
		for kid, k := range j.keys {
			set.Keys = append(set.Keys, jose.JSONWebKey{Key: &k.PublicKey, KeyID: kid, Algorithm: "ES256", Use: "sig"})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(set)
	}))
	t.Cleanup(j.srv.Close)
	return j
}

func (j *testJWKS) add(t *testing.T, kid string) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	j.keys[kid] = k
	j.mu.Unlock()
	return k
}

func (j *testJWKS) key(kid string) *ecdsa.PrivateKey {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.keys[kid]
}

func (j *testJWKS) policy() TrustedIssuer {
	return TrustedIssuer{Issuer: testIssuer, JWKSURI: j.srv.URL + "/api/oauth/jwks", Audience: testAudience, InstallID: 42, KidPrefix: "at-", Typ: "at+jwt", MaxTTL: 600}
}

// tokenGateway is the API harness trusting a test console, with a fake
// clock.
type tokenGateway struct {
	apiHarness
	jwks *testJWKS
	clk  *fakeClock
}

func trustTestIssuer(t *testing.T, h apiHarness) tokenGateway {
	t.Helper()
	j := newTestJWKS(t)
	client := j.srv.Client()
	client.Timeout = 10 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	h.g.tokenHTTP = client
	clk := &fakeClock{t: time.Now().Truncate(time.Second)}
	h.g.opts.Now = clk.Now
	code, _, raw := h.do(t, h.operator, "PUT", "/api/admin/trusted-issuer", j.policy())
	if code != http.StatusOK {
		t.Fatalf("PUT trusted-issuer: %d %s", code, raw)
	}
	return tokenGateway{apiHarness: h, jwks: j, clk: clk}
}

// claims are a good token's claims at the clock's time.
func (h tokenGateway) claims() map[string]any {
	now := h.clk.Now().Unix()
	return map[string]any{
		"iss": testIssuer, "aud": testAudience, "sub": "7", "client_id": "hatch",
		"team_id": 3, "install_id": 42, "role": "developer", "scope": "fake:read",
		"iat": now, "nbf": now, "exp": now + 600, "jti": "j-1",
	}
}

// sign makes an ES256 token with typ and kid, signed by key.
func signES256(t *testing.T, key *ecdsa.PrivateKey, kid, typ string, claims map[string]any) string {
	t.Helper()
	opts := (&jose.SignerOptions{}).WithHeader("kid", kid)
	if typ != "" {
		opts = opts.WithType(jose.ContentType(typ))
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, opts)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(claims)
	obj, err := signer.Sign(body)
	if err != nil {
		t.Fatal(err)
	}
	s, err := obj.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (h tokenGateway) token(t *testing.T, edit func(map[string]any)) string {
	t.Helper()
	c := h.claims()
	if edit != nil {
		edit(c)
	}
	return signES256(t, h.jwks.key("at-1"), "at-1", "at+jwt", c)
}

func b64(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

func TestTrustedIssuerRoute(t *testing.T) {
	h := newAPIHarness(t)
	j := newTestJWKS(t)
	good := j.policy()

	// No policy: none is reported.
	if code, _, raw := h.do(t, h.operator, "GET", "/api/admin/trusted-issuer", nil); code != http.StatusNotFound {
		t.Fatalf("GET with none: %d %s", code, raw)
	}
	// Operators only.
	for _, m := range []string{"PUT", "GET", "DELETE"} {
		if code, _, raw := h.do(t, h.reader, m, "/api/admin/trusted-issuer", good); code != http.StatusForbidden {
			t.Fatalf("reader %s: %d %s", m, code, raw)
		}
	}
	for name, edit := range map[string]func(*TrustedIssuer){
		"http issuer":    func(p *TrustedIssuer) { p.Issuer = "http://console.example.test" },
		"http jwks":      func(p *TrustedIssuer) { p.JWKSURI = "http://console.example.test/jwks" },
		"no audience":    func(p *TrustedIssuer) { p.Audience = "" },
		"no install":     func(p *TrustedIssuer) { p.InstallID = 0 },
		"no kid prefix":  func(p *TrustedIssuer) { p.KidPrefix = "" },
		"another typ":    func(p *TrustedIssuer) { p.Typ = "JWT" },
		"no max_ttl":     func(p *TrustedIssuer) { p.MaxTTL = 0 },
		"long max_ttl":   func(p *TrustedIssuer) { p.MaxTTL = 3600 },
		"user in issuer": func(p *TrustedIssuer) { p.Issuer = "https://a@console.example.test" },
	} {
		p := good
		edit(&p)
		if code, _, raw := h.do(t, h.operator, "PUT", "/api/admin/trusted-issuer", p); code != http.StatusBadRequest {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
	}
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/admin/trusted-issuer", map[string]any{"issuer": testIssuer, "extra": 1}); code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d %s", code, raw)
	}
	if h.g.TrustedIssuerPolicy() != nil {
		t.Fatal("a refused policy was applied")
	}

	if code, _, raw := h.do(t, h.operator, "PUT", "/api/admin/trusted-issuer", good); code != http.StatusOK {
		t.Fatalf("PUT: %d %s", code, raw)
	}
	code, m, raw := h.do(t, h.operator, "GET", "/api/admin/trusted-issuer", nil)
	if code != http.StatusOK || m["issuer"] != testIssuer || m["audience"] != testAudience || m["install_id"] != float64(42) || m["kid_prefix"] != "at-" || m["typ"] != "at+jwt" || m["max_ttl"] != float64(600) {
		t.Fatalf("GET: %d %s", code, raw)
	}
	// Saved: a gateway opened again on the same store has it.
	g2, err := New(h.g.store, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if p := g2.TrustedIssuerPolicy(); p == nil || *p != good {
		t.Fatalf("after a restart: %+v", p)
	}
	// Audited by name only.
	calls, _ := h.g.Calls(context.Background(), CallFilter{Tool: "trusted_issuer.set"})
	if len(calls) == 0 || calls[0].Status != StatusOK || !strings.Contains(calls[0].ArgsSummary, testIssuer) {
		t.Fatalf("audit: %+v", calls)
	}

	if code, _, raw := h.do(t, h.operator, "DELETE", "/api/admin/trusted-issuer", nil); code != http.StatusNoContent {
		t.Fatalf("DELETE: %d %s", code, raw)
	}
	if h.g.TrustedIssuerPolicy() != nil {
		t.Fatal("DELETE left the policy")
	}
	if v, _ := h.g.store.TrustedIssuer(); v != "" {
		t.Fatalf("DELETE left %q saved", v)
	}
}

func TestAccessTokenChecks(t *testing.T) {
	h := trustTestIssuer(t, newAPIHarness(t))
	ctx := context.Background()

	key, err := h.g.Authenticate(ctx, h.token(t, nil))
	if err != nil {
		t.Fatalf("good token: %v", err)
	}
	if key.Name != "member:7" || key.Member != "7" || key.ClientID != "hatch" || !slices.Equal(key.Grants, []string{"fake:read"}) || key.ID != 0 {
		t.Fatalf("principal = %+v", key)
	}
	// application/at+jwt is the same typ; the leeway lets a token 30 s
	// past its exp through.
	if _, err := h.g.Authenticate(ctx, signES256(t, h.jwks.key("at-1"), "at-1", "application/at+jwt", h.claims())); err != nil {
		t.Fatalf("application/at+jwt: %v", err)
	}
	if _, err := h.g.Authenticate(ctx, h.token(t, func(c map[string]any) {
		c["iat"], c["nbf"], c["exp"] = h.clk.Now().Unix()-630, h.clk.Now().Unix()-630, h.clk.Now().Unix()-30
	})); err != nil {
		t.Fatalf("within the leeway: %v", err)
	}

	now := h.clk.Now().Unix()
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	h.jwks.add(t, "id-1") // an ID-token key: published, never used
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	rsSigner, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: rsaKey}, (&jose.SignerOptions{}).WithType("at+jwt").WithHeader("kid", "at-1"))
	rsObj, _ := rsSigner.Sign([]byte(`{}`))
	rs256, _ := rsObj.CompactSerialize()
	good := h.claims()
	hsHead := b64(map[string]any{"alg": "HS256", "typ": "at+jwt", "kid": "at-1"})
	mac := hmac.New(sha256.New, []byte("secret"))
	mac.Write([]byte(hsHead + "." + b64(good)))
	hs256 := hsHead + "." + b64(good) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	none := b64(map[string]any{"alg": "none", "typ": "at+jwt", "kid": "at-1"}) + "." + b64(good) + "."

	bad := map[string]string{
		"alg none":       none,
		"HS256":          hs256,
		"RS256":          rs256,
		"typ JWT":        signES256(t, h.jwks.key("at-1"), "at-1", "JWT", good),
		"no typ":         signES256(t, h.jwks.key("at-1"), "at-1", "", good),
		"ID-token kid":   signES256(t, h.jwks.key("id-1"), "id-1", "at+jwt", good),
		"another key":    signES256(t, other, "at-1", "at+jwt", good),
		"wrong aud":      h.token(t, func(c map[string]any) { c["aud"] = "https://other.example.test" }),
		"aud array":      h.token(t, func(c map[string]any) { c["aud"] = []string{testAudience} }),
		"wrong install":  h.token(t, func(c map[string]any) { c["install_id"] = 43 }),
		"install string": h.token(t, func(c map[string]any) { c["install_id"] = "42" }),
		"wrong iss":      h.token(t, func(c map[string]any) { c["iss"] = "https://evil.example.test" }),
		"expired":        h.token(t, func(c map[string]any) { c["iat"], c["nbf"], c["exp"] = now-700, now-700, now-61 }),
		"too long":       h.token(t, func(c map[string]any) { c["exp"] = now + 601 }),
		"ttl wraps": h.token(t, func(c map[string]any) {
			c["iat"], c["nbf"], c["exp"] = int64(math.MinInt64)+5, now, now+10*365*86400
		}),
		"not yet":          h.token(t, func(c map[string]any) { c["nbf"] = now + 120 }),
		"issued in future": h.token(t, func(c map[string]any) { c["iat"], c["nbf"], c["exp"] = now+120, now, now+300 }),
		"no exp":           h.token(t, func(c map[string]any) { delete(c, "exp") }),
		"no nbf":           h.token(t, func(c map[string]any) { delete(c, "nbf") }),
		"no sub":           h.token(t, func(c map[string]any) { delete(c, "sub") }),
		"sub not decimal":  h.token(t, func(c map[string]any) { c["sub"] = "ana" }),
		"no client_id":     h.token(t, func(c map[string]any) { delete(c, "client_id") }),
		"no team_id":       h.token(t, func(c map[string]any) { delete(c, "team_id") }),
		"wrong role":       h.token(t, func(c map[string]any) { c["role"] = "owner" }),
		"no jti":           h.token(t, func(c map[string]any) { delete(c, "jti") }),
		"two parts":        "abc.def",
	}
	reasons := map[string]string{
		"alg none": "not an ES256 JWT", "HS256": "not an ES256 JWT", "RS256": "not an ES256 JWT", "two parts": "not an ES256 JWT",
		"typ JWT": "typ", "no typ": "typ", "ID-token kid": "kid", "another key": "bad signature",
		"wrong aud": "aud", "aud array": "aud", "wrong install": "install_id", "install string": "claims",
		"wrong iss": "iss", "expired": "expired", "too long": "max_ttl", "ttl wraps": "max_ttl", "not yet": "not valid yet",
		"issued in future": "issued in the future", "no exp": "exp are required", "no nbf": "exp are required",
		"no sub": "sub", "sub not decimal": "sub", "no client_id": "client_id", "no team_id": "team_id",
		"wrong role": "role", "no jti": "jti",
	}
	for name, tok := range bad {
		// Refused for its own reason, not another.
		if _, why := h.g.verifyToken(ctx, tok); why == nil || !strings.Contains(why.Error(), reasons[name]) {
			t.Fatalf("%s: refused for %v, want %q", name, why, reasons[name])
		}
		if _, err := h.g.Authenticate(ctx, tok); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("%s: err = %v, want refused", name, err)
		}
	}

	// Over HTTP it is a plain 401.
	code, _, raw := h.do(t, bad["wrong aud"], "GET", "/api/install", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("wrong aud over HTTP: %d %s", code, raw)
	}

	// No policy, no tokens.
	tok := h.token(t, nil)
	if err := h.g.SetTrustedIssuer(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.Authenticate(ctx, tok); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("no policy: err = %v", err)
	}
}

// An unknown kid fetches the JWKS again, at most once a minute; a key
// the console rotated in is then accepted.
func TestAccessTokenKeyRotation(t *testing.T) {
	h := trustTestIssuer(t, newAPIHarness(t))
	ctx := context.Background()
	if _, err := h.g.Authenticate(ctx, h.token(t, nil)); err != nil {
		t.Fatal(err)
	}
	if n := h.jwks.fetches.Load(); n != 1 {
		t.Fatalf("fetches = %d, want 1", n)
	}
	// Cached: no second fetch.
	if _, err := h.g.Authenticate(ctx, h.token(t, nil)); err != nil || h.jwks.fetches.Load() != 1 {
		t.Fatalf("cached: %v, fetches %d", err, h.jwks.fetches.Load())
	}

	// A kid the gateway has not seen, before the console publishes it.
	next, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	h.clk.Add(2 * time.Minute)
	tok := signES256(t, next, "at-2", "at+jwt", h.claims())
	if _, err := h.g.Authenticate(ctx, tok); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("unpublished kid: %v", err)
	}
	if n := h.jwks.fetches.Load(); n != 2 {
		t.Fatalf("an unknown kid did not fetch again: %d", n)
	}
	// Published now, but within the minute: no fetch, still refused.
	h.jwks.mu.Lock()
	h.jwks.keys["at-2"] = next
	h.jwks.mu.Unlock()
	for range 5 {
		if _, err := h.g.Authenticate(ctx, tok); !errors.Is(err, ErrUnauthenticated) {
			t.Fatalf("within the minute: %v", err)
		}
	}
	if n := h.jwks.fetches.Load(); n != 2 {
		t.Fatalf("fetches within the minute = %d, want 2", n)
	}
	// The old key still works from the cache.
	if _, err := h.g.Authenticate(ctx, h.token(t, nil)); err != nil {
		t.Fatalf("old key from the cache: %v", err)
	}
	// After the minute: fetched again and accepted.
	h.clk.Add(61 * time.Second)
	tok = signES256(t, next, "at-2", "at+jwt", h.claims())
	if _, err := h.g.Authenticate(ctx, tok); err != nil {
		t.Fatalf("rotated key: %v", err)
	}
	if n := h.jwks.fetches.Load(); n != 3 {
		t.Fatalf("fetches = %d, want 3", n)
	}
	// After an hour the JWKS is fetched again even for a known kid.
	h.clk.Add(time.Hour)
	if _, err := h.g.Authenticate(ctx, h.token(t, nil)); err != nil || h.jwks.fetches.Load() != 4 {
		t.Fatalf("after an hour: %v, fetches %d", err, h.jwks.fetches.Load())
	}
}

// A token never carries operator, observer, agent or the machine grants,
// whatever its scope says, and never passes an operator or agent check.
func TestAccessTokenNeverOperator(t *testing.T) {
	h := trustTestIssuer(t, newAPIHarness(t))
	tok := h.token(t, func(c map[string]any) {
		c["scope"] = "operator observer agent scans:report registry:push fake:read fake:read Bad"
	})
	key, err := h.g.Authenticate(context.Background(), tok)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(key.Grants, []string{"fake:read"}) || key.IsOperator() || key.IsObserver() || IsAgent(key) {
		t.Fatalf("grants = %v", key.Grants)
	}
	// Even a principal built with the grants is no operator.
	forged := Key{Name: "member:7", Member: "7", Grants: []string{OperatorGrant, ObserverGrant, AgentGrant}}
	if forged.IsOperator() || forged.IsObserver() || IsAgent(forged) {
		t.Fatal("a token principal passed an operator, observer or agent check")
	}
	for _, r := range []struct{ method, path string }{
		{"GET", "/api/keys"}, {"GET", "/api/calls"}, {"GET", "/api/install"},
		{"PUT", "/api/admin/trusted-issuer"}, {"DELETE", "/api/admin/trusted-issuer"},
		{"GET", "/api/apps/" + strings.Repeat("a", 32) + "/secrets"},
	} {
		if code, _, raw := h.do(t, tok, r.method, r.path, nil); code != http.StatusForbidden {
			t.Fatalf("%s %s with a token: %d %s", r.method, r.path, code, raw)
		}
	}
	if h.g.TrustedIssuerPolicy() == nil {
		t.Fatal("a token cleared the policy")
	}
}

// Over MCP a token's principal sees and calls what its grants allow, like
// a key, and every call is recorded with the member and the client.
func TestAccessTokenOverMCP(t *testing.T) {
	h := trustTestIssuer(t, newAPIHarness(t))
	ctx := context.Background()
	cs, err := mcpSession(t, h.srv.URL, h.token(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := toolNames(list); got != "fake.echo" {
		t.Fatalf("token sees %q", got)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.echo", Arguments: map[string]any{"hello": "world"}})
	if err != nil || res.IsError {
		t.Fatalf("echo: %v %+v", err, res)
	}
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "fake.upper", Arguments: map[string]any{}})
	if err != nil || !res.IsError {
		t.Fatalf("upper: %v %+v", err, res)
	}
	calls, err := h.g.Calls(ctx, CallFilter{KeyName: "member:7"})
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	for _, c := range calls {
		if c.Member != "7" || c.ClientID != "hatch" {
			t.Fatalf("row without the member: %+v", c)
		}
		seen = append(seen, string(c.Status)+":"+c.Tool)
	}
	if !slices.Contains(seen, "ok:fake.echo") || !slices.Contains(seen, "refused:fake.upper") {
		t.Fatalf("rows = %v", seen)
	}
	// /api/calls shows the member.
	_, _, raw := h.do(t, h.operator, "GET", "/api/calls?client=member:7", nil)
	if !strings.Contains(raw, `"member":"7"`) || !strings.Contains(raw, `"client_id":"hatch"`) {
		t.Fatalf("/api/calls: %s", raw)
	}
	// A key's calls carry no member.
	kc, err := h.g.Calls(ctx, CallFilter{KeyName: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range kc {
		if c.Member != "" || c.ClientID != "" {
			t.Fatalf("a key's row has a member: %+v", c)
		}
	}
	// Members' activity numbers count token calls.
	// The test clock is frozen while calls are stamped as they happen, so ask
	// up to a real time just ahead of both.
	stats, err := h.g.CallStats(ctx, CallFilter{ExcludeInternal: true, GroupByKey: true, Until: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, k := range stats.Keys {
		if k.Key == "member:7" && k.Kind == KeyKindMember {
			found = true
		}
	}
	if !found {
		t.Fatalf("stats keys = %+v", stats.Keys)
	}
}

// The workspace hold refuses a token's caller as it refuses a key's.
func TestAccessTokenHeld(t *testing.T) {
	ah := newAppsHarness(t)
	h := trustTestIssuer(t, ah.apiHarness)
	setHold(t, h.apiHarness, "unpaid")
	cs, err := mcpSession(t, h.srv.URL, h.token(t, func(c map[string]any) { c["scope"] = "apps:deploy" }))
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if text, isErr := callText(t, cs, "apps.install", map[string]any{"recipe": "uptime-kuma", "name": "other"}); !isErr || text != unpaidText {
		t.Fatalf("apps.install while held: %v %q", isErr, text)
	}
}
