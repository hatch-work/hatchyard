package console

// View as: a site admin sees a customer's account exactly as the customer
// does, read only, to help them. The admin's own session carries it
// (sessions.view_as and view_as_until): the session stays the admin's, and
// each request in it is drawn as the customer's account. Nothing can be
// changed: every request but GET and HEAD is refused before its handler
// runs, except the one that ends the view. Pages that hand out something
// the customer would have to prove themselves for are refused too (app
// sign-in, credential editing, payment returns), as is any session found
// through the sign-in cookie, so no app can be signed in to as the
// customer. A view ends after viewAsLife, when the admin exits, or when
// the admin is no longer a site admin; its start and end are audited, and
// the customer's team sees "Hatchyard support viewed your account" in its
// activity (support_access).

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	// viewAsLife is how long a view lasts.
	viewAsLife = 30 * time.Minute
	// viewAsExitPath ends the view: the one form a view may post.
	viewAsExitPath = "/view-as/exit"
)

// viewAsState is a view in progress, on the request's state.
type viewAsState struct {
	// Admin is the site admin's own account; the request's account is the
	// customer's.
	Admin Account
	Until time.Time
}

// viewAsBanner is the banner every page of a view shows.
type viewAsBanner struct {
	Name, Until string
	// CSRF is the session's token, so Exit works on every page, those
	// drawn without one (s.message) too.
	CSRF string
}

// --- the store ---

func (s *Store) startViewAs(idHash string, target int64, until time.Time) error {
	_, err := s.db.Exec(`UPDATE sessions SET view_as = ?, view_as_until = ? WHERE id_hash = ?`, target, ts(until), idHash)
	return err
}

// endViewAs ends the session's view; ended is false when it had none (it
// was ended already).
func (s *Store) endViewAs(idHash string) (target int64, ended bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	err = tx.QueryRow(`SELECT view_as FROM sessions WHERE id_hash = ? AND view_as IS NOT NULL`, idHash).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if _, err := tx.Exec(`UPDATE sessions SET view_as = NULL, view_as_until = NULL WHERE id_hash = ?`, idHash); err != nil {
		return 0, false, err
	}
	return target, true, tx.Commit()
}

type openView struct {
	idHash        string
	admin, target int64
}

// expiredViews are the views whose time is up at now.
func (s *Store) expiredViews(now time.Time) ([]openView, error) {
	rows, err := s.db.Query(`SELECT id_hash, account_id, view_as FROM sessions WHERE view_as IS NOT NULL AND view_as_until <= ?`, ts(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []openView
	for rows.Next() {
		var v openView
		if err := rows.Scan(&v.idHash, &v.admin, &v.target); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// noteSupport records what Hatchyard support did in team teamID's account,
// for the team's activity.
func (s *Store) noteSupport(teamID int64, kind, detail string, at time.Time) error {
	_, err := s.db.Exec(`INSERT INTO support_access (team_id, at, kind, detail) VALUES (?, ?, ?, ?)`, teamID, ts(at), kind, detail)
	return err
}

type supportRow struct {
	At           time.Time
	Kind, Detail string
}

// supportOf is the newest of what support did in team teamID's account.
func (s *Store) supportOf(teamID int64, limit int) ([]supportRow, error) {
	rows, err := s.db.Query(`SELECT at, kind, detail FROM support_access WHERE team_id = ? ORDER BY at DESC, id DESC LIMIT ?`, teamID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []supportRow
	for rows.Next() {
		var r supportRow
		var at string
		if err := rows.Scan(&at, &r.Kind, &r.Detail); err != nil {
			return nil, err
		}
		r.At = parseTS(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// supportWords are support_access kinds in the words the team reads.
var supportWords = map[string]string{
	"viewed": "Hatchyard support viewed your account",
	"shell":  "Hatchyard support opened a shell on your server",
}

// --- the session ---

// endView ends a view and audits how; nothing when it was ended already.
func (s *Server) endView(idHash string, admin int64, how string) {
	target, ended, err := s.store.endViewAs(idHash)
	if err != nil {
		s.log.Error("a read-only view could not be ended", "err", err)
		return
	}
	if ended {
		s.audit(admin, "view_as_ended", fmt.Sprintf("account %d: %s", target, how))
	}
}

// endExpiredViews ends every view past its time (PruneSessions): a view
// the admin left open ends in the audit even if they never come back.
func (s *Server) endExpiredViews(now time.Time) error {
	views, err := s.store.expiredViews(now)
	if err != nil {
		return err
	}
	for _, v := range views {
		s.endView(v.idHash, v.admin, "its 30 minutes were up")
	}
	return nil
}

// viewOf turns the admin's state st into the customer's for a session
// with a live view. A view past its time, of an account that is gone or a
// site admin, or by an account that is no longer a site admin, ends and
// st stays the admin's.
func (s *Server) viewOf(st *reqState, se *Session, now time.Time) {
	admin := st.account
	if !now.Before(se.ViewAsUntil) {
		s.endView(se.IDHash, admin.ID, "its 30 minutes were up")
		return
	}
	if !admin.Admin {
		s.endView(se.IDHash, admin.ID, "the account is no longer a site admin")
		return
	}
	target, err := s.store.AccountByID(se.ViewAs)
	if err != nil || target.Admin {
		s.endView(se.IDHash, admin.ID, "the account viewed is gone or is a site admin")
		return
	}
	st.viewAs = &viewAsState{Admin: *admin, Until: se.ViewAsUntil}
	st.account = &target
	st.member = nil
	if m, err := s.store.MembershipOf(target.ID); err == nil {
		st.member = &m
		if !m.Expired(now) {
			target.TeamRole, target.TeamName, target.TeamID = m.Role, m.TeamName, m.TeamID
		}
	}
}

// viewRefusal is why a request in a view is refused, or "" when it may go
// on. Every request that is not GET or HEAD is refused but the exit, and
// GETs that sign in to an app, edit a credential or finish a payment.
func viewRefusal(r *http.Request) string {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		// The exit, and signing out, which ends the view first
		// (endViewBeforeSignOut).
		if r.Method == http.MethodPost && (r.URL.Path == viewAsExitPath || r.URL.Path == "/signout" || r.URL.Path == "/signout-everywhere") {
			return ""
		}
		return "You are viewing this account read only, so nothing was changed. Exit the view at the top of the page to work as yourself."
	}
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/oauth/"), strings.HasPrefix(p, "/invite/"), strings.HasPrefix(p, "/password/"),
		p == "/signup", p == "/setup", p == "/billing/return", p == billingCardReturnPath, p == "/domains/return",
		strings.HasPrefix(p, "/credentials/") && strings.HasSuffix(p, "/edit"):
		return "This page is not open in a read-only view: it signs in, shows a secret or finishes a payment as the customer. Exit the view at the top of the page to work as yourself."
	}
	return ""
}

// --- the routes ---

// viewAsStart starts a view of an account for a site admin.
func (s *Server) viewAsStart(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.message(w, http.StatusNotFound, "Account not found", "There is no such account.")
		return
	}
	target, err := s.store.AccountByID(id)
	if errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusNotFound, "Account not found", "There is no such account.")
		return
	}
	if err != nil {
		panic(err)
	}
	if target.ID == st.account.ID || target.Admin {
		s.renderAdmin(w, r, http.StatusBadRequest, "A site admin's account cannot be viewed this way. Ask them instead.", "", "")
		return
	}
	now := s.now()
	if err := s.store.startViewAs(st.session.IDHash, target.ID, now.Add(viewAsLife)); err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "view_as_started", fmt.Sprintf("account %d", target.ID))
	if m, err := s.store.MembershipOf(target.ID); err == nil {
		if err := s.store.noteSupport(m.TeamID, "viewed", "", now); err != nil {
			s.log.ErrorContext(r.Context(), "the team's activity could not note the view", "err", err)
		}
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// viewAsExit ends the session's view.
func (s *Server) viewAsExit(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	admin := st.account.ID
	if st.viewAs != nil {
		admin = st.viewAs.Admin.ID
	}
	s.endView(st.session.IDHash, admin, "the admin exited")
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// endViewBeforeSignOut ends st's view, if it has one, before a sign-out
// deletes its session.
func (s *Server) endViewBeforeSignOut(st *reqState) {
	if st == nil || st.viewAs == nil || st.session == nil {
		return
	}
	s.endView(st.session.IDHash, st.viewAs.Admin.ID, "the admin signed out")
}

// viewBannerOf is the banner for a view, or nil.
func viewBannerOf(st *reqState, now time.Time) *viewAsBanner {
	if st == nil || st.viewAs == nil || st.account == nil {
		return nil
	}
	name := st.account.Email
	if st.account.TeamName != "" {
		name = st.account.Email + " (" + st.account.TeamName + ")"
	}
	left := st.viewAs.Until.Sub(now).Round(time.Minute)
	b := &viewAsBanner{Name: name, Until: fmt.Sprintf("%d minutes left", int(left/time.Minute))}
	if st.session != nil {
		b.CSRF = st.session.CSRF
	}
	return b
}
