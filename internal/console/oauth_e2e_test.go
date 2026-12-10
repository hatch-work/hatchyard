package console

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/hatch-work/hatchyard/internal/oidc/oidctest"
)

// handlerClient is an HTTP client whose every request is served by h
// in-process, from 198.51.100.30, through a recorder: no network.
func handlerClient(h http.Handler) *http.Client {
	return &http.Client{Transport: handlerTransport{h}}
}

type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r := req.Clone(req.Context())
	r.RemoteAddr = "198.51.100.30:40000"
	r.RequestURI = req.URL.RequestURI()
	if r.Host == "" {
		r.Host = req.URL.Host
	}
	if r.Body == nil {
		r.Body = http.NoBody
	}
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

// e2eEnv is a console that accepts dev clients, with the oidctest relying
// party registered as one, and a member signed in in a browser.
func e2eEnv(t *testing.T) (*testEnv, *oidctest.RP, *browser, int64) {
	t.Helper()
	e := newEnvWith(t, "", func(c *Config) { c.OIDCDevClients = true })
	hc := handlerClient(e.h)
	rp := oidctest.New(t, testPublicURL, hc, "rp-dev", "")
	rp.Now = e.clock.Now
	rp.Secret = e.addClient(NewClient{ID: "rp-dev", Name: "Test app", RedirectURIs: []string{rp.RedirectURI()},
		AfterSignupURI: rp.RedirectURI(), Dev: true})
	acct := e.addAccount(memberEmail, memberPassword, false)
	b := e.browser("192.0.2.50")
	b.mustSignIn(memberEmail, memberPassword)
	return e, rp, b, acct
}

// follow takes the browser from an absolute console address through the
// console's redirects, and returns the first address off the console.
func follow(t *testing.T, b *browser, u string) string {
	t.Helper()
	for range 10 {
		if !strings.HasPrefix(u, testPublicURL+"/") && !strings.HasPrefix(u, "/") {
			return u
		}
		rec := b.do("GET", strings.TrimPrefix(u, testPublicURL), nil)
		if rec.Code != http.StatusSeeOther && rec.Code != http.StatusFound {
			t.Fatalf("GET %s: %d %s", u, rec.Code, rec.Body.String())
		}
		u = rec.Header().Get("Location")
	}
	t.Fatal("too many redirects")
	return ""
}

func TestEndToEndWithTestRelyingParty(t *testing.T) {
	e, rp, b, acct := e2eEnv(t)
	u, verifier, _, nonce := rp.AuthorizeURL(nil)
	code, err := rp.Callback(follow(t, b, u))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := rp.Exchange(code, verifier)
	if err != nil {
		t.Fatal(err)
	}
	if tok.TokenType != "Bearer" || tok.ExpiresIn != 900 || tok.Access == "" || tok.Refresh == "" {
		t.Fatalf("tokens %+v", tok)
	}
	claims, err := rp.CheckIDToken(tok.ID, nonce)
	if err != nil {
		t.Fatal(err)
	}
	if claims["sub"] != strconv.FormatInt(acct, 10) || claims["email"] != memberEmail || claims["role"] != "admin" {
		t.Errorf("claims %v", claims)
	}
	// The code is spent.
	if _, err := rp.Exchange(code, verifier); err == nil {
		t.Error("the code worked twice")
	}

	// A sign-in in a browser that is not signed in goes through the
	// sign-in page and back.
	b2 := e.browser("192.0.2.51")
	u, verifier, _, nonce = rp.AuthorizeURL(nil)
	loc := b2.do("GET", strings.TrimPrefix(u, testPublicURL), nil).Header().Get("Location")
	if !strings.HasPrefix(loc, "/signin") {
		t.Fatalf("not sent to sign in: %q", loc)
	}
	tokCSRF := b2.csrf(loc)
	rec := b2.do("POST", "/signin", url.Values{"csrf": {tokCSRF}, "email": {memberEmail}, "password": {memberPassword}, "next": {"/oauth/continue"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("sign in: %d", rec.Code)
	}
	code, err = rp.Callback(follow(t, b2, rec.Header().Get("Location")))
	if err != nil {
		t.Fatal(err)
	}
	tok, err = rp.Exchange(code, verifier)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rp.CheckIDToken(tok.ID, nonce); err != nil {
		t.Fatal(err)
	}
}

func TestEndToEndWithOAuth2Package(t *testing.T) {
	e, rp, b, acct := e2eEnv(t)
	hc := handlerClient(e.h)
	conf := oauth2.Config{
		ClientID:     "rp-dev",
		ClientSecret: rp.Secret,
		Endpoint: oauth2.Endpoint{
			AuthURL:   testPublicURL + "/oauth/authorize",
			TokenURL:  testPublicURL + "/api/oauth/token",
			AuthStyle: oauth2.AuthStyleInHeader,
		},
		RedirectURL: rp.RedirectURI(),
		Scopes:      []string{"openid", "email", "hatchyard:team"},
	}
	verifier := oauth2.GenerateVerifier()
	const state, nonce = "oauth2-package-state", "oauth2-package-nonce"
	u := conf.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), oauth2.SetAuthURLParam("nonce", nonce))
	loc := follow(t, b, u)
	back, err := url.Parse(loc)
	if err != nil {
		t.Fatal(err)
	}
	q := back.Query()
	if q.Get("state") != state || q.Get("iss") != testPublicURL || q.Get("code") == "" {
		t.Fatalf("answer %s", loc)
	}
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, hc)
	tok, err := conf.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(verifier))
	if err != nil {
		t.Fatal(err)
	}
	if tok.TokenType != "Bearer" || tok.RefreshToken == "" || tok.Extra("scope") != "openid email hatchyard:team" {
		t.Fatalf("token %+v", tok)
	}
	raw, _ := tok.Extra("id_token").(string)
	claims, err := rp.CheckIDToken(raw, nonce)
	if err != nil {
		t.Fatal(err)
	}
	if claims["sub"] != strconv.FormatInt(acct, 10) || claims["team_short_name"] != "member-example-test" {
		t.Errorf("claims %v", claims)
	}
	if _, ok := claims["name"]; ok {
		t.Error("name without the profile scope")
	}
	// The package refreshes an expired token through the refresh grant.
	tok.Expiry = e.clock.Now().Add(-time.Second)
	next, err := conf.TokenSource(ctx, tok).Token()
	if err != nil {
		t.Fatal(err)
	}
	if next.AccessToken == tok.AccessToken || next.RefreshToken == tok.RefreshToken || next.RefreshToken == "" {
		t.Fatalf("refresh gave %+v", next)
	}
	raw, _ = next.Extra("id_token").(string)
	if c := e.idClaims(raw); c["sub"] != strconv.FormatInt(acct, 10) {
		t.Errorf("refreshed claims %v", c)
	}
}
