package console

import (
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"strconv"
	"time"
)

// inviteLife is how long an invite link works.
const inviteLife = 7 * 24 * time.Hour

const maxEmailLen = 320

const inviteEmailRefused = "That invite can't be used with this email. Ask for a new invite or sign in."

// accountRow and inviteRow are what the admin page draws.
type accountRow struct {
	ID         int64
	Email      string
	Admin      bool
	Disabled   bool
	Self       bool
	Created    string
	LastSignIn string
}

type inviteRow struct {
	Lock    string
	Created string
	Expires string
	Status  string
	Role    string // team invites only
	ID      int64  // team invites only, for withdrawing
	// CreatedOn and ExpiresOn are the days, for the Team page's rows.
	CreatedOn, ExpiresOn localDate
	Open                 bool
}

func day(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") + " UTC" }

// validEmail accepts a plain address such as name@example.com.
func validEmail(e string) bool {
	if e == "" || len(e) > maxEmailLen {
		return false
	}
	a, err := mail.ParseAddress(e)
	return err == nil && a.Address == e && a.Name == ""
}

func passwordOK(p string) bool {
	return len([]rune(p)) >= minPasswordLen && len(p) <= maxPasswordLen
}

const passwordRule = "Choose a password of at least 12 characters (and at most 1024)."

// --- invite sign-up ---

func (s *Server) inviteBad(w http.ResponseWriter) {
	s.message(w, http.StatusNotFound, "This invite link does not work",
		"The link has already been used, has expired (links last 7 days) or is not right. Ask an admin of this console for a new one.")
}

func (s *Server) invitePage(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	inv, err := s.store.OpenInvite(hashToken(token), s.now())
	if errors.Is(err, ErrInviteInvalid) {
		s.inviteBad(w)
		return
	}
	if err != nil {
		panic(err)
	}
	tok, err := anonCSRF(w, r)
	if err != nil {
		panic(err)
	}
	if st := stateOf(r); st.session != nil {
		tok = st.session.CSRF
	}
	s.render(w, http.StatusOK, "invite", page{Title: "Create your account", CSRF: tok, Email: inv.EmailLock, EmailLocked: inv.EmailLock != ""})
}

func (s *Server) inviteSubmit(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	hash := hashToken(token)
	email := normalizeEmail(r.PostForm.Get("email"))
	password := r.PostForm.Get("password")
	csrf := r.PostForm.Get("csrf")
	inv, err := s.store.OpenInvite(hash, s.now())
	if errors.Is(err, ErrInviteInvalid) {
		s.inviteBad(w)
		return
	}
	if err != nil {
		panic(err)
	}
	again := func(status int, msg string) {
		s.render(w, status, "invite", page{Title: "Create your account", CSRF: csrf, Email: email, EmailLocked: inv.EmailLock != "", Error: msg})
	}
	if inv.EmailLock != "" && email != inv.EmailLock {
		again(http.StatusForbidden, inviteEmailRefused)
		return
	}
	if !validEmail(email) {
		again(http.StatusBadRequest, "Enter your email address, such as name@example.com.")
		return
	}
	if !passwordOK(password) {
		again(http.StatusBadRequest, passwordRule)
		return
	}
	pwHash, err := hashPasswordWith(r.Context(), s.params, password)
	if errors.Is(err, ErrBusy) {
		w.Header().Set("Retry-After", "10")
		again(http.StatusServiceUnavailable, "The console is busy right now. Please try again in a moment.")
		return
	}
	if err != nil {
		panic(err)
	}
	id, err := s.store.RedeemInvite(hash, email, pwHash, "", s.now())
	switch {
	case errors.Is(err, ErrInviteInvalid):
		s.inviteBad(w)
		return
	case errors.Is(err, ErrInviteEmail):
		again(http.StatusForbidden, inviteEmailRefused)
		return
	case errors.Is(err, ErrEmailTaken):
		// Same answer as any other failed sign-up, so it does not reveal
		// which emails have accounts. The invite stays unused.
		again(http.StatusForbidden, inviteEmailRefused)
		return
	case err != nil:
		panic(err)
	}
	if err := s.store.TouchSignIn(id, s.now()); err != nil {
		panic(err)
	}
	if err := s.startSession(w, r, id, ""); err != nil {
		panic(err)
	}
	s.audit(id, "signup_invite", "")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// --- the account page ---

func (s *Server) accountPage(w http.ResponseWriter, r *http.Request) {
	s.renderAccount(w, r, http.StatusOK, "", "")
}

func (s *Server) renderAccount(w http.ResponseWriter, r *http.Request, status int, errMsg, notice string) {
	st := stateOf(r)
	p := page{Title: "Your account", Account: st.account, CSRF: st.session.CSRF, Error: errMsg, Notice: notice, Avatar: accountAvatar(st.account)}
	p.AvatarStyles, p.AvatarColours = avatarChoices(st.account)
	s.render(w, status, "account", p)
}

// setName saves the signed-in person's optional name.
func (s *Server) setName(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	name, ok := cleanPersonName(r.PostForm.Get("name"))
	if !ok {
		s.renderAccount(w, r, http.StatusBadRequest, personNameRule, "")
		return
	}
	if err := s.store.SetName(st.account.ID, name); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "name_changed", "")
	acct := *st.account
	acct.Name = name
	st.account = &acct
	s.renderAccount(w, r, http.StatusOK, "", "Your name was saved.")
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	acct := st.account
	current := r.PostForm.Get("current")
	next := r.PostForm.Get("new")
	if !passwordOK(next) {
		s.renderAccount(w, r, http.StatusBadRequest, "The new password is not allowed. "+passwordRule, "")
		return
	}
	// Checking the current password is a guess an attacker with a stolen
	// session could repeat, so it counts against the sign-in limits too.
	ip := clientIP(r, s.proxyHops)
	res, ok, auditIt := s.limits.reserve(acct.Email, ip, s.now())
	if !ok {
		if auditIt {
			s.audit(acct.ID, "password_change_limited", "")
		}
		s.renderAccount(w, r, http.StatusTooManyRequests, "Too many wrong passwords. "+limitLiftsText, "")
		return
	}
	good := false
	var err error
	if len(current) <= maxPasswordLen {
		good, err = verifyPassword(r.Context(), acct.PasswordHash, current)
	}
	if errors.Is(err, ErrBusy) {
		s.limits.release(res)
		w.Header().Set("Retry-After", "10")
		s.renderAccount(w, r, http.StatusServiceUnavailable, "The console is busy right now, so nothing was changed. Please try again in a moment.", "")
		return
	}
	if err != nil {
		s.limits.release(res)
		panic(err)
	}
	if !good {
		s.audit(acct.ID, "password_change_failed", "")
		s.renderAccount(w, r, http.StatusForbidden, "Your current password is wrong, so nothing was changed.", "")
		return
	}
	s.limits.release(res)
	pwHash, err := hashPasswordWith(r.Context(), s.params, next)
	if errors.Is(err, ErrBusy) {
		w.Header().Set("Retry-After", "10")
		s.renderAccount(w, r, http.StatusServiceUnavailable, "The console is busy right now, so nothing was changed. Please try again in a moment.", "")
		return
	}
	if err != nil {
		panic(err)
	}
	if err := s.store.ChangePassword(acct.ID, pwHash, st.session.IDHash, s.now()); err != nil {
		panic(err)
	}
	s.audit(acct.ID, "password_changed", "")
	s.renderAccount(w, r, http.StatusOK, "", "Your password was changed, and you were signed out of your other browsers.")
}

// --- admin pages ---

// requireAdmin sends a browser that is not signed in to the sign-in page and
// refuses any signed-in account that is not an admin of the console (a site
// admin). It does not look at teams: being a site admin never depends on a
// team membership, so nothing a team admin does can lock the console's
// operator out of /admin.
func (s *Server) requireAdmin(h http.HandlerFunc) http.HandlerFunc {
	return s.requireSignedIn(func(w http.ResponseWriter, r *http.Request) {
		if !stateOf(r).account.Admin {
			s.message(w, http.StatusForbidden, "Admins only", "Only an admin of this console can use this page.")
			return
		}
		h(w, r)
	})
}

func (s *Server) adminPage(w http.ResponseWriter, r *http.Request) {
	s.renderAdmin(w, r, http.StatusOK, "", "", "")
}

func (s *Server) renderAdmin(w http.ResponseWriter, r *http.Request, status int, errMsg, notice, link string) {
	st := stateOf(r)
	accts, err := s.store.ListAccounts()
	if err != nil {
		panic(err)
	}
	invs, err := s.store.ListInvites(50)
	if err != nil {
		panic(err)
	}
	now := s.now()
	p := page{Title: "Admin", Account: st.account, CSRF: st.session.CSRF, Error: errMsg, Notice: notice, NewLink: link}
	for _, a := range accts {
		row := accountRow{ID: a.ID, Email: a.Email, Admin: a.Admin, Disabled: a.Disabled, Self: a.ID == st.account.ID, Created: day(a.CreatedAt), LastSignIn: "never"}
		if !a.LastSignInAt.IsZero() {
			row.LastSignIn = day(a.LastSignInAt)
		}
		p.Accounts = append(p.Accounts, row)
	}
	for _, inv := range invs {
		row := inviteRow{Lock: inv.EmailLock, Created: day(inv.CreatedAt), Expires: day(inv.ExpiresAt), Status: "waiting"}
		switch {
		case inv.Used:
			row.Status = "used"
		case !inv.ExpiresAt.After(now):
			row.Status = "expired"
		}
		if row.Lock == "" {
			row.Lock = "any email"
		}
		p.Invites = append(p.Invites, row)
	}
	s.render(w, status, "admin", p)
}

func (s *Server) createInvite(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	lock := normalizeEmail(r.PostForm.Get("email"))
	if lock != "" && !validEmail(lock) {
		s.renderAdmin(w, r, http.StatusBadRequest, "That is not an email address. Leave it empty to let any email use the invite.", "", "")
		return
	}
	tok, err := randomToken()
	if err != nil {
		panic(err)
	}
	now := s.now()
	if err := s.store.CreateInvite(hashToken(tok), lock, st.account.ID, now, now.Add(inviteLife)); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "invite_created", "")
	s.renderAdmin(w, r, http.StatusCreated, "", "The invite link is below. It is shown only now, works once and expires in 7 days.", s.publicURL+"/invite/"+tok)
}

func (s *Server) setDisabled(w http.ResponseWriter, r *http.Request, disabled bool) {
	st := stateOf(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.message(w, http.StatusNotFound, "Account not found", "There is no such account.")
		return
	}
	if disabled && id == st.account.ID {
		s.renderAdmin(w, r, http.StatusBadRequest, "You cannot turn off your own account.", "", "")
		return
	}
	if err := s.store.SetDisabled(id, disabled, s.now()); errors.Is(err, ErrLastAdmin) {
		s.renderAdmin(w, r, http.StatusBadRequest, "That is the last turned-on admin. Turn on or make another admin first, so someone can still run the console.", "", "")
		return
	} else if errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusNotFound, "Account not found", "There is no such account.")
		return
	} else if err != nil {
		panic(err)
	}
	action := "account_enabled"
	notice := "The account was turned on."
	if disabled {
		action, notice = "account_disabled", "The account was turned off and signed out everywhere, including apps that sign in with Hatchyard."
	}
	s.audit(st.account.ID, action, fmt.Sprintf("account %d", id))
	s.renderAdmin(w, r, http.StatusOK, "", notice, "")
}

func (s *Server) disableAccount(w http.ResponseWriter, r *http.Request) { s.setDisabled(w, r, true) }
func (s *Server) enableAccount(w http.ResponseWriter, r *http.Request)  { s.setDisabled(w, r, false) }
