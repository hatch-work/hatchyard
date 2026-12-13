package console

import (
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"time"

	"github.com/hatch-work/hatchyard/internal/oidckeys"
)

// The token endpoint, POST /api/oauth/token (spec §3.3): a client proves
// itself with HTTP Basic and exchanges a one-time code, or a refresh token,
// for an access token, a new refresh token and an ID token. And the revoke
// endpoint, POST /api/oauth/revoke (RFC 7009), where a client hands a token
// back. Errors are RFC 6749 §5.2 JSON that never say which check failed.

const (
	// accessPrefix and refreshPrefix start the two kinds of token, so a
	// leaked one is recognised for what it is.
	accessPrefix  = "hya_"
	refreshPrefix = "hyr_"
)

// tokenResponse is a successful token answer (RFC 6749 §5.1, OIDC Core
// §3.1.3.3).
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	Scope        string `json:"scope"`
}

// tokenEndpoint is POST /api/oauth/token. Every answer is no-store.
func (s *Server) tokenEndpoint(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	if publicClientForm(r) {
		// A self-registered MCP client: no secret (mcp_token.go).
		s.mcpTokenEndpoint(w, r)
		return
	}
	client, ok := s.clientForEndpoint(w, r)
	if !ok {
		return
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/x-www-form-urlencoded" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	// Only the body counts. One way to authenticate per request (RFC 6749
	// §2.3): a client_secret beside the Basic credentials is refused, and a
	// client_id, if sent, must be the authenticated client's.
	form := r.PostForm
	if id, ok := oneParam(form, "client_id"); !ok || form.Has("client_secret") || (id != "" && id != client.ID) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	switch gt, ok := oneParam(form, "grant_type"); {
	case !ok || gt == "":
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
	case isFirstPartyClientID(client.ID) && gt != "authorization_code" && gt != "refresh_token":
		// A server's front door and its apps sign people in and keep them
		// signed in; nothing else (door_client.go, appaccounts_signin.go).
		writeOAuthError(w, http.StatusBadRequest, "unauthorized_client")
	case gt == "authorization_code":
		s.codeGrant(w, r, client, form)
	case gt == "refresh_token":
		s.refreshGrant(w, r, client, form)
	case gt == grantTokenExchange:
		s.exchangeGrant(w, r, client, form)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type")
	}
}

// clientForEndpoint authenticates the client of a token or revoke request,
// or answers the refusal itself and reports false. Only failed client
// authentications count against the address (ruling Task 5 I1); there is
// no cap on calls whose client proved itself.
func (s *Server) clientForEndpoint(w http.ResponseWriter, r *http.Request) (OAuthClient, bool) {
	ip, at := clientIP(r, s.proxyHops), s.now()
	reserved := s.tokenFails.reserve(ip, at)
	client, err := s.authenticateClient(r)
	if reserved && !errors.Is(err, errClientAuth) {
		s.tokenFails.release(ip, at)
	}
	if errors.Is(err, errClientAuth) {
		if !reserved {
			w.Header().Set("Retry-After", "60")
			writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable")
			return OAuthClient{}, false
		}
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client")
		return OAuthClient{}, false
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "a client request could not be answered", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error")
		return OAuthClient{}, false
	}
	return client, true
}

// codeGrant is grant_type=authorization_code.
func (s *Server) codeGrant(w http.ResponseWriter, r *http.Request, client OAuthClient, form url.Values) {
	code, ok1 := oneParam(form, "code")
	redirect, ok2 := oneParam(form, "redirect_uri")
	verifier, ok3 := oneParam(form, "code_verifier")
	// Only an app's client may come without a verifier, for a code asked
	// for without PKCE; the exchange checks the two match.
	if !ok1 || !ok2 || !ok3 || code == "" || redirect == "" || (verifier == "" && !isAppClientID(client.ID)) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	access, refresh := newToken(accessPrefix), newToken(refreshPrefix)
	now := s.now()
	// keyOps before the store: the exchange signs inside its transaction
	// (lock order, RotateSigningKeys).
	v, err := withKeyOps(s, func() (grantView, error) {
		return s.store.ExchangeCode(hashToken(code), client.ID, redirect,
			func(challenge string) bool { return pkceMatches(client.ID, verifier, challenge) },
			issued{AccessHash: hashToken(access), RefreshHash: hashToken(refresh)},
			func(v grantView) (string, error) {
				return s.idToken(v.Grant, v.Account, v.Member, v.AppRole, client.ID, v.Nonce, now)
			}, now)
	})
	var denied grantDenied
	if errors.As(err, &denied) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	if err != nil {
		s.tokenFailed(w, r, "a code could not be exchanged", err)
		return
	}
	writeTokens(w, tokenResponse{
		AccessToken:  access,
		TokenType:    "Bearer",
		ExpiresIn:    max(int64(v.AccessExpires.Sub(now).Seconds()), 1),
		RefreshToken: refresh,
		IDToken:      v.IDToken,
		Scope:        v.Grant.Scope,
	})
}

// withKeyOps runs f, a store call that signs an ID token inside its
// transaction, holding s.keyOps shared (lock order, RotateSigningKeys).
func withKeyOps[T any](s *Server, f func() (T, error)) (T, error) {
	s.keyOps.RLock()
	defer s.keyOps.RUnlock()
	return f()
}

// tokenFailed answers a store or signing error: 503 while the signing key
// is being replaced, else 500. Nothing was stored, so nothing is revoked
// and the client may try again.
func (s *Server) tokenFailed(w http.ResponseWriter, r *http.Request, what string, err error) {
	if errors.Is(err, oidckeys.ErrCompromised) {
		w.Header().Set("Retry-After", "60")
		writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	s.log.ErrorContext(r.Context(), what, "err", err)
	writeOAuthError(w, http.StatusInternalServerError, "server_error")
}

// refreshGrant is grant_type=refresh_token (spec §4.5): a new access
// token, a new refresh token and a new ID token with the claims as they
// are now. Inside the grace window a repeat gets the first answer's pair.
//
// A scope parameter may name the grant's scope again or a narrower one
// (RFC 6749 §6), in any order and with any spacing; the new access token
// and ID token then carry only that scope, while the grant keeps its own
// for later refreshes. A scope the grant does not hold is invalid_scope,
// and so is one without openid, since every answer carries an ID token.
func (s *Server) refreshGrant(w http.ResponseWriter, r *http.Request, client OAuthClient, form url.Values) {
	presented, ok := oneParam(form, "refresh_token")
	if !ok || presented == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	asked := "" // the grant's own scope
	if form.Has("scope") {
		raw, ok := oneParam(form, "scope")
		if !ok {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		if asked, ok = grantedScope(raw); !ok {
			writeOAuthError(w, http.StatusBadRequest, "invalid_scope")
			return
		}
	}
	now := s.now()
	oldHash := hashToken(presented)
	pair := tokenPair{Access: newToken(accessPrefix), Refresh: newToken(refreshPrefix), AccessExpires: now.Add(accessLife), Scope: asked}
	sealed, err := s.sealPair(oldHash, pair)
	if err != nil {
		s.tokenFailed(w, r, "a refresh could not be answered", err)
		return
	}
	// keyOps before the store, as in codeGrant.
	res, err := withKeyOps(s, func() (refreshResult, error) {
		return s.store.RefreshGrant(oldHash, client.ID, asked, issued{AccessHash: hashToken(pair.Access), RefreshHash: hashToken(pair.Refresh)}, sealed,
			func(v grantView) (string, error) {
				return s.idToken(v.Grant, v.Account, v.Member, v.AppRole, client.ID, "", now)
			}, now)
	})
	var denied grantDenied
	if errors.As(err, &denied) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	if errors.Is(err, errScopeNotGranted) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_scope")
		return
	}
	if err != nil {
		s.tokenFailed(w, r, "a refresh token could not be used", err)
		return
	}
	v := res.View
	if res.Replay != nil {
		if pair, err = s.openPair(oldHash, res.Replay); err != nil {
			s.tokenFailed(w, r, "a refresh's first answer could not be opened", err)
			return
		}
		// The repeat must ask what the first answer was given: its access
		// token was stored with that scope. Nothing was changed.
		if pair.Scope != asked {
			writeOAuthError(w, http.StatusBadRequest, "invalid_scope")
			return
		}
	}
	// The access token stops at the first of its own time, the end of the
	// membership and the grant's last day, as stored.
	expires := pair.AccessExpires
	if v.AccessExpires.Before(expires) {
		expires = v.AccessExpires
	}
	writeTokens(w, tokenResponse{
		AccessToken:  pair.Access,
		TokenType:    "Bearer",
		ExpiresIn:    max(int64(expires.Sub(now).Seconds()), 1),
		RefreshToken: pair.Refresh,
		IDToken:      v.IDToken,
		Scope:        v.Grant.Scope,
	})
}

// tokenPair is a refresh's answer, kept sealed for the grace window so a
// repeat gets the same tokens.
type tokenPair struct {
	Access, Refresh string
	AccessExpires   time.Time
	// Scope is the scope the refresh asked for, as grantedScope gives it,
	// or "" for none (the grant's own).
	Scope string `json:",omitempty"`
}

// graceAAD binds a sealed pair to the refresh token it answered, so a pair
// copied onto another row does not open.
func graceAAD(oldHash string) []byte { return []byte("oidc-grace:" + oldHash) }

// sealPair seals p under the master key for the refresh token oldHash.
func (s *Server) sealPair(oldHash string, p tokenPair) ([]byte, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return s.sealer.raw().Seal(b, graceAAD(oldHash))
}

// openPair opens a pair sealPair sealed for oldHash.
func (s *Server) openPair(oldHash string, b []byte) (tokenPair, error) {
	pt, err := s.sealer.raw().Open(b, graceAAD(oldHash))
	if err != nil {
		return tokenPair{}, ErrUnseal
	}
	var p tokenPair
	if err := json.Unmarshal(pt, &p); err != nil {
		return tokenPair{}, err
	}
	return p, nil
}

// revokeEndpoint is POST /api/oauth/revoke (RFC 7009): a client hands back
// one of its own tokens. A refresh token ends its whole grant; an access
// token ends alone. Unknown tokens and other clients' tokens get the same
// 200 and change nothing, so the answer tells nobody whose a token is.
func (s *Server) revokeEndpoint(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	if publicClientForm(r) {
		s.mcpRevokeEndpoint(w, r)
		return
	}
	client, ok := s.clientForEndpoint(w, r)
	if !ok {
		return
	}
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/x-www-form-urlencoded" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	form := r.PostForm
	tok, ok := oneParam(form, "token")
	if id, idOK := oneParam(form, "client_id"); !ok || tok == "" || !idOK || form.Has("client_secret") || (id != "" && id != client.ID) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	// token_type_hint is only a hint (RFC 7009 §2.1): both kinds are looked
	// up whatever it says.
	if err := s.store.RevokeClientToken(hashToken(tok), client.ID, s.now()); err != nil {
		s.log.ErrorContext(r.Context(), "a token could not be revoked", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error")
		return
	}
	w.WriteHeader(http.StatusOK)
}

// newToken is prefix and 32 random bytes, base64url.
func newToken(prefix string) string {
	t, err := randomToken()
	if err != nil {
		panic(err)
	}
	return prefix + t
}

func writeTokens(w http.ResponseWriter, t tokenResponse) {
	b, err := json.Marshal(t)
	if err != nil {
		panic(err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

// writeOAuthError answers {"error":code} with status, and nothing more: no
// description, never anything from the request. invalid_client names the
// Basic scheme the client must use (RFC 6749 §5.2).
func writeOAuthError(w http.ResponseWriter, status int, code string) {
	b, err := json.Marshal(struct {
		Error string `json:"error"`
	}{code})
	if err != nil {
		panic(err)
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	if code == "invalid_client" {
		h.Set("WWW-Authenticate", `Basic realm="hatchyard"`)
	}
	w.WriteHeader(status)
	w.Write(b)
}
