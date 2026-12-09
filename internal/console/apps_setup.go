package console

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// appSetup is the Finish setup button of an app whose first admin is made
// by hand (recipe bootstrap: manual). It asks the stack's gateway for a
// private setup session and sends the browser there: the gateway serves
// the app's own setup page on its setup host for 30 minutes, to this
// browser only (internal/gateway/setup.go). The page never passes through
// the console.
//
// Only the person who installed the app or a team admin may: whoever has
// the page makes the app's admin, as for publishing.
func (s *Server) appSetup(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, ok := s.loadOurApp(w, r, in)
	if !ok {
		return
	}
	st := stateOf(r)
	again := func(status int, msg string) { s.renderApp(w, r, in, c, a, status, msg, "") }
	sa, err := s.store.StackApp(st.member.TeamID, in.InstallID, a.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.logFrom(r.Context()).Error("an app's record could not be read for its setup page", "install_id", in.ID, "app_id", a.ID, "err", err)
	}
	if err != nil || (sa.CreatedBy != st.account.ID && st.member.Role != RoleAdmin) {
		again(http.StatusForbidden, "Only the person who installed this app or a team admin can open its setup page.")
		return
	}
	rec, known := s.recipes[a.Recipe]
	if !known || rec.Bootstrap == nil || !rec.Bootstrap.Manual {
		again(http.StatusConflict, "This app sets itself up; it has no setup page to open.")
		return
	}
	if a.State != "needs-setup" {
		again(http.StatusConflict, "Only an app that waits for its setup has a setup page to open.")
		return
	}
	sealed, err := s.store.SetupToken(st.member.TeamID, in.InstallID, a.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.logFrom(r.Context()).Error("an app's setup token could not be read", "install_id", in.ID, "app_id", a.ID, "err", err)
	}
	if err != nil || sealed == nil {
		again(http.StatusConflict, "This app was installed before private setup pages existed, so this console cannot open its setup page. Its setup was never finished, so it holds nothing to keep: remove it and install it again.")
		return
	}
	token, err := s.sealer.raw().Open(sealed, setupAAD(in.InstallID, a.ID))
	if err != nil {
		s.logFrom(r.Context()).Error("an app's setup token could not be opened", "install_id", in.ID, "app_id", a.ID, "err", err)
		again(http.StatusInternalServerError, "This console could not open the token for this app's setup page.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	sess, err := c.CreateSetupSession(ctx, a.ID, string(token), st.account.Email)
	clear(token)
	if err != nil {
		status, msg := s.appGatewayProblem(r, in, err)
		again(status, "The setup page could not be opened. "+msg)
		return
	}
	if !setupURLFits(in.URL, sess.URL) {
		s.audit(st.account.ID, "app_setup_refused", "stack "+in.InstallID+" app "+a.ID+": the gateway's setup link is not on its own domain")
		again(http.StatusBadGateway, "The workspace answered with a setup link that is not on its own address, so the console did not open it.")
		return
	}
	detail := "stack " + in.InstallID + " app " + a.ID + " until " + sess.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC")
	if sess.Ended != "" {
		detail += "; closed the setup page of " + sess.Ended
	}
	s.audit(st.account.ID, "app_setup_opened", detail)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, sess.URL, http.StatusSeeOther)
}

// setupAAD binds a sealed setup token to its stack and app.
func setupAAD(stackID, appID string) []byte { return []byte("setup/" + stackID + "/" + appID) }

// setupNotice says which app's setup page is open on the stack, if any,
// for an app page that shows Finish setup.
func (s *Server) setupNotice(r *http.Request, c *client.Client, a gateway.App) string {
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	cur, err := c.SetupSession(ctx)
	if err != nil || cur.AppID == "" {
		return ""
	}
	until := cur.ExpiresAt.UTC().Format("15:04 UTC")
	if cur.AppID == a.ID {
		return "Its setup page is open until " + until + ". Finish setup again closes that one and opens a new one."
	}
	return "The setup page of " + shorten(cur.AppName) + " is open in this workspace until " + until + ". A workspace opens one setup page at a time: Finish setup here closes that one."
}

// setupURLFits says the setup link is an https address on the gateway's
// setup host: hatchyard-setup.<domain> beside yard.<domain>.
func setupURLFits(gatewayURL, setup string) bool {
	u, err := url.Parse(setup)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || !strings.HasPrefix(u.Path, "/_hatchyard/setup/") {
		return false
	}
	origin, ok := setupOrigin(gatewayURL)
	if !ok {
		// A gateway reached by another name (a test, a tunnel): the link
		// must still be on a setup host.
		return strings.HasPrefix(u.Hostname(), gateway.SetupHostLabel+".")
	}
	return strings.EqualFold("https://"+u.Hostname(), origin)
}

// setupOrigin is the setup host's origin for a gateway at yard.<domain>.
func setupOrigin(gatewayURL string) (string, bool) {
	g, err := url.Parse(gatewayURL)
	if err != nil {
		return "", false
	}
	domain, ok := strings.CutPrefix(strings.ToLower(g.Hostname()), "yard.")
	if !ok || domain == "" {
		return "", false
	}
	return "https://" + gateway.SetupHost(domain), true
}
