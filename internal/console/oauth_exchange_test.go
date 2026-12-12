package console

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// needsScope is what Hatch asks for to use the "Needs you" queue.
const needsScope = "openid hatchyard:needs"

// otherClient is a second registered client, not a source.
var otherClient = NewClient{
	ID:             "other-app",
	Name:           "Other app",
	RedirectURIs:   []string{hatchCallback},
	AfterSignupURI: "https://other.example.test/start",
}

// needsTokenFor signs the person in browser b in to client (with its
// secret) with scope, and returns the access token.
func (e *tokenEnv) needsTokenFor(b *browser, client, secret, scope string) string {
	e.t.Helper()
	code := e.mustCode(b, func(q url.Values) {
		q.Set("scope", scope)
		q.Set("client_id", client)
	}).Get("code")
	return mustTokens(e.t, e.postToken(codeForm(code), client, secret)).AccessToken
}

// needsToken is a Hatch access token with hatchyard:needs for b.
func (e *tokenEnv) needsToken(b *browser) string {
	e.t.Helper()
	return e.needsTokenFor(b, "hatch", e.secret, needsScope)
}

func exchangeForm(subject string) url.Values {
	return url.Values{
		"grant_type":         {grantTokenExchange},
		"subject_token":      {subject},
		"subject_token_type": {tokenTypeAccess},
		"scope":              {scopeNeedsAssist},
	}
}

type exchangeBody struct {
	AccessToken     string `json:"access_token"`
	IssuedTokenType string `json:"issued_token_type"`
	TokenType       string `json:"token_type"`
	ExpiresIn       int    `json:"expires_in"`
	Scope           string `json:"scope"`
}

// assistToken exchanges subject as hatch, wanting a 200.
func (e *tokenEnv) assistToken(subject string) exchangeBody {
	e.t.Helper()
	rec := e.postToken(exchangeForm(subject), "hatch", e.secret)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("exchange: %d %s", rec.Code, rec.Body.String())
	}
	var b exchangeBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		e.t.Fatal(err)
	}
	return b
}

func TestExchangeGivesAnAssistantToken(t *testing.T) {
	e := newTokenEnv(t)
	person := e.needsToken(e.b)
	rec := e.postToken(exchangeForm(person), "hatch", e.secret)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("exchange: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	m := jsonMap(t, rec)
	for _, k := range []string{"refresh_token", "id_token"} {
		if _, ok := m[k]; ok {
			t.Errorf("the answer has %s: %v", k, m)
		}
	}
	var b exchangeBody
	if err := json.Unmarshal(rec.Body.Bytes(), &b); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(b.AccessToken, accessPrefix) || b.IssuedTokenType != tokenTypeAccess || b.TokenType != "Bearer" ||
		b.ExpiresIn != 600 || b.Scope != scopeNeedsAssist {
		t.Errorf("answer %+v", b)
	}
	var act, scope, parent string
	if err := e.store.db.QueryRow(`SELECT act, scope, parent_hash FROM oauth_access_tokens WHERE token_hash = ?`, hashToken(b.AccessToken)).
		Scan(&act, &scope, &parent); err != nil {
		t.Fatal(err)
	}
	if act != actAssistant || scope != scopeNeedsAssist || parent != hashToken(person) {
		t.Errorf("stored act %q scope %q parent %q", act, scope, parent)
	}
	// It reads the queue, and nothing else.
	if rec := e.needsCall("GET", "/api/needs", b.AccessToken, ""); rec.Code != http.StatusOK {
		t.Errorf("queue with the assistant token: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.bearerGet("/api/workspace", b.AccessToken); rec.Code != http.StatusForbidden {
		t.Errorf("workspace with the assistant token: %d", rec.Code)
	}
	if rec := e.bearerGet("/api/oauth/userinfo", b.AccessToken); rec.Code != http.StatusForbidden {
		t.Errorf("userinfo with the assistant token: %d", rec.Code)
	}
}

func TestExchangeRefusals(t *testing.T) {
	e := newTokenEnv(t)
	otherSecret := e.addClient(otherClient)
	person := e.needsToken(e.b)
	noNeeds := e.signInTokens().AccessToken // openid email profile hatchyard:team
	otherPerson := e.needsTokenFor(e.b, otherClient.ID, otherSecret, needsScope)
	act := e.assistToken(person).AccessToken
	with := func(subject string, f func(url.Values)) url.Values {
		v := exchangeForm(subject)
		if f != nil {
			f(v)
		}
		return v
	}
	for _, c := range []struct {
		name           string
		form           url.Values
		client, secret string
		status         int
		code           string
	}{
		{"wrong client", with(person, nil), otherClient.ID, otherSecret, 400, "invalid_grant"},
		{"other client's subject", with(otherPerson, nil), "hatch", e.secret, 400, "invalid_grant"},
		{"chained", with(act, nil), "hatch", e.secret, 400, "invalid_grant"},
		{"unknown subject", with(accessPrefix+"nope", nil), "hatch", e.secret, 400, "invalid_grant"},
		{"not an access token", with("hyr_x", nil), "hatch", e.secret, 400, "invalid_grant"},
		{"scope hatchyard:needs", with(person, func(v url.Values) { v.Set("scope", scopeNeeds) }), "hatch", e.secret, 400, "invalid_scope"},
		{"two scopes", with(person, func(v url.Values) { v.Set("scope", scopeNeedsAssist+" openid") }), "hatch", e.secret, 400, "invalid_scope"},
		{"no scope", with(person, func(v url.Values) { v.Del("scope") }), "hatch", e.secret, 400, "invalid_scope"},
		{"subject without hatchyard:needs", with(noNeeds, nil), "hatch", e.secret, 400, "invalid_scope"},
		{"refresh token type", with(person, func(v url.Values) { v.Set("subject_token_type", "urn:ietf:params:oauth:token-type:refresh_token") }), "hatch", e.secret, 400, "invalid_request"},
		{"no subject", with("", nil), "hatch", e.secret, 400, "invalid_request"},
		{"actor token", with(person, func(v url.Values) { v.Set("actor_token", person) }), "hatch", e.secret, 400, "invalid_request"},
		{"audience", with(person, func(v url.Values) { v.Set("audience", "x") }), "hatch", e.secret, 400, "invalid_request"},
		{"id token wanted", with(person, func(v url.Values) { v.Set("requested_token_type", "urn:ietf:params:oauth:token-type:id_token") }), "hatch", e.secret, 400, "invalid_request"},
		{"repeated subject", with(person, func(v url.Values) { v.Add("subject_token", person) }), "hatch", e.secret, 400, "invalid_request"},
		{"no client", with(person, nil), "", "", 401, "invalid_client"},
	} {
		wantOAuthError(t, c.name, e.postToken(c.form, c.client, c.secret), c.status, c.code)
	}
	if n := e.count("oauth_access_tokens WHERE act != ''"); n != 1 {
		t.Errorf("%d assistant tokens stored, want only the first", n)
	}
}

func TestExchangeOfExpiredOrRevokedSubject(t *testing.T) {
	e := newTokenEnv(t)
	person := e.needsToken(e.b)
	e.clock.Advance(accessLife)
	wantOAuthError(t, "expired", e.postToken(exchangeForm(person), "hatch", e.secret), 400, "invalid_grant")

	person = e.needsToken(e.b)
	if rec := e.revoke(person); rec.Code != http.StatusOK {
		t.Fatalf("revoke: %d", rec.Code)
	}
	wantOAuthError(t, "revoked", e.postToken(exchangeForm(person), "hatch", e.secret), 400, "invalid_grant")

	// A whole grant revoked.
	person = e.needsToken(e.b)
	if _, err := e.store.db.Exec(`UPDATE oauth_grants SET revoked_at = ?`, ts(e.clock.Now())); err != nil {
		t.Fatal(err)
	}
	wantOAuthError(t, "grant revoked", e.postToken(exchangeForm(person), "hatch", e.secret), 400, "invalid_grant")
}

// revoke is POST /api/oauth/revoke of tok as hatch.
func (e *tokenEnv) revoke(tok string) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequest("POST", testPublicURL+"/api/oauth/revoke", strings.NewReader(url.Values{"token": {tok}}.Encode()))
	req.RemoteAddr = tokenAddr + ":40000"
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("hatch", url.QueryEscape(e.secret))
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// The assistant token never outlives the person's token, membership or
// grant: it lives min(10 minutes, what is left of each).
func TestExchangeLifetimeIsCapped(t *testing.T) {
	e := newTokenEnv(t)
	person := e.needsToken(e.b)
	e.clock.Advance(11 * time.Minute) // the person's token has 4 minutes left
	b := e.assistToken(person)
	if b.ExpiresIn != 240 {
		t.Errorf("expires_in %d, want 240 (the person's token's end)", b.ExpiresIn)
	}
	e.clock.Advance(4 * time.Minute)
	if rec := e.needsCall("GET", "/api/needs", b.AccessToken, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("after the person's token ended: %d", rec.Code)
	}

	// The membership ends in 3 minutes.
	person = e.needsToken(e.b)
	if _, err := e.store.db.Exec(`UPDATE memberships SET expires_at = ? WHERE account_id = ?`, ts(e.clock.Now().Add(3*time.Minute)), e.acct); err != nil {
		t.Fatal(err)
	}
	if b := e.assistToken(person); b.ExpiresIn != 180 {
		t.Errorf("expires_in %d, want 180 (the membership's end)", b.ExpiresIn)
	}
	if _, err := e.store.db.Exec(`UPDATE memberships SET expires_at = NULL WHERE account_id = ?`, e.acct); err != nil {
		t.Fatal(err)
	}

	// The grant's last day is 2 minutes away.
	person = e.needsToken(e.b)
	if _, err := e.store.db.Exec(`UPDATE oauth_grants SET created_at = ?`, ts(e.clock.Now().Add(-grantMax+2*time.Minute))); err != nil {
		t.Fatal(err)
	}
	if b := e.assistToken(person); b.ExpiresIn != 120 {
		t.Errorf("expires_in %d, want 120 (the grant's last day)", b.ExpiresIn)
	}
}

// Ending the person's token, its grant, or the person's sign-ins ends the
// assistant token at once.
func TestAssistantTokenEndsWithItsSubject(t *testing.T) {
	e := newTokenEnv(t)
	works := func(tok string) bool {
		return e.needsCall("GET", "/api/needs", tok, "").Code == http.StatusOK
	}

	person := e.needsToken(e.b)
	act := e.assistToken(person).AccessToken
	if !works(act) {
		t.Fatal("a fresh assistant token does not work")
	}
	if rec := e.revoke(person); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	if works(act) {
		t.Error("the assistant token works after its person's token was revoked")
	}
	if n := e.count("oauth_access_tokens WHERE act != ''"); n != 0 {
		t.Errorf("%d assistant tokens kept after their parent was revoked", n)
	}

	// The parent's row gone some other way (pruned, say) ends it too.
	person = e.needsToken(e.b)
	act = e.assistToken(person).AccessToken
	if _, err := e.store.db.Exec(`DELETE FROM oauth_access_tokens WHERE token_hash = ?`, hashToken(person)); err != nil {
		t.Fatal(err)
	}
	if works(act) {
		t.Error("the assistant token works without its person's token")
	}

	// The grant revoked.
	person = e.needsToken(e.b)
	act = e.assistToken(person).AccessToken
	var grantID string
	if err := e.store.db.QueryRow(`SELECT grant_id FROM oauth_access_tokens WHERE token_hash = ?`, hashToken(person)).Scan(&grantID); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RevokeGrant(grantID, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if works(act) {
		t.Error("the assistant token works after its grant was revoked")
	}

	// The person signs out everywhere.
	person = e.needsToken(e.b)
	act = e.assistToken(person).AccessToken
	if err := e.store.RevokeAccountGrants(e.acct, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if works(act) {
		t.Error("the assistant token works after its person signed out everywhere")
	}
}
