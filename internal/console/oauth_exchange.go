package console

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Token exchange (RFC 8693) for Hatch's assistant: Hatch's server hands in
// a person's access token that carries hatchyard:needs and gets back a
// short token for the same person and team that can only do what the
// assistant may in the "Needs you" queue (needs_api.go). The person's own
// token never has to reach the assistant's tools.
//
// Deny by default: the client must be the one the person's token was
// issued to, the only scope it may ask for is hatchyard:needs.assist, the
// answer has no refresh token, no ID token and no other scope, and an
// assistant token is never exchanged again. The new token lives at most
// assistantLife, never past the person's token, membership or grant, and
// stops working as soon as the person's token does.

const (
	grantTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	tokenTypeAccess    = "urn:ietf:params:oauth:token-type:access_token"
	assistantLife      = 10 * time.Minute
	exchangesPerMinute = 30
	scopeNeeds         = "hatchyard:needs"
	scopeNeedsAssist   = "hatchyard:needs.assist"
	maxPresentedToken  = 200
)

// exchangeResponse is a successful token exchange answer (RFC 8693 §2.2.1).
type exchangeResponse struct {
	AccessToken     string `json:"access_token"`
	IssuedTokenType string `json:"issued_token_type"`
	TokenType       string `json:"token_type"`
	ExpiresIn       int64  `json:"expires_in"`
	Scope           string `json:"scope"`
}

// exchangeGrant is grant_type=urn:ietf:params:oauth:grant-type:token-exchange.
func (s *Server) exchangeGrant(w http.ResponseWriter, r *http.Request, client OAuthClient, form url.Values) {
	if form.Has("resource") {
		// A gateway access token for the person (mcp_exchange.go).
		s.gatewayExchange(w, r, client, form)
		return
	}
	subject, ok1 := oneParam(form, "subject_token")
	subjectType, ok2 := oneParam(form, "subject_token_type")
	scope, ok3 := oneParam(form, "scope")
	wanted, ok4 := oneParam(form, "requested_token_type")
	if !ok1 || !ok2 || !ok3 || !ok4 || subject == "" || subjectType != tokenTypeAccess ||
		(wanted != "" && wanted != tokenTypeAccess) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	// No delegation chains, audiences or resources: those parameters are
	// refused, never ignored.
	for _, k := range []string{"actor_token", "actor_token_type", "audience", "resource"} {
		if form.Has(k) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request")
			return
		}
	}
	if strings.TrimSpace(scope) != scopeNeedsAssist {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope")
		return
	}
	if !strings.HasPrefix(subject, accessPrefix) || len(subject) > maxPresentedToken {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	subjectHash := hashToken(subject)
	now := s.now()
	if !s.exchanges.take(subjectHash, now) {
		w.Header().Set("Retry-After", "60")
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable")
		return
	}
	tok := newToken(accessPrefix)
	expires, err := s.store.ExchangeAccess(subjectHash, client.ID, hashToken(tok), now)
	var denied grantDenied
	switch {
	case errors.Is(err, errScopeNotGranted):
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope")
		return
	case errors.As(err, &denied):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
		return
	case err != nil:
		s.tokenFailed(w, r, "a token could not be exchanged", err)
		return
	}
	b, err := json.Marshal(exchangeResponse{
		AccessToken:     tok,
		IssuedTokenType: tokenTypeAccess,
		TokenType:       "Bearer",
		ExpiresIn:       max(int64(expires.Sub(now).Seconds()), 1),
		Scope:           scopeNeedsAssist,
	})
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

// ExchangeAccess stores an assistant token, newHash, made from the person's
// access token subjectHash for clientID, and returns when it expires. In
// one transaction, deny by default:
//
//   - unknown, expired or revoked subject token: "unknown", "expired" or
//     "revoked"; an assistant token as subject: "chained";
//   - a subject issued to another client: "client";
//   - an account that is off or gone, or a membership that has ended:
//     "account" or "membership";
//   - a subject without hatchyard:needs: errScopeNotGranted.
//
// The new token has the subject's grant and account, scope
// hatchyard:needs.assist only, act "assistant", and the subject as its
// parent. It expires at the first of assistantLife from now, the subject's
// own end, the membership's end and the grant's last day.
func (s *Store) ExchangeAccess(subjectHash, clientID, newHash string, now time.Time) (time.Time, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return time.Time{}, err
	}
	defer tx.Rollback()
	var g grant
	var scope, expires, act, created string
	var revoked sql.NullString
	err = tx.QueryRow(`SELECT t.scope, t.expires_at, t.act, g.id, g.client_id, g.account_id, g.created_at, g.revoked_at
		FROM oauth_access_tokens t JOIN oauth_grants g ON g.id = t.grant_id WHERE t.token_hash = ?`, subjectHash).
		Scan(&scope, &expires, &act, &g.ID, &g.ClientID, &g.AccountID, &created, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, grantDenied{"unknown"}
	}
	if err != nil {
		return time.Time{}, err
	}
	g.CreatedAt = parseTS(created)
	subjectExpires := parseTS(expires)
	switch {
	case act != "":
		return time.Time{}, grantDenied{"chained"}
	case revoked.Valid:
		return time.Time{}, grantDenied{"revoked"}
	case !now.Before(subjectExpires):
		return time.Time{}, grantDenied{"expired"}
	case g.ClientID != clientID:
		return time.Time{}, grantDenied{"client"}
	case !now.Before(g.CreatedAt.Add(grantMax)):
		return time.Time{}, grantDenied{"age"}
	}
	if !(accessView{Scope: scope}).hasScope(scopeNeeds) {
		return time.Time{}, errScopeNotGranted
	}
	_, m, err := liveMember(tx, g.AccountID, now)
	if err != nil {
		return time.Time{}, err
	}
	exp := now.Add(assistantLife)
	if subjectExpires.Before(exp) {
		exp = subjectExpires
	}
	if limit := accessExpires(g, m, now); limit.Before(exp) {
		exp = limit
	}
	if _, err := tx.Exec(`INSERT INTO oauth_access_tokens (token_hash, grant_id, account_id, scope, expires_at, act, parent_hash) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		newHash, g.ID, g.AccountID, scopeNeedsAssist, ts(exp), actAssistant, subjectHash); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, err
	}
	return exp, nil
}
