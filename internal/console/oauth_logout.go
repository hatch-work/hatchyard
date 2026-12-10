package console

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/oidc"
)

// maxHint bounds the id_token_hint read: the console's ID tokens are well
// under 2 KiB, so anything longer is not one of them and is not parsed.
const maxHint = 8 << 10

// hintBeforeSession is how long before the session began a hint may have
// been issued: a token from an earlier session never ends this one, with a
// minute's slack for clocks and the sign-in round trip.
const hintBeforeSession = time.Minute

// logoutPage is GET /oauth/logout, the sign-out a client starts (OpenID
// Connect RP-Initiated Logout, spec §5.5). It reads the session through the
// Lax sign-in cookie too (ssoRoutes), because the browser arrives from the
// client's site. Being a GET that any site can link to, it ends the
// session only for a valid id_token_hint: one this console signed (an
// expired one is fine), for an enabled client, naming the account this
// browser is signed in as, issued no earlier than a minute before this
// session began (so an old token cannot end a later session). Anything else leaves the session alone and
// shows a page with a Sign out form, whose post needs the Strict cookie
// and the CSRF token like every other form.
//
// The browser is sent back only to one of the client's registered sign-out
// addresses, byte for byte, with state passed on; otherwise it is shown a
// page. It never revokes the client's grant: the client revokes its own
// refresh token (/api/oauth/revoke) before it sends the browser here.
func (s *Server) logoutPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !s.signInRequestAllowed(w, r) {
		return
	}
	q := r.URL.Query()
	st := s.browserSession(w, r)
	claims, hinted := s.logoutHint(q)

	// The client: client_id, or the hint's audience when it is left out.
	clientID, _ := oneParam(q, "client_id")
	if _, given := q["client_id"]; !given && hinted {
		clientID = claims.Audience
	}
	var client OAuthClient
	found := false
	if slugRE.MatchString(clientID) {
		client, found = s.enabledClient(clientID)
	}
	back := ""
	if found {
		if u, ok := oneParam(q, "post_logout_redirect_uri"); ok && client.logoutAllowed(u) {
			back = u
			if state, ok := oneParam(q, "state"); ok && visibleASCII(state, 1, maxState) {
				sep := "?"
				if strings.Contains(u, "?") {
					sep = "&"
				}
				back += sep + url.Values{"state": {state}}.Encode()
			}
		}
	}

	if st.session != nil {
		if !found || !hinted || claims.Audience != client.ID || claims.Subject != strconv.FormatInt(st.session.AccountID, 10) ||
			claims.IssuedAt < st.session.CreatedAt.Add(-hintBeforeSession).Unix() {
			// Not shown to be this person's own sign-out: ask.
			msg := "You're still signed in to Hatchyard."
			if found {
				msg = "You're signed out of " + client.Name + ". " + msg
			}
			s.render(w, http.StatusOK, "logout", page{Title: "Sign out of Hatchyard", Message: msg,
				CSRF: st.session.CSRF, Back: back, Name: client.Name})
			return
		}
		if err := s.store.DeleteSession(st.session.IDHash, st.session.AccountID); err != nil {
			panic(err)
		}
		s.endBrowserSession(w)
		s.audit(st.session.AccountID, "signout", "from "+client.ID)
	}
	// Signed out now, or already: back to the client when it asked for one
	// of its own addresses.
	if back != "" {
		seeOther(w, back)
		return
	}
	s.render(w, http.StatusOK, "logout", page{Title: "Signed out", Message: "You're signed out."})
}

// logoutHint is the request's id_token_hint when it is exactly one value
// that this console signed with a key it still publishes, for this issuer.
// Its expiry is not checked: a client signing someone out may hold an
// expired ID token. The audience and subject are the caller's to check.
func (s *Server) logoutHint(q url.Values) (oidc.IDClaims, bool) {
	hint, ok := oneParam(q, "id_token_hint")
	if !ok || hint == "" || len(hint) > maxHint {
		return oidc.IDClaims{}, false
	}
	c, err := oidc.VerifyIDToken(hint, s.keys.JWKS())
	if err != nil || c.Issuer != s.publicURL || c.Audience == "" || c.Subject == "" {
		return oidc.IDClaims{}, false
	}
	return c, true
}
