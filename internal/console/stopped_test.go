package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// A stopped app is a state of its own: the customer chose it, so it is
// neither a problem nor work in progress.
func TestStoppedState(t *testing.T) {
	if got := shownState("stopped"); got != shownStopped {
		t.Errorf("shownState(stopped) = %q", got)
	}
	if got := stateLabel("stopped"); got != "Stopped" {
		t.Errorf("stateLabel(stopped) = %q", got)
	}
	if got := shownTone("stopped"); got != "neutral" {
		t.Errorf("shownTone(stopped) = %q", got)
	}
	if got := stClass("stopped"); got != "off" {
		t.Errorf("stClass(stopped) = %q", got)
	}
	if (snapApp{State: "stopped"}).needsAttention() || appUp("stopped") {
		t.Error("a stopped app needs attention or counts as up")
	}
}

// stoppedApp installs crm as the team's admin and leaves it stopped; it
// returns the app's id and page.
func stoppedApp(t *testing.T, f *appTeam) (string, string) {
	t.Helper()
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"crm"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	f.g.changeApp(appID, func(a *gateway.App) {
		a.State, a.Hosts = "stopped", []string{"crm.example.com"}
	})
	f.g.mu.Lock()
	for i := range f.g.requests {
		f.g.requests[i].State = "done"
	}
	f.g.mu.Unlock()
	return appID, "/installs/" + f.adminIn + "/apps/" + appID
}

const stoppedPill = `<span class="st st-off"><span class="dot" aria-hidden="true"></span>Stopped</span>`

func TestStoppedAppEverywhere(t *testing.T) {
	f := newAppTeam(t)
	_, path := stoppedApp(t, f)
	base := "/installs/" + f.adminIn

	// The apps list: the row says Stopped, and a Stopped tab counts it.
	list := f.admin.do("GET", base+"/apps", nil).Body.String()
	assertCustomerPage(t, "apps list", list, "Stopped")
	if !strings.Contains(list, stoppedPill) {
		t.Error("the apps list row does not say Stopped with the grey dot")
	}
	if !strings.Contains(list, `Stopped<span class="n">1</span>`) {
		t.Errorf("the apps list has no Stopped (1) tab: %s", between(list, `id="apps-tabs"`, `</div>`))
	}
	if strings.Contains(list, `aria-label="Open crm"`) {
		t.Error("the apps list offers to open a stopped app")
	}
	only := f.admin.do("GET", base+"/apps?state=stopped", nil).Body.String()
	if !strings.Contains(only, stoppedPill) {
		t.Error("the Stopped tab does not list the stopped app")
	}

	// No Stopped tab when nothing is stopped.
	g := newAppTeam(t)
	if code, id := installApp(g.admin, g.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"crm"}, "size": {"small"}}); code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, id)
	} else {
		g.g.changeApp(id, func(a *gateway.App) { a.State = "running" })
	}
	if body := g.admin.do("GET", "/installs/"+g.adminIn+"/apps", nil).Body.String(); strings.Contains(between(body, `id="apps-tabs"`, `</div>`), "Stopped") {
		t.Error("the apps list shows a Stopped tab with nothing stopped")
	}

	// The app page: the grey dot and Stopped in its head, no Open button.
	page := f.admin.do("GET", path, nil).Body.String()
	assertCustomerPage(t, "app page", page, "Stopped")
	head := between(page, `id="ap-head"`, `</header>`)
	if !strings.Contains(head, stoppedPill) {
		t.Errorf("the app head lacks the stopped pill: %s", head)
	}
	if strings.Contains(head, "Open crm") || strings.Contains(head, "Open Uptime Kuma") || strings.Contains(head, `class="go"`) {
		t.Errorf("the app head offers to open a stopped app: %s", head)
	}

	// The Overview: not running, not needing input, a Stopped slice.
	ov := f.admin.do("GET", base, nil).Body.String()
	assertCustomerPage(t, "overview", ov, "Stopped")
	if !strings.Contains(ov, `aria-label="App health: 0 running, 0 setting up, 0 needs your input, 1 stopped, of 1 app."`) {
		t.Errorf("the ring does not count the app as stopped: %s", between(ov, `<svg class="donut"`, `</svg>`))
	}
	if !strings.Contains(ov, "seg-off") {
		t.Error("the ring has no Stopped slice")
	}
	rail := between(ov, `class="rail"`, `</aside>`)
	if !strings.Contains(rail, "<b>1</b> stopped") {
		t.Errorf("App health does not list 1 stopped: %s", rail)
	}
	if strings.Contains(rail, "Finish setup (crm)") {
		t.Error("Needs your input lists a stopped app")
	}

	// How it fits together: the app shows as stopped.
	fit := f.admin.do("GET", base+"/apps?view=fit", nil).Body.String()
	if !strings.Contains(fit, "crm · Stopped") || !strings.Contains(fit, "fd-off") {
		t.Error("the map does not show the app stopped")
	}
	if strings.Contains(fit, "Visitors reach crm") {
		t.Error("the map says visitors reach a stopped app")
	}
}
