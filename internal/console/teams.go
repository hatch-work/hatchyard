package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/mail"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/vault"
)

// teamAuth is the console's vault.Authorizer and vault.Directory: the
// vault's role table, after refusing anyone whose access has ended, over
// the console's memberships.
type teamAuth struct {
	store *Store
	now   func() time.Time
}

// Can implements vault.Authorizer.
func (a teamAuth) Can(m vault.Member, act vault.Action, c *vault.Credential) bool {
	if m.Expired(a.now()) {
		return false
	}
	return vault.Roles{}.Can(m, act, c)
}

// Member implements vault.Directory.
func (a teamAuth) Member(_ context.Context, teamID, accountID int64) (vault.Member, error) {
	m, err := a.store.TeamMember(teamID, accountID)
	if err != nil {
		return vault.Member{}, err
	}
	return m.vaultMember(), nil
}

func (m Membership) vaultMember() vault.Member {
	return vault.Member{TeamID: m.TeamID, AccountID: m.AccountID, Role: m.Role, Expires: m.Expires}
}

// requireRole is requireSession plus a role the member must have.
func (s *Server) requireRole(h http.HandlerFunc, roles ...Role) http.HandlerFunc {
	return s.requireSession(func(w http.ResponseWriter, r *http.Request) {
		got := stateOf(r).member.Role
		for _, want := range roles {
			if got == want {
				h(w, r)
				return
			}
		}
		if len(roles) == 1 && roles[0] == RoleAdmin {
			s.message(w, http.StatusForbidden, "Team admins only", "Only an admin of your team can do this.")
			return
		}
		s.message(w, http.StatusForbidden, "Not for your role", "Your role in the team does not include this page.")
	})
}

// memberHandler serves a route that takes a member's account id. It only
// ever gets a member of the signed-in admin's own team.
type memberHandler func(w http.ResponseWriter, r *http.Request, m *Membership)

type memberRoute struct {
	pattern string
	h       memberHandler
}

// memberRoutes are every route that takes a member id. Handler registers
// them only through withMember, and the sweep walks them.
func memberRoutes(s *Server) []memberRoute {
	return []memberRoute{
		{"POST /team/members/{id}/remove", s.removeMember},
		{"POST /team/members/{id}/role", s.changeRole},
		{"POST /team/members/{id}/approver", s.setApprover},
	}
}

// withMember checks the signed-in account is a team admin and loads the
// member named by {id} from that team. Anyone else, an unknown id and a
// malformed one all get the same 404.
func (s *Server) withMember(h memberHandler) http.HandlerFunc {
	return s.requireRole(func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil || id <= 0 {
			s.memberNotFound(w)
			return
		}
		m, err := s.store.TeamMember(stateOf(r).member.TeamID, id)
		if errors.Is(err, ErrNotFound) {
			s.memberNotFound(w)
			return
		}
		if err != nil {
			panic(err)
		}
		h(w, r, &m)
	}, RoleAdmin)
}

func (s *Server) memberNotFound(w http.ResponseWriter) {
	s.message(w, http.StatusNotFound, "Member not found", "There is no such member in your team. Go to the team page to see its members.")
}

// memberRow is what the team page draws for a member.
type memberRow struct {
	ID      int64
	Email   string
	Role    string
	Expires string
	Self    bool
	Avatar  Avatar
	// Approver: an admin marked them "Can approve changes"; Admin: they
	// approve by their role. ApproverLabel and AdminNote are the words
	// (changequeue_words.go).
	Approver bool
	Admin    bool
	// MayApprove: their role may take the mark (developers only).
	MayApprove               bool
	ApproverLabel, AdminNote string
	// Access is when their access ends, in words; Contributor says the
	// row's More menu offers to change it (only contributors have an end).
	Access      string
	AccessDate  *localDate
	Contributor bool
	// Days is the days of access left, rounded up, for the access form;
	// "" when there is no end.
	Days string
}

// More says the row has a More menu: something an admin can change
// besides the role.
func (m memberRow) More() bool { return m.MayApprove || m.Contributor || !m.Self }

// roleConfirm asks a team admin to confirm a change that grants or takes
// away admin before it is saved.
type roleConfirm struct {
	ID          int64
	Role, Days  string
	Title, Text string
}

// teamOpts are what a Team page draws beyond its members: the Changes
// section as an admin sent it, the Private network asking to confirm
// turning a server's network off, a role change to confirm, and whether
// the invite form is open.
type teamOpts struct {
	changes    *teamChangesView
	offConfirm *netOffConfirm
	role       *roleConfirm
	inviteOpen bool
}

func (s *Server) teamPage(w http.ResponseWriter, r *http.Request) {
	s.renderTeam(w, r, http.StatusOK, "", "", "")
}

func (s *Server) renderTeam(w http.ResponseWriter, r *http.Request, status int, errMsg, notice, link string) {
	s.renderTeamWith(w, r, status, errMsg, notice, link, nil)
}

// renderTeamWith is renderTeam with the Changes section as changes, when
// set: what an admin sent, drawn again with its refusal.
func (s *Server) renderTeamWith(w http.ResponseWriter, r *http.Request, status int, errMsg, notice, link string, changes *teamChangesView) {
	s.renderTeamPage(w, r, status, errMsg, notice, link, changes, nil)
}

// renderTeamPage is renderTeamWith with the Private network card asking to
// confirm turning a server's network off, when offConfirm is set.
func (s *Server) renderTeamPage(w http.ResponseWriter, r *http.Request, status int, errMsg, notice, link string, changes *teamChangesView, offConfirm *netOffConfirm) {
	s.renderTeamOpts(w, r, status, errMsg, notice, link, teamOpts{changes: changes, offConfirm: offConfirm})
}

// renderTeamOpts draws the Team page with o.
func (s *Server) renderTeamOpts(w http.ResponseWriter, r *http.Request, status int, errMsg, notice, link string, o teamOpts) {
	changes, offConfirm := o.changes, o.offConfirm
	st := stateOf(r)
	me := st.member
	members, err := s.store.TeamMembers(me.TeamID)
	if err != nil {
		panic(err)
	}
	p := page{Title: "Team", Account: st.account, CSRF: st.session.CSRF, Error: errMsg, Notice: notice, NewLink: link,
		TeamAdmin: me.Role == RoleAdmin, MaxDays: maxContributorDays, RoleConfirm: o.role, InviteOpen: o.inviteOpen || link != "", MailOn: s.mail != nil}
	approvers, err := s.store.ChangeApprovers(me.TeamID)
	if err != nil {
		panic(err)
	}
	for _, m := range members {
		row := memberRow{ID: m.AccountID, Email: m.Email, Role: string(m.Role), Expires: "no end", Self: m.AccountID == me.AccountID, Avatar: avatarOf(m.AccountID, m.Email, m.AvatarStyle, m.AvatarColour, m.AvatarPhoto),
			Admin: m.Role == RoleAdmin, Approver: countsAsApprover(m.Role, approvers[m.AccountID]), MayApprove: m.Role == approverRole, ApproverLabel: changeApproverLabel, AdminNote: changeAdminApproves,
			Access: "No end date", Contributor: m.Role == RoleContributor}
		if !m.Expires.IsZero() {
			row.Expires = day(m.Expires)
			d := localDateOf(m.Expires)
			row.Access, row.AccessDate = "Access ends", &d
			if m.Expired(s.now()) {
				row.Expires += " (ended)"
				row.Access = "Access ended"
			} else if left := m.Expires.Sub(s.now()); left > 0 {
				row.Days = strconv.Itoa(min(maxContributorDays, int((left+24*time.Hour-1)/(24*time.Hour))))
			}
		}
		p.Members = append(p.Members, row)
	}
	if p.TeamAdmin {
		plan, err := s.store.TeamPlan(me.TeamID)
		if err != nil {
			panic(err)
		}
		p.PlanLine = fmt.Sprintf("Plan: %s · tool call history shown %d days", planName(plan), visibleDaysFor(plan))
		if p.TeamSettings, err = s.teamSettingRows(me.TeamID); err != nil {
			panic(err)
		}
		if p.TeamNet = s.teamNetworkOf(r, me.TeamID); p.TeamNet != nil {
			p.TeamNet.Confirm = offConfirm
		}
		if p.TeamChanges = changes; changes == nil {
			if p.TeamChanges, err = s.teamChangesOf(r, me.TeamID); err != nil {
				panic(err)
			}
		}
		invs, err := s.store.ListTeamInvites(me.TeamID, 50)
		if err != nil {
			panic(err)
		}
		now := s.now()
		for _, inv := range invs {
			row := inviteRow{ID: inv.ID, Lock: inv.EmailLock, Created: day(inv.CreatedAt), Expires: day(inv.ExpiresAt), Status: "waiting", Role: string(inv.Role), Open: true,
				CreatedOn: localDateOf(inv.CreatedAt), ExpiresOn: localDateOf(inv.ExpiresAt)}
			switch {
			case inv.Used:
				row.Status, row.Open = "used", false
			case inv.Withdrawn:
				row.Status, row.Open = "withdrawn", false
			case !inv.ExpiresAt.After(now):
				row.Status, row.Open = "expired", false
			}
			if row.Lock == "" {
				row.Lock = "Anyone with the link"
			}
			if row.Open {
				p.Invites = append(p.Invites, row)
			} else {
				p.PastInvites = append(p.PastInvites, row)
			}
		}
	}
	s.render(w, status, "team", p)
}

// roleAndDays reads a role and, for a contributor, the days of access:
// blank for no end date, or 1 to maxContributorDays. The error is a plain
// sentence for the page.
func roleAndDays(r *http.Request) (Role, int, string) {
	role := Role(r.PostForm.Get("role"))
	if !role.Valid() {
		return "", 0, "Choose a role: admin, developer or contributor."
	}
	if role != RoleContributor {
		return role, 0, ""
	}
	raw := strings.TrimSpace(r.PostForm.Get("days"))
	if raw == "" {
		return role, 0, ""
	}
	days, err := strconv.Atoi(raw)
	if err != nil || days < 1 || days > maxContributorDays {
		return "", 0, fmt.Sprintf("Access ends: give a number of days from 1 to %d, or leave it blank to keep access until removed.", maxContributorDays)
	}
	return role, days, ""
}

func (s *Server) teamInvite(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	lock := normalizeEmail(r.PostForm.Get("email"))
	if lock != "" && !validEmail(lock) {
		s.renderTeamOpts(w, r, http.StatusBadRequest, "That is not an email address. Leave it empty to let any email use the invite.", "", "", teamOpts{inviteOpen: true})
		return
	}
	role, days, msg := roleAndDays(r)
	if msg != "" {
		s.renderTeamOpts(w, r, http.StatusBadRequest, msg, "", "", teamOpts{inviteOpen: true})
		return
	}
	tok, err := randomToken()
	if err != nil {
		panic(err)
	}
	now := s.now()
	life, lifeText := inviteLife, "7 days"
	if role == RoleAdmin {
		life, lifeText = adminInviteLife, "48 hours"
	}
	err = s.store.CreateTeamInvite(hashToken(tok), lock, st.account.ID, st.member.TeamID, role, days, now, now.Add(life))
	if errors.Is(err, ErrTooManyInvites) {
		s.renderTeamOpts(w, r, http.StatusTooManyRequests, fmt.Sprintf("Your team already has %d open invites. Withdraw some first.", maxOpenTeamInvites), "", "", teamOpts{inviteOpen: true})
		return
	}
	if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "team_invite_created", fmt.Sprintf("team %d role %s", st.member.TeamID, role))
	link := s.publicURL + "/invite/" + tok
	notice := "The invite link is below. It is shown only now, works once and expires in " + lifeText + ". It stops working if you leave the team or stop being its admin."
	if lock != "" && s.mail != nil {
		if s.sendInviteMail(r.Context(), st.account.Email, st.member.TeamID, lock, role, link, lifeText) {
			s.audit(st.account.ID, "team_invite_mailed", fmt.Sprintf("team %d role %s", st.member.TeamID, role))
			notice = "We emailed the invite to " + lock + ". The link is also below, shown only now: it works once and expires in " + lifeText + "."
		} else {
			notice = "The email to " + lock + " could not be sent, so send them the link below yourself. It is shown only now, works once and expires in " + lifeText + "."
		}
	}
	s.renderTeam(w, r, http.StatusCreated, "", notice, link)
}

// inviteSubject is the subject of an invite email. The team's name stays
// in the body: it is the customer's own text.
const inviteSubject = "You are invited to a team on Hatchyard"

// sendInviteMail emails the invite link to the address it is locked to,
// and says whether it went. It is sent now, not through the outbox, so the
// link is never stored readable. Neither the link nor the address is
// logged.
func (s *Server) sendInviteMail(ctx context.Context, from string, teamID int64, to string, role Role, link, lifeText string) bool {
	team := "your team"
	if t, err := s.store.Team(teamID); err == nil && t.Name != "" {
		team = "the team " + t.Name
	}
	text := from + " invited you to join " + team + " on Hatchyard as " + string(role) + ".\n\n" +
		"Open this link to accept. It works once and expires in " + lifeText + ":\n\n" + link + "\n\n" +
		"If you did not expect this email, you can ignore it.\n"
	mctx, cancel := context.WithTimeout(ctx, mail.DefaultTimeout)
	defer cancel()
	if err := s.mail.Send(mctx, mail.Message{To: to, Subject: inviteSubject, Text: text}); err != nil {
		s.log.WarnContext(ctx, "a team invite email could not be sent; the admin was told to send the link themselves", "team_id", teamID, "err", obs.HidePII(err.Error()))
		return false
	}
	return true
}

// lastTeamAdmin says the team has one admin.
func (s *Server) lastTeamAdmin(teamID int64) (bool, error) {
	members, err := s.store.TeamMembers(teamID)
	if err != nil {
		return false, err
	}
	n := 0
	for _, m := range members {
		if m.Role == RoleAdmin {
			n++
		}
	}
	return n <= 1, nil
}

// adminInviteLife is how long an invite to join a team as admin works.
const adminInviteLife = 48 * time.Hour

func (s *Server) withdrawInvite(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err == nil && id > 0 {
		err = s.store.WithdrawInvite(st.member.TeamID, id, s.now())
	} else {
		err = ErrNotFound
	}
	if errors.Is(err, ErrNotFound) {
		s.message(w, http.StatusNotFound, "Invite not found", "There is no open invite at this address in your team. Go to the team page to see its invites.")
		return
	}
	if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "team_invite_withdrawn", fmt.Sprintf("team %d invite %d", st.member.TeamID, id))
	s.renderTeam(w, r, http.StatusOK, "", "The invite was withdrawn. Its link no longer works.", "")
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request, m *Membership) {
	st := stateOf(r)
	if m.AccountID == st.account.ID {
		s.renderTeam(w, r, http.StatusBadRequest, "You cannot remove yourself. Ask another admin of the team.", "", "")
		return
	}
	n, err := s.store.RemoveMember(m.TeamID, m.AccountID, s.now())
	switch {
	case errors.Is(err, ErrLastTeamAdmin):
		s.renderTeam(w, r, http.StatusBadRequest, "That is the team's last admin. Make someone else an admin first.", "", "")
		return
	case errors.Is(err, ErrNotFound):
		s.memberNotFound(w)
		return
	case err != nil:
		panic(err)
	}
	s.audit(st.account.ID, "member_removed", fmt.Sprintf("team %d account %d orphaned %d", m.TeamID, m.AccountID, n))
	// They approve nothing more: every server hears now, not at the sweep.
	if err := s.store.dropChangeApprover(m.TeamID, m.AccountID); err != nil {
		panic(err)
	}
	s.pushChangePolicyAll(r.Context(), m.TeamID)
	// Their VPN devices stop working now; the member drop sweep tries
	// again on a server that did not answer (door_members.go).
	s.revokeMemberVPNsAll(r.Context(), m.TeamID, m.AccountID)
	notice := m.Email + " was removed from the team and signed out."
	if n > 0 {
		notice += fmt.Sprintf(" %d personal credential(s) of theirs are kept sealed and can no longer be used. Delete them on the Credentials page, and revoke them at the provider: Hatchyard cannot do that.", n)
	}
	s.renderTeam(w, r, http.StatusOK, "", notice, "")
}

func (s *Server) changeRole(w http.ResponseWriter, r *http.Request, m *Membership) {
	st := stateOf(r)
	role, days, msg := roleAndDays(r)
	if msg != "" {
		s.renderTeam(w, r, http.StatusBadRequest, msg, "", "")
		return
	}
	// Granting or taking away admin is asked again before it is saved,
	// unless it would be refused anyway (the team's last admin).
	if (role == RoleAdmin) != (m.Role == RoleAdmin) && r.PostForm.Get("confirm") != "yes" {
		if m.Role == RoleAdmin {
			last, err := s.lastTeamAdmin(m.TeamID)
			if err != nil {
				panic(err)
			}
			if last {
				s.renderTeam(w, r, http.StatusBadRequest, "That is the team's last admin. Make someone else an admin first.", "", "")
				return
			}
		}
		c := &roleConfirm{ID: m.AccountID, Role: string(role), Days: strings.TrimSpace(r.PostForm.Get("days"))}
		switch {
		case role == RoleAdmin:
			c.Title, c.Text = "Make "+m.Email+" an admin?", "Admins manage the team, its members, its credentials and its workspaces."
		case m.AccountID == st.account.ID:
			c.Title, c.Text = "Stop being an admin?", "You become a "+string(role)+" and can no longer manage the team. Only another admin can make you an admin again."
		default:
			c.Title, c.Text = "Stop "+m.Email+" being an admin?", "They become a "+string(role)+" and can no longer manage the team."
		}
		s.renderTeamOpts(w, r, http.StatusOK, "", "", "", teamOpts{role: c})
		return
	}
	var expires time.Time
	if days > 0 {
		expires = s.now().Add(time.Duration(days) * 24 * time.Hour)
	}
	err := s.store.SetRole(m.TeamID, m.AccountID, role, expires, s.now())
	switch {
	case errors.Is(err, ErrLastTeamAdmin):
		s.renderTeam(w, r, http.StatusBadRequest, "That is the team's last admin. Make someone else an admin first.", "", "")
		return
	case errors.Is(err, ErrNotFound):
		s.memberNotFound(w)
		return
	case err != nil:
		panic(err)
	}
	s.audit(st.account.ID, "member_role_changed", fmt.Sprintf("team %d account %d role %s", m.TeamID, m.AccountID, role))
	// A role decides who approves and whose AI has free rein: a new role
	// drops the approver mark (an admin sets it again for a developer),
	// and every server hears now, not at the sweep.
	if role != m.Role {
		if err := s.store.dropChangeApprover(m.TeamID, m.AccountID); err != nil {
			panic(err)
		}
	}
	s.pushChangePolicyAll(r.Context(), m.TeamID)
	if m.AccountID == st.account.ID && role != RoleAdmin {
		http.Redirect(w, r, "/credentials", http.StatusSeeOther)
		return
	}
	// The page reloads the members, so it shows the new role.
	s.renderTeam(w, r, http.StatusOK, "", m.Email+" is now "+string(role)+".", "")
}
