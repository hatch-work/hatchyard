package console

import (
	"regexp"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// tagRe and spaceRe turn a page into the words a customer reads.
var (
	tagRe   = regexp.MustCompile(`(?s)<script.*?</script>|<style.*?</style>|<[^>]*>`)
	spaceRe = regexp.MustCompile(`\s+`)
)

func pageText(body string) string {
	return spaceRe.ReplaceAllString(tagRe.ReplaceAllString(body, " "), " ")
}

// downWords are the words of a failure; a customer never reads them about
// an app or a workspace. ("Not reachable" is left out: the catalog says a
// database is not reachable from the internet, which is a feature.)
var downWords = regexp.MustCompile(`(?i)\b(failed|failing|down|error|errors|couldn't reach|cannot reach)\b`)

// A failed app shows as setting up, in a calm tone, on its page, in the
// apps list, on the server's page, on the map and on the Overview, and
// the gateway's message is not shown. Nothing says failed, down or error.
func TestFailedAppShowsSettingUp(t *testing.T) {
	f := newAppTeam(t)
	appID, path := sleepyApp(t, f, "stats")
	const msg = "helm upgrade: context deadline exceeded on node pool-7"
	f.g.changeApp(appID, func(a *gateway.App) { a.State, a.Message = "failed", msg })
	settingUp := `<span class="pill pill-warn">Setting up</span>`
	listSettingUp := `<span class="st st-setup"><span class="dot" aria-hidden="true"></span>Setting up</span>`
	pages := map[string]string{
		"app page":    path,
		"apps list":   "/installs/" + f.adminIn + "/apps",
		"server page": "/installs/" + f.adminIn,
		"map":         "/installs/" + f.adminIn + "/apps?view=fit",
	}
	for what, p := range pages {
		body := f.admin.do("GET", p, nil).Body.String()
		if what == "map" {
			if !strings.Contains(body, "stats · Setting up") {
				t.Errorf("the map does not show the app setting up")
			}
		} else if what == "server page" {
			if !strings.Contains(body, `<span class="st st-setup"><span class="dot" aria-hidden="true"></span>Setting up</span>`) {
				t.Errorf("the %s does not say Setting up", what)
			}
		} else if what == "apps list" || what == "app page" {
			if !strings.Contains(body, listSettingUp) {
				t.Errorf("the %s does not say Setting up", what)
			}
		} else if !strings.Contains(body, settingUp) {
			t.Errorf("the %s does not say Setting up", what)
		}
		if strings.Contains(body, msg) || strings.Contains(body, "pill-bad") {
			t.Errorf("the %s shows the gateway's message or a red pill", what)
		}
		if w := downWords.FindString(pageText(body)); w != "" {
			t.Errorf("the %s says %q", what, w)
		}
	}
	body := f.admin.do("GET", "/workspaces", nil).Body.String()
	if !strings.Contains(body, `aria-label="App health: 0 running, 1 setting up, 0 needs your input, of 1 app."`) {
		t.Errorf("the ring does not count the app as setting up: %s", body)
	}
	if strings.Contains(body, "did not install") || strings.Contains(body, "Failing") || strings.Contains(body, msg) {
		t.Error("the overview tells the customer the app failed")
	}
	// A site admin sees what the gateway says, on the app's page.
	if _, err := f.e.store.db.Exec(`UPDATE accounts SET admin = 1 WHERE id = ?`, f.adminID); err != nil {
		t.Fatal(err)
	}
	if body := f.admin.do("GET", path, nil).Body.String(); !strings.Contains(body, "For site admins: the workspace says failed: "+msg) {
		t.Error("a site admin does not see the gateway's state and message")
	}
}

// An app that waits for its first-run setup needs the customer's input,
// and says what to do.
func TestNeedsSetupShowsNeedsYourInput(t *testing.T) {
	f := newAppTeam(t)
	appID, path := sleepyApp(t, f, "stats")
	f.g.changeApp(appID, func(a *gateway.App) {
		a.State, a.Message = "needs-setup", "Open the setup page and create the first admin."
	})
	want := `<span class="st st-input"><span class="dot" aria-hidden="true"></span>Needs your input</span>`
	body := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(body, want) || !strings.Contains(body, "Open the setup page and create the first admin.") {
		t.Errorf("the app page: %s", body)
	}
	if !strings.Contains(f.admin.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String(), `<span class="st st-input"><span class="dot" aria-hidden="true"></span>Needs your input</span>`) {
		t.Error("the apps list does not say Needs your input")
	}
	if body := f.admin.do("GET", "/workspaces", nil).Body.String(); !strings.Contains(body, "needs your input to finish its setup") ||
		!strings.Contains(body, `aria-label="App health: 0 running, 0 setting up, 1 needs your input, of 1 app."`) {
		t.Errorf("the overview: %s", body)
	}
}

// Every app state a customer can see is one of the few words, and never
// the red of a failure.
func TestShownStateWords(t *testing.T) {
	for in, want := range map[string]string{
		"running": "Running", "sleeping": "Running", "waking": "Running",
		"installing": "Setting up", "upgrading": "Setting up", "failed": "Setting up", "removing": "Setting up",
		"new": "Setting up", "some-error": "Setting up",
		"needs-setup": "Needs your input", "removed": "Removed", "": "",
	} {
		if got := stateLabel(in); got != want {
			t.Errorf("stateLabel(%q) = %q, want %q", in, got, want)
		}
		if shownTone(in) == "bad" {
			t.Errorf("shownTone(%q) is bad", in)
		}
	}
	for _, st := range []string{"pending", "running", "failed", "done"} {
		if requestTone(st) == "bad" || requestLabel(st) == "failed" {
			t.Errorf("request %s: %q %q", st, requestLabel(st), requestTone(st))
		}
	}
	// The template runner and health checks keep the gateway's states.
	if appUp("failed") || !appUp("sleeping") {
		t.Error("appUp changed")
	}
}

// No page shows a server's IP address: an app whose only public name is
// made from it shows no address, and the map names it by its first label.
func TestNoServerIPOnPages(t *testing.T) {
	f := newAppTeam(t)
	appID, path := sleepyApp(t, f, "stats")
	f.g.changeApp(appID, func(a *gateway.App) {
		a.State, a.Hosts = "running", []string{"stats.203.0.113.7.sslip.io", "stats-203-0-113-7.sslip.io"}
	})
	ipv4 := regexp.MustCompile(`\b(?:\d{1,3}[.-]){3}\d{1,3}\b`)
	for _, p := range []string{path, path + "/domains", "/installs/" + f.adminIn + "/apps", "/installs/" + f.adminIn,
		"/installs/" + f.adminIn + "/apps?view=fit", "/", "/apps"} {
		body := f.admin.do("GET", p, nil).Body.String()
		for _, ip := range ipv4.FindAllString(body, -1) {
			if !strings.HasPrefix(ip, "127.0.0.1") {
				t.Errorf("%s shows %q", p, ip)
			}
		}
	}
}

// makeSiteAdmin makes an account a site admin of the console.
func makeSiteAdmin(t *testing.T, e *testEnv, email string) {
	t.Helper()
	if _, err := e.store.db.Exec(`UPDATE accounts SET admin = 1 WHERE email = ?`, email); err != nil {
		t.Fatal(err)
	}
}
