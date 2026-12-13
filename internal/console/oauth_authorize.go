package console

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/oidc"
)

// App sign-in (spec §3.2): GET /oauth/authorize checks an app's request,
// stores it for this browser and sends the person to sign in if they need
// to; GET /oauth/continue finishes it with a one-time code sent back to the
// app. Only first-party apps are registered, so there is no consent screen.

// authzCookie binds a pending authorize request to the browser that
// started it: a random value, its hash the request's key. It is Lax, so it
// comes back when the app sends the browser here.
const authzCookie = "__Host-hy_authz"

const (
	// maxState and maxNonce bound the client's values, which go back to it
	// unchanged.
	maxState = 512
	maxNonce = 512
	// minState is the shortest state accepted: a client's state must be
	// random enough to bind the answer to its own browser.
	minState = 8
	// authorizePerMinute is how many authorize requests one address may make
	// in a minute. Each can store a 15-minute row, so a stranger must not be
	// able to make them without end; 30 is far above what a person signing in
	// (or a few people behind one office address) ever needs.
	authorizePerMinute = 30
	// continuePath is where a pending request is finished.
	continuePath = "/oauth/continue"
	// signInToContinue is the sign-in page that goes on to continuePath.
	signInToContinue = "/signin?next=%2Foauth%2Fcontinue"
)

// The pages an app sign-in can end on. None names the app's address
// unless it was checked against the client's registered ones.
const (
	linkNotRight    = "This sign-in link is not right. Go back to the app and try again."
	signInSpent     = "This sign-in has expired or was already used. Go back to the app and try again."
	teamAccessEnded = "Your access to this team has ended. Ask a team admin to invite you again."
	doorOtherTeam   = "This app belongs to another team, so you can't open it. Ask a team admin of that team to invite you."
	appNotListed    = "You are not on this app's list of people, so you can't sign in to it. Ask a team admin to add you to the app."
)

// knownScopes are the scopes the provider grants, in the order a granted
// scope is stored. scopeNeeds is the "Needs you" queue (needs_api.go);
// scopeNeedsAssist is not here, as only token exchange grants it.
var knownScopes = []string{"openid", "email", "profile", "hatchyard:team", scopeNeeds, gateway.GatewayScope, scopeApp}

// oneParam is parameter k of q and whether it was given at most once (OAuth
// refuses a repeated parameter).
func oneParam(q url.Values, k string) (string, bool) {
	switch vs := q[k]; len(vs) {
	case 0:
		return "", true
	case 1:
		return vs[0], true
	}
	return "", false
}

// visibleASCII reports whether v is min to max bytes of printable ASCII
// without spaces (0x21 to 0x7e).
func visibleASCII(v string, min, max int) bool {
	if len(v) < min || len(v) > max {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x21 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// grantedScope is the requested scope with duplicates dropped, in the
// fixed order, or false when it lacks openid or names a scope the provider
// does not know.
func grantedScope(raw string) (string, bool) {
	asked := strings.Fields(raw)
	for _, s := range asked {
		if !slices.Contains(knownScopes, s) {
			return "", false
		}
	}
	if !slices.Contains(asked, "openid") {
		return "", false
	}
	var out []string
	for _, s := range knownScopes {
		if slices.Contains(asked, s) {
			out = append(out, s)
		}
	}
	return strings.Join(out, " "), true
}

// promptOf is the stored prompt: "none", "login" or "". Discovery
// advertises none and login. consent and select_account are accepted and
// ignored (ruling S13: first-party clients have no consent screen and an
// account per browser); none with anything else, or any other value such
// as create, is refused (OpenID Connect Core §3.1.2.1).
func promptOf(raw string) (string, bool) {
	vals := strings.Fields(raw)
	out := ""
	for _, v := range vals {
		switch v {
		case "none":
			if len(vals) > 1 {
				return "", false
			}
			out = "none"
		case "login":
			out = "login"
		case "consent", "select_account":
		default:
			return "", false
		}
	}
	return out, true
}

// checkAuthorize checks the rest of an authorize request whose client and
// redirect address are already good, in spec §3.2's order, filling in req.
// It returns the OAuth error code to send back, or "".
func checkAuthorize(q url.Values, req *authRequest) string {
	switch rt, ok := oneParam(q, "response_type"); {
	case !ok || rt == "":
		return "invalid_request"
	case rt != "code":
		return "unsupported_response_type"
	}
	challenge, ok1 := oneParam(q, "code_challenge")
	method, ok2 := oneParam(q, "code_challenge_method")
	// An app's client proves itself with its secret and has exact redirect
	// addresses, so it may leave PKCE out when it sends a nonce instead
	// (appaccounts_signin.go). Every other client must use PKCE.
	noPKCE := ok1 && ok2 && challenge == "" && method == "" && isAppClientID(req.ClientID)
	if !noPKCE && (!ok1 || !ok2 || method != "S256" || !oidc.ValidChallenge(challenge)) {
		return "invalid_request"
	}
	req.CodeChallenge = challenge
	if state, ok := oneParam(q, "state"); !ok || !visibleASCII(state, minState, maxState) {
		return "invalid_request"
	}
	nonce, ok := oneParam(q, "nonce")
	if !ok || !visibleASCII(nonce, 0, maxNonce) {
		return "invalid_request"
	}
	if noPKCE && nonce == "" {
		return "invalid_request"
	}
	req.Nonce = nonce
	rawScope, ok := oneParam(q, "scope")
	if !ok {
		return "invalid_request"
	}
	scope, ok := grantedScope(rawScope)
	if !ok {
		return "invalid_scope"
	}
	req.Scope = scope
	// Registered apps have no consent screen, so only the apps listed in
	// gatewayExchangeClients may ask for gateway tokens (mcp_exchange.go).
	if slices.Contains(strings.Fields(scope), gateway.GatewayScope) && !gatewayExchangeClients[req.ClientID] {
		return "invalid_scope"
	}
	// A server's front door asks only who the person is (door_client.go).
	if isDoorClientID(req.ClientID) && !doorScopeOK(scope) {
		return "invalid_scope"
	}
	// An app's client asks who the person is and their role on the app,
	// nothing more; no other client gets an app role.
	if isAppClientID(req.ClientID) {
		if !appScopeOK(scope) {
			return "invalid_scope"
		}
	} else if slices.Contains(strings.Fields(scope), scopeApp) {
		return "invalid_scope"
	}
	if q.Has("request") {
		return "request_not_supported"
	}
	if q.Has("request_uri") {
		return "request_uri_not_supported"
	}
	// Gateway tokens go to self-registered MCP clients only; an app
	// registered here gets them by token exchange.
	if q.Has("resource") {
		return "invalid_target"
	}
	if mode, ok := oneParam(q, "response_mode"); !ok || (mode != "" && mode != "query") {
		return "invalid_request"
	}
	rawPrompt, ok := oneParam(q, "prompt")
	if !ok {
		return "invalid_request"
	}
	prompt, ok := promptOf(rawPrompt)
	if !ok {
		return "invalid_request"
	}
	req.Prompt = prompt
	// login_hint, max_age, ui_locales and display are ignored.
	return ""
}

// oauthAuthorize is GET /oauth/authorize. Until the client and its
// redirect address are known good it only ever shows a page: nothing taken
// from the request is redirected to.
func (s *Server) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.signInRequestAllowed(w, r) {
		return
	}
	q := r.URL.Query()
	clientID, ok1 := oneParam(q, "client_id")
	if ok1 && isDynClientID(clientID) {
		// A self-registered MCP client (mcp_authorize.go).
		s.mcpAuthorize(w, r, q, clientID)
		return
	}
	redirect, ok2 := oneParam(q, "redirect_uri")
	var client OAuthClient
	found := false
	if ok1 && ok2 && slugRE.MatchString(clientID) {
		client, found = s.enabledClient(clientID)
	}
	if !found || !client.redirectAllowed(redirect) {
		s.render(w, http.StatusBadRequest, "oauth", page{Title: "Sign-in link not right", Message: linkNotRight})
		return
	}
	now := s.now()
	req := authRequest{ClientID: client.ID, RedirectURI: redirect, CreatedAt: now, ExpiresAt: now.Add(authRequestLife)}
	// The state goes back with an error too, when it is one safe value.
	if state, ok := oneParam(q, "state"); ok && visibleASCII(state, 1, maxState) {
		req.State = state
	}
	if code := checkAuthorize(q, &req); code != "" {
		s.authorizeError(w, r, req, code)
		return
	}
	st := s.browserSession(w, r)
	id, err := randomToken()
	if err != nil {
		panic(err)
	}
	req.IDHash = hashToken(id)
	if req.Prompt == "none" {
		// No page may be shown: signed in, the code at once; else an error.
		// The browser's own pending request, if any, is left alone.
		if st.session == nil {
			s.authorizeError(w, r, req, "login_required")
			return
		}
		if err := s.store.PutAuthRequest("", req); err != nil {
			panic(err)
		}
		s.finishSignIn(w, r, st, req, client, false)
		return
	}
	// A browser has one pending request: this one replaces the last.
	replace := ""
	if c, err := r.Cookie(authzCookie); err == nil && len(c.Value) == 43 {
		replace = hashToken(c.Value)
	}
	if err := s.store.PutAuthRequest(replace, req); err != nil {
		panic(err)
	}
	setLaxCookie(w, authzCookie, id, int(authRequestLife.Seconds()))
	if st.session == nil || req.Prompt == "login" {
		seeOther(w, signInToContinue)
		return
	}
	seeOther(w, continuePath)
}

// signInRequestAllowed takes one of the address's requests to the
// unauthenticated app sign-in routes (authorize and logout share the
// bucket). Over the limit it answers with the plain 429 page and reports
// false.
func (s *Server) signInRequestAllowed(w http.ResponseWriter, r *http.Request) bool {
	if s.authorizeLimit.take(clientIP(r, s.proxyHops), s.now()) {
		return true
	}
	w.Header().Set("Retry-After", "60")
	s.render(w, http.StatusTooManyRequests, "oauth", page{Title: "Too many sign-in attempts",
		Message: "Too many sign-in attempts from this network. Wait a minute and try again."})
	return false
}

// oauthContinue is GET /oauth/continue: it finishes the pending request
// this browser's cookie names. Its query is never read.
func (s *Server) oauthContinue(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	req, ok := s.authzRequest(r)
	if !ok {
		s.startAgain(w)
		return
	}
	client, ok := s.requestClient(req)
	if !ok {
		// Turned off or changed since the request was made.
		s.dropRequest(w, req.IDHash, true)
		s.render(w, http.StatusBadRequest, "oauth", page{Title: "Sign-in link not right", Message: linkNotRight})
		return
	}
	w.Header().Set("Content-Security-Policy", cspWith(client.origin(req.RedirectURI)))
	st := s.browserSession(w, r)
	if st.session == nil || loginDue(req, st.session) {
		seeOther(w, signInToContinue)
		return
	}
	s.finishSignIn(w, r, st, req, client, true)
}

// loginDue reports whether req asked for a fresh sign-in (prompt=login)
// that se, signed in before the request was made, does not satisfy.
func loginDue(req authRequest, se *Session) bool {
	return req.Prompt == "login" && se.CreatedAt.Before(req.CreatedAt)
}

// finishSignIn ends a request for a signed-in person: the membership
// check, the plan gate, then a grant and a code sent back to the client.
// interactive is false for prompt=none, where no page may be shown and the
// browser's request cookie is not this request's.
func (s *Server) finishSignIn(w http.ResponseWriter, r *http.Request, st *reqState, req authRequest, client OAuthClient, interactive bool) {
	now := s.now()
	if st.member == nil || st.member.Expired(now) {
		s.dropRequest(w, req.IDHash, interactive)
		if !interactive {
			s.authorizeError(w, r, req, "access_denied")
			return
		}
		s.render(w, http.StatusForbidden, "oauth", page{Title: "Your access has ended", Message: teamAccessEnded,
			Back: s.clientURL(req, url.Values{"error": {"access_denied"}}), Name: client.Name})
		return
	}
	if isDoorClientID(client.ID) && !s.doorTeamAllowed(r.Context(), client.ID, st.member.TeamID) {
		// A server's front door signs in its own team only: no other
		// team's server learns who the person is.
		s.dropRequest(w, req.IDHash, interactive)
		if !interactive {
			s.authorizeError(w, r, req, "access_denied")
			return
		}
		s.render(w, http.StatusForbidden, "oauth", page{Title: "Not your team's app", Message: doorOtherTeam,
			Back: s.clientURL(req, url.Values{"error": {"access_denied"}}), Name: client.Name})
		return
	}
	if isAppClientID(client.ID) {
		// An app signs in only the people on its list (appaccounts_signin.go).
		title, msg := s.appSignInRefusal(r.Context(), client.ID, *st.member)
		if msg != "" {
			s.dropRequest(w, req.IDHash, interactive)
			if !interactive {
				s.authorizeError(w, r, req, "access_denied")
				return
			}
			s.render(w, http.StatusForbidden, "oauth", page{Title: title, Message: msg,
				Back: s.clientURL(req, url.Values{"error": {"access_denied"}}), Name: client.Name})
			return
		}
	}
	// Choose a plan is never in the way of opening a team's own app.
	if to := s.doorlessPlanGate(r, st, client.ID); to != "" {
		if !interactive {
			s.dropRequest(w, req.IDHash, false)
			s.authorizeError(w, r, req, "interaction_required")
			return
		}
		seeOther(w, to)
		return
	}
	code, err := randomToken()
	if err != nil {
		panic(err)
	}
	gid := make([]byte, 16)
	if _, err := rand.Read(gid); err != nil {
		panic(err)
	}
	g := grant{ID: hex.EncodeToString(gid), ClientID: client.ID, AccountID: st.account.ID, Scope: req.Scope,
		AuthTime: st.session.CreatedAt, CreatedAt: now, LastUsedAt: now}
	if err := s.store.IssueCode(req.IDHash, g, hashToken(code), now.Add(codeLife)); err != nil {
		if errors.Is(err, ErrNotFound) { // finished or replaced meanwhile
			s.startAgain(w)
			return
		}
		panic(err)
	}
	if interactive {
		setLaxCookie(w, authzCookie, "", -1)
	}
	s.audit(st.account.ID, "oauth_code_issued", "client "+client.ID)
	seeOther(w, s.clientURL(req, url.Values{"code": {code}}))
}

// planGate is billing's gate: the console path to send the browser to
// before the client gets its answer, or "" to go on. With billing on, a
// team admin whose team is unplaced (teamUnplaced: no subscription, no
// server, nothing ordered, not Enterprise) goes to Choose a plan, and the
// session remembers clientID (R13), so paying ends back at that app. Every
// other person, and every team that already runs something, goes on. Sign-up
// calls it too, right after the new session starts. A gate that cannot read
// the team lets the person on: the app sees "no plan" in /api/workspace.
func (s *Server) planGate(r *http.Request, st *reqState, clientID string) string {
	if !s.billingOn() || st == nil || st.member == nil || st.member.Role != RoleAdmin {
		return ""
	}
	ctx := context.Background()
	if r != nil {
		ctx = r.Context()
	}
	unplaced, err := s.teamUnplaced(st.member.TeamID)
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the team's plan could not be read, so Choose a plan is skipped", "team_id", st.member.TeamID, "err", err)
		return ""
	}
	if !unplaced {
		return ""
	}
	if clientID != "" && st.session != nil {
		if err := s.store.SetReturnClient(st.session.IDHash, clientID); err != nil {
			s.log.ErrorContext(ctx, "billing: the app to go back to after paying could not be remembered", "err", err)
		}
	}
	return "/billing/plans"
}

// doorlessPlanGate is planGate for every client but a server's front door
// and its apps, which go on.
func (s *Server) doorlessPlanGate(r *http.Request, st *reqState, clientID string) string {
	if isFirstPartyClientID(clientID) {
		return ""
	}
	return s.planGate(r, st, clientID)
}

// sendBackToClient sends a browser back to the client its session
// remembered (sign-up, then Choose a plan), or to the start page.
func (s *Server) sendBackToClient(w http.ResponseWriter, r *http.Request, se *Session) {
	http.Redirect(w, r, s.clientReturnURL(r.Context(), se, "/"), http.StatusSeeOther)
}

// clientReturnURL is where a browser goes back to: the after-sign-up
// address of the client its session se remembered, when that client is
// still enabled and has one, else fallback. The remembered client is read
// once. Billing's /billing/return uses it with the overview as fallback.
func (s *Server) clientReturnURL(ctx context.Context, se *Session, fallback string) string {
	if se == nil {
		return fallback
	}
	id, err := s.store.TakeReturnClient(se.IDHash)
	if err != nil {
		s.log.ErrorContext(ctx, "the app to go back to could not be read", "err", err)
	}
	if id != "" {
		if c, ok := s.enabledClient(id); ok && c.AfterSignupURI != "" {
			return c.AfterSignupURI
		}
	}
	return fallback
}

// authorizeError sends an OAuth error back to the request's (checked)
// redirect address, with its state and our issuer.
func (s *Server) authorizeError(w http.ResponseWriter, r *http.Request, req authRequest, code string) {
	seeOther(w, s.clientURL(req, url.Values{"error": {code}}))
}

// clientURL is the request's registered redirect address with params, the
// state and iss (RFC 9207) added to its query; the registered bytes are
// kept as they are.
func (s *Server) clientURL(req authRequest, params url.Values) string {
	params.Set("iss", s.publicURL)
	if req.State != "" {
		params.Set("state", req.State)
	}
	sep := "?"
	if strings.Contains(req.RedirectURI, "?") {
		sep = "&"
	}
	return req.RedirectURI + sep + params.Encode()
}

// seeOther is a 303 to loc with no body: a code in the address must never
// be written into a page, as http.Redirect would.
func seeOther(w http.ResponseWriter, loc string) {
	w.Header().Set("Location", loc)
	w.WriteHeader(http.StatusSeeOther)
}

// authzRequest is the live pending request this browser's cookie names.
func (s *Server) authzRequest(r *http.Request) (authRequest, bool) {
	c, err := r.Cookie(authzCookie)
	if err != nil || len(c.Value) != 43 {
		return authRequest{}, false
	}
	req, err := s.store.AuthRequest(hashToken(c.Value), s.now())
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.log.ErrorContext(r.Context(), "a pending sign-in could not be read", "err", err)
		}
		return authRequest{}, false
	}
	return req, true
}

// requestClient is req's client, when it is still enabled and req's
// redirect address is still one of its own.
func (s *Server) requestClient(req authRequest) (OAuthClient, bool) {
	c, ok := s.enabledClient(req.ClientID)
	if !ok || !c.redirectAllowed(req.RedirectURI) {
		return OAuthClient{}, false
	}
	return c, true
}

// pendingRequest is this browser's live pending request and its client.
// A page that may end at that client (sign-in, sign-up) lets its forms go
// there: the browser applies form-action to the redirects after a post, and
// the last one goes to the client. It reports false, and leaves the CSP
// alone, when there is no such request.
func (s *Server) pendingRequest(w http.ResponseWriter, r *http.Request) (authRequest, OAuthClient, bool) {
	req, ok := s.authzRequest(r)
	if !ok {
		return authRequest{}, OAuthClient{}, false
	}
	c, ok := s.requestClient(req)
	if !ok {
		return authRequest{}, OAuthClient{}, false
	}
	w.Header().Set("Content-Security-Policy", cspWith(c.origin(req.RedirectURI)))
	return req, c, true
}

// dropRequest deletes a pending request, and its cookie when clearCookie.
func (s *Server) dropRequest(w http.ResponseWriter, idHash string, clearCookie bool) {
	if err := s.store.DeleteAuthRequest(idHash); err != nil {
		s.log.ErrorContext(logCtx(w), "a pending sign-in could not be removed", "err", err)
	}
	if clearCookie {
		setLaxCookie(w, authzCookie, "", -1)
	}
}

// startAgain is the page for a continue with no live request: none
// started in this browser, expired, or already finished.
func (s *Server) startAgain(w http.ResponseWriter) {
	s.render(w, http.StatusBadRequest, "oauth", page{Title: "Start again from the app", Message: signInSpent})
}
