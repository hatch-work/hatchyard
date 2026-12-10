package console

import (
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
	// Another team's member, with a workspace of their own, whose stored
	// last install is this team's id: GET / opens their own workspace.
	e.addAccount("other@example.test", "a long test password", false)
	other := e.browser("192.0.2.122")
	other.mustSignIn("other@example.test", "a long test password")
	ge := newFakeGateway(t, gwKeyA, strings.Repeat("6", 32))
	own := other.mustAddInstall("Echo box", ge.URL(), gwKeyA)
	if err := e.store.SetLastInstall(accountIDOf(t, e, "other@example.test"), c, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.srv.lastNoted.Clear()
	rec = other.do("GET", "/", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/installs/"+own {
		t.Fatalf("other team: %d %q, want 303 to their own workspace", rec.Code, rec.Header().Get("Location"))
	}
	if body := other.do("GET", "/workspaces", nil).Body.String(); strings.Contains(body, "Charlie box") {
		t.Fatal("other team's overview shows this team's workspace")
	}
}

func TestInstallsListRedirectsToWorkspaces(t *testing.T) {
	_, admin, _, _ := twoWorkspaces(t)
	rec := admin.do("GET", "/installs", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/workspaces" {
		t.Fatalf("GET /installs: %d %q, want 303 to /workspaces", rec.Code, rec.Header().Get("Location"))
	}
}

func TestInstallNotFoundPointsToAllWorkspaces(t *testing.T) {
	_, admin, _, _ := twoWorkspaces(t)
	rec := admin.do("GET", "/installs/"+strings.Repeat("ab", 16), nil)
	body := rec.Body.String()
	if rec.Code != http.StatusNotFound || !strings.Contains(body, "All workspaces") || !strings.Contains(body, `href="/workspaces"`) {
		t.Fatalf("missing workspace: %d, want a pointer to All workspaces at /workspaces", rec.Code)
	}
}

// The stored last workspace and the cache in front of it never disagree, even
// when one account opens two workspaces at once: the first writer is held
// after its write while the second runs, then let go.
func TestNoteLastInstallCacheMatchesStore(t *testing.T) {
	e, _, a, b := twoWorkspaces(t)
	acct := accountIDOf(t, e, "boss@example.test")
	e.srv.lastNoted.Clear()
	held, release := make(chan struct{}), make(chan struct{})
	var n atomic.Int32
	lastInstallWritten = func() {
		if n.Add(1) == 1 {
			close(held)
			<-release
		}
	}
	t.Cleanup(func() { lastInstallWritten = func() {} })
	first := make(chan struct{})
	go func() { e.srv.noteLastInstall(acct, &Install{ID: a}); close(first) }()
	<-held
	second := make(chan struct{})
	go func() { e.srv.noteLastInstall(acct, &Install{ID: b}); close(second) }()
	select {
	case <-second:
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-first
	<-second
	stored, err := e.store.LastInstall(acct)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := e.srv.lastNoted.Load(acct); v != stored {
		t.Fatalf("cache says %v, store says %s", v, stored)
	}
}

// Removing an account removes its last workspace with it.
func TestLastInstallGoesWithAccount(t *testing.T) {
	e, _, a, _ := twoWorkspaces(t)
	id := e.addAccount("gone@example.test", "a long test password", false)
	if err := e.store.SetLastInstall(id, a, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`DELETE FROM accounts WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT COUNT(*) FROM last_install WHERE account_id = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("last_install kept %d rows for a removed account", n)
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
