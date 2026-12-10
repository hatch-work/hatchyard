package console

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/oidckeys"
)

// refreshForm is a refresh_token grant of rt.
func refreshForm(rt string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}}
}

// signInTokens exchanges a fresh code for the signed-in member's tokens.
func (e *tokenEnv) signInTokens() tokenBody {
	e.t.Helper()
	return mustTokens(e.t, e.postToken(codeForm(e.code()), "hatch", e.secret))
}

// refresh refreshes rt as hatch.
func (e *tokenEnv) refresh(rt string) tokenBody {
	e.t.Helper()
	return mustTokens(e.t, e.postToken(refreshForm(rt), "hatch", e.secret))
}

// refreshRow is a stored refresh token's row.
type refreshRow struct {
	used, replacedBy, graceUntil sql.NullString
	graceSealed                  []byte
}

func (e *tokenEnv) refreshRow(rt string) refreshRow {
	e.t.Helper()
	var r refreshRow
	if err := e.store.db.QueryRow(`SELECT used_at, replaced_by, grace_sealed, grace_until FROM oauth_refresh_tokens WHERE token_hash = ?`, hashToken(rt)).
		Scan(&r.used, &r.replacedBy, &r.graceSealed, &r.graceUntil); err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *tokenEnv) wantRefused(name, rt string) {
	e.t.Helper()
	wantOAuthError(e.t, name, e.postToken(refreshForm(rt), "hatch", e.secret), http.StatusBadRequest, "invalid_grant")
}

// wantAllRevoked checks the member's grants are revoked with every token.
func (e *tokenEnv) wantAllRevoked(name string) {
	e.t.Helper()
	var live int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM oauth_grants WHERE revoked_at IS NULL`).Scan(&live); err != nil {
		e.t.Fatal(err)
	}
	if live != 0 || e.count("oauth_refresh_tokens") != 0 || e.count("oauth_access_tokens") != 0 {
		e.t.Errorf("%s: %d live grants, %d refresh and %d access tokens left", name, live, e.count("oauth_refresh_tokens"), e.count("oauth_access_tokens"))
	}
}

func TestRefreshRotates(t *testing.T) {
	e := newTokenEnv(t)
	first := e.signInTokens()
	e.clock.Advance(time.Minute)
	next := e.refresh(first.RefreshToken)
	now := e.clock.Now()
	if !strings.HasPrefix(next.AccessToken, "hya_") || !strings.HasPrefix(next.RefreshToken, "hyr_") ||
		next.AccessToken == first.AccessToken || next.RefreshToken == first.RefreshToken ||
		next.TokenType != "Bearer" || next.ExpiresIn != 900 || next.Scope != first.Scope {
		t.Fatalf("answer %+v", next)
	}
	old := e.refreshRow(first.RefreshToken)
	if old.used.String != ts(now) || old.replacedBy.String != hashToken(next.RefreshToken) {
		t.Errorf("old row used %v replaced by %v", old.used, old.replacedBy)
	}
	if r := e.refreshRow(next.RefreshToken); r.used.Valid {
		t.Error("the new refresh token is already used")
	}
	c := e.idClaims(next.IDToken)
	if c["iat"] != float64(now.Unix()) || c["exp"] != float64(now.Add(15*time.Minute).Unix()) || c["role"] != "admin" ||
		c["auth_time"] != float64(e.signedInAt.Unix()) || c["aud"] != "hatch" {
		t.Errorf("claims %v", c)
	}
	if _, ok := c["nonce"]; ok {
		t.Error("a refreshed ID token carries the nonce")
	}
	var lastUsed string
	if err := e.store.db.QueryRow(`SELECT last_used_at FROM oauth_grants`).Scan(&lastUsed); err != nil {
		t.Fatal(err)
	}
	if lastUsed != ts(now) {
		t.Errorf("last used %s, want %s", lastUsed, ts(now))
	}
	var expires string
	if err := e.store.db.QueryRow(`SELECT expires_at FROM oauth_access_tokens WHERE token_hash = ?`, hashToken(next.AccessToken)).Scan(&expires); err != nil {
		t.Fatal(err)
	}
	if expires != ts(now.Add(15*time.Minute)) {
		t.Errorf("access expires %s", expires)
	}
	// And again from the new one.
	e.clock.Advance(time.Minute)
	e.refresh(next.RefreshToken)
}

func TestRefreshReuseAfterGraceRevokes(t *testing.T) {
	e := newTokenEnv(t)
	r1 := e.signInTokens().RefreshToken
	r2 := e.refresh(r1).RefreshToken
	e.clock.Advance(31 * time.Second)
	e.wantRefused("R1 after the window", r1)
	e.wantAllRevoked("after reuse")
	if n := e.audited(t, "oauth_refresh_reuse"); n != 1 {
		t.Errorf("%d reuse lines, want 1", n)
	}
	e.wantRefused("R2 after reuse", r2)
}

func TestRefreshGraceReturnsTheSamePair(t *testing.T) {
	e := newTokenEnv(t)
	r1 := e.signInTokens().RefreshToken
	first := e.refresh(r1)
	e.clock.Advance(10 * time.Second)
	again := e.refresh(r1)
	if again.AccessToken != first.AccessToken || again.RefreshToken != first.RefreshToken {
		t.Fatal("the grace answer is not the first answer's pair")
	}
	if again.ExpiresIn != 890 {
		t.Errorf("expires_in %d, want 890", again.ExpiresIn)
	}
	if c := e.idClaims(again.IDToken); c["role"] != "admin" {
		t.Errorf("claims %v", c)
	}
	// At exactly 30 seconds it still holds.
	e.clock.Advance(20 * time.Second)
	e.refresh(r1)
	if e.grantRevoked(t) || e.audited(t, "oauth_refresh_reuse") != 0 {
		t.Fatal("the grace answer revoked the grant")
	}
	e.refresh(first.RefreshToken)
}

func TestGraceRefusedForAnotherClient(t *testing.T) {
	e := newTokenEnv(t)
	other := oidcHatch
	other.ID = "hatch2"
	secret2 := e.addClient(other)
	r1 := e.signInTokens().RefreshToken
	e.refresh(r1)
	wantOAuthError(t, "hatch2", e.postToken(refreshForm(r1), "hatch2", secret2), http.StatusBadRequest, "invalid_grant")
	e.wantAllRevoked("another client")
	if rows := e.auditRows("oauth_refresh_denied"); len(rows) != 1 || !strings.Contains(rows[0], "client") {
		t.Errorf("denied lines %q", rows)
	}
}

func TestGraceRefusedOnceR2Used(t *testing.T) {
	e := newTokenEnv(t)
	r1 := e.signInTokens().RefreshToken
	r2 := e.refresh(r1).RefreshToken
	e.refresh(r2)
	e.wantRefused("R1 after R2 was used", r1)
	e.wantAllRevoked("after reuse")
	if n := e.audited(t, "oauth_refresh_reuse"); n != 1 {
		t.Errorf("%d reuse lines, want 1", n)
	}
}

func TestGracePairNotKeptAfterWindow(t *testing.T) {
	e := newTokenEnv(t)
	r1 := e.signInTokens().RefreshToken
	p2 := e.refresh(r1)
	row := e.refreshRow(r1)
	if len(row.graceSealed) == 0 || row.graceUntil.String != ts(e.clock.Now().Add(30*time.Second)) {
		t.Fatalf("no grace pair: %+v", row)
	}
	for _, clear := range []string{p2.AccessToken, p2.RefreshToken, strings.TrimPrefix(p2.AccessToken, "hya_"), strings.TrimPrefix(p2.RefreshToken, "hyr_")} {
		if bytes.Contains(row.graceSealed, []byte(clear)) {
			t.Fatal("the grace pair is stored in clear")
		}
	}
	// The minute tick clears it once the window has passed, not before.
	if err := e.srv.PruneAuthRequests(); err != nil {
		t.Fatal(err)
	}
	if row := e.refreshRow(r1); len(row.graceSealed) == 0 {
		t.Fatal("the tick cleared a grace pair inside its window")
	}
	e.clock.Advance(31 * time.Second)
	if err := e.srv.PruneAuthRequests(); err != nil {
		t.Fatal(err)
	}
	if row := e.refreshRow(r1); row.graceSealed != nil || row.graceUntil.Valid {
		t.Errorf("after the window: %+v", row)
	}
	// Using the new token clears its predecessor's pair at once (S7).
	r3 := e.refresh(p2.RefreshToken).RefreshToken
	if row := e.refreshRow(p2.RefreshToken); len(row.graceSealed) == 0 {
		t.Fatal("no grace pair for R2")
	}
	e.refresh(r3)
	if row := e.refreshRow(p2.RefreshToken); row.graceSealed != nil || row.graceUntil.Valid {
		t.Errorf("R2's pair outlived R3's use: %+v", row)
	}
}

// secondAdmin adds another admin to the member's team, so the member can
// be demoted or removed.
func (e *tokenEnv) secondAdmin() {
	e.t.Helper()
	joinTeam(e.t, e.b, "admin2@example.test", "admin", "", "192.0.2.41")
}

func TestRefreshSeesARoleChange(t *testing.T) {
	e := newTokenEnv(t)
	e.secondAdmin()
	tb := e.signInTokens()
	if err := e.store.SetRole(teamOf(t, e.testEnv, e.acct), e.acct, RoleDeveloper, time.Time{}, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM oauth_access_tokens WHERE account_id = ?`, e.acct).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d access tokens left after the role change", n)
	}
	if e.grantRevoked(t) {
		t.Fatal("a role change revoked the grant")
	}
	next := e.refresh(tb.RefreshToken)
	if c := e.idClaims(next.IDToken); c["role"] != "developer" {
		t.Errorf("role %v, want developer", c["role"])
	}
}

func TestRefreshRefusedForDisabledAccount(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	if err := e.store.SetDisabled(e.acct, true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.wantAllRevoked("disabled")
	e.wantRefused("disabled", tb.RefreshToken)
	// Turning it on again brings nothing back.
	if err := e.store.SetDisabled(e.acct, false, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.wantRefused("on again", tb.RefreshToken)
}

func TestRefreshRefusedForRemovedMember(t *testing.T) {
	e := newTokenEnv(t)
	e.secondAdmin()
	tb := e.signInTokens()
	if _, err := e.store.RemoveMember(teamOf(t, e.testEnv, e.acct), e.acct, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.wantAllRevoked("removed")
	e.wantRefused("removed", tb.RefreshToken)
}

func TestRefreshRefusedForEndedContributor(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	end := e.clock.Now().Add(time.Hour)
	if _, err := e.store.db.Exec(`UPDATE memberships SET role = 'contributor', expires_at = ? WHERE account_id = ?`, ts(end), e.acct); err != nil {
		t.Fatal(err)
	}
	// Before the end, the new access token stops at the end.
	e.clock.Advance(55 * time.Minute)
	next := e.refresh(tb.RefreshToken)
	if next.ExpiresIn != 300 {
		t.Errorf("expires_in %d, want 300", next.ExpiresIn)
	}
	e.clock.Advance(5 * time.Minute)
	e.wantRefused("ended", next.RefreshToken)
	e.wantAllRevoked("ended")
	if rows := e.auditRows("oauth_refresh_denied"); len(rows) != 1 || !strings.Contains(rows[0], "reason membership") {
		t.Errorf("denied lines %q", rows)
	}
}

func TestRefreshRefusedForDeletedAccount(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	if _, err := e.store.db.Exec(`DELETE FROM accounts WHERE id = ?`, e.acct); err != nil {
		t.Fatal(err)
	}
	e.wantRefused("deleted", tb.RefreshToken)
}

func TestGrantIdleAndAgeLimits(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		e := newTokenEnv(t)
		tb := e.signInTokens()
		e.clock.Advance(30*24*time.Hour + time.Second)
		e.wantRefused("idle", tb.RefreshToken)
		e.wantAllRevoked("idle")
		if rows := e.auditRows("oauth_refresh_denied"); len(rows) != 1 || !strings.Contains(rows[0], "reason idle") {
			t.Errorf("denied lines %q", rows)
		}
	})
	t.Run("age", func(t *testing.T) {
		e := newTokenEnv(t)
		rt := e.signInTokens().RefreshToken
		start := e.clock.Now()
		for range 4 {
			e.clock.Advance(20 * 24 * time.Hour)
			rt = e.refresh(rt).RefreshToken
		}
		// Ten minutes before the 90 days, the access token stops at them.
		e.clock.Advance(start.Add(90*24*time.Hour - 10*time.Minute).Sub(e.clock.Now()))
		next := e.refresh(rt)
		if next.ExpiresIn != 600 {
			t.Errorf("expires_in %d, want 600", next.ExpiresIn)
		}
		e.clock.Advance(10 * time.Minute)
		e.wantRefused("90 days", next.RefreshToken)
		e.wantAllRevoked("age")
		if rows := e.auditRows("oauth_refresh_denied"); len(rows) != 1 || !strings.Contains(rows[0], "reason age") {
			t.Errorf("denied lines %q", rows)
		}
	})
}

func TestStoreErrorIsARefusal(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	e.store.db.Close()
	rec := e.postToken(refreshForm(tb.RefreshToken), "hatch", e.secret)
	wantOAuthError(t, "closed store", rec, http.StatusInternalServerError, "server_error")
	if strings.Contains(rec.Body.String(), "hy") {
		t.Errorf("body %s", rec.Body.String())
	}
}

func TestDisabledClientStopsRefresh(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	if err := e.store.SetClientDisabled("hatch", true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	wantOAuthError(t, "disabled client", e.postToken(refreshForm(tb.RefreshToken), "hatch", e.secret), http.StatusUnauthorized, "invalid_client")
	e.wantAllRevoked("disabled client")
	// Turned on again, the client signs people in afresh; old grants stay gone.
	if err := e.store.SetClientDisabled("hatch", false, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.wantRefused("enabled again", tb.RefreshToken)
	e.signInTokens()
}

func TestRefreshNeedsItsParameters(t *testing.T) {
	e := newTokenEnv(t)
	rt := e.signInTokens().RefreshToken
	wantOAuthError(t, "no token", e.postToken(url.Values{"grant_type": {"refresh_token"}}, "hatch", e.secret), http.StatusBadRequest, "invalid_request")
	twice := refreshForm(rt)
	twice.Add("refresh_token", rt)
	wantOAuthError(t, "twice", e.postToken(twice, "hatch", e.secret), http.StatusBadRequest, "invalid_request")
	scoped := refreshForm(rt)
	scoped.Set("scope", "openid offline_access")
	wantOAuthError(t, "unknown scope", e.postToken(scoped, "hatch", e.secret), http.StatusBadRequest, "invalid_scope")
	scoped.Add("scope", "openid")
	wantOAuthError(t, "scope twice", e.postToken(scoped, "hatch", e.secret), http.StatusBadRequest, "invalid_request")
	e.wantRefused("unknown", "hyr_"+strings.Repeat("x", 43))
	// None of that used the token.
	e.refresh(rt)
}

func TestPasswordChangeAndSignOutEverywhereRevoke(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	rec := e.b.do("POST", "/account/password", url.Values{"csrf": {e.b.csrf("/account")}, "current": {memberPassword}, "new": {"another long password"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("password change: %d", rec.Code)
	}
	e.wantAllRevoked("password change")
	e.wantRefused("after the password change", tb.RefreshToken)

	tb = e.signInTokens() // the browser that changed it is still signed in
	if !e.b.signedIn() {
		t.Fatal("signed out")
	}
	rec = e.b.do("POST", "/signout-everywhere", url.Values{"csrf": {e.b.csrf("/workspaces")}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("sign out everywhere: %d", rec.Code)
	}
	e.wantAllRevoked("sign out everywhere")
	e.wantRefused("after signing out everywhere", tb.RefreshToken)
}

func TestRotateNowRevokesEveryGrant(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	if _, err := rotateSigningKeysNow(context.Background(), e.store, e.srv.sealer, e.clock.Now); err != nil {
		t.Fatal(err)
	}
	e.wantAllRevoked("rotate --now")
	e.wantRefused("after rotate --now", tb.RefreshToken)
}

// The hourly sweep drops expired access tokens, old revoked grants, grants
// past their limits, and grants whose code was never exchanged.
func TestPruneDropsDeadGrantsAndTokens(t *testing.T) {
	e := newTokenEnv(t)
	live := e.signInTokens()
	e.code() // a grant whose code is never exchanged
	if n := e.count("oauth_grants"); n != 2 {
		t.Fatalf("%d grants", n)
	}
	e.clock.Advance(16 * time.Minute)
	live = e.refresh(live.RefreshToken)
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if n := e.count("oauth_access_tokens"); n != 1 {
		t.Errorf("%d access tokens, want only the live one", n)
	}
	// A day on, the unexchanged grant's code is gone and so is it.
	e.clock.Advance(codeKeep + time.Minute)
	live = e.refresh(live.RefreshToken)
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if n := e.count("oauth_grants"); n != 1 {
		t.Errorf("%d grants, want the live one", n)
	}
	// A revoked grant is kept 7 days, for the record.
	var id string
	if err := e.store.db.QueryRow(`SELECT id FROM oauth_grants`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RevokeGrant(id, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(7*24*time.Hour - time.Second)
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if n := e.count("oauth_grants"); n != 1 {
		t.Fatal("a revoked grant went before 7 days")
	}
	e.clock.Advance(time.Second)
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if n := e.count("oauth_grants"); n != 0 {
		t.Error("a revoked grant outlived 7 days")
	}
}

// Used refresh tokens are kept for reuse detection, but not forever: the
// hourly sweep drops those used 30 days ago (ruling Task 6 I1). One pruned
// so is refused as unknown, without revoking the grant.
func TestOldUsedRefreshTokensArePruned(t *testing.T) {
	e := newTokenEnv(t)
	r1 := e.signInTokens().RefreshToken
	r2 := e.refresh(r1).RefreshToken
	e.clock.Advance(29 * 24 * time.Hour)
	e.refresh(r2)
	e.clock.Advance(24*time.Hour + time.Second)
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM oauth_refresh_tokens WHERE token_hash = ?`, hashToken(r1)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("a token used 30 days ago was kept")
	}
	e.wantRefused("pruned token", r1)
	if e.grantRevoked(t) || e.audited(t, "oauth_refresh_reuse") != 0 {
		t.Fatal("a pruned token revoked its grant")
	}
	// R2, used a day ago, is still kept: its reuse revokes.
	e.wantRefused("R2 reused", r2)
	e.wantAllRevoked("R2 reused")
	if n := e.audited(t, "oauth_refresh_reuse"); n != 1 {
		t.Errorf("%d reuse lines, want 1", n)
	}
}

// A grant keeps at most the newest usedKeepMax used tokens.
func TestUsedRefreshTokensCappedPerGrant(t *testing.T) {
	e := newTokenEnv(t)
	rt := e.signInTokens().RefreshToken
	var grantID string
	if err := e.store.db.QueryRow(`SELECT id FROM oauth_grants`).Scan(&grantID); err != nil {
		t.Fatal(err)
	}
	now := e.clock.Now()
	const extra = 5
	tx, err := e.store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= usedKeepMax+extra; i++ {
		at := ts(now.Add(-time.Duration(i) * time.Second))
		if _, err := tx.Exec(`INSERT INTO oauth_refresh_tokens (token_hash, grant_id, created_at, used_at) VALUES (?, ?, ?, ?)`,
			hashToken(fmt.Sprintf("used-%d", i)), grantID, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	var used int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM oauth_refresh_tokens WHERE used_at IS NOT NULL`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if used != usedKeepMax {
		t.Errorf("%d used tokens kept, want %d", used, usedKeepMax)
	}
	for i := usedKeepMax + 1; i <= usedKeepMax+extra; i++ {
		var n int
		if err := e.store.db.QueryRow(`SELECT count(*) FROM oauth_refresh_tokens WHERE token_hash = ?`, hashToken(fmt.Sprintf("used-%d", i))).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("old token %d was kept", i)
		}
	}
	// The live token is not counted and still works.
	e.refresh(rt)
}

// The grant's last day caps the ID token too, and a grace replay past it is
// refused (review m1).
func TestGrantEndCapsIDTokenAndReplay(t *testing.T) {
	e := newTokenEnv(t)
	rt := e.signInTokens().RefreshToken
	end := e.clock.Now().Add(grantMax)
	for range 4 {
		e.clock.Advance(20 * 24 * time.Hour)
		rt = e.refresh(rt).RefreshToken
	}
	e.clock.Advance(end.Add(-10 * time.Minute).Sub(e.clock.Now()))
	next := e.refresh(rt)
	if c := e.idClaims(next.IDToken); c["exp"] != float64(end.Unix()) {
		t.Errorf("ID token exp %v, want the grant's end %d", c["exp"], end.Unix())
	}
	e.clock.Advance(end.Add(-5 * time.Second).Sub(e.clock.Now()))
	e.refresh(next.RefreshToken)
	e.clock.Advance(25 * time.Second) // inside the grace window, past the end
	e.wantRefused("replay past 90 days", next.RefreshToken)
	e.wantAllRevoked("replay past 90 days")
	if rows := e.auditRows("oauth_refresh_denied"); len(rows) != 1 || !strings.Contains(rows[0], "reason age") {
		t.Errorf("denied lines %q", rows)
	}
}

// A signing failure is a 500 (or 503 while the key is replaced) that
// changes nothing: the token stays unused and the grant stands (review m2).
func TestSigningFailureChangesNothing(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	accessBefore := e.count("oauth_access_tokens")
	e.srv.signIDFails = func() error { return errors.New("signing broke") }
	wantOAuthError(t, "refresh, signing broken", e.postToken(refreshForm(tb.RefreshToken), "hatch", e.secret), http.StatusInternalServerError, "server_error")
	code := e.code()
	wantOAuthError(t, "exchange, signing broken", e.postToken(codeForm(code), "hatch", e.secret), http.StatusInternalServerError, "server_error")
	e.srv.signIDFails = func() error { return oidckeys.ErrCompromised }
	rec := e.postToken(refreshForm(tb.RefreshToken), "hatch", e.secret)
	wantOAuthError(t, "refresh, key being replaced", rec, http.StatusServiceUnavailable, "temporarily_unavailable")
	if rec.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	if e.grantRevoked(t) || e.count("oauth_access_tokens") != accessBefore || e.refreshRow(tb.RefreshToken).used.Valid {
		t.Fatal("a signing failure changed the stored tokens")
	}
	e.srv.signIDFails = nil
	e.refresh(tb.RefreshToken)
	mustTokens(t, e.postToken(codeForm(code), "hatch", e.secret))
}

// Two refreshes of one token at once get the same pair: one rotates, the
// other is the grace replay, and nothing is revoked (review m4).
func TestConcurrentRefreshesGetOnePair(t *testing.T) {
	e := newTokenEnv(t)
	rt := e.signInTokens().RefreshToken
	const n = 2
	recs := make([]*httptest.ResponseRecorder, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("POST", testPublicURL+"/api/oauth/token", strings.NewReader(refreshForm(rt).Encode()))
			req.RemoteAddr = tokenAddr + ":40000"
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.SetBasicAuth("hatch", url.QueryEscape(e.secret))
			rec := httptest.NewRecorder()
			e.h.ServeHTTP(rec, req)
			recs[i] = rec
		}()
	}
	wg.Wait()
	a, b := mustTokens(t, recs[0]), mustTokens(t, recs[1])
	if a.AccessToken != b.AccessToken || a.RefreshToken != b.RefreshToken {
		t.Fatal("two refreshes of one token got different pairs")
	}
	if e.grantRevoked(t) || e.count("oauth_refresh_tokens") != 2 || e.audited(t, "oauth_refresh_reuse") != 0 {
		t.Fatalf("revoked %v, %d refresh rows", e.grantRevoked(t), e.count("oauth_refresh_tokens"))
	}
	e.refresh(a.RefreshToken)
}

// A refresh and a key sweep that saves a key, run at the same moment, both
// finish (final review C1). The sweep starts while the refresh holds the
// database connection inside its transaction, just before it signs. In the
// old lock order the sweep then took the keys' lock and waited for the
// connection while the refresh waited for the keys' lock, for ever.
func TestRefreshAndKeyRotationDoNotDeadlock(t *testing.T) {
	e := newTokenEnv(t)
	rt := e.signInTokens().RefreshToken
	e.clock.Advance(29 * 24 * time.Hour) // the sweep now saves a pending key
	kidsBefore := len(jwksKids(t, e.srv.keys.JWKS()))
	started := make(chan struct{})
	e.srv.keySweepStarted = func() { close(started) }
	rotated := make(chan error, 1)
	var once sync.Once
	e.srv.signIDFails = func() error {
		once.Do(func() {
			go func() { rotated <- e.srv.RotateSigningKeys(context.Background()) }()
			<-started
			// Time for a sweep that did not wait for keyOps to take the
			// keys' lock and reach the connection, as the old order did.
			time.Sleep(100 * time.Millisecond)
		})
		return nil
	}
	refreshed := make(chan *httptest.ResponseRecorder, 1)
	go func() { refreshed <- e.postToken(refreshForm(rt), "hatch", e.secret) }()
	deadline := time.After(10 * time.Second)
	var rec *httptest.ResponseRecorder
	for range 2 {
		select {
		case rec = <-refreshed:
		case err := <-rotated:
			if err != nil {
				t.Fatalf("the key sweep: %v", err)
			}
		case <-deadline:
			t.Fatal("a refresh and a key sweep run at the same moment did not finish")
		}
	}
	mustTokens(t, rec)
	if kids := jwksKids(t, e.srv.keys.JWKS()); len(kids) != kidsBefore+1 {
		t.Fatalf("JWKS %v after the sweep, want a pending key added to %d", kids, kidsBefore)
	}
}

// refreshScoped refreshes rt as hatch asking for scope.
func (e *tokenEnv) refreshScoped(rt, scope string) *httptest.ResponseRecorder {
	e.t.Helper()
	f := refreshForm(rt)
	f.Set("scope", scope)
	return e.postToken(f, "hatch", e.secret)
}

// A refresh may ask again for its grant's scope, or a narrower one, in
// any order and spacing (RFC 6749 §6, final review Minor 1); the narrower
// one limits only that answer. A broader one, or one without openid, is
// invalid_scope and uses nothing.
func TestRefreshScope(t *testing.T) {
	e := newTokenEnv(t)
	const full = "openid email profile hatchyard:team"
	tb := e.signInTokens()

	// Equal, out of order, with a repeat and extra spaces.
	same := mustTokens(t, e.refreshScoped(tb.RefreshToken, "  hatchyard:team openid   profile email email "))
	if same.Scope != full {
		t.Fatalf("equal scope answered %q", same.Scope)
	}
	if c := e.idClaims(same.IDToken); c["email"] == nil || c["name"] == nil || c["team_id"] == nil {
		t.Fatalf("equal scope: ID token claims %v", c)
	}

	// Narrower: only email, in the answer, the ID token, the access token.
	narrow := mustTokens(t, e.refreshScoped(same.RefreshToken, "email openid"))
	if narrow.Scope != "openid email" {
		t.Fatalf("narrower scope answered %q", narrow.Scope)
	}
	c := e.idClaims(narrow.IDToken)
	if c["email"] == nil || c["name"] != nil || c["team_id"] != nil {
		t.Fatalf("narrower scope: ID token claims %v", c)
	}
	var stored string
	if err := e.store.db.QueryRow(`SELECT scope FROM oauth_access_tokens WHERE token_hash = ?`, hashToken(narrow.AccessToken)).Scan(&stored); err != nil || stored != "openid email" {
		t.Fatalf("narrower access token stored with scope %q (%v)", stored, err)
	}
	if u := e.userinfo(narrow.AccessToken); u["email"] == nil || u["name"] != nil || u["team_id"] != nil {
		t.Fatalf("narrower access token: userinfo %v", u)
	}
	// A repeat inside the grace window asking something else changes nothing.
	wantOAuthError(t, "repeat with another scope", e.postToken(refreshForm(same.RefreshToken), "hatch", e.secret), http.StatusBadRequest, "invalid_scope")
	if again := mustTokens(t, e.refreshScoped(same.RefreshToken, "openid email")); again.RefreshToken != narrow.RefreshToken {
		t.Fatal("the grace repeat did not give the first pair")
	}

	// Absent: the grant still holds its whole scope.
	if absent := e.refresh(narrow.RefreshToken); absent.Scope != full {
		t.Fatalf("no scope after a narrower refresh answered %q", absent.Scope)
	}

	// Broader than the grant, or without openid: refused, token unused.
	small := mustTokens(t, e.postToken(codeForm(e.mustCode(e.b, func(q url.Values) { q.Set("scope", "openid email") }).Get("code")), "hatch", e.secret))
	for name, sc := range map[string]string{"broader": "openid email profile", "no openid": "email", "empty": ""} {
		wantOAuthError(t, name, e.refreshScoped(small.RefreshToken, sc), http.StatusBadRequest, "invalid_scope")
	}
	if e.refreshRow(small.RefreshToken).used.Valid || e.grantRevoked(t) {
		t.Fatal("a refused scope used the refresh token or revoked a grant")
	}
	if got := e.refresh(small.RefreshToken); got.Scope != "openid email" {
		t.Fatalf("absent scope answered %q", got.Scope)
	}
}

// The prunes the final review named (Minor 4) use an index, not a scan of
// the whole table.
func TestOAuthPrunesUseIndexes(t *testing.T) {
	e := newEnv(t, "")
	for q, index := range map[string]string{
		`DELETE FROM oauth_requests WHERE expires_at <= '2026-12-10'`:                                               "oauth_requests_expires",
		`DELETE FROM oauth_access_tokens WHERE expires_at <= '2026-12-10'`:                                          "oauth_access_expires",
		`UPDATE oauth_grants SET revoked_at = COALESCE(revoked_at, '2026-12-10') WHERE client_id = 'hatch'`:         "oauth_grants_client",
		`DELETE FROM oauth_access_tokens WHERE grant_id IN (SELECT id FROM oauth_grants WHERE client_id = 'hatch')`: "oauth_grants_client",
	} {
		rows, err := e.store.db.Query(`EXPLAIN QUERY PLAN ` + q)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		if !strings.Contains(strings.Join(plan, "; "), index) {
			t.Errorf("%s: plan %q does not use %s", q, plan, index)
		}
	}
}
