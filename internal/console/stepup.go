package console

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// Step-up: a change that touches a secret needs a sign-in within
// SecretStepUpWindow. Confirm it's you is a sign-in again: the password,
// then a new session (new id, CSRF token and sign-in time) in place of
// the old one, so a session cookie taken earlier gains nothing from it.
//
// Every member of the console signs in with a password (imported accounts
// set theirs from a reset mail), so confirming is re-entering it.
const (
	SecretStepUpWindow = 15 * time.Minute
	// stepUpPath is the Confirm it's you page.
	stepUpPath = "/account/confirm"
	// stepUpText is what a stale session is told, on the page and when a
	// save with a secret value is refused.
	stepUpText = "Confirm it's you to change secret values."
)

// recentlyConfirmed says the request's session signed in or confirmed its
// password within SecretStepUpWindow. A site admin viewing an account
// never is.
func (s *Server) recentlyConfirmed(r *http.Request) bool {
	st := stateOf(r)
	if st.session == nil || st.viewAs != nil {
		return false
	}
	return s.now().Sub(st.session.CreatedAt) <= SecretStepUpWindow
}

// stepUpHref is the Confirm it's you page, coming back to next.
func stepUpHref(next string) string {
	return stepUpPath + "?next=" + url.QueryEscape(next)
}

// needsStepUp says p touches a secret, so it needs a recent sign-in: it
// sets or removes a name that is secret now or that p makes secret, which
// covers every value on a secret and every Secret box ticked or unticked.
func needsStepUp(cur gateway.AppEnv, p gateway.EnvPatch) bool {
	secret := map[string]bool{}
	for _, v := range cur.Vars {
		secret[v.Name] = v.Secret
	}
	for _, name := range p.Remove {
		if secret[name] {
			return true
		}
	}
	for name, ch := range p.Set {
		if secret[name] || (ch.Secret != nil && *ch.Secret) {
			return true
		}
	}
	return false
}

// confirmPage is GET /account/confirm.
func (s *Server) confirmPage(w http.ResponseWriter, r *http.Request) {
	s.renderConfirm(w, r, http.StatusOK, safeNext(r.URL.Query().Get("next")), "")
}

func (s *Server) renderConfirm(w http.ResponseWriter, r *http.Request, status int, next, errMsg string) {
	st := stateOf(r)
	s.render(w, status, "confirm", page{Title: "Confirm it's you", Account: st.account, CSRF: st.session.CSRF, Next: next, Error: errMsg,
		Message: "Changing secret values needs your password from the last " + strconv.Itoa(int(SecretStepUpWindow/time.Minute)) + " minutes. Enter it again to go on."})
}

// confirmSubmit is POST /account/confirm: the password again, counted
// against the sign-in limits like any other guess at it.
func (s *Server) confirmSubmit(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	acct := st.account
	next := safeNext(r.PostForm.Get("next"))
	if st.viewAs != nil {
		s.renderConfirm(w, r, http.StatusForbidden, next, "You are viewing this account, so you can't confirm it.")
		return
	}
	ip := clientIP(r, s.proxyHops)
	res, ok, auditIt := s.limits.reserve(acct.Email, ip, s.now())
	if !ok {
		if auditIt {
			s.audit(acct.ID, "session_confirm_limited", "")
		}
		s.renderConfirm(w, r, http.StatusTooManyRequests, next, "Too many tries. "+limitLiftsText)
		return
	}
	password := r.PostForm.Get("password")
	good := false
	var err error
	if len(password) <= maxPasswordLen {
		good, err = verifyPassword(r.Context(), acct.PasswordHash, password)
	}
	if errors.Is(err, ErrBusy) {
		s.limits.release(res)
		w.Header().Set("Retry-After", "10")
		s.renderConfirm(w, r, http.StatusServiceUnavailable, next, "The console is busy right now. Please try again in a moment.")
		return
	}
	if err != nil {
		s.limits.release(res)
		panic(err)
	}
	if !good {
		s.audit(acct.ID, "session_confirm_failed", "")
		s.renderConfirm(w, r, http.StatusForbidden, next, "That password is wrong. Try again.")
		return
	}
	s.limits.release(res)
	if err := s.startSession(w, r, acct.ID, st.session.ReturnClient); err != nil {
		panic(err)
	}
	s.audit(acct.ID, "session_confirmed", "")
	if next == "" {
		next = "/account"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}
