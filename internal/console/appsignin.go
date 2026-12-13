package console

// Personal sign-in and roles inside an app (app accounts, phase 2; spec
// docs/superpowers/specs/2026-12-12-app-accounts-design.md). On an app
// that can do it (the gateway's personal_signin.available), the "Who can
// reach it" card shows each team member's role inside the app: Admin,
// Developer or Reader, or "Team role (X)" when they have none of their
// own (a contributor's team role reads as Reader). Team admins change
// roles there; everyone else reads them. A role change never restarts
// the app: it applies the next time the person signs in to it.
//
// The gateway does the work (client.SetAppRoles, PATCH /api/apps/{id}
// {"roles": {email: role}}); only the rows that changed since the card
// was drawn are sent, so a change another admin made meanwhile is kept.
// A gateway older than the feature answers without personal_signin,
// which hides all of it.

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// errSignInSkipped stands for a read of personal sign-in that was not
// made (a removed app).
var errSignInSkipped = errors.New("not read")

// maxRoleChanges is the most roles one save may send (the gateway takes
// at most 500).
const maxRoleChanges = 500

// signinBox is the card's personal sign-in part.
type signinBox struct {
	// App is the app's name; Action where its forms post (the app's page
	// address, without a trailing slash); CSRF the session's token.
	App, Action, CSRF string
	// CanEdit: a team admin of the team that added the app.
	CanEdit bool
	// Roles is each team member's role inside the app.
	Roles []roleRow
}

// roleRow is one member's role inside the app: Role is the stored value
// (client.AppRole*, "team" when they have none of their own) and Word how
// it reads ("Developer", "Team role (Reader)"). Options are the choices a
// team admin has.
type roleRow struct {
	ID          int64
	Name, Email string
	Role, Word  string
	Options     []roleOption
}

// roleOption is one choice of the role picker.
type roleOption struct {
	Value, Label string
	Selected     bool
}

// appRoleWord is how an app role reads.
func appRoleWord(role string) string {
	switch role {
	case client.AppRoleAdmin:
		return "Admin"
	case client.AppRoleDeveloper:
		return "Developer"
	case client.AppRoleReader:
		return "Reader"
	}
	return ""
}

// teamRoleOnApp is the app role a team role gives: a contributor is a
// reader inside apps.
func teamRoleOnApp(teamRole string) string {
	switch teamRole {
	case string(RoleAdmin):
		return client.AppRoleAdmin
	case string(RoleDeveloper):
		return client.AppRoleDeveloper
	}
	return client.AppRoleReader
}

// appRoleOK says whether role is one a person may be given.
func appRoleOK(role string) bool {
	return role == client.AppRoleTeam || appRoleWord(role) != ""
}

// roleOf is a member's own role in roles (by email, in any case), or
// "team" when they have none.
func roleOf(roles map[string]string, email string) string {
	for k, v := range roles {
		if strings.EqualFold(k, email) && appRoleWord(v) != "" {
			return v
		}
	}
	return client.AppRoleTeam
}

// signinAvailable says whether a read of an app answered with personal
// sign-in, and the app can do it.
func signinAvailable(v client.AppSignInView) bool {
	return v.PersonalSignIn != nil && v.PersonalSignIn.Available
}

// signinBoxOf draws the personal sign-in part for app a from the read v
// (err its error), or nil when it is hidden: the read failed, the
// gateway is older than the feature, or the app cannot do it.
func (s *Server) signinBoxOf(r *http.Request, in *Install, a gateway.App, ours bool, v client.AppSignInView, err error) *signinBox {
	if err != nil || !signinAvailable(v) || appGone(a.State) || !isInstallID(a.ID) {
		return nil
	}
	b := &signinBox{App: shorten(a.Name), Action: "/installs/" + in.ID + "/apps/" + a.ID, CSRF: stateOf(r).session.CSRF,
		CanEdit: ours && s.canAdmin(r)}
	b.Roles = s.roleRowsOf(in, v.Roles)
	return b
}

// roleRowsOf is each member of in's team with their role in roles.
func (s *Server) roleRowsOf(in *Install, roles map[string]string) []roleRow {
	ms, err := s.store.doorMembers(in.TeamID, s.now())
	if err != nil {
		panic(err)
	}
	var out []roleRow
	for _, m := range ms {
		name := m.Name
		if name == "" {
			name = m.Email
		}
		team := "Team role (" + appRoleWord(teamRoleOnApp(m.Role)) + ")"
		row := roleRow{ID: m.ID, Name: name, Email: m.Email, Role: roleOf(roles, m.Email)}
		row.Word = appRoleWord(row.Role)
		if row.Role == client.AppRoleTeam {
			row.Word = team
		}
		for _, o := range []roleOption{{client.AppRoleTeam, team, false}, {client.AppRoleAdmin, "Admin", false},
			{client.AppRoleDeveloper, "Developer", false}, {client.AppRoleReader, "Reader", false}} {
			o.Selected = o.Value == row.Role
			row.Options = append(row.Options, o)
		}
		out = append(out, row)
	}
	return out
}

// appRoles saves the roles a team admin changed on the card. Only a team
// admin of the team that added the app may; the CSRF token and the
// origin were checked before this runs.
func (s *Server) appRoles(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.message(w, http.StatusForbidden, "Only team admins can do this",
			"Only a team admin can change people's roles in an app. Ask one of them. Nothing was changed.")
		return
	}
	c, a, ok := s.loadOurApp(w, r, in)
	if !ok {
		return
	}
	if appGone(a.State) {
		s.appNotFound(w)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	v, err := c.AppSignIn(ctx, a.ID)
	if err != nil {
		status, msg := s.appGatewayProblem(r, in, err)
		s.renderApp(w, r, in, c, a, status, msg, "")
		return
	}
	if !signinAvailable(v) {
		s.renderApp(w, r, in, c, a, http.StatusConflict, "Personal sign-in is not available for "+shorten(a.Name)+". Nothing was changed.", "")
		return
	}
	changes, ok := s.roleChanges(r, in)
	if !ok {
		s.renderApp(w, r, in, c, a, http.StatusBadRequest, "Choose Team role, Admin, Developer or Reader for people on your team. Nothing was changed.", "")
		return
	}
	if len(changes) == 0 {
		http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID+"?done="+reachDone(gateway.AllowUnchanged), http.StatusSeeOther)
		return
	}
	if _, err := c.SetAppRoles(ctx, a.ID, changes); err != nil {
		status, msg := s.rolesProblem(r, in, err)
		s.renderApp(w, r, in, c, a, status, msg, "")
		return
	}
	s.audit(stateOf(r).account.ID, "app_roles", "stack "+in.InstallID+" app "+a.ID+" "+plural(len(changes), "role", "roles")+" changed")
	s.readsDrop(in.ID)
	http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID+"?done=roles-saved", http.StatusSeeOther)
}

// roleChanges is the roles the form changed, by email: each "role.<id>"
// that differs from its "rolewas.<id>" (the role when the card was
// drawn). Only team members may be given one; a person who left the team
// since the card was drawn is skipped. ok is false for anything else.
func (s *Server) roleChanges(r *http.Request, in *Install) (map[string]string, bool) {
	ms, err := s.store.doorMembers(in.TeamID, s.now())
	if err != nil {
		panic(err)
	}
	emails := map[int64]string{}
	for _, m := range ms {
		emails[m.ID] = m.Email
	}
	out := map[string]string{}
	for field, vals := range r.PostForm {
		raw, isRole := strings.CutPrefix(field, "role.")
		if !isRole {
			continue
		}
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || len(vals) != 1 || !appRoleOK(vals[0]) {
			return nil, false
		}
		email, member := emails[id]
		if !member {
			if r.PostForm.Has("rolewas." + raw) {
				continue
			}
			return nil, false
		}
		if vals[0] != r.PostForm.Get("rolewas."+raw) {
			out[email] = vals[0]
		}
	}
	if len(out) > maxRoleChanges {
		return nil, false
	}
	return out, true
}

// rolesProblem is the status and sentence for a role change the gateway
// refused: its own plain words for a 400 (a person not on the team), and
// the page's usual sentences otherwise.
func (s *Server) rolesProblem(r *http.Request, in *Install, err error) (int, string) {
	if client.StatusCode(err) == http.StatusBadRequest {
		if t := client.RefusalText(err); t != "" {
			return http.StatusBadRequest, sentence(t) + " Nothing was changed."
		}
	}
	if st := client.StatusCode(err); st == http.StatusNotFound || st == http.StatusMethodNotAllowed {
		return http.StatusConflict, oldGatewayText
	}
	return s.appGatewayProblem(r, in, err)
}
