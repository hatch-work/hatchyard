// Package oidctest is a small OpenID Connect relying party for tests: it
// starts a sign-in the way an app does (PKCE S256, state, nonce), takes the
// code at its own callback server, exchanges it with HTTP Basic, and checks
// the ID token with the standard library alone, so a test of the provider
// does not lean on the provider's own verification code.
package oidctest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// Tokens is a token endpoint's answer.
type Tokens struct {
	Access, Refresh, ID, Scope, TokenType string
	ExpiresIn                             int
}

// RP is one registered client of the provider at Issuer.
type RP struct {
	Issuer, ClientID, Secret string
	// Scope is what AuthorizeURL asks for.
	Scope string
	// Now is the clock ID tokens are checked against; time.Now by default.
	Now func() time.Time
	// Redirect, when set, is the callback address registered for this
	// client instead of the local callback server's (an app's own https
	// address that the provider only allows on the app's hosts). Callback
	// then reads the provider's answer from the address itself.
	Redirect string

	hc  *http.Client
	srv *httptest.Server

	mu       sync.Mutex
	state    string
	callback url.Values
}

// New is a relying party for issuer that talks to it through hc, with a
// callback server on 127.0.0.1 that t's cleanup closes.
func New(t testing.TB, issuer string, hc *http.Client, clientID, secret string) *RP {
	t.Helper()
	rp := &RP{Issuer: issuer, ClientID: clientID, Secret: secret, Scope: "openid email profile hatchyard:team", Now: time.Now, hc: hc}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rp.srv = &httptest.Server{Listener: l, Config: &http.Server{Handler: http.HandlerFunc(rp.serveCallback)}}
	rp.srv.Start()
	t.Cleanup(rp.srv.Close)
	return rp
}

// RedirectURI is the callback address to register for this client.
func (rp *RP) RedirectURI() string {
	if rp.Redirect != "" {
		return rp.Redirect
	}
	return rp.srv.URL + "/callback"
}

func (rp *RP) serveCallback(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/callback" {
		http.NotFound(w, r)
		return
	}
	rp.mu.Lock()
	rp.callback = r.URL.Query()
	rp.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// AuthorizeURL is the authorize address to send a browser to, with a new
// PKCE verifier, state and nonce; extra parameters are set over the usual
// ones, and a parameter set to nil is left out (code_challenge, say). The
// state is remembered for Callback.
func (rp *RP) AuthorizeURL(extra url.Values) (u, verifier, state, nonce string) {
	verifier, state, nonce = random(), random(), random()
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"client_id":             {rp.ClientID},
		"response_type":         {"code"},
		"redirect_uri":          {rp.RedirectURI()},
		"scope":                 {rp.Scope},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	for k, vs := range extra {
		if vs == nil {
			delete(q, k)
			continue
		}
		q[k] = vs
	}
	rp.mu.Lock()
	rp.state = q.Get("state")
	rp.mu.Unlock()
	return rp.Issuer + "/oauth/authorize?" + q.Encode(), verifier, state, nonce
}

// Callback follows location, the provider's answer, to the callback
// server, and returns the code once state and iss (RFC 9207) are right.
func (rp *RP) Callback(location string) (code string, err error) {
	if !strings.HasPrefix(location, rp.RedirectURI()+"?") {
		return "", fmt.Errorf("the answer does not go to the callback: %q", location)
	}
	var q url.Values
	if rp.Redirect != "" {
		u, err := url.Parse(location)
		if err != nil {
			return "", err
		}
		q = u.Query()
	} else {
		resp, err := rp.srv.Client().Get(location)
		if err != nil {
			return "", err
		}
		resp.Body.Close()
		rp.mu.Lock()
		q = rp.callback
		rp.mu.Unlock()
	}
	rp.mu.Lock()
	state := rp.state
	rp.mu.Unlock()
	if q == nil {
		return "", errors.New("the callback was not reached")
	}
	if q.Get("state") != state || state == "" {
		return "", errors.New("the state does not match")
	}
	if q.Get("iss") != rp.Issuer {
		return "", fmt.Errorf("iss is %q, not the issuer", q.Get("iss"))
	}
	if e := q.Get("error"); e != "" {
		return "", fmt.Errorf("the provider answered %s", e)
	}
	if q.Get("code") == "" {
		return "", errors.New("no code")
	}
	return q.Get("code"), nil
}

// Exchange trades code for tokens.
func (rp *RP) Exchange(code, verifier string) (Tokens, error) {
	return rp.token(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {rp.RedirectURI()}, "code_verifier": {verifier}})
}

// Refresh trades a refresh token for new tokens.
func (rp *RP) Refresh(refresh string) (Tokens, error) {
	return rp.token(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
}

// TokenError is a token endpoint's refusal.
type TokenError struct {
	Status int
	Code   string
}

func (e *TokenError) Error() string { return fmt.Sprintf("token endpoint: %d %s", e.Status, e.Code) }

func (rp *RP) token(form url.Values) (Tokens, error) {
	req, err := http.NewRequest("POST", rp.Issuer+"/api/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return Tokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(rp.ClientID), url.QueryEscape(rp.Secret))
	resp, err := rp.hc.Do(req)
	if err != nil {
		return Tokens{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return Tokens{}, err
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		json.Unmarshal(body, &e)
		return Tokens{}, &TokenError{Status: resp.StatusCode, Code: e.Error}
	}
	var t struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		ID        string `json:"id_token"`
		Scope     string `json:"scope"`
		TokenType string `json:"token_type"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &t); err != nil {
		return Tokens{}, fmt.Errorf("the token answer is not JSON: %w", err)
	}
	return Tokens{Access: t.Access, Refresh: t.Refresh, ID: t.ID, Scope: t.Scope, TokenType: t.TokenType, ExpiresIn: t.ExpiresIn}, nil
}

// CheckIDToken verifies raw with the standard library: an ES256 compact
// JWS whose kid names a P-256 key in the provider's JWKS, signed r||s, with
// iss the issuer, aud this client, exp in the future and nonce the given
// one (absent when nonce is ""). It returns the claims.
func (rp *RP) CheckIDToken(raw, nonce string) (map[string]any, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a compact JWS")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodePart(parts[0], &header); err != nil {
		return nil, fmt.Errorf("header: %w", err)
	}
	if header.Alg != "ES256" || header.Kid == "" {
		return nil, fmt.Errorf("alg %q kid %q", header.Alg, header.Kid)
	}
	pub, err := rp.jwk(header.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return nil, errors.New("the signature is not 64 bytes of r||s")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pub, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return nil, errors.New("the signature does not verify")
	}
	var claims map[string]any
	if err := decodePart(parts[1], &claims); err != nil {
		return nil, fmt.Errorf("claims: %w", err)
	}
	if claims["iss"] != rp.Issuer {
		return nil, fmt.Errorf("iss %v", claims["iss"])
	}
	if !audienceHas(claims["aud"], rp.ClientID) {
		return nil, fmt.Errorf("aud %v", claims["aud"])
	}
	exp, ok := claims["exp"].(float64)
	if !ok || !rp.Now().Before(time.Unix(int64(exp), 0)) {
		return nil, fmt.Errorf("exp %v has passed", claims["exp"])
	}
	got, has := claims["nonce"]
	if (nonce == "" && has) || (nonce != "" && got != nonce) {
		return nil, errors.New("the nonce does not match")
	}
	return claims, nil
}

// jwk fetches the provider's key set and returns the P-256 key kid.
func (rp *RP) jwk(kid string) (*ecdsa.PublicKey, error) {
	resp, err := rp.hc.Get(rp.Issuer + "/api/oauth/jwks")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("JWKS: status %d", resp.StatusCode)
	}
	var set struct {
		Keys []struct {
			Kty, Crv, Kid, X, Y, D string
		} `json:"keys"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&set); err != nil {
		return nil, fmt.Errorf("JWKS: %w", err)
	}
	for _, k := range set.Keys {
		if k.Kid != kid {
			continue
		}
		if k.D != "" {
			return nil, errors.New("JWKS: a private key is published")
		}
		if k.Kty != "EC" || k.Crv != "P-256" {
			return nil, fmt.Errorf("JWKS: key %s is %s %s", kid, k.Kty, k.Crv)
		}
		x, err1 := base64.RawURLEncoding.DecodeString(k.X)
		y, err2 := base64.RawURLEncoding.DecodeString(k.Y)
		if err1 != nil || err2 != nil || len(x) != 32 || len(y) != 32 {
			return nil, errors.New("JWKS: the key's coordinates are not 32 bytes")
		}
		return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
	}
	return nil, fmt.Errorf("JWKS: no key %s", kid)
}

func audienceHas(aud any, id string) bool {
	switch a := aud.(type) {
	case string:
		return a == id
	case []any:
		for _, v := range a {
			if v == id {
				return true
			}
		}
	}
	return false
}

func decodePart(p string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func random() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
