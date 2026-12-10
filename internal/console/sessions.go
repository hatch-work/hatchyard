package console

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"time"
)

const (
	// The __Host- prefix makes browsers refuse these cookies unless they are
	// Secure, Path=/ and carry no Domain, so a sibling subdomain cannot plant
	// them.
	sessionCookie = "__Host-hy_session"
	// csrfCookie carries the CSRF token for forms shown before sign-in (sign
	// in, setup); after sign-in the token lives on the session row.
	csrfCookie  = "__Host-hy_csrf"
	sessionIdle = 12 * time.Hour
	sessionMax  = 7 * 24 * time.Hour
)

// randomToken is 32 random bytes, base64url without padding.
func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// hashToken is the hex SHA-256 of a token: what the store keeps instead of
// session ids and the setup token.
func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func equalTokens(a, b string) bool {
	return a != "" && b != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// setCookie writes a cookie with the console's fixed flags: HttpOnly, Secure,
// SameSite=Strict, Path=/, host-only. maxAge < 0 clears it.
func setCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	})
}

// reqState is what the middleware learned about the request.
type reqState struct {
	session *Session
	account *Account
	// member is the account's team membership; nil when it is in no team.
	// requireSession refuses a member whose access has ended.
	member *Membership
}

type ctxKey struct{}

func stateOf(r *http.Request) *reqState {
	if st, ok := r.Context().Value(ctxKey{}).(*reqState); ok {
		return st
	}
	return &reqState{}
}

// loadSession finds the request's live session and its account. An expired
// session is deleted and its cookie cleared; a disabled account counts as
// signed out. Activity moves the idle timeout forward; a passive request
// (passive) does not.
func (s *Server) loadSession(w http.ResponseWriter, r *http.Request) *reqState {
	st := &reqState{}
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return st
	}
	se, err := s.store.SessionByHash(hashToken(c.Value))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			setCookie(w, sessionCookie, "", -1)
		}
		return st
	}
	now := s.now()
	if now.Sub(se.LastSeenAt) > sessionIdle || now.Sub(se.CreatedAt) > sessionMax {
		s.store.DeleteSession(se.IDHash, se.AccountID)
		setCookie(w, sessionCookie, "", -1)
		return st
	}
	acct, err := s.store.AccountByID(se.AccountID)
	if err != nil || acct.Disabled {
		return st
	}
	// A passive request (console.js polling) still needs a live session,
	// but is not activity: a tab left open does not keep it alive.
	if !passive(r) {
		if err := s.store.TouchSession(se.IDHash, se.AccountID, now); err != nil {
			return st
		}
		se.LastSeenAt = now
	}
	st.session, st.account = &se, &acct
	if m, err := s.store.MembershipOf(acct.ID); err == nil {
		st.member = &m
		if !m.Expired(now) {
			acct.TeamRole = m.Role
			acct.TeamName = m.TeamName
			acct.TeamID = m.TeamID
		}
	}
	return st
}

// startSession signs the account in on this browser: a new random session id
// in the cookie, only its hash stored, and a fresh CSRF token. Any session the
// browser already had is ended first.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, accountID int64) error {
	if old := stateOf(r).session; old != nil {
		s.store.DeleteSession(old.IDHash, old.AccountID)
	}
	id, err := randomToken()
	if err != nil {
		return err
	}
	csrf, err := randomToken()
	if err != nil {
		return err
	}
	if err := s.store.CreateSession(hashToken(id), accountID, csrf, s.now()); err != nil {
		return err
	}
	setCookie(w, sessionCookie, id, int(sessionMax/time.Second))
	return nil
}

// anonCSRF returns the pre-sign-in CSRF token, setting its cookie when the
// browser has none.
func anonCSRF(w http.ResponseWriter, r *http.Request) (string, error) {
	if c, err := r.Cookie(csrfCookie); err == nil && len(c.Value) == 43 {
		return c.Value, nil
	}
	tok, err := randomToken()
	if err != nil {
		return "", err
	}
	setCookie(w, csrfCookie, tok, int((24 * time.Hour).Seconds()))
	return tok, nil
}

// PruneSessions deletes expired sessions. The console calls it hourly; a
// session past its time is refused at use whether or not it was pruned.
func (s *Server) PruneSessions() error {
	now := s.now()
	return s.store.DeleteExpiredSessions(now.Add(-sessionIdle), now.Add(-sessionMax))
}

func withState(r *http.Request, st *reqState) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxKey{}, st))
}
