package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// twoWorkspaces is a team admin with workspaces A and B on separate gateways.
func twoWorkspaces(t *testing.T) (e *testEnv, admin *browser, a, b string) {
	t.Helper()
	e = newInstallEnv(t)
	e.addAccount("boss@example.test", "a long test password", false)
	admin = e.browser("192.0.2.120")
	admin.mustSignIn("boss@example.test", "a long test password")
	ga := newFakeGateway(t, gwKeyA, gwInstallID)
	gb := newFakeGateway(t, gwKeyB, strings.Repeat("7", 32))
	a = admin.mustAddInstall("Alpha box", ga.URL(), gwKeyA)
	b = admin.mustAddInstall("Bravo box", gb.URL(), gwKeyB)
	return
}

func TestSignInLandsOnLastWorkspace(t *testing.T) {
	e, admin, a, b := twoWorkspaces(t)
	if rec := admin.do("GET", "/installs/"+b+"/apps", nil); rec.Code != http.StatusOK {
		t.Fatalf("apps page: %d", rec.Code)
	}
	again := e.browser("192.0.2.121")
	again.mustSignIn("boss@example.test", "a long test password")
	rec := again.do("GET", "/", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/installs/"+b {
		t.Fatalf("GET /: %d %q, want 303 to B", rec.Code, rec.Header().Get("Location"))
	}
	rec = again.do("GET", "/workspaces", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "Alpha box") || !strings.Contains(body, "Bravo box") {
		t.Fatalf("GET /workspaces: %d, want both workspaces listed", rec.Code)
	}
	if !strings.Contains(again.do("GET", "/installs/"+a, nil).Body.String(), `href="/workspaces"`) {
		t.Error("the switcher does not link All workspaces to /workspaces")
	}
	// Opening A moves the landing place.
	again.do("GET", "/installs/"+a, nil)
	if rec := again.do("GET", "/", nil); rec.Header().Get("Location") != "/installs/"+a {
		t.Errorf("after opening A, GET / goes to %q", rec.Header().Get("Location"))
	}
}

func TestLastWorkspaceGoneFallsBack(t *testing.T) {
	e, admin, a, b := twoWorkspaces(t)
	admin.do("GET", "/installs/"+b, nil)
	tok := admin.csrf("/installs/" + b + "/remove")
	if rec := admin.do("POST", "/installs/"+b+"/remove", url.Values{"csrf": {tok}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("remove: %d", rec.Code)
	}
	rec := admin.do("GET", "/", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/installs/"+a {
		t.Fatalf("one left: %d %q, want 303 to A", rec.Code, rec.Header().Get("Location"))
	}
	gc := newFakeGateway(t, gwKeyB, strings.Repeat("8", 32))
	c := admin.mustAddInstall("Charlie box", gc.URL(), gwKeyB)
	_ = c
	// A is still the last one used and still there.
	admin.do("GET", "/installs/"+a, nil)
	if rec := admin.do("GET", "/", nil); rec.Header().Get("Location") != "/installs/"+a {
		t.Fatalf("A still there: %q", rec.Header().Get("Location"))
	}
	// Remove A: A is last, gone; C alone is left, so it opens.
	tok = admin.csrf("/installs/" + a + "/remove")
	admin.do("POST", "/installs/"+a+"/remove", url.Values{"csrf": {tok}})
	if rec := admin.do("GET", "/", nil); rec.Header().Get("Location") != "/installs/"+c {
		t.Fatalf("only C left: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// Two left and the last one gone: the team overview, 200.
	gd := newFakeGateway(t, gwKeyA, strings.Repeat("9", 32))
	admin.mustAddInstall("Delta box", gd.URL(), gwKeyA)
	if err := e.store.SetLastInstall(accountIDOf(t, e, "boss@example.test"), a, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.srv.lastNoted.Clear()
	if rec := admin.do("GET", "/", nil); rec.Code != http.StatusOK {
		t.Fatalf("two left, last gone: %d, want the overview", rec.Code)
	}
	// Another team's member whose stored last install is this team's id.
	e.addAccount("other@example.test", "a long test password", false)
	other := e.browser("192.0.2.122")
	other.mustSignIn("other@example.test", "a long test password")
	if err := e.store.SetLastInstall(accountIDOf(t, e, "other@example.test"), c, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	rec = other.do("GET", "/", nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Charlie box") {
		t.Fatalf("other team: %d, want their own overview with nothing of this team", rec.Code)
	}
}

func accountIDOf(t *testing.T, e *testEnv, email string) int64 {
	t.Helper()
	var id int64
	if err := e.store.db.QueryRow(`SELECT id FROM accounts WHERE email = ?`, email).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
