package console

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/hatch-work/hatchyard/internal/oidc"
)

// Sign-in for MCP clients, the browser half. GET /oauth/authorize with a
// self-registered client's id comes here (mcpAuthorize): the request is
// checked, stored for this browser under the __Host-hy_mcpz cookie, and
// the person signs in if they must. Then the consent page
// (GET /oauth/consent) names the client, marked self-registered, the
// workspace, the server and what the client may do; allowing it
// (POST /oauth/consent) makes the grant and sends a one-time code back.
//
// Until the client and its redirect address are known good, only a page
// is shown: nothing from the request is redirected to. The resource is
// checked against the person's own team at consent; a gateway of another
// team, or one that does not take tokens yet, is invalid_target.

const (
	// mcpCookie binds a pending MCP sign-in to the browser that started it.
	mcpCookie = "__Host-hy_mcpz"
	// consentPath is the consent page.
	consentPath = "/oauth/consent"
	// signInToConsent is the sign-in page that goes on to consentPath.
	signInToConsent = "/signin?next=%2Foauth%2Fconsent"
)

// mcpAuthorize is GET /oauth/authorize for a self-registered client.
func (s *Server) mcpAuthorize(w http.ResponseWriter, r *http.Request, q url.Values, clientID string) {
	redirect, ok := oneParam(q, "redirect_uri")
	c, err := s.store.mcpClient(clientID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(r.Context(), "a self-registered client could not be read", "err", err)
	}
	if errors.Is(err, ErrNotFound) {
		// Kept by the app after the console removed it (never allowed in
		// 30 days, or no grant left): the app must register again.
		s.render(w, http.StatusBadRequest, "oauth", page{Title: "Connect the app again",
			Message: "Hatchyard no longer knows this app's connection. In the app, remove the Hatchyard connector and add it again with the same address."})
		return
	}
	if err != nil || !ok || !c.redirectMatches(redirect) {
		s.render(w, http.StatusBadRequest, "oauth", page{Title: "Sign-in link not right", Message: linkNotRight})
		return
	}
	now := s.now()
	req := mcpRequest{ClientID: c.ID, RedirectURI: redirect, CreatedAt: now, ExpiresAt: now.Add(authRequestLife)}
	if state, ok := oneParam(q, "state"); ok && visibleASCII(state, 1, maxState) {
		req.State = state
	}
	back := func(code string) { s.mcpRefuse(w, req, code) }
	switch rt, ok := oneParam(q, "response_type"); {
	case !ok || rt == "":
		back("invalid_request")
		return
	case rt != "code":
		back("unsupported_response_type")
		return
	}
	if state, ok := oneParam(q, "state"); !ok || (state != "" && !visibleASCII(state, 1, maxState)) {
		back("invalid_request")
		return
	}
	challenge, ok1 := oneParam(q, "code_challenge")
	method, ok2 := oneParam(q, "code_challenge_method")
	if !ok1 || !ok2 || method != "S256" || !oidc.ValidChallenge(challenge) {
		back("invalid_request")
		return
	}
	req.CodeChallenge = challenge
	for _, k := range []string{"request", "request_uri"} {
		if q.Has(k) {
			back(k + "_not_supported")
			return
		}
	}
	if mode, ok := oneParam(q, "response_mode"); !ok || (mode != "" && mode != "query") {
		back("invalid_request")
		return
	}
	resource, ok := oneParam(q, "resource")
	if !ok || resourceAudience(resource) == "" {
		back("invalid_target")
		return
	}
	req.Resource = resource
	rawScope, ok := oneParam(q, "scope")
	if !ok {
		back("invalid_request")
		return
	}
	ask, ok := parseGatewayScope(rawScope)
	if !ok {
		back("invalid_scope")
		return
	}
	req.Scope = ask.String()
	if prompt, _ := oneParam(q, "prompt"); strings.Contains(" "+prompt+" ", " none ") {
		// Every MCP sign-in asks the person.
		back("consent_required")
		return
	}
	st := s.browserSession(w, r)
	id, err := randomToken()
	if err != nil {
		panic(err)
	}
	req.IDHash = hashToken(id)
	replace := ""
	if ck, err := r.Cookie(mcpCookie); err == nil && len(ck.Value) == 43 {
		replace = hashToken(ck.Value)
	}
	if err := s.store.putMCPRequest(replace, req); err != nil {
		panic(err)
	}
	setLaxCookie(w, mcpCookie, id, int(authRequestLife.Seconds()))
	if st.session == nil {
		seeOther(w, signInToConsent)
		return
	}
	seeOther(w, consentPath)
}

// mcpRefusals are the plain words for an MCP sign-in the console cannot go
// on with, by OAuth error code.
var mcpRefusals = map[string]string{
	"invalid_target":   "This app asked to use a server that is not one of your team's hosted servers, or that does not take sign-in yet.",
	"invalid_scope":    "This app asked only for things your role in the team does not allow.",
	"consent_required": "This app asked to connect without showing you this page. Connect it again from the app.",
}

// mcpRefuse answers an MCP sign-in that cannot go on with a page that
// says why and links back to the app with the error. It never redirects
// by itself: anyone can register a client, so an automatic redirect would
// make the console an open redirect (RFC 9700 §4.11.2).
func (s *Server) mcpRefuse(w http.ResponseWriter, req mcpRequest, code string) {
	msg, ok := mcpRefusals[code]
	if !ok {
		msg = "The app sent a sign-in request Hatchyard cannot use. Go back to the app and try again."
	}
	host := req.RedirectURI
	if u, err := url.Parse(req.RedirectURI); err == nil {
		host = u.Host
	}
	s.render(w, http.StatusBadRequest, "oauth", page{Title: "This app cannot connect", Message: msg,
		Back: s.mcpClientURL(req, url.Values{"error": {code}}), Name: host})
}

// mcpClientURL is the request's checked redirect address with params, the
// state and iss (RFC 9207) added to its query.
func (s *Server) mcpClientURL(req mcpRequest, params url.Values) string {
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

// consentView is what the consent page draws.
type consentView struct {
	ClientName   string
	RedirectHost string
	TeamName     string
	ServerName   string
	ServerHost   string
	Grants       []grantChoice
	// Scope is the grants shown, posted back: a change since (a role
	// changed, a building block came or went) draws the page again.
	Scope string
	// Request names the pending request the page shows (its id hash), so
	// that Allow cannot apply to another request started in this browser
	// since.
	Request string
}

// pendingMCP is this browser's live pending MCP request and its client,
// with the CSP that lets the page's form end at the client.
func (s *Server) pendingMCP(w http.ResponseWriter, r *http.Request) (mcpRequest, mcpClient, bool) {
	ck, err := r.Cookie(mcpCookie)
	if err != nil || len(ck.Value) != 43 {
		return mcpRequest{}, mcpClient{}, false
	}
	req, err := s.store.mcpRequestFor(hashToken(ck.Value), s.now())
	if err != nil {
		if !errors.Is(err, ErrNotFound) {
			s.log.ErrorContext(r.Context(), "a pending MCP sign-in could not be read", "err", err)
		}
		return mcpRequest{}, mcpClient{}, false
	}
	c, err := s.store.mcpClient(req.ClientID)
	if err != nil || !c.redirectMatches(req.RedirectURI) {
		return mcpRequest{}, mcpClient{}, false
	}
	w.Header().Set("Content-Security-Policy", cspWith(originOf(req.RedirectURI)))
	return req, c, true
}

// originOf is the scheme://host of an absolute address, or "".
func originOf(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Scheme == "" || p.Host == "" {
		return ""
	}
	return p.Scheme + "://" + p.Host
}

// dropMCP deletes a pending request and its cookie.
func (s *Server) dropMCP(w http.ResponseWriter, req mcpRequest) {
	if err := s.store.deleteMCPRequest(req.IDHash); err != nil {
		s.log.ErrorContext(logCtx(w), "a pending MCP sign-in could not be removed", "err", err)
	}
	setLaxCookie(w, mcpCookie, "", -1)
}

// consentState is the checked state of a pending request for a signed-in
// member: the gateway it names in their team and the grants it would get.
type consentState struct {
	req    mcpRequest
	client mcpClient
	st     *reqState
	gw     mcpGateway
	grants []string
}

// consentFor checks this browser's pending request for its signed-in
// member, answering the browser itself whenever it cannot go on.
func (s *Server) consentFor(w http.ResponseWriter, r *http.Request) (consentState, bool) {
	req, c, ok := s.pendingMCP(w, r)
	if !ok {
		s.startAgain(w)
		return consentState{}, false
	}
	st := s.browserSession(w, r)
	if st.session == nil {
		seeOther(w, signInToConsent)
		return consentState{}, false
	}
	now := s.now()
	back := func(code string) {
		s.dropMCP(w, req)
		s.mcpRefuse(w, req, code)
	}
	if st.member == nil || st.member.Expired(now) {
		s.dropMCP(w, req)
		s.render(w, http.StatusForbidden, "oauth", page{Title: "Your access has ended", Message: teamAccessEnded})
		return consentState{}, false
	}
	gw, err := s.store.teamGatewayFor(st.member.TeamID, resourceAudience(req.Resource))
	if errors.Is(err, ErrNotFound) {
		back("invalid_target")
		return consentState{}, false
	}
	if err != nil {
		panic(err)
	}
	bundles, err := s.gatewayBundles(r.Context(), gw.Install)
	if err != nil {
		s.log.WarnContext(r.Context(), "a server's building blocks could not be read for a sign-in", "install", gw.Install.ID, "err", err)
		s.render(w, http.StatusBadGateway, "oauth", page{Title: "The server did not answer",
			Message: "The console could not reach " + gw.Install.Name + " to see what it offers. Wait a minute, then reload this page."})
		return consentState{}, false
	}
	ask, _ := parseGatewayScope(req.Scope)
	grants := ask.give(roleGrants(st.member.Role, bundles))
	if len(grants) == 0 {
		back("invalid_scope")
		return consentState{}, false
	}
	return consentState{req: req, client: c, st: st, gw: gw, grants: grants}, true
}

// consentPage is GET /oauth/consent.
func (s *Server) consentPage(w http.ResponseWriter, r *http.Request) {
	cs, ok := s.consentFor(w, r)
	if !ok {
		return
	}
	s.renderConsent(w, http.StatusOK, cs, "")
}

func (s *Server) renderConsent(w http.ResponseWriter, status int, cs consentState, notice string) {
	v := &consentView{ClientName: cs.client.Name, TeamName: cs.st.member.TeamName, ServerName: cs.gw.Install.Name,
		Scope: strings.Join(cs.grants, " "), Request: cs.req.IDHash}
	if u, err := url.Parse(cs.req.RedirectURI); err == nil {
		v.RedirectHost = u.Host
	}
	if u, err := url.Parse(cs.gw.Audience); err == nil {
		v.ServerHost = u.Host
	}
	for _, g := range cs.grants {
		v.Grants = append(v.Grants, grantChoice{Value: g, Label: grantLabelOf(g)})
	}
	s.render(w, status, "oauth_consent", page{Title: "Allow " + shorten(cs.client.Name) + "?", Account: cs.st.account,
		CSRF: cs.st.session.CSRF, Notice: notice, Consent: v})
}

// consentSubmit is POST /oauth/consent: allow or deny.
func (s *Server) consentSubmit(w http.ResponseWriter, r *http.Request) {
	cs, ok := s.consentFor(w, r)
	if !ok {
		return
	}
	req := cs.req
	if subtle.ConstantTimeCompare([]byte(r.PostForm.Get("request")), []byte(req.IDHash)) != 1 {
		// Another sign-in started in this browser after the page was
		// drawn: show that one instead of acting on it unseen.
		s.renderConsent(w, http.StatusOK, cs, "Another app asked to connect since this page was drawn. Check this one before you choose.")
		return
	}
	if r.PostForm.Get("decision") != "allow" {
		s.dropMCP(w, req)
		s.audit(cs.st.account.ID, "mcp_consent_denied", "client "+cs.client.ID)
		seeOther(w, s.mcpClientURL(req, url.Values{"error": {"access_denied"}}))
		return
	}
	shown := strings.Join(cs.grants, " ")
	if r.PostForm.Get("scope") != shown {
		s.renderConsent(w, http.StatusOK, cs, "What this app may do changed since the page was drawn. Check it again.")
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
	now := s.now()
	g := mcpGrant{ID: hex.EncodeToString(gid), ClientID: cs.client.ID, AccountID: cs.st.account.ID, TeamID: cs.st.member.TeamID,
		Role: cs.st.member.Role, GatewayID: cs.gw.ID, Scope: shown, CreatedAt: now, LastUsedAt: now}
	if err := s.store.issueMCPCode(req.IDHash, g, hashToken(code), now.Add(codeLife)); err != nil {
		if errors.Is(err, ErrNotFound) {
			s.startAgain(w)
			return
		}
		panic(err)
	}
	setLaxCookie(w, mcpCookie, "", -1)
	s.audit(cs.st.account.ID, "mcp_code_issued", "client "+cs.client.ID+" grant "+g.ID+" install "+cs.gw.Install.ID)
	seeOther(w, s.mcpClientURL(req, url.Values{"code": {code}}))
}
