package console

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"mime/multipart"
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
	// viewAs is set while a site admin views account read only
	// (viewas.go): account and member are then the customer's.
	viewAs *viewAsState
	// upload is an upload's multipart body after its csrf part, which
	// sessionAndCSRF checked (sites_upload.go).
	upload *multipart.Reader
}

type ctxKey struct{}

func stateOf(r *http.Request) *reqState {
	if st, ok := r.Context().Value(ctxKey{}).(*reqState); ok {
		return st
	}
	return &reqState{}
}

// loadSession finds the request's live session and its account, through
// the Strict session cookie only (browserSession is the one other way). An
// unknown session id clears its cookie.
func (s *Server) loadSession(w http.ResponseWriter, r *http.Request) *reqState {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return &reqState{}
	}
	se, err := s.store.SessionByHash(hashToken(c.Value))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			setCookie(w, sessionCookie, "", -1)
		}
		return &reqState{}
	}
	return s.stateForSession(w, r, se)
}

// stateForSession checks a session found by either cookie. An expired
// session is deleted and both its cookies cleared; a disabled account
// counts as signed out. Activity moves the idle timeout forward; a passive
// request (passive) does not.
func (s *Server) stateForSession(w http.ResponseWriter, r *http.Request, se Session) *reqState {
	st := &reqState{}
	now := s.now()
	if now.Sub(se.LastSeenAt) > sessionIdle || now.Sub(se.CreatedAt) > sessionMax {
		s.store.DeleteSession(se.IDHash, se.AccountID)
		s.endBrowserSession(w)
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
	if se.ViewAs != 0 {
		s.viewOf(st, &se, now)
		if st.viewAs != nil {
			return st
		}
	}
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
// in the Strict cookie and a second random value in the Lax sign-in cookie
// (oauth_sso.go), only their hashes stored, and a fresh CSRF token.
// returnClient is the sign-in client to go back to after Choose a plan, or
// "". Any session the browser already had, found by either cookie, is ended
// first, so both cookies change whenever the session does.
func (s *Server) startSession(w http.ResponseWriter, r *http.Request, accountID int64, returnClient string) error {
	_, err := s.startSessionHash(w, r, accountID, returnClient)
	return err
}

// startSessionHash is startSession, returning the new session's id hash.
func (s *Server) startSessionHash(w http.ResponseWriter, r *http.Request, accountID int64, returnClient string) (string, error) {
	if old := stateOf(r).session; old != nil {
		s.store.DeleteSession(old.IDHash, old.AccountID)
	}
	if c, err := r.Cookie(ssoCookie); err == nil && len(c.Value) == 43 {
		if old, err := s.store.SessionBySSO(hashToken(c.Value)); err == nil {
			s.store.DeleteSession(old.IDHash, old.AccountID)
		}
	}
	id, err := randomToken()
	if err != nil {
		return "", err
	}
	sso, err := randomToken()
	if err != nil {
		return "", err
	}
	csrf, err := randomToken()
	if err != nil {
		return "", err
	}
	if err := s.store.CreateSession(NewSession{
		IDHash: hashToken(id), SSOHash: hashToken(sso), CSRF: csrf,
		ReturnClient: returnClient, AccountID: accountID, At: s.now(),
	}); err != nil {
		return "", err
	}
	maxAge := int(sessionMax / time.Second)
	setCookie(w, sessionCookie, id, maxAge)
	setLaxCookie(w, ssoCookie, sso, maxAge)
	return hashToken(id), nil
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

// PruneSessions deletes expired sessions, ends read-only views of an
// account past their 30 minutes (viewas.go), drops server readings past
// their time (fleet_metrics.go), and deletes expired pending app sign-ins,
// app sign-in codes a day past their time (codeKeep), expired app access
// tokens, app grants that are dead (DeleteDeadGrants) and password reset
// links past their hour. The console
// calls it hourly; each is refused at use past its time whether or not it
// was pruned.
func (s *Server) PruneSessions() error {
	now := s.now()
	// Views past their time end first, with why, before their sessions go.
	if err := s.endExpiredViews(now); err != nil {
		return err
	}
	if err := s.store.DeleteExpiredSessions(now.Add(-sessionIdle), now.Add(-sessionMax)); err != nil {
		return err
	}
	if err := s.store.DeleteExpiredOAuth(now); err != nil {
		return err
	}
	if err := s.store.DeleteExpiredPasswordResets(now); err != nil {
		return err
	}
	if err := s.store.pruneOps(now); err != nil {
		return err
	}
	if err := s.store.pruneMetrics(now); err != nil {
		return err
	}
	return s.store.DeleteDeadGrants(now)
}

// PruneAuthRequests deletes expired pending app sign-ins and the sealed
// token pairs of refresh grace windows that have passed. The console calls
// it every minute, so rows anyone can make by opening /oauth/authorize do
// not wait an hour to go, and a grace pair is kept at most a minute past
// its 30 seconds.
func (s *Server) PruneAuthRequests() error {
	now := s.now()
	if err := s.store.DeleteExpiredAuthRequests(now); err != nil {
		return err
	}
	return s.store.ClearExpiredGrace(now)
}

func withState(r *http.Request, st *reqState) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), ctxKey{}, st))
}
