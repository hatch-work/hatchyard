package console

// Restart, Stop and Start: a member who may change apps (canDeploy) can
// restart an app (rolling, so it stays up), stop it (nothing reaches it
// until it is started; its data is kept) or start it again. Stop asks
// first, on the page itself (GET ?confirm=stop), never in a browser
// dialog. The gateway does the work (POST /api/apps/{id}/restart, /stop
// and /start); its own words never reach the page.

import (
	"context"
	"net/http"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The gateway's refusals of a control (409 reasons).
const (
	// reasonBlockInUse refuses to stop a building block that running apps
	// use; the refusal's used_by names them.
	reasonBlockInUse = "block_in_use"
	// reasonNotRunning says the app is not running: stopped already, or
	// asleep (to the customer it runs).
	reasonNotRunning = "not_running"
	// reasonNotStopped refuses a Start of an app that is not stopped.
	reasonNotStopped = "not_stopped"
	// reasonBusy says another change to the app is under way.
	reasonBusy = "busy"
	// reasonCannotStop refuses to stop an app built from the customer's
	// code.
	reasonCannotStop = "cannot_stop"
	// reasonAppStopped refuses an upgrade, a domain change or a restore
	// of an app a member stopped.
	reasonAppStopped = "app_stopped"
)

// appStoppedText is the sentence for a change the gateway refused because
// the app is stopped; name "" reads "This app".
func appStoppedText(name string) string {
	if name == "" {
		name = "This app"
	}
	return shorten(name) + " is stopped. Start it first, then try again."
}

// appStoppedSaved reports whether err is the gateway's app_stopped answer
// to a deploy of the app as it is (its domains changed): the change is
// saved, and the gateway deploys it when the app is started.
func appStoppedSaved(err error) bool { return client.Reason(err) == reasonAppStopped }

// appStoppedSavedText is the notice for such a change.
func appStoppedSavedText(name string) string {
	return "Saved. It applies when " + shorten(name) + " starts."
}

// appStoppedProblem is the status and sentence for err when it is the
// gateway's app_stopped refusal of a change to the app named name.
func appStoppedProblem(err error, name string) (int, string, bool) {
	if client.Reason(err) != reasonAppStopped {
		return 0, "", false
	}
	return http.StatusConflict, appStoppedText(name), true
}

// oldGatewayText is the page's line when the workspace's gateway has no
// route for a control: it is older than Restart, Stop and Start.
const oldGatewayText = "This needs a newer Hatchyard on this workspace."

// appControl is one of Restart, Stop and Start.
type appControl struct {
	// action is the route's last part and the gateway's; done is the
	// notice key the app page shows after it (controlNotice).
	action, done, audit string
	call                func(c *client.Client, ctx context.Context, id string) error
}

var (
	controlRestart = appControl{"restart", "restarted", "app_restarted", (*client.Client).RestartApp}
	controlStop    = appControl{"stop", "stopped", "app_stopped", (*client.Client).StopApp}
	controlStart   = appControl{"start", "started", "app_started", (*client.Client).StartApp}
)

func (s *Server) appRestart(w http.ResponseWriter, r *http.Request, in *Install) {
	s.appControlDo(w, r, in, controlRestart)
}

func (s *Server) appStop(w http.ResponseWriter, r *http.Request, in *Install) {
	s.appControlDo(w, r, in, controlStop)
}

func (s *Server) appStart(w http.ResponseWriter, r *http.Request, in *Install) {
	s.appControlDo(w, r, in, controlStart)
}

// appControlDo runs one control of the app named by {app}. A member who
// may not change apps, and an app removed or being removed, get the same
// 404 as an app that is not there. The CSRF token was checked before this
// runs (sessionAndCSRF).
func (s *Server) appControlDo(w http.ResponseWriter, r *http.Request, in *Install, ctl appControl) {
	if !s.canDeploy(r) {
		s.appNotFound(w)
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
	err := ctl.call(c, ctx, a.ID)
	page := "/installs/" + in.ID + "/apps/" + a.ID
	fromEnv := r.PostForm.Get("from") == "env" && s.envHref(in, a) != ""
	if fromEnv {
		// Restart now on the Environment page comes back to it.
		page = s.envHref(in, a)
	}
	// The gateway state, not shownStateOf, here and below: an app whose
	// address is not answering still runs, and Restart is offered for it.
	if ctl.action == "restart" && client.Reason(err) == reasonNotRunning && shownState(a.State) == shownRunning {
		// Asleep: the customer sees it running, and its next visit starts
		// it fresh, which is what a restart asks for.
		err = nil
	}
	switch {
	case err == nil:
		s.audit(stateOf(r).account.ID, ctl.audit, "stack "+in.InstallID+" app "+a.ID)
		// The next poll reads the workspace again and redraws the state.
		s.freshDrop(in.ID)
		s.readsDrop(in.ID)
		http.Redirect(w, r, page+"?done="+ctl.done, http.StatusSeeOther)
	case client.Reason(err) == reasonNotRunning:
		// A second Stop, or a Restart of an app that is stopped: calm, not
		// an error.
		done := "not-running"
		switch {
		case ctl.action == "restart" && shownState(a.State) == shownSettingUp:
			// Starting (or otherwise on its way): not one to start.
			done = "restart-setting-up"
		case ctl.action == "restart":
			done = "restart-not-running"
		}
		http.Redirect(w, r, page+"?done="+done, http.StatusSeeOther)
	case client.Reason(err) == reasonNotStopped:
		// A second Start: calm, not an error.
		http.Redirect(w, r, page+"?done=start-not-stopped", http.StatusSeeOther)
	default:
		status, msg := s.controlRefusal(r, in, err, a)
		if fromEnv {
			s.renderEnv(w, r, in, c, a, status, msg, "", nil)
			return
		}
		s.renderApp(w, r, in, c, a, status, msg, "")
	}
}

// controlRefusal is the status and the page's sentence for a control the
// gateway refused or did not answer: a mapped sentence for the refusals
// it names, the workspace's reach note for the rest. Never the gateway's
// own text.
func (s *Server) controlRefusal(r *http.Request, in *Install, err error, a gateway.App) (int, string) {
	switch {
	case client.Reason(err) == reasonBlockInUse:
		used := client.UsedBy(err)
		block := shorten(s.recipeTitle(a.Recipe))
		if len(used) == 0 {
			return http.StatusConflict, block + " can't be stopped while other apps use it. Stop those first."
		}
		verb := " use it."
		if len(used) == 1 {
			verb = " uses it."
		}
		return http.StatusConflict, block + " can't be stopped while " + joinAnd(used) + verb + " Stop those first."
	case client.Reason(err) == reasonBusy:
		return http.StatusConflict, shorten(a.Name) + " is busy with another change. Try again in a minute."
	case client.Reason(err) == reasonCannotStop:
		return http.StatusConflict, shorten(a.Name) + " is built from your code, so it can't be stopped here."
	case client.StatusCode(err) == http.StatusConflict && client.Reason(err) == "":
		return http.StatusConflict, "Stopping isn't available on this workspace."
	case client.StatusCode(err) == http.StatusNotFound:
		s.logFrom(r.Context()).InfoContext(r.Context(), "the workspace has no app control routes", "install_id", in.ID, "err", errText(err))
		return http.StatusNotImplemented, oldGatewayText
	case client.StatusCode(err) == http.StatusConflict:
		s.logFrom(r.Context()).InfoContext(r.Context(), "the workspace refused an app control", "install_id", in.ID, "reason", client.Reason(err), "err", errText(err))
		return http.StatusConflict, shorten(a.Name) + " can't be changed right now. Reload this page in a minute and try again."
	}
	return http.StatusBadGateway, s.reachNoteOf(r, in, err).Text
}

// joinAnd joins names with ", " and " and " before the last one.
func joinAnd(names []string) string {
	short := make([]string, len(names))
	for i, n := range names {
		short[i] = shorten(n)
	}
	if len(short) < 2 {
		return strings.Join(short, "")
	}
	return strings.Join(short[:len(short)-1], ", ") + " and " + short[len(short)-1]
}

// controlNotice is the app page's calm line after a control, from the
// page's ?done=; "" for any other value.
func controlNotice(done, name string) string {
	name = shorten(name)
	switch done {
	case "restarted":
		return name + " is restarting. It stays up while it does."
	case "stopped":
		return name + " is stopped. Its data is kept."
	case "started":
		return name + " is starting. It shows as Setting up until it is running."
	case "not-running":
		return name + " is already stopped."
	case "start-not-stopped":
		return name + " isn't stopped."
	case "restart-setting-up":
		return name + " is setting up. Restart it once it is running."
	case "restart-not-running":
		return name + " isn't running, so it can't be restarted. Start it first."
	}
	return reachNotice(done, name)
}
