package console

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/mail"
)

// Forgotten password (spec §5.7). /password/forgot takes an email and
// always answers the same page, whether or not the email has an account,
// is turned off or was asked for too often. Everything that depends on the
// account (reading it, storing the link, sending the mail) happens after
// the answer, in the background, so the answer takes the same time either
// way. The mailed link is one-use and lives one hour; only its hash is
// stored. Opening it moves the token from the address bar into a cookie
// (GET /password/reset/{token} answers a redirect to /password/reset), so it
// stays out of the browser's history and of any Referer. Setting the new
// password signs the account out everywhere, this browser included, and
// revokes every app grant (setPasswordTx).
//
// The mail is sent at once through internal/mail and never queued in a
// table: its body holds a working link, and nothing stored may let anyone
// sign in.

const (
	// resetTTL is how long a mailed link works.
	resetTTL = time.Hour
	// resetsPerAddress and resetsPerEmail cap reset requests an hour.
	resetsPerAddress = 5
	resetsPerEmail   = 3
	// resetsInFlight bounds the background work: requests past it are
	// dropped with an error in the log (the page says the same either way).
	resetsInFlight = 16
	// resetCookie carries the token from the link to the form. Lax, so it
	// is sent on the redirect that follows a click in a mail program.
	resetCookie = "__Host-hy_reset"
	resetPath   = "/password/reset"

	resetSent    = "If that email has an account, we've sent a link."
	resetMailOff = "Password reset by email isn't set up on this console. Ask an admin of this console to reset it."
	resetLinkBad = "This link has expired or was already used. Ask for a new one."
	resetDone    = "Your password was changed, and you were signed out everywhere. Sign in with your new password."
	resetSubject = "Reset your Hatchyard password"
)

// resetMailText is the reset email's body.
func resetMailText(link string) string {
	return "Someone asked to reset the password for your Hatchyard account. Open this link within an hour to choose a new one: " +
		link + ". If it wasn't you, ignore this email."
}

// passwordResets holds the reset limits and the background sends.
type passwordResets struct {
	perAddress *rateLimit
	perEmail   *rateLimit
	slots      chan struct{}
	wg         sync.WaitGroup
}

func newPasswordResets() *passwordResets {
	return &passwordResets{
		perAddress: newRateLimit(resetsPerAddress, time.Hour),
		perEmail:   newRateLimit(resetsPerEmail, time.Hour),
		slots:      make(chan struct{}, resetsInFlight),
	}
}

// wait returns when no reset is being worked on in the background. Tests
// call it before reading the mail.
func (p *passwordResets) wait() { p.wg.Wait() }

// --- store ---

// ErrResetInvalid is a reset token that is unknown, used, expired, or for
// an account that is turned off.
var ErrResetInvalid = errors.New("the password reset link has expired or was already used")

// PutPasswordReset stores a new reset link's token hash for accountID and
// removes the account's older links.
func (s *Store) PutPasswordReset(tokenHash string, accountID int64, at, expires time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM password_resets WHERE account_id = ?`, accountID); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO password_resets (token_hash, account_id, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		tokenHash, accountID, ts(at), ts(expires)); err != nil {
		return err
	}
	return tx.Commit()
}

// PasswordResetExpiry is when a usable reset link ends, or ErrResetInvalid.
func (s *Store) PasswordResetExpiry(tokenHash string, now time.Time) (time.Time, error) {
	var exp string
	err := s.db.QueryRow(`SELECT p.expires_at FROM password_resets p JOIN accounts a ON a.id = p.account_id
		WHERE p.token_hash = ? AND p.used_at IS NULL AND p.expires_at > ? AND a.disabled = 0`, tokenHash, ts(now)).Scan(&exp)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, ErrResetInvalid
	}
	if err != nil {
		return time.Time{}, err
	}
	return parseTS(exp), nil
}

// UsePasswordReset claims a reset link once and, in the same transaction,
// sets the account's password, deletes every one of its sessions and
// revokes its app grants (setPasswordTx). It returns the account, or
// ErrResetInvalid.
func (s *Store) UsePasswordReset(tokenHash, passwordHash string, at time.Time) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRow(`SELECT p.account_id FROM password_resets p JOIN accounts a ON a.id = p.account_id
		WHERE p.token_hash = ? AND p.used_at IS NULL AND p.expires_at > ? AND a.disabled = 0`, tokenHash, ts(at)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrResetInvalid
	}
	if err != nil {
		return 0, err
	}
	res, err := tx.Exec(`UPDATE password_resets SET used_at = ? WHERE token_hash = ? AND used_at IS NULL`, ts(at), tokenHash)
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return 0, ErrResetInvalid
	}
	if _, err := tx.Exec(`DELETE FROM password_resets WHERE account_id = ? AND token_hash != ?`, id, tokenHash); err != nil {
		return 0, err
	}
	if err := setPasswordTx(tx, id, passwordHash, "", at); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// DeleteExpiredPasswordResets deletes reset links past their hour, used or
// not.
func (s *Store) DeleteExpiredPasswordResets(now time.Time) error {
	_, err := s.db.Exec(`DELETE FROM password_resets WHERE expires_at <= ?`, ts(now))
	return err
}

// --- pages ---

// formCSRF is the form token for a page: the session's, or the signed-out
// one.
func formCSRF(w http.ResponseWriter, r *http.Request) string {
	if st := stateOf(r); st.session != nil {
		return st.session.CSRF
	}
	tok, err := anonCSRF(w, r)
	if err != nil {
		panic(err)
	}
	return tok
}

func (s *Server) forgotPage(w http.ResponseWriter, r *http.Request) {
	if s.mail == nil {
		s.render(w, http.StatusOK, "reset_request", page{Title: "Reset your password", Message: resetMailOff})
		return
	}
	s.render(w, http.StatusOK, "reset_request", page{Title: "Reset your password", CSRF: formCSRF(w, r)})
}

func (s *Server) forgotSubmit(w http.ResponseWriter, r *http.Request) {
	if s.mail == nil {
		s.render(w, http.StatusOK, "reset_request", page{Title: "Reset your password", Message: resetMailOff})
		return
	}
	email := normalizeEmail(r.PostForm.Get("email"))
	if !validEmail(email) {
		s.render(w, http.StatusBadRequest, "reset_request", page{Title: "Reset your password", CSRF: formCSRF(w, r),
			Email: capLen(email, maxEmailLen), Error: "Enter your email address, such as name@example.com."})
		return
	}
	// Nothing here depends on whether the email has an account: a known,
	// an unknown, a turned-off and a limited email get the same page in
	// the same time.
	now := s.now()
	if s.resets.perAddress.take(clientIP(r, s.proxyHops), now) && s.resets.perEmail.take(email, now) {
		s.startResetMail(r.Context(), email)
	}
	s.render(w, http.StatusOK, "reset_request", page{Title: "Reset your password", Notice: resetSent})
}

// startResetMail hands a reset request to the background, or drops it with
// an error in the log when too many are being worked on.
func (s *Server) startResetMail(ctx context.Context, email string) {
	select {
	case s.resets.slots <- struct{}{}:
	default:
		s.log.ErrorContext(ctx, "a password reset request was dropped because too many are being sent at once; if this repeats, check that the mail server answers quickly",
			"in_flight", resetsInFlight)
		return
	}
	s.resets.wg.Add(1)
	go func() {
		defer s.resets.wg.Done()
		defer func() { <-s.resets.slots }()
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("a password reset failed unexpectedly", "err", fmt.Sprint(v))
			}
		}()
		s.sendResetMail(email)
	}()
}

// sendResetMail mails a reset link to email when it belongs to a turned-on
// account. The link and its token are never logged.
func (s *Server) sendResetMail(email string) {
	ctx, cancel := context.WithTimeout(context.Background(), mail.DefaultTimeout)
	defer cancel()
	acct, err := s.store.AccountByEmail(email)
	if errors.Is(err, ErrNotFound) {
		return
	}
	if err != nil {
		s.log.ErrorContext(ctx, "a password reset could not be started because the account could not be read", "err", err)
		return
	}
	if acct.Disabled {
		return
	}
	tok, err := randomToken()
	if err != nil {
		s.log.ErrorContext(ctx, "a password reset could not be started because no random token could be made", "err", err)
		return
	}
	now := s.now()
	if err := s.store.PutPasswordReset(hashToken(tok), acct.ID, now, now.Add(resetTTL)); err != nil {
		s.log.ErrorContext(ctx, "a password reset could not be started because the link could not be stored", "account_id", acct.ID, "err", err)
		return
	}
	msg := mail.Message{To: acct.Email, Subject: resetSubject, Text: resetMailText(s.publicURL + resetPath + "/" + tok)}
	if err := s.mail.Send(ctx, msg); err != nil {
		s.log.ErrorContext(ctx, "a password reset email could not be sent; the person was told it was, so check the mail server and the HATCHYARD_CONSOLE_SMTP_* settings",
			"account_id", acct.ID, "err", err)
		s.audit(acct.ID, "password_reset_mail_failed", "")
		return
	}
	s.audit(acct.ID, "password_reset_sent", "")
}

// resetBad answers a reset link or form whose token does not work, and
// drops the cookie.
func (s *Server) resetBad(w http.ResponseWriter) {
	setCookie(w, resetCookie, "", -1)
	s.render(w, http.StatusGone, "reset", page{Title: "Choose a new password", Message: resetLinkBad})
}

// setResetCookie keeps tok for the form until the link ends.
func setResetCookie(w http.ResponseWriter, tok string, life time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name:     resetCookie,
		Value:    tok,
		Path:     "/",
		MaxAge:   max(1, int(life.Seconds())),
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
}

// resetLink is the mailed link: it moves the token into a cookie and sends
// the browser to the form, so the token leaves the address bar.
func (s *Server) resetLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	// A mail program may take the sentence's full stop into the link.
	tok := strings.TrimRight(r.PathValue("token"), ".")
	if !inviteTokenRE.MatchString(tok) {
		s.resetBad(w)
		return
	}
	now := s.now()
	exp, err := s.store.PasswordResetExpiry(hashToken(tok), now)
	if errors.Is(err, ErrResetInvalid) {
		s.resetBad(w)
		return
	}
	if err != nil {
		panic(err)
	}
	setResetCookie(w, tok, exp.Sub(now))
	seeOther(w, resetPath)
}

// resetTokenOf is the token in the reset cookie, or "".
func resetTokenOf(r *http.Request) string {
	c, err := r.Cookie(resetCookie)
	if err != nil || !inviteTokenRE.MatchString(c.Value) {
		return ""
	}
	return c.Value
}

func (s *Server) resetPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	tok := resetTokenOf(r)
	if tok == "" {
		s.resetBad(w)
		return
	}
	if _, err := s.store.PasswordResetExpiry(hashToken(tok), s.now()); errors.Is(err, ErrResetInvalid) {
		s.resetBad(w)
		return
	} else if err != nil {
		panic(err)
	}
	s.render(w, http.StatusOK, "reset", page{Title: "Choose a new password", CSRF: formCSRF(w, r)})
}

func (s *Server) resetSubmit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	tok := resetTokenOf(r)
	if tok == "" {
		s.resetBad(w)
		return
	}
	hash := hashToken(tok)
	again := func(status int, msg string) {
		s.render(w, status, "reset", page{Title: "Choose a new password", CSRF: formCSRF(w, r), Error: msg})
	}
	if _, err := s.store.PasswordResetExpiry(hash, s.now()); errors.Is(err, ErrResetInvalid) {
		s.resetBad(w)
		return
	} else if err != nil {
		panic(err)
	}
	password := r.PostForm.Get("password")
	if !passwordOK(password) {
		again(http.StatusBadRequest, "The new password is not allowed. "+passwordRule)
		return
	}
	pwHash, err := hashPasswordWith(r.Context(), s.params, password)
	if errors.Is(err, ErrBusy) {
		w.Header().Set("Retry-After", "10")
		again(http.StatusServiceUnavailable, "The console is busy right now, so nothing was changed. Please try again in a moment.")
		return
	}
	if err != nil {
		panic(err)
	}
	id, err := s.store.UsePasswordReset(hash, pwHash, s.now())
	if errors.Is(err, ErrResetInvalid) {
		s.resetBad(w)
		return
	}
	if err != nil {
		panic(err)
	}
	s.audit(id, "password_reset_used", "")
	setCookie(w, resetCookie, "", -1)
	s.render(w, http.StatusOK, "reset", page{Title: "Choose a new password", Notice: resetDone})
}
