package console

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// Token exchange (RFC 8693) for a gateway access token: Hatch's server
// hands in a person's access token that carries hatchyard:gateway, with
// resource=<a gateway's URL> (RFC 8707), and gets back a gateway access
// token (mcp_token.go) for that person on that gateway. The token exchange
// for the "Needs you" assistant (oauth_exchange.go) is the same grant
// type without resource.
//
// Deny by default: the client must be the one the person's token was
// issued to, the gateway must be one of the person's team's with sign-in
// on, and the grants are the role's ∩ the scope asked (hatchyard:gateway,
// or none, for all of them). The answer has no refresh token: Hatch asks
// again with the person's token. It lives at most 600 s, never past the
// person's token, membership or grant.

// gatewaySubject is the person behind an access token presented for a
// gateway token.
type gatewaySubject struct {
	AccountID int64
	Member    Membership
	// Until is the first of the subject token's end and its grant's last
	// day.
	Until time.Time
}

// gatewaySubjectFor checks access token subjectHash for clientID at now:
// known, not an assistant token, not revoked or expired, issued to
// clientID, its grant not past grantMax, with hatchyard:gateway, and its
// account a live member. A refusal is a grantDenied, or errScopeNotGranted
// for a token without the scope.
func (s *Store) gatewaySubjectFor(subjectHash, clientID string, now time.Time) (gatewaySubject, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return gatewaySubject{}, err
	}
	defer tx.Rollback()
	var scope, expires, act, grantClient, created string
	var accountID int64
	var revoked sql.NullString
	err = tx.QueryRow(`SELECT t.scope, t.expires_at, t.act, g.client_id, g.account_id, g.created_at, g.revoked_at
		FROM oauth_access_tokens t JOIN oauth_grants g ON g.id = t.grant_id WHERE t.token_hash = ?`, subjectHash).
		Scan(&scope, &expires, &act, &grantClient, &accountID, &created, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return gatewaySubject{}, grantDenied{"unknown"}
	}
	if err != nil {
		return gatewaySubject{}, err
	}
	until := parseTS(expires)
	if end := parseTS(created).Add(grantMax); end.Before(until) {
		until = end
	}
	switch {
	case act != "":
		return gatewaySubject{}, grantDenied{"chained"}
	case revoked.Valid:
		return gatewaySubject{}, grantDenied{"revoked"}
	case !now.Before(until):
		return gatewaySubject{}, grantDenied{"expired"}
	case grantClient != clientID:
		return gatewaySubject{}, grantDenied{"client"}
	}
	if !(accessView{Scope: scope}).hasScope(gateway.GatewayScope) {
		return gatewaySubject{}, errScopeNotGranted
	}
	_, m, err := liveMember(tx, accountID, now)
	if err != nil {
		return gatewaySubject{}, err
	}
	return gatewaySubject{AccountID: accountID, Member: m, Until: until}, nil
}

// gatewayExchangeClients are the registered apps that may get gateway
// tokens: ask for hatchyard:gateway at sign-in and exchange it with
// resource. Registered apps sign people in with no consent screen, so the
// list is fixed in code, like needsSources.
var gatewayExchangeClients = map[string]bool{"hatch": true}

// gatewayExchange is the token exchange with resource.
func (s *Server) gatewayExchange(w http.ResponseWriter, r *http.Request, client OAuthClient, form url.Values) {
	if !gatewayExchangeClients[client.ID] {
		writeOAuthError(w, http.StatusBadRequest, "unauthorized_client")
		return
	}
	subject, ok1 := oneParam(form, "subject_token")
	subjectType, ok2 := oneParam(form, "subject_token_type")
	rawScope, ok3 := oneParam(form, "scope")
	wanted, ok4 := oneParam(form, "requested_token_type")
	resource, ok5 := oneParam(form, "resource")
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || subject == "" || subjectType != tokenTypeAccess ||
		(wanted != "" && wanted != tokenTypeAccess) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	for _, k := range []string{"actor_token", "actor_token_type", "audience"} {
		if form.Has(k) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request")
			return
		}
	}
	audience := resourceAudience(resource)
	if audience == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target")
		return
	}
	ask, ok := parseGatewayScope(rawScope)
	if !ok {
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
	sub, err := s.store.gatewaySubjectFor(subjectHash, client.ID, now)
	var denied grantDenied
	switch {
	case errors.Is(err, errScopeNotGranted):
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope")
		return
	case errors.As(err, &denied):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
		return
	case err != nil:
		s.tokenFailed(w, r, "a gateway token could not be exchanged", err)
		return
	}
	gw, err := s.store.teamGatewayFor(sub.Member.TeamID, audience)
	if errors.Is(err, ErrNotFound) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target")
		return
	}
	if err != nil {
		s.tokenFailed(w, r, "a gateway token could not be exchanged", err)
		return
	}
	bundles, err := s.gatewayBundles(r.Context(), gw.Install)
	if err != nil {
		s.log.WarnContext(r.Context(), "a server's building blocks could not be read for a token exchange", "install", gw.Install.ID, "err", err)
		w.Header().Set("Retry-After", "60")
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	grants := ask.give(roleGrants(sub.Member.Role, bundles))
	if len(grants) == 0 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope")
		return
	}
	exp := now.Add(gatewayTokenLife)
	if sub.Until.Before(exp) {
		exp = sub.Until
	}
	if !sub.Member.Expires.IsZero() && sub.Member.Expires.Before(exp) {
		exp = sub.Member.Expires
	}
	tok, err := s.signGatewayToken(sub.AccountID, sub.Member, client.ID, gw, grants, now, exp)
	if err != nil {
		s.tokenFailed(w, r, "a gateway token could not be signed", err)
		return
	}
	s.auditGatewayToken(sub.AccountID, client.ID, gw, "exchange")
	b, err := json.Marshal(exchangeResponse{
		AccessToken:     tok,
		IssuedTokenType: tokenTypeAccess,
		TokenType:       "Bearer",
		ExpiresIn:       max(int64(exp.Sub(now).Seconds()), 1),
		Scope:           strings.Join(grants, " "),
	})
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}
