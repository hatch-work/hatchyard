package console

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
)

// The stored side of the token endpoint (spec §3.3, §4.3, §4.5): a code
// is exchanged once for an access and a refresh token, both kept only as
// hashes and both tied to the code's grant, so revoking the grant ends
// every token it gave.

const (
	// accessLife is how long an access token lasts, never past the end of
	// the membership it was issued for, nor past its grant's grantMax.
	accessLife = 15 * time.Minute
	// graceWindow is how long after a refresh the same client may present
	// the spent refresh token again and get the same new pair back, for an
	// answer lost on the way (owner, 2026-12-10).
	graceWindow = 30 * time.Second
	// grantIdle ends a grant not refreshed for this long, and grantMax
	// every grant this long after the sign-in that made it: the person
	// then signs in again (owner: 30 days unused, 90 days at most).
	grantIdle = 30 * 24 * time.Hour
	grantMax  = 90 * 24 * time.Hour
	// revokedKeep is how long a revoked grant's row (no tokens) is kept.
	revokedKeep = 7 * 24 * time.Hour
)

// issued is the hashes of a new access token and refresh token.
type issued struct{ AccessHash, RefreshHash string }

// grantView is what an exchange answers: the grant, the account and its
// membership as they are now, when the new access token expires, and the
// nonce the code carried (for the ID token).
type grantView struct {
	Grant         grant
	Account       Account
	Member        Membership
	AccessExpires time.Time
	Nonce         string
	// AppRole is the person's role on the app of an app's client
	// (appAccess), "" for any other client.
	AppRole string
	// IDToken is the ID token sign made for this answer, inside the
	// transaction: if signing fails, nothing is stored or used up.
	IDToken string
}

// signer signs the ID token of an answer about to be given. Its error
// rolls the whole exchange or refresh back and is returned as it is.
type signer func(v grantView) (string, error)

// grantDenied is a refused exchange. Reason is for the audit log only:
// the client is told invalid_grant and nothing more.
type grantDenied struct{ Reason string }

func (d grantDenied) Error() string { return "the grant was refused: " + d.Reason }

// ExchangeCode exchanges the code codeHash names for the tokens nt, in one
// transaction (the console's one database connection runs them one at a
// time, so of two exchanges of one code only the first gets tokens):
//
//   - unknown code: "unknown";
//   - a code already used: "code_reuse", and its grant is revoked with
//     every token it gave (RFC 9700), which also ends the first exchange's
//     tokens;
//   - expired, or another client's: "expired" or "client", and nothing
//     changes (the rightful client may still use it until it expires).
//     A used code is reuse whichever client presents it: a used code in
//     another client's hands has leaked, so its grant is revoked;
//   - otherwise the code is used up now, and a wrong redirect address, a
//     PKCE verifier pkceOK refuses, a revoked grant, or an account that is
//     off or no longer a member is a denial that revokes the grant.
//
// Then the access token (expiring now+15m, or at the membership's end if
// sooner) and the refresh token are stored and the grant is marked used.
// The ID token is signed last, by sign, before the commit. A store or
// signing error is returned as it is: the caller issues nothing, and the
// code stays unused.
func (s *Store) ExchangeCode(codeHash, clientID, redirectURI string, pkceOK func(challenge string) bool, nt issued, sign signer, now time.Time) (grantView, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return grantView{}, err
	}
	defer tx.Rollback()
	var v grantView
	g := &v.Grant
	var redirect, challenge, expires, authTime, created, lastUsed string
	var used, revoked sql.NullString
	err = tx.QueryRow(`SELECT c.redirect_uri, c.code_challenge, c.nonce, c.expires_at, c.used_at,
			g.id, g.client_id, g.account_id, g.scope, g.auth_time, g.created_at, g.last_used_at, g.revoked_at
		FROM oauth_codes c JOIN oauth_grants g ON g.id = c.grant_id WHERE c.code_hash = ?`, codeHash).
		Scan(&redirect, &challenge, &v.Nonce, &expires, &used,
			&g.ID, &g.ClientID, &g.AccountID, &g.Scope, &authTime, &created, &lastUsed, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return grantView{}, grantDenied{"unknown"}
	}
	if err != nil {
		return grantView{}, err
	}
	g.AuthTime, g.CreatedAt, g.LastUsedAt = parseTS(authTime), parseTS(created), parseTS(lastUsed)
	if revoked.Valid {
		g.RevokedAt = parseTS(revoked.String)
	}
	// deny revokes the grant, records why, and commits: the code stays used.
	deny := func(reason string) (grantView, error) {
		if err := revokeGrant(tx, g.ID, now); err != nil {
			return grantView{}, err
		}
		if err := auditTo(tx, g.AccountID, "oauth_grant_revoked", "client "+g.ClientID+": "+reason, now); err != nil {
			return grantView{}, err
		}
		if err := tx.Commit(); err != nil {
			return grantView{}, err
		}
		return grantView{}, grantDenied{reason}
	}
	if used.Valid {
		return deny("code_reuse")
	}
	if !now.Before(parseTS(expires)) {
		return grantView{}, grantDenied{"expired"}
	}
	if g.ClientID != clientID {
		return grantView{}, grantDenied{"client"}
	}
	res, err := tx.Exec(`UPDATE oauth_codes SET used_at = ? WHERE code_hash = ? AND used_at IS NULL AND expires_at > ?`, ts(now), codeHash, ts(now))
	if err != nil {
		return grantView{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return grantView{}, err
	} else if n != 1 {
		return deny("code_reuse")
	}
	if redirect != redirectURI {
		return deny("redirect")
	}
	if !pkceOK(challenge) {
		return deny("pkce")
	}
	if revoked.Valid {
		// Already revoked, with its tokens: the code is used up, nothing more.
		if err := tx.Commit(); err != nil {
			return grantView{}, err
		}
		return grantView{}, grantDenied{"revoked"}
	}
	a, m, err := liveMember(tx, g.AccountID, now)
	if err == nil {
		v.AppRole, err = appRoleIn(tx, g.ClientID, m)
	}
	var d grantDenied
	if errors.As(err, &d) {
		return deny(d.Reason)
	}
	if err != nil {
		return grantView{}, err
	}
	v.Account, v.Member = a, m
	v.AccessExpires = accessExpires(*g, m, now)
	if _, err := tx.Exec(`INSERT INTO oauth_access_tokens (token_hash, grant_id, account_id, scope, expires_at) VALUES (?, ?, ?, ?, ?)`,
		nt.AccessHash, g.ID, g.AccountID, g.Scope, ts(v.AccessExpires)); err != nil {
		return grantView{}, err
	}
	if _, err := tx.Exec(`INSERT INTO oauth_refresh_tokens (token_hash, grant_id, created_at) VALUES (?, ?, ?)`,
		nt.RefreshHash, g.ID, ts(now)); err != nil {
		return grantView{}, err
	}
	if _, err := tx.Exec(`UPDATE oauth_grants SET last_used_at = ? WHERE id = ?`, ts(now), g.ID); err != nil {
		return grantView{}, err
	}
	g.LastUsedAt = now
	if v.IDToken, err = sign(v); err != nil {
		return grantView{}, err
	}
	if err := tx.Commit(); err != nil {
		return grantView{}, err
	}
	return v, nil
}

// revokeGrant revokes grantID inside tx: it is marked revoked (the first
// time is kept) and every refresh and access token it gave is deleted.
func revokeGrant(tx *sql.Tx, grantID string, at time.Time) error {
	if _, err := tx.Exec(`UPDATE oauth_grants SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`, ts(at), grantID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM oauth_refresh_tokens WHERE grant_id = ?`, grantID); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM oauth_access_tokens WHERE grant_id = ?`, grantID)
	return err
}

// RevokeGrant revokes grantID and every token it gave.
func (s *Store) RevokeGrant(grantID string, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := revokeGrant(tx, grantID, at); err != nil {
		return err
	}
	return tx.Commit()
}

// liveMember is the account and its membership when the account exists
// and is on and its membership has not ended at now. Otherwise it is a
// grantDenied ("account" or "membership"); a store error is returned as it
// is, and is a refusal too.
func liveMember(tx queryRower, accountID int64, now time.Time) (Account, Membership, error) {
	a, err := scanAccount(tx.QueryRow(`SELECT `+accountColumns+` FROM accounts WHERE id = ?`, accountID))
	if errors.Is(err, ErrNotFound) || (err == nil && a.Disabled) {
		return Account{}, Membership{}, grantDenied{"account"}
	}
	if err != nil {
		return Account{}, Membership{}, err
	}
	m, err := scanMembership(tx.QueryRow(`SELECT `+membershipColumns+membershipFrom+activeMember+`m.account_id = ?`, accountID))
	if errors.Is(err, ErrNotFound) || (err == nil && m.Expired(now)) {
		return Account{}, Membership{}, grantDenied{"membership"}
	}
	if err != nil {
		return Account{}, Membership{}, err
	}
	return a, m, nil
}

// accessExpires is when an access token issued now under g, for a member
// m, expires: accessLife on, but never past the end of the membership nor
// past grantMax after the grant was made.
func accessExpires(g grant, m Membership, now time.Time) time.Time {
	exp := now.Add(accessLife)
	if !m.Expires.IsZero() && m.Expires.Before(exp) {
		exp = m.Expires
	}
	if end := g.CreatedAt.Add(grantMax); end.Before(exp) {
		exp = end
	}
	return exp
}

// refreshResult is what a refresh answers. Replay, when set, is the sealed
// pair the first answer gave for this refresh token: the client asked again
// inside the grace window and gets that pair back, not a new one, so its
// tokens do not fork. View is then the grant, account and membership as
// they are now, and AccessExpires the cap on the replayed access token.
type refreshResult struct {
	View   grantView
	Replay []byte
}

// RefreshGrant rotates the refresh token refreshHash names for the tokens
// nt, in one transaction (spec §4.5), deny by default:
//
//   - unknown token: "unknown". A revoked grant: "revoked" (its tokens are
//     already gone). Another client's token: "client", and the grant is
//     revoked, since its token has leaked.
//   - a token already used: within graceWindow of that use, presented by the
//     same client, while the token that replaced it is still unused and the
//     account and membership still hold, the stored sealed pair is
//     returned as Replay and nothing changes. Otherwise it is reuse: the
//     whole grant is revoked and audited oauth_refresh_reuse.
//   - a grant unused for grantIdle ("idle") or made grantMax ago ("age"), an
//     account that is gone or off ("account"), a membership that has ended
//     ("membership"), or, for an app's client, a person no longer on the
//     app's list (appAccess): the grant is revoked, audited
//     oauth_refresh_denied.
//
// Otherwise the token is marked used and replaced by nt's refresh token,
// keeps sealedPair (the new pair, sealed by the caller) for graceWindow,
// the predecessor's sealed pair is cleared (the token it named is now
// used), and the new refresh and access tokens are stored.
//
// askedScope, when not "", is the scope the client asked for, as
// grantedScope gives it: it must lie within the grant's scope, and the
// answer (View.Grant.Scope, the access token's row, the ID token) then
// carries only it; the grant keeps its own. A broader one is
// errScopeNotGranted, checked after reuse is caught and before anything
// is written, so it changes nothing. On both answers
// the ID token is signed by sign before anything is committed, so a signing
// error changes nothing and the client may simply try again. Every denial
// is a grantDenied; a store or signing error is returned as it is, and is a
// refusal too.
func (s *Store) RefreshGrant(refreshHash, clientID, askedScope string, nt issued, sealedPair []byte, sign signer, now time.Time) (refreshResult, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return refreshResult{}, err
	}
	defer tx.Rollback()
	var v grantView
	g := &v.Grant
	var authTime, created, lastUsed string
	var used, replacedBy, graceUntil, revoked sql.NullString
	var graceSealed []byte
	err = tx.QueryRow(`SELECT r.used_at, r.replaced_by, r.grace_sealed, r.grace_until,
			g.id, g.client_id, g.account_id, g.scope, g.auth_time, g.created_at, g.last_used_at, g.revoked_at
		FROM oauth_refresh_tokens r JOIN oauth_grants g ON g.id = r.grant_id WHERE r.token_hash = ?`, refreshHash).
		Scan(&used, &replacedBy, &graceSealed, &graceUntil,
			&g.ID, &g.ClientID, &g.AccountID, &g.Scope, &authTime, &created, &lastUsed, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return refreshResult{}, grantDenied{"unknown"}
	}
	if err != nil {
		return refreshResult{}, err
	}
	g.AuthTime, g.CreatedAt, g.LastUsedAt = parseTS(authTime), parseTS(created), parseTS(lastUsed)
	if revoked.Valid {
		return refreshResult{}, grantDenied{"revoked"}
	}
	// deny revokes the grant, writes one audit line, and commits.
	deny := func(reason string) (refreshResult, error) {
		if err := revokeGrant(tx, g.ID, now); err != nil {
			return refreshResult{}, err
		}
		action, detail := "oauth_refresh_denied", "client "+g.ClientID+", reason "+reason
		if reason == "reuse" {
			action, detail = "oauth_refresh_reuse", "client "+g.ClientID
		}
		if err := auditTo(tx, g.AccountID, action, detail, now); err != nil {
			return refreshResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return refreshResult{}, err
		}
		return refreshResult{}, grantDenied{reason}
	}
	if g.ClientID != clientID {
		return deny("client")
	}
	if used.Valid {
		if len(graceSealed) == 0 || !graceUntil.Valid || now.After(parseTS(graceUntil.String)) || !replacedBy.Valid {
			return deny("reuse")
		}
		var nextUsed sql.NullString
		err := tx.QueryRow(`SELECT used_at FROM oauth_refresh_tokens WHERE token_hash = ? AND grant_id = ?`, replacedBy.String, g.ID).Scan(&nextUsed)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && nextUsed.Valid) {
			return deny("reuse")
		}
		if err != nil {
			return refreshResult{}, err
		}
		// The grant may have reached its last day since the first answer.
		if !now.Before(g.CreatedAt.Add(grantMax)) {
			return deny("age")
		}
		if !narrowScope(g, askedScope) {
			return refreshResult{}, errScopeNotGranted
		}
		a, m, err := liveMember(tx, g.AccountID, now)
		if err == nil {
			v.AppRole, err = appRoleIn(tx, g.ClientID, m)
		}
		var d grantDenied
		if errors.As(err, &d) {
			return deny(d.Reason)
		}
		if err != nil {
			return refreshResult{}, err
		}
		v.Account, v.Member = a, m
		v.AccessExpires = accessExpires(*g, m, now)
		if v.IDToken, err = sign(v); err != nil {
			return refreshResult{}, err
		}
		return refreshResult{View: v, Replay: graceSealed}, nil
	}
	if !now.Before(g.LastUsedAt.Add(grantIdle)) {
		return deny("idle")
	}
	if !now.Before(g.CreatedAt.Add(grantMax)) {
		return deny("age")
	}
	a, m, err := liveMember(tx, g.AccountID, now)
	if err == nil {
		v.AppRole, err = appRoleIn(tx, g.ClientID, m)
	}
	var d grantDenied
	if errors.As(err, &d) {
		return deny(d.Reason)
	}
	if err != nil {
		return refreshResult{}, err
	}
	v.Account, v.Member = a, m
	v.AccessExpires = accessExpires(*g, m, now)
	if !narrowScope(g, askedScope) {
		return refreshResult{}, errScopeNotGranted
	}
	res, err := tx.Exec(`UPDATE oauth_refresh_tokens SET used_at = ?, replaced_by = ?, grace_sealed = ?, grace_until = ?
		WHERE token_hash = ? AND used_at IS NULL`, ts(now), nt.RefreshHash, sealedPair, ts(now.Add(graceWindow)), refreshHash)
	if err != nil {
		return refreshResult{}, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return refreshResult{}, err
	} else if n != 1 {
		return deny("reuse")
	}
	// The token just used was the replacement of an earlier one: that one's
	// grace pair can no longer be asked for, so it goes now (spec, S7).
	if _, err := tx.Exec(`UPDATE oauth_refresh_tokens SET grace_sealed = NULL, grace_until = NULL
		WHERE grace_until IS NOT NULL AND grant_id = ? AND replaced_by = ?`,
		g.ID, refreshHash); err != nil {
		return refreshResult{}, err
	}
	if _, err := tx.Exec(`INSERT INTO oauth_access_tokens (token_hash, grant_id, account_id, scope, expires_at) VALUES (?, ?, ?, ?, ?)`,
		nt.AccessHash, g.ID, g.AccountID, g.Scope, ts(v.AccessExpires)); err != nil {
		return refreshResult{}, err
	}
	if _, err := tx.Exec(`INSERT INTO oauth_refresh_tokens (token_hash, grant_id, created_at) VALUES (?, ?, ?)`,
		nt.RefreshHash, g.ID, ts(now)); err != nil {
		return refreshResult{}, err
	}
	if _, err := tx.Exec(`UPDATE oauth_grants SET last_used_at = ? WHERE id = ?`, ts(now), g.ID); err != nil {
		return refreshResult{}, err
	}
	g.LastUsedAt = now
	if v.IDToken, err = sign(v); err != nil {
		return refreshResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return refreshResult{}, err
	}
	return refreshResult{View: v}, nil
}

// errScopeNotGranted is a refresh that asked for a scope its grant does
// not hold.
var errScopeNotGranted = errors.New("the refresh asked for a scope its grant does not hold")

// narrowScope limits g's scope to asked ("" for no change) and reports
// whether asked lies within it. Both are space-separated sets.
func narrowScope(g *grant, asked string) bool {
	if asked == "" {
		return true
	}
	held := strings.Fields(g.Scope)
	for _, sc := range strings.Fields(asked) {
		if !slices.Contains(held, sc) {
			return false
		}
	}
	g.Scope = asked
	return true
}

// revokeAccountGrants revokes, inside tx, every grant of accountID and
// deletes every refresh and access token they gave. It is part of every
// change that ends an account's access: turning it off, removing it from
// its team, a new password, signing out everywhere.
func revokeAccountGrants(tx *sql.Tx, accountID int64, at time.Time) error {
	if _, err := tx.Exec(`UPDATE oauth_grants SET revoked_at = COALESCE(revoked_at, ?) WHERE account_id = ?`, ts(at), accountID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM oauth_refresh_tokens WHERE grant_id IN (SELECT id FROM oauth_grants WHERE account_id = ?)`, accountID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM oauth_access_tokens WHERE account_id = ?`, accountID); err != nil {
		return err
	}
	// A site admin's command line sign-ins end too (ops_device.go).
	if _, err := tx.Exec(`DELETE FROM ops_tokens WHERE account_id = ?`, accountID); err != nil {
		return err
	}
	// MCP clients' sign-ins end with them (mcp_store.go).
	return revokeAccountMCPGrants(tx, accountID, at)
}

// RevokeAccountGrants revokes every grant of accountID with its tokens.
func (s *Store) RevokeAccountGrants(accountID int64, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := revokeAccountGrants(tx, accountID, at); err != nil {
		return err
	}
	return tx.Commit()
}

// revokeClientGrants revokes, inside tx, every grant of clientID with its
// tokens.
func revokeClientGrants(tx *sql.Tx, clientID string, at time.Time) error {
	if _, err := tx.Exec(`UPDATE oauth_grants SET revoked_at = COALESCE(revoked_at, ?) WHERE client_id = ?`, ts(at), clientID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM oauth_refresh_tokens WHERE grant_id IN (SELECT id FROM oauth_grants WHERE client_id = ?)`, clientID); err != nil {
		return err
	}
	_, err := tx.Exec(`DELETE FROM oauth_access_tokens WHERE grant_id IN (SELECT id FROM oauth_grants WHERE client_id = ?)`, clientID)
	return err
}

// RevokeAllGrants revokes every grant there is, with every token: after a
// signing key may have been stolen, everyone signs in to apps again.
func (s *Store) RevokeAllGrants(at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM oauth_refresh_tokens`, `DELETE FROM oauth_access_tokens`} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE oauth_grants SET revoked_at = ? WHERE revoked_at IS NULL`, ts(at)); err != nil {
		return err
	}
	if err := revokeAllMCPGrants(tx, at); err != nil {
		return err
	}
	return tx.Commit()
}

// RevokeClientToken is RFC 7009 revocation by clientID of the token whose
// hash is tokenHash. A refresh token of clientID's revokes its whole grant
// (audited oauth_grant_revoked); an access token of clientID's is deleted
// alone. Any other token, unknown or another client's, changes nothing.
func (s *Store) RevokeClientToken(tokenHash, clientID string, at time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var grantID string
	var accountID int64
	err = tx.QueryRow(`SELECT g.id, g.account_id FROM oauth_refresh_tokens r JOIN oauth_grants g ON g.id = r.grant_id
		WHERE r.token_hash = ? AND g.client_id = ?`, tokenHash, clientID).Scan(&grantID, &accountID)
	switch {
	case err == nil:
		if err := revokeGrant(tx, grantID, at); err != nil {
			return err
		}
		if err := auditTo(tx, accountID, "oauth_grant_revoked", "client "+clientID+": revoked by the client", at); err != nil {
			return err
		}
	case errors.Is(err, sql.ErrNoRows):
		// An access token goes with every assistant token exchanged from it.
		if _, err := tx.Exec(`DELETE FROM oauth_access_tokens WHERE (token_hash = ? OR parent_hash = ?)
			AND grant_id IN (SELECT id FROM oauth_grants WHERE client_id = ?)`, tokenHash, tokenHash, clientID); err != nil {
			return err
		}
	default:
		return err
	}
	return tx.Commit()
}

// ClearExpiredGrace drops every sealed grace pair whose window has passed
// at now: the pair is kept only for those 30 seconds (owner). The console
// runs it every minute.
func (s *Store) ClearExpiredGrace(now time.Time) error {
	_, err := s.db.Exec(`UPDATE oauth_refresh_tokens SET grace_sealed = NULL, grace_until = NULL
		WHERE grace_until IS NOT NULL AND grace_until < ?`, ts(now))
	return err
}

// usedKeepMax is how many used refresh tokens a grant keeps, newest first,
// for reuse detection; older ones go in the hourly sweep (ruling Task 6 I1).
const usedKeepMax = 3000

// DeleteDeadGrants drops, at now, expired access tokens, grants revoked
// revokedKeep ago, grants past grantIdle or grantMax (refused at use
// anyway), and grants that never got a token and whose code is gone (a
// sign-in that was never finished). Deleting a grant deletes its tokens.
// It also bounds the used refresh tokens kept for reuse detection: those
// used grantIdle ago go, and a grant keeps only its usedKeepMax newest. A
// token pruned so is unknown when presented again: refused, but its grant
// is not revoked (ruling Task 6 I1).
func (s *Store) DeleteDeadGrants(now time.Time) error {
	if _, err := s.db.Exec(`DELETE FROM oauth_access_tokens WHERE expires_at <= ?`, ts(now)); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM oauth_refresh_tokens WHERE used_at IS NOT NULL AND used_at <= ?`, ts(now.Add(-grantIdle))); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM oauth_refresh_tokens WHERE token_hash IN (
		SELECT token_hash FROM (
			SELECT token_hash, ROW_NUMBER() OVER (PARTITION BY grant_id ORDER BY used_at DESC, token_hash) AS n
			FROM oauth_refresh_tokens WHERE used_at IS NOT NULL)
		WHERE n > ?)`, usedKeepMax); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM oauth_grants WHERE revoked_at <= ? OR last_used_at <= ? OR created_at <= ?
		OR (revoked_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM oauth_refresh_tokens r WHERE r.grant_id = oauth_grants.id)
			AND NOT EXISTS (SELECT 1 FROM oauth_codes c WHERE c.grant_id = oauth_grants.id))`,
		ts(now.Add(-revokedKeep)), ts(now.Add(-grantIdle)), ts(now.Add(-grantMax)))
	return err
}
