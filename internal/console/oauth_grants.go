package console

import (
	"database/sql"
	"errors"
	"time"
)

// The stored side of the token endpoint (spec §3.3, §4.3, §4.5): a code
// is exchanged once for an access and a refresh token, both kept only as
// hashes and both tied to the code's grant, so revoking the grant ends
// every token it gave.

// accessLife is how long an access token lasts, never past the end of the
// membership it was issued for.
const accessLife = 15 * time.Minute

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
}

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
// A store error is returned as it is: the caller issues nothing.
func (s *Store) ExchangeCode(codeHash, clientID, redirectURI string, pkceOK func(challenge string) bool, nt issued, now time.Time) (grantView, error) {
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
	var d grantDenied
	if errors.As(err, &d) {
		return deny(d.Reason)
	}
	if err != nil {
		return grantView{}, err
	}
	v.Account, v.Member = a, m
	v.AccessExpires = now.Add(accessLife)
	if !m.Expires.IsZero() && m.Expires.Before(v.AccessExpires) {
		v.AccessExpires = m.Expires
	}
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
