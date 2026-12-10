package console

import (
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"

	"github.com/hatch-work/hatchyard/internal/oidc"
	"github.com/hatch-work/hatchyard/internal/oidckeys"
)

// The token endpoint, POST /api/oauth/token (spec §3.3): a client proves
// itself with HTTP Basic and exchanges a one-time code for an access
// token, a refresh token and an ID token. Errors are RFC 6749 §5.2 JSON
// that never say which check failed.

const (
	// tokenPerAddrPerMinute is how many token calls one address may make in
	// a minute, counted before the client is checked, so one address cannot
	// make the console look up clients and write audit lines without end.
	// Hosted Hatch sends every user's calls from its own address, so this is
	// far above what it needs; there is no per-client cap (ruling S2).
	tokenPerAddrPerMinute = 600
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
	if !s.tokenCalls.take(clientIP(r, s.proxyHops), s.now()) {
		h.Set("Retry-After", "60")
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable")
		return
	}
	client, err := s.authenticateClient(r)
	if errors.Is(err, errClientAuth) {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client")
		return
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "a token request could not be answered", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error")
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
	case gt == "authorization_code":
		s.codeGrant(w, r, client, form)
	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type")
	}
}

// codeGrant is grant_type=authorization_code.
func (s *Server) codeGrant(w http.ResponseWriter, r *http.Request, client OAuthClient, form url.Values) {
	code, ok1 := oneParam(form, "code")
	redirect, ok2 := oneParam(form, "redirect_uri")
	verifier, ok3 := oneParam(form, "code_verifier")
	if !ok1 || !ok2 || !ok3 || code == "" || redirect == "" || verifier == "" {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	access, refresh := newToken(accessPrefix), newToken(refreshPrefix)
	now := s.now()
	v, err := s.store.ExchangeCode(hashToken(code), client.ID, redirect,
		func(challenge string) bool { return oidc.VerifyPKCE(verifier, challenge) },
		issued{AccessHash: hashToken(access), RefreshHash: hashToken(refresh)}, now)
	var denied grantDenied
	if errors.As(err, &denied) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
		return
	}
	if err != nil {
		s.log.ErrorContext(r.Context(), "a code could not be exchanged", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error")
		return
	}
	id, err := s.idToken(v.Grant, v.Account, v.Member, client.ID, v.Nonce, now)
	if err != nil {
		// The tokens just stored must not outlive an answer that never went.
		if rerr := s.store.RevokeGrant(v.Grant.ID, now); rerr != nil {
			s.log.ErrorContext(r.Context(), "a grant could not be revoked after its ID token failed", "err", rerr)
		}
		if errors.Is(err, oidckeys.ErrCompromised) {
			w.Header().Set("Retry-After", "60")
			writeOAuthError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
			return
		}
		s.log.ErrorContext(r.Context(), "an ID token could not be signed", "err", err)
		writeOAuthError(w, http.StatusInternalServerError, "server_error")
		return
	}
	writeTokens(w, tokenResponse{
		AccessToken:  access,
		TokenType:    "Bearer",
		ExpiresIn:    max(int64(v.AccessExpires.Sub(now).Seconds()), 1),
		RefreshToken: refresh,
		IDToken:      id,
		Scope:        v.Grant.Scope,
	})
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
