package console

import (
	"database/sql"
	"errors"
	"time"
)

// The stored side of an app sign-in (spec §3.2, §6): a browser's pending
// authorize request, and the grant and one-time code that finishing it
// writes. Only hashes of the request cookie and of the code are kept.

const (
	// authRequestLife is how long a pending authorize request waits for
	// the person to sign in.
	authRequestLife = 15 * time.Minute
	// codeLife is how long a code may be exchanged, once.
	codeLife = 60 * time.Second
	// codeKeep is how long a code's row (hashes only) is kept after it
	// expires, so a second use of it is still recognised and revokes its
	// grant (spec §3.3, §8). A code is always used, if at all, before it
	// expires, so this is also at least 24 hours after its use.
	codeKeep = 24 * time.Hour
)

// authRequest is a pending authorize request, checked and stored.
type authRequest struct {
	// IDHash is the SHA-256 of the browser's __Host-hy_authz cookie.
	IDHash, ClientID, RedirectURI, State, Nonce, CodeChallenge string
	// Scope is the granted scopes in their fixed order; Prompt is "none",
	// "login" or "".
	Scope, Prompt        string
	CreatedAt, ExpiresAt time.Time
}

// grant is one sign-in of one account at one client. Its codes and, later,
// its tokens hang off it; revoking it ends them all.
type grant struct {
	ID, ClientID string
	AccountID    int64
	Scope        string
	// AuthTime is when the person signed in to Hatchyard (the session's
	// start), for the ID token's auth_time.
	AuthTime, CreatedAt, LastUsedAt, RevokedAt time.Time
}

// PutAuthRequest stores req, first deleting the request replaceHash names
// (the one this browser had before, if any): a browser has one pending
// request.
func (s *Store) PutAuthRequest(replaceHash string, req authRequest) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if replaceHash != "" {
		if _, err := tx.Exec(`DELETE FROM oauth_requests WHERE id_hash = ?`, replaceHash); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO oauth_requests (id_hash, client_id, redirect_uri, state, nonce, code_challenge, scope, prompt, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		req.IDHash, req.ClientID, req.RedirectURI, req.State, req.Nonce, req.CodeChallenge, req.Scope, req.Prompt, ts(req.CreatedAt), ts(req.ExpiresAt)); err != nil {
		return err
	}
	return tx.Commit()
}

// AuthRequest is the pending request idHash names, or ErrNotFound when
// there is none or it has expired at now.
func (s *Store) AuthRequest(idHash string, now time.Time) (authRequest, error) {
	if idHash == "" {
		return authRequest{}, ErrNotFound
	}
	var req authRequest
	var created, expires string
	err := s.db.QueryRow(`SELECT id_hash, client_id, redirect_uri, state, nonce, code_challenge, scope, prompt, created_at, expires_at
		FROM oauth_requests WHERE id_hash = ?`, idHash).
		Scan(&req.IDHash, &req.ClientID, &req.RedirectURI, &req.State, &req.Nonce, &req.CodeChallenge, &req.Scope, &req.Prompt, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return authRequest{}, ErrNotFound
	}
	if err != nil {
		return authRequest{}, err
	}
	req.CreatedAt, req.ExpiresAt = parseTS(created), parseTS(expires)
	if !now.Before(req.ExpiresAt) {
		return authRequest{}, ErrNotFound
	}
	return req, nil
}

// DeleteAuthRequest drops a pending request.
func (s *Store) DeleteAuthRequest(idHash string) error {
	_, err := s.db.Exec(`DELETE FROM oauth_requests WHERE id_hash = ?`, idHash)
	return err
}

// IssueCode finishes the pending request reqHash in one transaction: it
// deletes the request, inserts the grant g, and inserts the code (by its
// hash, expiring at expires) bound to g and to the request's redirect
// address, PKCE challenge and nonce. ErrNotFound when the request is gone
// (finished or replaced) or names another client than g, so of two
// finishes of one request only one gets a code.
func (s *Store) IssueCode(reqHash string, g grant, codeHash string, expires time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var clientID, redirect, challenge, nonce string
	err = tx.QueryRow(`SELECT client_id, redirect_uri, code_challenge, nonce FROM oauth_requests WHERE id_hash = ?`, reqHash).
		Scan(&clientID, &redirect, &challenge, &nonce)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && clientID != g.ClientID) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if res, err := tx.Exec(`DELETE FROM oauth_requests WHERE id_hash = ?`, reqHash); err != nil {
		return err
	} else if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotFound
	}
	if _, err := tx.Exec(`INSERT INTO oauth_grants (id, client_id, account_id, scope, auth_time, created_at, last_used_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		g.ID, g.ClientID, g.AccountID, g.Scope, ts(g.AuthTime), ts(g.CreatedAt), ts(g.LastUsedAt)); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO oauth_codes (code_hash, grant_id, redirect_uri, code_challenge, nonce, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		codeHash, g.ID, redirect, challenge, nonce, ts(expires)); err != nil {
		return err
	}
	return tx.Commit()
}

// DeleteExpiredAuthRequests drops pending requests past their time at now.
func (s *Store) DeleteExpiredAuthRequests(now time.Time) error {
	_, err := s.db.Exec(`DELETE FROM oauth_requests WHERE expires_at <= ?`, ts(now))
	return err
}

// DeleteExpiredOAuth drops pending requests past their time at now, and
// codes codeKeep past theirs. A code's grant stays, with any tokens it has.
func (s *Store) DeleteExpiredOAuth(now time.Time) error {
	if err := s.DeleteExpiredAuthRequests(now); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM oauth_codes WHERE expires_at <= ?`, ts(now.Add(-codeKeep)))
	return err
}
