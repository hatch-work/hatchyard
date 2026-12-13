package console

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/oidc"
)

// Bearer calls from a client's server (spec §3, §4.2, §4.3): userinfo,
// GET /api/oauth/userinfo, and the workspace summary, GET /api/workspace
// (workspace_api.go). Both take an access token in the Authorization
// header and nowhere else, look it up by its hash and read the account,
// its membership and the client as they are now, so a person turned off,
// removed or demoted is refused at once.

var (
	// errBadToken is a missing, malformed, unknown, expired or revoked
	// access token, or one whose account or client is turned off: 401
	// invalid_token, which tells the client nothing more.
	errBadToken = errors.New("the access token is not valid")
	// errMembershipEnded is a good token whose person is no longer in the
	// team (a contributor's end date passed): 403 on /api/workspace.
	errMembershipEnded = errors.New("the membership has ended")
)

// accessView is what a good access token stands for, read now.
type accessView struct {
	Grant     grant
	Account   Account
	Member    Membership
	Scope     string
	TokenHash string
	// Act is actAssistant on a token made by token exchange for Hatch's
	// assistant (oauth_exchange.go), and "" on a person's own token.
	Act string
	// Parent is the hash of the person's token an assistant token was
	// exchanged from, "" for a person's own token.
	Parent string
	// ExpiresAt is when the token stops working.
	ExpiresAt time.Time
	// AppRole is the person's role on the app of an app's client, read
	// now (appAccess); "" for any other client.
	AppRole string
}

// actAssistant marks a token exchanged for the assistant.
const actAssistant = "assistant"

// assistant says whether the token is the assistant's, not a person's.
// Any act at all counts, so an unknown one is never taken for a person.
func (v accessView) assistant() bool { return v.Act != "" }

// hasScope says whether the token was granted scope.
func (v accessView) hasScope(scope string) bool {
	return slices.Contains(strings.Fields(v.Scope), scope)
}

// bearer is the access token of r: from the Authorization header only
// ("Bearer hya_…", one header, the scheme in any case). A token in the
// query or the body is refused even beside a good header, as a token in an address
// ends up in logs. The token is looked up by its SHA-256 (no token is
// compared byte by byte), then checked: not expired, its grant not
// revoked, its client on, its account on and still a member. A store
// error is returned as it is, and is a refusal too.
func (s *Server) bearer(r *http.Request) (accessView, error) {
	if r.URL.Query().Has("access_token") || bodyHasToken(r) {
		return accessView{}, errBadToken
	}
	h := r.Header.Values("Authorization")
	if len(h) != 1 {
		return accessView{}, errBadToken
	}
	scheme, tok, ok := strings.Cut(h[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || !strings.HasPrefix(tok, accessPrefix) || len(tok) > 200 {
		return accessView{}, errBadToken
	}
	v, err := s.store.AccessToken(hashToken(tok), s.now())
	if err != nil {
		return accessView{}, err
	}
	if _, ok := s.enabledClient(v.Grant.ClientID); !ok {
		return accessView{}, errBadToken
	}
	return v, nil
}

// bodyHasToken says whether r's body carries an access_token (RFC 6750
// §2.2), or cannot be read: a token there is refused like one in the
// query, never ignored. The body is already capped by sessionAndCSRF.
func bodyHasToken(r *http.Request) bool {
	if r.Body == nil || r.Body == http.NoBody {
		return false
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return true
	}
	if len(b) == 0 {
		return false
	}
	q, err := url.ParseQuery(string(b))
	return err != nil || q.Has("access_token")
}

// AccessToken is the access token whose hash is tokenHash, as it stands at
// now, read in one transaction: errBadToken when it is unknown or expired,
// its grant revoked, or its account gone or off; errMembershipEnded when
// its person is no longer a member. The client is the caller's to check.
func (s *Store) AccessToken(tokenHash string, now time.Time) (accessView, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return accessView{}, err
	}
	defer tx.Rollback()
	v := accessView{TokenHash: tokenHash}
	g := &v.Grant
	var expires, authTime, created, lastUsed string
	var revoked, parent sql.NullString
	err = tx.QueryRow(`SELECT t.scope, t.expires_at, t.act, t.parent_hash, g.id, g.client_id, g.account_id, g.scope, g.auth_time, g.created_at, g.last_used_at, g.revoked_at
		FROM oauth_access_tokens t JOIN oauth_grants g ON g.id = t.grant_id WHERE t.token_hash = ?`, tokenHash).
		Scan(&v.Scope, &expires, &v.Act, &parent, &g.ID, &g.ClientID, &g.AccountID, &g.Scope, &authTime, &created, &lastUsed, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return accessView{}, errBadToken
	}
	if err != nil {
		return accessView{}, err
	}
	if revoked.Valid || !now.Before(parseTS(expires)) {
		return accessView{}, errBadToken
	}
	v.ExpiresAt = parseTS(expires)
	// An exchanged token works only while the token it came from does: one
	// revoked, expired, or deleted with its grant or its person's sign-out
	// takes it along. An act with no parent is never good.
	if parent.Valid {
		var parentExpires string
		err := tx.QueryRow(`SELECT expires_at FROM oauth_access_tokens WHERE token_hash = ? AND grant_id = ? AND account_id = ? AND act = ''`,
			parent.String, g.ID, g.AccountID).Scan(&parentExpires)
		if errors.Is(err, sql.ErrNoRows) {
			return accessView{}, errBadToken
		}
		if err != nil {
			return accessView{}, err
		}
		if !now.Before(parseTS(parentExpires)) {
			return accessView{}, errBadToken
		}
		v.Parent = parent.String
	} else if v.Act != "" {
		return accessView{}, errBadToken
	}
	g.AuthTime, g.CreatedAt, g.LastUsedAt = parseTS(authTime), parseTS(created), parseTS(lastUsed)
	a, m, err := liveMember(tx, g.AccountID, now)
	var d grantDenied
	switch {
	case errors.As(err, &d) && d.Reason == "membership":
		return accessView{}, errMembershipEnded
	case errors.As(err, &d):
		return accessView{}, errBadToken
	case err != nil:
		return accessView{}, err
	}
	v.Account, v.Member = a, m
	// An app's client works only while the person is on the app's list.
	role, err := appRoleIn(tx, g.ClientID, m)
	if errors.As(err, &d) {
		return accessView{}, errBadToken
	}
	if err != nil {
		return accessView{}, err
	}
	v.AppRole = role
	return v, nil
}

// bearerFor answers a refused bearer call and reports false, or gives the
// token's view: 401 invalid_token for a bad token, 403 access_ended for an
// ended membership when ended is true (else 401 too), 500 for a store
// error.
func (s *Server) bearerFor(w http.ResponseWriter, r *http.Request, ended bool) (accessView, bool) {
	v, err := s.bearer(r)
	switch {
	case err == nil:
		return v, true
	case errors.Is(err, errMembershipEnded) && ended:
		writeAPIError(w, http.StatusForbidden, "access_ended")
	case errors.Is(err, errBadToken), errors.Is(err, errMembershipEnded):
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		writeAPIError(w, http.StatusUnauthorized, "invalid_token")
	default:
		s.log.ErrorContext(r.Context(), "an access token could not be checked", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "server_error")
	}
	return accessView{}, false
}

// userinfoClaims are a's claims for scope, the ID token's (userClaims)
// with sub.
func (s *Server) userinfoClaims(a Account, m Membership, scope string) oidc.UserClaims {
	c := s.userClaims(a, m, scope)
	c.Subject = subjectOf(a.ID)
	return c
}

// userinfo is GET /api/oauth/userinfo (OIDC Core §5.3): the same claims
// as the ID token for the granted scope, read now. Userinfo knows only
// invalid_token, so an ended membership is a 401 here.
func (s *Server) userinfo(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	v, ok := s.bearerFor(w, r, false)
	if !ok {
		return
	}
	if !v.hasScope("openid") {
		w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="openid"`)
		writeAPIError(w, http.StatusForbidden, "insufficient_scope")
		return
	}
	c := s.userinfoClaims(v.Account, v.Member, v.Scope)
	c.AppClaims = appClaims(v.Scope, v.AppRole)
	writeAPIJSON(w, c)
}

// writeAPIJSON answers v as JSON, never cached.
func writeAPIJSON(w http.ResponseWriter, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.Write(b)
}

// writeAPIError answers {"error":code} with status, never cached, and
// nothing more.
func writeAPIError(w http.ResponseWriter, status int, code string) {
	b, err := json.Marshal(struct {
		Error string `json:"error"`
	}{code})
	if err != nil {
		panic(err)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	w.Write(b)
}
