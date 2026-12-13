package console

// An app's admin login, made by its bootstrap. The stack gives it once; the
// console shows it on the next page only, to the member who installed the
// app, and saves it as a personal app.login credential in their vault. It
// is never written to the console's database in the clear, never logged and
// never shown again.

import (
	"context"
	"net/http"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/vault"
)

// LoginCredentialType is the credential type an app's admin login is saved as.
const LoginCredentialType = "app.login"

// revealAAD binds a sealed reveal token to its stack and app.
func revealAAD(stackID, appID string) []byte { return []byte("reveal/" + stackID + "/" + appID) }

// shownLogin is the admin login drawn once on the app page.
type shownLogin struct {
	Username string
	Password string
	URL      string
	Saved    bool // saved in the member's vault
}

// appLogin reveals the app's admin login to the member who installed it.
func (s *Server) appLogin(w http.ResponseWriter, r *http.Request, in *Install) {
	c, a, ok := s.loadOurApp(w, r, in)
	if !ok {
		return
	}
	st := stateOf(r)
	again := func(status int, msg string) { s.renderApp(w, r, in, c, a, status, msg, "") }
	if !s.canAdmin(r) {
		// While personal sign-in is on, the admin login is the emergency
		// one, for team admins only.
		ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
		v, err := c.AppSignIn(ctx, a.ID)
		cancel()
		if err != nil {
			status, msg := s.appGatewayProblem(r, in, err)
			again(status, msg)
			return
		}
		if signinInEffect(v) {
			again(http.StatusForbidden, "Personal sign-in is on for "+shorten(a.Name)+", so only team admins can see its emergency admin login.")
			return
		}
	}
	sa, err := s.store.StackApp(st.member.TeamID, in.InstallID, a.ID)
	if err != nil || sa.CreatedBy != st.account.ID {
		again(http.StatusForbidden, "Only the person who installed this app can see its admin login.")
		return
	}
	if a.Login != "ready" {
		again(http.StatusConflict, "This app has no admin login to show: it was shown once already, or its setup has not made one.")
		return
	}
	sealed, err := s.store.RevealToken(st.member.TeamID, in.InstallID, a.ID)
	if err != nil || sealed == nil {
		again(http.StatusConflict, "This console has no token for this app's admin login: it was shown already, or the app was installed another way.")
		return
	}
	token, err := s.sealer.raw().Open(sealed, revealAAD(in.InstallID, a.ID))
	if err != nil {
		again(http.StatusInternalServerError, "This console could not open the token for this app's admin login.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	l, err := c.RevealAppLogin(ctx, a.ID, string(token))
	if err == nil || client.StatusCode(err) == http.StatusGone {
		// Used up either way: the token is not kept.
		if derr := s.store.SetRevealToken(st.member.TeamID, in.InstallID, a.ID, nil); derr != nil {
			panic(derr)
		}
	}
	if err != nil {
		if client.StatusCode(err) == http.StatusGone {
			again(http.StatusGone, "The admin login was shown once already. It is in the vault of the person who saw it.")
			return
		}
		status, msg := s.appGatewayProblem(r, in, err)
		again(status, msg)
		return
	}
	shown := &shownLogin{Username: l.Username, Password: l.Password}
	for _, u := range appURLs(a) {
		shown.URL = u
		break
	}
	values := map[string]string{"username": l.Username, "password": l.Password}
	if shown.URL != "" {
		values["url"] = shown.URL
	} else if appOpenable(a) {
		// Its only address holds the server's IP: the page links through
		// the console, and the vault keeps no address.
		shown.URL = appOpenPath(in.ID, a.ID)
	}
	if _, err := s.vault.Create(r.Context(), member(r), vault.NewCredential{
		Type: LoginCredentialType, Label: shorten(a.Name + " admin login"), Personal: true, Values: values,
	}); err == nil {
		shown.Saved = true
	}
	s.audit(st.account.ID, "app_login_shown", "stack "+in.InstallID+" app "+a.ID)
	a.Login = "revealed"
	w.Header().Set("Cache-Control", "no-store")
	s.renderAppWith(w, r, in, c, a, http.StatusOK, "", "", shown)
}
