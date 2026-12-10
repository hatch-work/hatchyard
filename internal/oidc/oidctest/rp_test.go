package oidctest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// fakeProvider serves a JWKS for one P-256 key on 127.0.0.1 and signs
// tokens with it the long way, so the RP's check is tested against the
// standard library alone.
type fakeProvider struct {
	key *ecdsa.PrivateKey
	srv *httptest.Server
}

func newFakeProvider(t *testing.T) *fakeProvider {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeProvider{key: key}
	pub, err := key.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	jwks, _ := json.Marshal(map[string]any{"keys": []map[string]string{{
		"kty": "EC", "crv": "P-256", "kid": "k1", "alg": "ES256", "use": "sig",
		"x": base64.RawURLEncoding.EncodeToString(pub[1:33]),
		"y": base64.RawURLEncoding.EncodeToString(pub[33:]),
	}}})
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/oauth/jwks" {
			w.Write(jwks)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *fakeProvider) sign(t *testing.T, header, claims map[string]any) string {
	t.Helper()
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	input := base64.RawURLEncoding.EncodeToString(h) + "." + base64.RawURLEncoding.EncodeToString(c)
	sum := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, p.key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestCheckIDToken(t *testing.T) {
	p := newFakeProvider(t)
	rp := New(t, p.srv.URL, p.srv.Client(), "hatch", "secret")
	now := time.Now()
	good := func() map[string]any {
		return map[string]any{"iss": p.srv.URL, "aud": "hatch", "sub": "7", "exp": now.Add(time.Minute).Unix(), "iat": now.Unix(), "nonce": "n1"}
	}
	hdr := map[string]any{"alg": "ES256", "kid": "k1", "typ": "JWT"}
	claims, err := rp.CheckIDToken(p.sign(t, hdr, good()), "n1")
	if err != nil || claims["sub"] != "7" {
		t.Fatalf("a good token: %v %v", claims, err)
	}
	bad := map[string]func(c, h map[string]any){
		"wrong iss":       func(c, h map[string]any) { c["iss"] = "https://other.example.test" },
		"wrong aud":       func(c, h map[string]any) { c["aud"] = "other" },
		"expired":         func(c, h map[string]any) { c["exp"] = now.Add(-time.Second).Unix() },
		"wrong nonce":     func(c, h map[string]any) { c["nonce"] = "n2" },
		"no nonce":        func(c, h map[string]any) { delete(c, "nonce") },
		"unknown kid":     func(c, h map[string]any) { h["kid"] = "k2" },
		"alg none":        func(c, h map[string]any) { h["alg"] = "none" },
		"alg HS256":       func(c, h map[string]any) { h["alg"] = "HS256" },
		"no exp":          func(c, h map[string]any) { delete(c, "exp") },
		"aud of another":  func(c, h map[string]any) { c["aud"] = []any{"other"} },
		"no kid":          func(c, h map[string]any) { delete(h, "kid") },
		"iss with a path": func(c, h map[string]any) { c["iss"] = p.srv.URL + "/" },
	}
	for name, mod := range bad {
		c, h := good(), map[string]any{"alg": "ES256", "kid": "k1"}
		mod(c, h)
		if _, err := rp.CheckIDToken(p.sign(t, h, c), "n1"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := good()
	c["aud"] = []any{"other", "hatch"}
	if _, err := rp.CheckIDToken(p.sign(t, hdr, c), "n1"); err != nil {
		t.Errorf("aud list with this client: %v", err)
	}
	tok := p.sign(t, hdr, good())
	parts := strings.Split(tok, ".")
	other := good()
	other["sub"] = "8"
	forged := parts[0] + "." + strings.Split(p.sign(t, hdr, other), ".")[1] + "." + parts[2]
	if _, err := rp.CheckIDToken(forged, "n1"); err == nil {
		t.Error("a token with swapped claims verified")
	}
	c = good()
	delete(c, "nonce")
	if _, err := rp.CheckIDToken(p.sign(t, hdr, c), ""); err != nil {
		t.Errorf("no nonce asked, none sent: %v", err)
	}
	if _, err := rp.CheckIDToken(p.sign(t, hdr, good()), ""); err == nil {
		t.Error("a nonce nobody asked for was accepted")
	}
}

func TestAuthorizeURLAndCallback(t *testing.T) {
	p := newFakeProvider(t)
	rp := New(t, p.srv.URL, p.srv.Client(), "hatch", "secret")
	if !strings.HasPrefix(rp.RedirectURI(), "http://127.0.0.1:") {
		t.Fatalf("callback %q is not on 127.0.0.1", rp.RedirectURI())
	}
	u, verifier, state, nonce := rp.AuthorizeURL(url.Values{"prompt": {"login"}})
	pu, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	q := pu.Query()
	sum := sha256.Sum256([]byte(verifier))
	if q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(sum[:]) || q.Get("code_challenge_method") != "S256" ||
		q.Get("state") != state || q.Get("nonce") != nonce || q.Get("prompt") != "login" || q.Get("redirect_uri") != rp.RedirectURI() || len(verifier) != 43 {
		t.Fatalf("authorize URL %s", u)
	}
	back := func(v url.Values) string { return rp.RedirectURI() + "?" + v.Encode() }
	if code, err := rp.Callback(back(url.Values{"code": {"c1"}, "state": {state}, "iss": {p.srv.URL}})); err != nil || code != "c1" {
		t.Fatalf("callback: %q %v", code, err)
	}
	for name, v := range map[string]url.Values{
		"wrong state": {"code": {"c1"}, "state": {"x"}, "iss": {p.srv.URL}},
		"no iss":      {"code": {"c1"}, "state": {state}},
		"wrong iss":   {"code": {"c1"}, "state": {state}, "iss": {"https://other.example.test"}},
		"an error":    {"error": {"access_denied"}, "state": {state}, "iss": {p.srv.URL}},
	} {
		if _, err := rp.Callback(back(v)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := rp.Callback("https://elsewhere.example.test/callback?code=c1"); err == nil {
		t.Error("an answer to another address was accepted")
	}
}
