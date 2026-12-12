package console

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/oidc"
)

// Gateway access tokens, and the token endpoint for self-registered MCP
// clients.
//
// A gateway access token is a JWT (RFC 9068) signed with an "at-" key
// (mcp_keys.go): typ at+jwt, iss this console, aud the gateway's own URL
// (a string), sub the account id, client_id, team_id and install_id (JSON
// numbers; install_id is the gateway's mcp_gateways id), role, scope (the
// gateway grants), iat, nbf, exp (at most 600 s on) and jti. It is never
// stored or logged; only its issuance is audited, by ids.
//
// A self-registered client is public: it sends its client_id in the form
// and no Authorization header. It may use authorization_code (with its
// PKCE verifier) and refresh_token; each answer has a new access token and
// a new refresh token, and no ID token. resource, when sent, must name the
// grant's gateway. Revoking a refresh token ends the whole grant; an
// access token cannot be revoked and ends within 10 minutes.

// gatewayClaims are a gateway access token's claims.
type gatewayClaims struct {
	Iss       string `json:"iss"`
	Sub       string `json:"sub"`
	Aud       string `json:"aud"`
	ClientID  string `json:"client_id"`
	TeamID    int64  `json:"team_id"`
	InstallID int64  `json:"install_id"`
	Role      string `json:"role"`
	Scope     string `json:"scope"`
	Iat       int64  `json:"iat"`
	Nbf       int64  `json:"nbf"`
	Exp       int64  `json:"exp"`
	Jti       string `json:"jti"`
}

// signGatewayToken signs an access token for accountID as a member of m at
// clientID, for gateway gw, with grants, issued now and ending at exp.
// The code and refresh grants call it holding keyOps shared, inside their
// transaction; the token exchange calls it after its transaction, without.
func (s *Server) signGatewayToken(accountID int64, m Membership, clientID string, gw mcpGateway, grants []string, now, exp time.Time) (string, error) {
	jti := make([]byte, 16)
	if _, err := rand.Read(jti); err != nil {
		return "", err
	}
	return s.atKeys.Sign(gatewayClaims{
		Iss: s.publicURL, Sub: subjectOf(accountID), Aud: gw.Audience, ClientID: clientID,
		TeamID: m.TeamID, InstallID: gw.ID, Role: string(m.Role), Scope: strings.Join(grants, " "),
		Iat: now.Unix(), Nbf: now.Unix(), Exp: exp.Unix(), Jti: base64.RawURLEncoding.EncodeToString(jti),
	})
}

// mcpTokenResponse is a public client's token answer.
type mcpTokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
}

// publicClientForm reports whether r is a token or revoke request of a
// self-registered client: no Authorization header and a dyn- client_id in
// a form body. It parses the form.
func publicClientForm(r *http.Request) bool {
	if r.Header.Get("Authorization") != "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/x-www-form-urlencoded" || r.ParseForm() != nil {
		return false
	}
	id, ok := oneParam(r.PostForm, "client_id")
	return ok && strings.HasPrefix(id, dynPrefix)
}

// publicClient is the self-registered client a token or revoke request
// names, or false after answering invalid_client itself. Failures count
// against the address like wrong client secrets.
func (s *Server) publicClient(w http.ResponseWriter, r *http.Request) (mcpClient, bool) {
	ip, at := clientIP(r, s.proxyHops), s.now()
	if !s.tokenFails.reserve(ip, at) {
		w.Header().Set("Retry-After", "60")
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable")
		return mcpClient{}, false
	}
	id, _ := oneParam(r.PostForm, "client_id")
	var c mcpClient
	err := ErrNotFound
	// A public client has no secret; some send an empty one.
	if isDynClientID(id) && r.PostForm.Get("client_secret") == "" {
		c, err = s.store.mcpClient(id)
	}
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.tokenFails.release(ip, at)
			s.tokenFailed(w, r, "a self-registered client could not be read", err)
			return mcpClient{}, false
		}
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client")
		return mcpClient{}, false
	}
	s.tokenFails.release(ip, at)
	return c, true
}

// mcpTokenEndpoint is POST /api/oauth/token for a self-registered client.
func (s *Server) mcpTokenEndpoint(w http.ResponseWriter, r *http.Request) {
	c, ok := s.publicClient(w, r)
	if !ok {
		return
	}
	form := r.PostForm
	switch gt, ok := oneParam(form, "grant_type"); {
	case !ok || gt == "":
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
	case gt == "authorization_code":
		s.mcpCodeGrant(w, r, c, form)
	case gt == "refresh_token":
		s.mcpRefreshGrant(w, r, c, form)
	case gt == grantTokenExchange:
		writeOAuthError(w, http.StatusBadRequest, "unauthorized_client")
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type")
	}
}

// mcpSign is the signer a store exchange calls inside its transaction.
func (s *Server) mcpSign(clientID string, now time.Time) answerSigner {
	return func(v grantAnswer) (string, error) {
		return s.signGatewayToken(v.Grant.AccountID, v.Member, clientID, v.Gateway, v.Scope, now, v.Expires)
	}
}

func (s *Server) mcpCodeGrant(w http.ResponseWriter, r *http.Request, c mcpClient, form url.Values) {
	code, ok1 := oneParam(form, "code")
	redirect, ok2 := oneParam(form, "redirect_uri")
	verifier, ok3 := oneParam(form, "code_verifier")
	if !ok1 || !ok2 || !ok3 || code == "" || redirect == "" || verifier == "" || len(code) > maxPresentedToken {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	res, ok := oneParam(form, "resource")
	audience := resourceAudience(res)
	if !ok || (res != "" && audience == "") {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target")
		return
	}
	refresh := newToken(refreshPrefix)
	now := s.now()
	v, err := withKeyOps(s, func() (grantAnswer, error) {
		return s.store.exchangeMCPCode(hashToken(code), c.ID, redirect, audience,
			func(challenge string) bool { return oidc.VerifyPKCE(verifier, challenge) },
			hashToken(refresh), s.mcpSign(c.ID, now), now)
	})
	var denied grantDenied
	switch {
	case errors.As(err, &denied):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
		return
	case errors.Is(err, errWrongTarget):
		writeOAuthError(w, http.StatusBadRequest, "invalid_target")
		return
	case errors.Is(err, errGatewayNotReady):
		w.Header().Set("Retry-After", "60")
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	case err != nil:
		s.tokenFailed(w, r, "a code could not be exchanged", err)
		return
	}
	writeMCPTokens(w, v, refresh, now)
}

func (s *Server) mcpRefreshGrant(w http.ResponseWriter, r *http.Request, c mcpClient, form url.Values) {
	presented, ok := oneParam(form, "refresh_token")
	if !ok || presented == "" || len(presented) > maxPresentedToken {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	var asked *gatewayAsk
	if form.Has("scope") {
		raw, ok := oneParam(form, "scope")
		a, good := parseGatewayScope(raw)
		if !ok || !good {
			writeOAuthError(w, http.StatusBadRequest, "invalid_scope")
			return
		}
		asked = &a
	}
	if res, ok := oneParam(form, "resource"); !ok || (res != "" && resourceAudience(res) == "") {
		writeOAuthError(w, http.StatusBadRequest, "invalid_target")
		return
	}
	refresh := newToken(refreshPrefix)
	oldHash := hashToken(presented)
	sealed, err := s.sealer.raw().Seal([]byte(refresh), graceAAD(oldHash))
	if err != nil {
		s.tokenFailed(w, r, "a refresh could not be answered", err)
		return
	}
	now := s.now()
	wantAud := ""
	if res, _ := oneParam(form, "resource"); res != "" {
		wantAud = resourceAudience(res)
	}
	v, err := withKeyOps(s, func() (grantAnswer, error) {
		return s.store.refreshMCP(oldHash, c.ID, asked, hashToken(refresh), sealed, func(v grantAnswer) (string, error) {
			if wantAud != "" && wantAud != v.Gateway.Audience {
				return "", errWrongTarget
			}
			return s.mcpSign(c.ID, now)(v)
		}, now)
	})
	var denied grantDenied
	switch {
	case errors.As(err, &denied):
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
	case errors.Is(err, errScopeNotGranted):
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope")
	case errors.Is(err, errWrongTarget):
		writeOAuthError(w, http.StatusBadRequest, "invalid_target")
	case errors.Is(err, errGatewayNotReady):
		w.Header().Set("Retry-After", "60")
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
	case err != nil:
		s.tokenFailed(w, r, "a refresh token could not be used", err)
	case v.Replay != nil:
		// A repeat within the race window: the first answer's refresh
		// token, with a new access token.
		first, err := s.sealer.raw().Open(v.Replay, graceAAD(oldHash))
		if err != nil {
			s.tokenFailed(w, r, "a refresh's first answer could not be opened", ErrUnseal)
			return
		}
		writeMCPTokens(w, v, string(first), now)
	default:
		writeMCPTokens(w, v, refresh, now)
	}
}

// errWrongTarget is a refresh whose resource names another gateway than
// its grant's: refused, nothing changed.
var errWrongTarget = errors.New("the resource is not the grant's gateway")

func writeMCPTokens(w http.ResponseWriter, v grantAnswer, refresh string, now time.Time) {
	b, err := json.Marshal(mcpTokenResponse{
		AccessToken: v.Token, TokenType: "Bearer", ExpiresIn: max(int64(v.Expires.Sub(now).Seconds()), 1),
		RefreshToken: refresh, Scope: strings.Join(v.Scope, " "),
	})
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

// mcpRevokeEndpoint is POST /api/oauth/revoke for a self-registered
// client: its refresh token ends its grant. Anything else gets the same
// 200 and changes nothing.
func (s *Server) mcpRevokeEndpoint(w http.ResponseWriter, r *http.Request) {
	c, ok := s.publicClient(w, r)
	if !ok {
		return
	}
	tok, ok := oneParam(r.PostForm, "token")
	if !ok || tok == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if err := s.store.revokeMCPToken(hashToken(tok), c.ID, s.now()); err != nil {
		s.log.ErrorContext(r.Context(), "a token could not be revoked", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error")
		return
	}
	w.WriteHeader(http.StatusOK)
}

// auditGatewayToken records an access token issued outside a store
// transaction (token exchange), by ids only.
func (s *Server) auditGatewayToken(accountID int64, clientID string, gw mcpGateway, how string) {
	s.audit(accountID, "mcp_token_issued", "client "+clientID+" gateway "+strconv.FormatInt(gw.ID, 10)+" by "+how)
}
