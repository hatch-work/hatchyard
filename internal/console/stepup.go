package console

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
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

// stepUpPurpose is what a Confirm it's you is for: the page and the
// refusal say so (the for= of the confirm page's address).
type stepUpPurpose string

const (
	stepUpSecrets     stepUpPurpose = "secrets"
	stepUpChanges     stepUpPurpose = "changes"
	stepUpChangeRules stepUpPurpose = "change-rules"
	stepUpNetwork     stepUpPurpose = "network"
	stepUpRestore     stepUpPurpose = "restore"
)

// stepUpWords are each purpose's line (what a stale session is told) and
// what the confirm page says needs the password.
var stepUpWords = map[stepUpPurpose]struct{ Text, Needs string }{
	stepUpSecrets:     {stepUpText, "Changing secret values"},
	stepUpChanges:     {"Confirm it's you to approve changes.", "Approving or declining changes"},
	stepUpChangeRules: {"Confirm it's you to change who approves changes and when they go live.", "Changing who approves changes and when they go live"},
	stepUpNetwork:     {"Confirm it's you to turn the private network on or off.", "Turning the private network on or off"},
	stepUpRestore:     {"Confirm it's you to restore a backup.", "Restoring a backup"},
}

// stepUpPages are the pages that need a recent sign-in before their
// decisions, by path pattern, with the purpose the confirm page names.
// Someone signed in who opens the sign-in page on the way to one is sent
// to Confirm it's you instead (signInPage).
var stepUpPages = []struct {
	re      *regexp.Regexp
	purpose stepUpPurpose
}{
	{regexp.MustCompile(`^/installs/[0-9a-f]+/changes(/[0-9]+)?$`), stepUpChanges},
}

// stepUpPageOf is the purpose of next when it is one of stepUpPages.
func stepUpPageOf(next string) (stepUpPurpose, bool) {
	path, _, _ := strings.Cut(next, "?")
	for _, p := range stepUpPages {
		if p.re.MatchString(path) {
			return p.purpose, true
		}
	}
	return "", false
}

// purposeOf is raw as a known purpose, else stepUpSecrets.
func purposeOf(raw string) stepUpPurpose {
	if _, ok := stepUpWords[stepUpPurpose(raw)]; ok {
		return stepUpPurpose(raw)
	}
	return stepUpSecrets
}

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

// stepUpHref is the Confirm it's you page for secret values, coming back
// to next.
func stepUpHref(next string) string {
	return stepUpPath + "?next=" + url.QueryEscape(next)
}

// stepUpHrefFor is the Confirm it's you page for purpose, coming back to
// next.
func stepUpHrefFor(next string, purpose stepUpPurpose) string {
	if purpose == stepUpSecrets {
		return stepUpHref(next)
	}
	return stepUpHref(next) + "&for=" + url.QueryEscape(string(purpose))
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
	q := r.URL.Query()
	s.renderConfirm(w, r, http.StatusOK, safeNext(q.Get("next")), purposeOf(q.Get("for")), "")
}

func (s *Server) renderConfirm(w http.ResponseWriter, r *http.Request, status int, next string, purpose stepUpPurpose, errMsg string) {
	st := stateOf(r)
	s.render(w, status, "confirm", page{Title: "Confirm it's you", Account: st.account, CSRF: st.session.CSRF, Next: next, Error: errMsg, StepUpFor: string(purpose),
		Message: stepUpWords[purpose].Needs + " needs your password from the last " + strconv.Itoa(int(SecretStepUpWindow/time.Minute)) + " minutes. Enter it again to go on."})
}

// confirmSubmit is POST /account/confirm: the password again, counted
// against the sign-in limits like any other guess at it.
func (s *Server) confirmSubmit(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	acct := st.account
	next := safeNext(r.PostForm.Get("next"))
	purpose := purposeOf(r.PostForm.Get("for"))
	if st.viewAs != nil {
		s.renderConfirm(w, r, http.StatusForbidden, next, purpose, "You are viewing this account, so you can't confirm it.")
		return
	}
	ip := clientIP(r, s.proxyHops)
	res, ok, auditIt := s.limits.reserve(acct.Email, ip, s.now())
	if !ok {
		if auditIt {
			s.audit(acct.ID, "session_confirm_limited", "")
		}
		s.renderConfirm(w, r, http.StatusTooManyRequests, next, purpose, "Too many tries. "+limitLiftsText)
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
		s.renderConfirm(w, r, http.StatusServiceUnavailable, next, purpose, "The console is busy right now. Please try again in a moment.")
		return
	}
	if err != nil {
		s.limits.release(res)
		panic(err)
	}
	if !good {
		s.audit(acct.ID, "session_confirm_failed", "")
		s.renderConfirm(w, r, http.StatusForbidden, next, purpose, "That password is wrong. Try again.")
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
