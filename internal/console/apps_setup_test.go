package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// Finish setup: the installer (or a team admin) gets a private setup
// session from the stack and is sent straight to it; nobody else gets one,
// and only for a manual app that waits for its setup.
func TestFinishSetupOpensAPrivateSession(t *testing.T) {
	f := newAppTeam(t)
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	g := f.g
	g.apps[0].State, g.apps[0].Placed = "needs-setup", true
	for i := range g.requests {
		g.requests[i].State = "done"
	}
	path := "/installs/" + f.adminIn + "/apps/" + appID
	page := f.admin.do("GET", path, nil).Body.String()
	if !strings.Contains(page, "Opens Uptime Kuma's own setup page privately for 30 minutes") || !strings.Contains(page, ">Finish setup</button>") {
		t.Fatalf("page:\n%s", page)
	}

	// The installer: redirected to the stack's setup link.
	rec := f.admin.do("POST", path+"/setup", url.Values{"csrf": {f.admin.csrf(path)}})
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "https://hatchyard-setup.example.com/_hatchyard/setup/"+appID+"/") {
		t.Fatalf("finish setup: %d %v", rec.Code, rec.Header())
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("headers %v", rec.Header())
	}
	if len(g.setupBy) != 1 || g.setupBy[0] != "boss@example.test" {
		t.Fatalf("sessions for %v", g.setupBy)
	}
	var audits int
	f.e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'app_setup_opened'`).Scan(&audits)
	if audits != 1 {
		t.Fatalf("%d audit rows", audits)
	}

	// A developer who did not install it, and a contributor, get none.
	devPath := "/installs/" + f.devIn + "/apps/" + appID
	if rec := f.dev.do("POST", devPath+"/setup", url.Values{"csrf": {f.dev.csrf(devPath)}}); rec.Code != http.StatusForbidden {
		t.Fatalf("developer: %d", rec.Code)
	}
	conPath := "/installs/" + f.conIn + "/apps/" + appID
	if rec := f.con.do("POST", conPath+"/setup", url.Values{"csrf": {f.con.csrf(conPath)}}); rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Fatalf("contributor: %d", rec.Code)
	}
	// No CSRF token, no session.
	if rec := f.admin.do("POST", path+"/setup", url.Values{}); rec.Code == http.StatusSeeOther {
		t.Fatal("a POST without its CSRF token opened a session")
	}
	if len(g.setupBy) != 1 {
		t.Fatalf("sessions for %v", g.setupBy)
	}

	// A link off the stack's setup host is not followed.
	g.setupURL = "https://elsewhere.example.net/_hatchyard/setup/x/y"
	if rec := f.admin.do("POST", path+"/setup", url.Values{"csrf": {f.admin.csrf(path)}}); rec.Code != http.StatusBadGateway || rec.Header().Get("Location") != "" {
		t.Fatalf("foreign link: %d %v", rec.Code, rec.Header())
	}
	g.setupURL = ""

	// Only while it waits for its setup.
	g.apps[0].State = "running"
	if rec := f.admin.do("POST", path+"/setup", url.Values{"csrf": {f.admin.csrf(path)}}); rec.Code != http.StatusConflict {
		t.Fatalf("running app: %d", rec.Code)
	}
	if strings.Contains(f.admin.do("GET", path, nil).Body.String(), ">Finish setup</button>") {
		t.Fatal("a running app shows Finish setup")
	}
}

// An app that sets itself up has no setup page to open.
func TestFinishSetupRefusesAnAutomaticSetup(t *testing.T) {
	f := newAppTeam(t)
	cred := f.admin.mustAddCredential("openai.api_key", "OpenAI", "team", openAIKey("Z"))
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"open-webui"}, "name": {"chat"}, "size": {"small"}, "cred.openai": {cred}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	f.g.apps[0].State = "needs-setup"
	path := "/installs/" + f.adminIn + "/apps/" + appID
	if rec := f.admin.do("POST", path+"/setup", url.Values{"csrf": {f.admin.csrf(path)}}); rec.Code != http.StatusConflict || len(f.g.setupBy) != 0 {
		t.Fatalf("automatic setup: %d", rec.Code)
	}
}

func TestSetupURLFits(t *testing.T) {
	for _, tc := range []struct {
		gw, link string
		ok       bool
	}{
		{"https://yard.example.com", "https://hatchyard-setup.example.com/_hatchyard/setup/a/b", true},
		{"https://yard.1.2.3.4.sslip.io", "https://hatchyard-setup.1.2.3.4.sslip.io/_hatchyard/setup/a/b", true},
		{"https://yard.example.com", "https://hatchyard-setup.example.org/_hatchyard/setup/a/b", false},
		{"https://yard.example.com", "http://hatchyard-setup.example.com/_hatchyard/setup/a/b", false},
		{"https://yard.example.com", "https://hatchyard-setup.example.com:8443/_hatchyard/setup/a/b", false},
		{"https://yard.example.com", "https://hatchyard-setup.example.com/elsewhere", false},
		{"https://yard.example.com", "https://u:p@hatchyard-setup.example.com/_hatchyard/setup/a/b", false},
		{"http://127.0.0.1:8080", "https://hatchyard-setup.example.com/_hatchyard/setup/a/b", true},
		{"http://127.0.0.1:8080", "https://evil.example.com/_hatchyard/setup/a/b", false},
	} {
		if got := setupURLFits(tc.gw, tc.link); got != tc.ok {
			t.Errorf("%s %s: %v", tc.gw, tc.link, got)
		}
	}
	if o, ok := setupOrigin("https://yard.example.com"); !ok || o != "https://hatchyard-setup.example.com" {
		t.Fatalf("origin %q %v", o, ok)
	}
}
