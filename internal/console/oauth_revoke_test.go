package console

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// postRevoke posts form to the revoke endpoint from tokenAddr, with HTTP
// Basic id and secret unless both are empty.
func (e *testEnv) postRevoke(form url.Values, id, secret string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest("POST", testPublicURL+"/api/oauth/revoke", strings.NewReader(form.Encode()))
	req.RemoteAddr = tokenAddr + ":40000"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if id != "" || secret != "" {
		req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func wantRevokeOK(t *testing.T, name string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Errorf("%s: %d %s, want 200 and no body", name, rec.Code, rec.Body.String())
	}
	if h := rec.Header(); h.Get("Cache-Control") != "no-store" || h.Get("Pragma") != "no-cache" {
		t.Errorf("%s: headers %v", name, h)
	}
}

func TestRevokeEndpoint(t *testing.T) {
	e := newTokenEnv(t)
	other := oidcHatch
	other.ID = "hatch2"
	secret2 := e.addClient(other)
	tb := e.signInTokens()
	tok := func(v string) url.Values { return url.Values{"token": {v}} }

	// Without client credentials: 401, and nothing changes.
	wantOAuthError(t, "no auth", e.postRevoke(tok(tb.RefreshToken), "", ""), http.StatusUnauthorized, "invalid_client")
	wantOAuthError(t, "wrong secret", e.postRevoke(tok(tb.RefreshToken), "hatch", "wrong"), http.StatusUnauthorized, "invalid_client")
	wantOAuthError(t, "no token", e.postRevoke(url.Values{}, "hatch", e.secret), http.StatusBadRequest, "invalid_request")

	// Unknown tokens, and another client's tokens: 200, nothing revoked.
	wantRevokeOK(t, "unknown", e.postRevoke(tok("hyr_"+strings.Repeat("x", 43)), "hatch", e.secret))
	wantRevokeOK(t, "not a token", e.postRevoke(tok("anything"), "hatch", e.secret))
	wantRevokeOK(t, "hatch2 and the refresh token", e.postRevoke(tok(tb.RefreshToken), "hatch2", secret2))
	wantRevokeOK(t, "hatch2 and the access token", e.postRevoke(tok(tb.AccessToken), "hatch2", secret2))
	if e.grantRevoked(t) || e.count("oauth_access_tokens") != 1 || e.count("oauth_refresh_tokens") != 1 {
		t.Fatal("another client revoked a token")
	}

	// The access token alone: it goes, the grant stays.
	f := tok(tb.AccessToken)
	f.Set("token_type_hint", "access_token")
	wantRevokeOK(t, "access token", e.postRevoke(f, "hatch", e.secret))
	if e.count("oauth_access_tokens") != 0 || e.grantRevoked(t) {
		t.Fatal("revoking the access token did the wrong thing")
	}

	// The refresh token, with a wrong hint: the whole grant goes.
	f = tok(tb.RefreshToken)
	f.Set("token_type_hint", "access_token")
	wantRevokeOK(t, "refresh token", e.postRevoke(f, "hatch", e.secret))
	e.wantAllRevoked("revoked refresh token")
	if n := e.audited(t, "oauth_grant_revoked"); n != 1 {
		t.Errorf("%d revoke lines, want 1", n)
	}
	e.wantRefused("after revoke", tb.RefreshToken)
	// Again: still 200.
	wantRevokeOK(t, "twice", e.postRevoke(tok(tb.RefreshToken), "hatch", e.secret))

	// An already-rotated refresh token of the client also ends its grant.
	r1 := e.signInTokens().RefreshToken
	e.refresh(r1)
	wantRevokeOK(t, "used refresh token", e.postRevoke(tok(r1), "hatch", e.secret))
	e.wantAllRevoked("used refresh token")
}
