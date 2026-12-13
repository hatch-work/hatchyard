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
//
// Turning personal sign-in on or off restarts the app for about a minute,
// so it is only ever the click of a team admin, said on the button, and
// asked again on the page itself (?confirm=signin) before anything is
// sent (client.SetPersonalSignIn). There are no restart windows yet: the
// click is the chosen time. While it turns on or off the card says so and
// has no button, the page refreshes itself through the freshness poll
// (signinWatch), and the gateway refuses a second change with 409. When
// it failed, the card shows the gateway's sentence as Needs your input,
// with Try again, which sends the same change again.

import (
	"context"
	"errors"
	"net/http"
	"net/url"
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
	// Key tells the parts of one page apart ("app", "gitea").
	Key string
	// Word is personal sign-in's state in words: "Off", "Turning on…",
	// "On" or "Turning off…"; Failed shows Message as Needs your input
	// instead. Message is the gateway's sentence, shown in any state.
	// Busy: it is turning on or off.
	Word, Message string
	Failed, Busy  bool
	// Choices are the buttons a team admin has: one, or Turn on and Turn
	// off when a failed change's direction is not known. Confirm is the
	// one whose second step is drawn instead (?confirm=signin-<key>-on or
	// -off); Cancel is where its Cancel goes.
	Choices []signinChoice
	Confirm *signinChoice
	// Retry labels a failed change's one button Try again.
	Retry  bool
	Cancel string
}

// signinChoice is one button: the change it sends, its label, the
// sentence beside it and the address of its second step.
type signinChoice struct {
	On                   bool
	Button, Notice, Href string
}

// signinNotYetText is the line when a server's Hatchyard does not have
// personal sign-in for a tool yet.
const signinNotYetText = "Personal sign-in is not available on this server yet. Nothing was changed."

// signinFallback is the line for a gateway sentence a customer should not
// read (signinWords).
const signinFallback = "Personal sign-in could not be changed. Try again, or contact support."

// signinWords are words of how the service runs, which a customer never
// reads: a gateway sentence with one is replaced by signinFallback.
var signinWords = []string{"oidc", "oauth", "client", "bundle", "droplet"}

// signinMessage is the gateway's sentence as the card shows it.
func signinMessage(msg string) string {
	msg = sentence(shorten(msg))
	low := strings.ToLower(msg)
	for _, w := range signinWords {
		if strings.Contains(low, w) {
			return signinFallback
		}
	}
	return msg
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
		CanEdit: ours && s.canAdmin(r), Key: "app"}
	b.Roles = s.roleRowsOf(in, v.Roles)
	s.signinStateOf(r, b, in, a.ID, v, b.Action)
	return b
}

// signinStateOf fills in b's state line and buttons from the read v, for
// the app or building block key (an app id or "bundle:<name>") of in, on
// the page at page, and records the state for the freshness poll
// (signinWatch).
func (s *Server) signinStateOf(r *http.Request, b *signinBox, in *Install, key string, v client.AppSignInView, page string) {
	ps := *v.PersonalSignIn
	b.Cancel = page
	// The gateway's sentence shows in every state: an app may need an
	// upgrade first, for example, while it is still off.
	if ps.Message != "" {
		b.Message = signinMessage(ps.Message)
	}
	turnOn, turnOff := true, true
	switch ps.State {
	case client.SignInOn:
		b.Word, turnOn = "On", false
	case client.SignInTurningOn:
		b.Word, b.Busy = "Turning on…", true
	case client.SignInTurningOff:
		b.Word, b.Busy = "Turning off…", true
	case client.SignInFailed:
		b.Failed = true
		if b.Message == "" {
			b.Message = "Personal sign-in could not be changed."
		}
		var retry bool
		turnOn, turnOff, retry = s.failedDirection(in, key, v)
		b.Retry = retry
	default:
		b.Word, turnOff = "Off", false
	}
	if !b.Busy && b.CanEdit {
		for _, on := range []bool{true, false} {
			if (on && !turnOn) || (!on && !turnOff) {
				continue
			}
			c := signinChoice{On: on, Button: "Turn on personal sign-in", Notice: "Turns on personal sign-in. " + b.App + " restarts for about a minute.",
				Href: page + "?confirm=signin-" + b.Key + "-on#signin-" + b.Key}
			if !on {
				c.Button, c.Notice, c.Href = "Turn off personal sign-in", "Turns off personal sign-in. "+b.App+" restarts for about a minute.",
					page+"?confirm=signin-"+b.Key+"-off#signin-"+b.Key
			}
			if b.Retry {
				c.Button = "Try again"
			}
			b.Choices = append(b.Choices, c)
		}
		if r.Method == http.MethodGet {
			want := r.URL.Query().Get("confirm")
			for i := range b.Choices {
				if want == "signin-"+b.Key+map[bool]string{true: "-on", false: "-off"}[b.Choices[i].On] {
					b.Confirm = &b.Choices[i]
				}
			}
		}
	}
	s.signinBusy.seen(in.ID, key, ps.State, s.now())
}

// failedDirection is which change to offer after a failed one (turnOn,
// turnOff; both when it cannot tell), and whether it is the same change
// again (retry, "Try again"). The gateway's own words come first: a
// sentence that says to turn it off (and on again, after the app's main
// address moved) offers Turn off. Then the change last asked for here (the
// audit log), the change this console last saw on its way, and a sign-in
// address (it was on, so it was being turned off).
func (s *Server) failedDirection(in *Install, key string, v client.AppSignInView) (turnOn, turnOff, retry bool) {
	if v.PersonalSignIn != nil && strings.Contains(strings.ToLower(v.PersonalSignIn.Message), "turn off") {
		return false, true, false
	}
	if on, ok := s.store.lastSignInChange(in.InstallID, key); ok {
		return on, !on, true
	}
	switch s.signinBusy.last(in.ID, key) {
	case client.SignInTurningOn:
		return true, false, true
	case client.SignInTurningOff:
		return false, true, true
	}
	if v.SignInURL != "" {
		return false, true, true
	}
	return true, true, false
}

// signinOpen points app a's Open at its own sign-in address while
// personal sign-in is on, and makes its admin login the emergency one,
// for team admins only. v is the read of a (err its error).
func (s *Server) signinOpen(r *http.Request, av *appView, a gateway.App, v client.AppSignInView, err error) {
	av.LoginWord = "Admin login"
	if err != nil && !errors.Is(err, errSignInSkipped) {
		// Not known whether it is the emergency login: only team admins
		// see it (fail closed).
		av.LoginHidden = !s.canAdmin(r)
		return
	}
	if err != nil || !signinInEffect(v) {
		return
	}
	av.LoginWord, av.Emergency, av.LoginHidden = "Emergency admin login", true, !s.canAdmin(r)
	if av.OpenURL != "" && av.OpenURL != "#setup" && v.PersonalSignIn.State == client.SignInOn && signinURLOK(v.SignInURL, appURLs(a)) {
		av.OpenURL = v.SignInURL
	}
}

// signinInEffect says whether people sign in to the app as themselves:
// personal sign-in is on, or still on while it turns off.
func signinInEffect(v client.AppSignInView) bool {
	return signinAvailable(v) && (v.PersonalSignIn.State == client.SignInOn || v.PersonalSignIn.State == client.SignInTurningOff)
}

// signinURLOK says whether raw, a sign-in address the gateway gave, may
// be linked: https, no user, and its host one of the app's own addresses
// (urls, "https://<host>") as the console knows them. Anything else is
// ignored, and Open goes where it always does.
func signinURLOK(raw string, urls []string) bool {
	if len(raw) > 2048 {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || u.Host == "" || u.Port() != "" {
		return false
	}
	for _, own := range urls {
		if strings.EqualFold("https://"+u.Host, own) {
			return true
		}
	}
	return false
}

// signinDetail is the audit detail of a change of personal sign-in.
func signinDetail(installID, key string, on bool) string {
	what := "app " + key
	if name, ok := strings.CutPrefix(key, "bundle:"); ok {
		what = "tool " + name
	}
	if on {
		return "stack " + installID + " " + what + " on"
	}
	return "stack " + installID + " " + what + " off"
}

// lastSignInChange is the change last asked for key's personal sign-in on
// the stack (true for on), from the audit log; ok is false when none is
// recorded.
func (s *Store) lastSignInChange(installID, key string) (on, ok bool) {
	var detail string
	err := s.db.QueryRow(`SELECT detail FROM audit WHERE action IN ('app_personal_signin', 'tool_personal_signin') AND detail IN (?, ?) ORDER BY id DESC LIMIT 1`,
		signinDetail(installID, key, true), signinDetail(installID, key, false)).Scan(&detail)
	if err != nil {
		return false, false
	}
	return strings.HasSuffix(detail, " on"), true
}

// appPersonalSignIn turns personal sign-in on or off for an app, after
// the page asked again. Only a team admin of the team that added it may;
// the CSRF token and the origin were checked before this runs.
func (s *Server) appPersonalSignIn(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canAdmin(r) {
		s.message(w, http.StatusForbidden, "Only team admins can do this",
			"Only a team admin can turn personal sign-in on or off. Ask one of them. Nothing was changed.")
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
	on, ok := signinOnOf(r)
	if !ok {
		s.renderApp(w, r, in, c, a, http.StatusBadRequest, "Use the button on this page and confirm it. Nothing was changed.", "")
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
	if msg := signinRefusal(v, shorten(a.Name)); msg != "" {
		s.renderApp(w, r, in, c, a, http.StatusConflict, msg, "")
		return
	}
	if err := c.SetPersonalSignIn(ctx, a.ID, on); err != nil {
		status, msg := s.signinProblem(r, in, err)
		s.renderApp(w, r, in, c, a, status, msg, "")
		return
	}
	s.audit(stateOf(r).account.ID, "app_personal_signin", signinDetail(in.InstallID, a.ID, on))
	s.signinBusy.seen(in.ID, a.ID, map[bool]string{true: client.SignInTurningOn, false: client.SignInTurningOff}[on], s.now())
	s.readsDrop(in.ID)
	done := "signin-on"
	if !on {
		done = "signin-off"
	}
	http.Redirect(w, r, "/installs/"+in.ID+"/apps/"+a.ID+"?done="+done, http.StatusSeeOther)
}

// signinOnOf is the change a confirmed form asks for: on "true" or
// "false", with confirm "yes" from the page's second step.
func signinOnOf(r *http.Request) (on, ok bool) {
	if r.PostForm.Get("confirm") != "yes" {
		return false, false
	}
	switch r.PostForm.Get("on") {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// signinRefusal is why personal sign-in cannot change now, from a read
// just made, or "": it is not available, or a change is on its way (a
// second click).
func signinRefusal(v client.AppSignInView, name string) string {
	switch {
	case !signinAvailable(v):
		return "Personal sign-in is not available for " + name + ". Nothing was changed."
	case v.PersonalSignIn.State == client.SignInTurningOn:
		return "Personal sign-in for " + name + " is already turning on. Wait until it is done."
	case v.PersonalSignIn.State == client.SignInTurningOff:
		return "Personal sign-in for " + name + " is already turning off. Wait until it is done."
	}
	return ""
}

// signinProblem is the status and sentence for a change of personal
// sign-in the gateway refused: its own plain reason for a 409 (stopped,
// another change running), and the page's usual sentences otherwise.
func (s *Server) signinProblem(r *http.Request, in *Install, err error) (int, string) {
	if errors.Is(err, client.ErrNoPersonalSignIn) {
		return http.StatusConflict, signinNotYetText
	}
	if client.StatusCode(err) == http.StatusConflict {
		if t := client.RefusalText(err); t != "" {
			return http.StatusConflict, sentence(t) + " Nothing was changed."
		}
	}
	if st := client.StatusCode(err); st == http.StatusNotFound || st == http.StatusMethodNotAllowed {
		return http.StatusConflict, oldGatewayText
	}
	return s.appGatewayProblem(r, in, err)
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
	if errors.Is(err, client.ErrNoPersonalSignIn) {
		return http.StatusConflict, signinNotYetText
	}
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
