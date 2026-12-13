package console

// Personal sign-in and roles for a server's Gitea and Jenkins (app
// accounts, phase 2). They are building blocks of the workspace, not
// apps: they have no app page, so the workspace's settings page has a
// compact section for each one the gateway offers it for, with the same
// parts as an app's card (appsignin.go): the state and its button, and
// each team member's role. Everyone on the team may sign in to them, with
// their team role unless they have one of their own. The gateway does the
// work under /api/bundles/{name} (client.BundleSignIn, SetBundleRoles,
// SetBundlePersonalSignIn); a gateway without those routes answers 404,
// and the section is not shown.
//
// The console's Open link for a tool (openTool) goes to the tool's own
// sign-in address while personal sign-in is on, when that address is
// https on one of the tool's own hosts.

import (
	"context"
	"net/http"
	"slices"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// signinTools are the building blocks that can have personal sign-in, in
// the order the settings page shows them.
var signinTools = []string{"gitea", "jenkins"}

// toolSigninsOf is the settings page's section for each of in's tools that
// has personal sign-in available; none when the workspace cannot be read
// or is older than the routes.
func (s *Server) toolSigninsOf(r *http.Request, in *Install) []*signinBox {
	c, ok := s.installClient(in)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	var out []*signinBox
	for _, name := range signinTools {
		bv, err := c.BundleSignIn(ctx, name)
		v := bundleSignin(bv)
		if err != nil || !signinAvailable(v) {
			continue
		}
		page := "/installs/" + in.ID + "/edit"
		b := &signinBox{App: platformTitle(name), Action: "/installs/" + in.ID + "/tools/" + name, CSRF: stateOf(r).session.CSRF,
			CanEdit: s.canAdmin(r), Key: name}
		b.Roles = s.roleRowsOf(in, v.Roles)
		s.signinStateOf(r, b, in, "bundle:"+name, v, page)
		out = append(out, b)
	}
	return out
}

// toolSigninNotice is the settings page's notice after a change to a
// tool's personal sign-in or roles.
func toolSigninNotice(done, tool string) string {
	if !slices.Contains(signinTools, tool) {
		return ""
	}
	switch done {
	case "signin-on", "signin-off", "roles-saved", "reach-same":
		return reachNotice(done, platformTitle(tool))
	}
	return ""
}

// toolOf is the tool a route names, when it is one that can have personal
// sign-in, and the workspace's client; it answers the request itself
// (and ok is false) otherwise. Only team admins get this far.
func (s *Server) toolOf(w http.ResponseWriter, r *http.Request, in *Install, refused string) (string, *client.Client, bool) {
	if !s.canAdmin(r) {
		s.message(w, http.StatusForbidden, "Only team admins can do this", refused)
		return "", nil, false
	}
	name := r.PathValue("bundle")
	if !slices.Contains(signinTools, name) {
		s.message(w, http.StatusNotFound, "Nothing to change", "This workspace has no such tool.")
		return "", nil, false
	}
	c, ok := s.installClient(in)
	if !ok {
		s.message(w, http.StatusInternalServerError, "This workspace is setting up", s.keyUnreadableText(r, in))
		return "", nil, false
	}
	return name, c, true
}

// toolRoles saves the roles a team admin changed for a tool.
func (s *Server) toolRoles(w http.ResponseWriter, r *http.Request, in *Install) {
	name, c, ok := s.toolOf(w, r, in, "Only a team admin can change people's roles in a tool. Ask one of them. Nothing was changed.")
	if !ok {
		return
	}
	title := platformTitle(name)
	again := func(status int, msg string) { s.renderSettings(w, r, status, in, msg, "", in.Name, nil) }
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	bv, err := c.BundleSignIn(ctx, name)
	v := bundleSignin(bv)
	if err != nil || !signinAvailable(v) {
		again(http.StatusConflict, "Personal sign-in is not available for "+title+". Nothing was changed.")
		return
	}
	changes, ok := s.roleChanges(r, in)
	if !ok {
		again(http.StatusBadRequest, "Choose Team role, Admin, Developer or Reader for people on your team. Nothing was changed.")
		return
	}
	done := "/installs/" + in.ID + "/edit?tool=" + name + "&done="
	if len(changes) == 0 {
		http.Redirect(w, r, done+"reach-same", http.StatusSeeOther)
		return
	}
	if _, err := c.SetBundleRoles(ctx, name, changes); err != nil {
		again(s.rolesProblem(r, in, err))
		return
	}
	s.audit(stateOf(r).account.ID, "tool_roles", "stack "+in.InstallID+" tool "+name+" "+plural(len(changes), "role", "roles")+" changed")
	http.Redirect(w, r, done+"roles-saved", http.StatusSeeOther)
}

// toolPersonalSignIn turns personal sign-in on or off for a tool, after
// the page asked again.
func (s *Server) toolPersonalSignIn(w http.ResponseWriter, r *http.Request, in *Install) {
	name, c, ok := s.toolOf(w, r, in, "Only a team admin can turn personal sign-in on or off. Ask one of them. Nothing was changed.")
	if !ok {
		return
	}
	again := func(status int, msg string) { s.renderSettings(w, r, status, in, msg, "", in.Name, nil) }
	on, ok := signinOnOf(r)
	if !ok {
		again(http.StatusBadRequest, "Use the button on this page and confirm it. Nothing was changed.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	bv, err := c.BundleSignIn(ctx, name)
	v := bundleSignin(bv)
	if err != nil {
		v = signinView{}
	}
	if msg := signinRefusal(v, platformTitle(name)); msg != "" {
		again(http.StatusConflict, msg)
		return
	}
	if err := c.SetBundlePersonalSignIn(ctx, name, on); err != nil {
		again(s.signinProblem(r, in, err))
		return
	}
	key := "bundle:" + name
	s.audit(stateOf(r).account.ID, "tool_personal_signin", signinDetail(in.InstallID, key, on))
	s.signinBusy.seen(in.ID, key, map[bool]string{true: gateway.SigninTurningOn, false: gateway.SigninTurningOff}[on], s.now())
	done := "signin-on"
	if !on {
		done = "signin-off"
	}
	http.Redirect(w, r, "/installs/"+in.ID+"/edit?tool="+name+"&done="+done, http.StatusSeeOther)
}

// toolSignInURL is the tool's own sign-in address while personal sign-in
// is on and the address is https on one of the tool's own hosts (urls),
// or "".
func (s *Server) toolSignInURL(ctx context.Context, in *Install, name string, urls []string) string {
	if !slices.Contains(signinTools, name) {
		return ""
	}
	c, ok := s.installClient(in)
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	bv, err := c.BundleSignIn(ctx, name)
	v := bundleSignin(bv)
	if err != nil || !signinAvailable(v) || v.PS.State != gateway.SigninOn || !signinURLOK(v.URL, urls) {
		return ""
	}
	return v.URL
}
