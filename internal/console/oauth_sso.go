package console

import (
	"errors"
	"net/http"
)

// The Lax sign-in cookie. The session cookie is SameSite=Strict, so a
// browser sent here from an app (Hatch's "Sign in with Hatchyard") arrives
// without it and would look signed out. __Host-hy_sso is a second random
// value set with every session (its hash on the session row), sent on such
// top-level navigations. It is read only by browserSession, only on the GET
// routes in ssoRoutes, and only to find the session: it never makes a form
// or any other state-changing request work, which still need the Strict
// cookie and the CSRF token (sessionAndCSRF). One exception: GET
// /oauth/logout ends the session it finds, but only for a valid
// id_token_hint naming this browser's account (oauth_logout.go).
const ssoCookie = "__Host-hy_sso"

// ssoRoutes is the one list of paths on which a GET (or HEAD) may find the
// session through the sign-in cookie. Each only finishes something this
// browser started, except /oauth/logout, which may end the session (see
// above). Add a path here, and nowhere else, when a route needs it.
// Billing's pages are where Stripe sends the browser back: after paying,
// after cancelling a payment, and after entering a new card.
var ssoRoutes = map[string]bool{
	"/oauth/authorize":    true,
	"/oauth/continue":     true,
	"/oauth/consent":      true,
	"/oauth/logout":       true,
	"/signup":             true,
	"/billing/return":     true,
	"/billing/plans":      true,
	"/billing":            true,
	billingCardReturnPath: true,
	"/domains":            true,
	"/domains/return":     true,
	// A private app's "Request access" link (access_requests.go).
	accessRequestPath: true,
}

// ssoAllowed reports whether r may be matched to a session by the sign-in
// cookie.
func ssoAllowed(r *http.Request) bool {
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) && ssoRoutes[r.URL.Path]
}

// setLaxCookie is setCookie with SameSite=Lax: HttpOnly, Secure, Path=/,
// host-only. maxAge < 0 clears it.
func setLaxCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}

// sessionFromSSO finds the session through the sign-in cookie, under the
// same expiry, turned-off and membership rules as the session cookie. A
// value that is not a token's 43 characters finds nothing without a query.
func (s *Server) sessionFromSSO(w http.ResponseWriter, r *http.Request) *reqState {
	c, err := r.Cookie(ssoCookie)
	if err != nil || len(c.Value) != 43 {
		return &reqState{}
	}
	se, err := s.store.SessionBySSO(hashToken(c.Value))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			setLaxCookie(w, ssoCookie, "", -1)
		}
		return &reqState{}
	}
	st := s.stateForSession(w, r, se)
	if st.viewAs != nil {
		// A read-only view never signs in to an app as the customer.
		return &reqState{}
	}
	return st
}

// browserSession is the request's session for the routes in ssoRoutes: the
// one the Strict cookie found, else the one the sign-in cookie names. On any
// other route or method it is only what the Strict cookie found.
func (s *Server) browserSession(w http.ResponseWriter, r *http.Request) *reqState {
	if st := stateOf(r); st.session != nil || !ssoAllowed(r) {
		return st
	}
	return s.sessionFromSSO(w, r)
}

// endBrowserSession clears both of a session's cookies.
func (s *Server) endBrowserSession(w http.ResponseWriter) {
	setCookie(w, sessionCookie, "", -1)
	setLaxCookie(w, ssoCookie, "", -1)
}
