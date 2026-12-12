package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// viewSetup is a site admin and a customer with a workspace of their own.
func viewSetup(t *testing.T) (e *testEnv, admin, cust *browser, custID int64) {
	t.Helper()
	e = newInstallEnv(t)
	admin, _ = e.signedInSiteAdmin("admin@example.test", "192.0.2.190")
	cust, custID = e.signedInBrowser("cust@example.test", "192.0.2.191")
	g := newFakeGateway(t, gwKeyA, gwInstallID)
	cust.mustAddInstall("Cust box", g.URL(), gwKeyA)
	return e, admin, cust, custID
}

func beginView(t *testing.T, admin *browser, id int64) {
	t.Helper()
	tok := admin.csrf("/admin")
	rec := admin.do("POST", "/admin/accounts/"+itoa(id)+"/view-as", url.Values{"csrf": {tok}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("view-as: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
}

// A site admin views a customer's account read only: the customer's pages
// with a banner, every form refused, pages that sign in or show secrets
// refused, admin pages gone; exiting ends it, and both ends are audited.
// The customer's team sees that support viewed the account.
func TestViewAsReadOnly(t *testing.T) {
	e, admin, cust, custID := viewSetup(t)
	beginView(t, admin, custID)
	if auditCount(t, e, "view_as_started") != 1 {
		t.Fatal("the start was not audited")
	}
	acct := admin.do("GET", "/account", nil)
	body := acct.Body.String()
	if acct.Code != http.StatusOK || !strings.Contains(body, "Viewing as cust@example.test") || !strings.Contains(body, "read only") {
		t.Fatalf("the account page in a view: %d", acct.Code)
	}
	if strings.Contains(body, `href="/admin/health"`) {
		t.Fatal("a view shows the admin menu")
	}
	tok := csrfField.FindStringSubmatch(body)[1]
	for _, p := range []string{"/account/name", "/installs", "/team/invites"} {
		rec := admin.do("POST", p, url.Values{"csrf": {tok}, "name": {"Changed"}})
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "read only") {
			t.Errorf("POST %s in a view: %d", p, rec.Code)
		}
	}
	if a, _ := e.store.AccountByID(custID); strings.Contains(a.Email, "Changed") {
		t.Fatal("a form changed the account")
	}
	for _, p := range []string{"/oauth/authorize?client_id=x", "/oauth/consent", "/credentials/1/edit", "/billing/return"} {
		if rec := admin.do("GET", p, nil); rec.Code != http.StatusForbidden {
			t.Errorf("GET %s in a view: %d", p, rec.Code)
		}
	}
	for _, p := range []string{"/admin", "/admin/servers", "/admin/health"} {
		if rec := admin.do("GET", p, nil); rec.Code == http.StatusOK {
			t.Errorf("GET %s in a view: %d", p, rec.Code)
		}
	}
	// The sign-in cookie alone never finds a view.
	sso := e.browser("192.0.2.190")
	sso.cookies[ssoCookie] = admin.cookies[ssoCookie]
	if rec := sso.do("GET", "/oauth/authorize?client_id=x", nil); strings.Contains(rec.Body.String(), "cust@example.test") {
		t.Fatal("the sign-in cookie found the view")
	}
	rec := admin.do("POST", viewAsExitPath, url.Values{"csrf": {tok}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin" {
		t.Fatalf("exit: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if auditCount(t, e, "view_as_ended") != 1 {
		t.Fatal("the end was not audited", e.log.String())
	}
	if rec := admin.do("GET", "/admin", nil); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "Viewing as") {
		t.Fatalf("after exit: %d", rec.Code)
	}
	if !strings.Contains(cust.do("GET", "/workspaces", nil).Body.String(), "Hatchyard support viewed your account") {
		t.Fatal("the customer's activity does not show the view")
	}
}

// A view ends by itself after 30 minutes, whether the admin comes back
// (the next page) or not (the hourly prune); each end is audited once.
func TestViewAsExpires(t *testing.T) {
	e, admin, _, custID := viewSetup(t)
	beginView(t, admin, custID)
	e.clock.Advance(31 * time.Minute)
	if body := admin.do("GET", "/admin", nil).Body.String(); strings.Contains(body, "Viewing as") || !strings.Contains(body, "cust@example.test") {
		t.Fatal("the view did not end after 30 minutes")
	}
	if auditCount(t, e, "view_as_ended") != 1 {
		t.Fatal("the expiry was not audited")
	}
	beginView(t, admin, custID)
	e.clock.Advance(31 * time.Minute)
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if auditCount(t, e, "view_as_ended") != 2 {
		t.Fatal("the prune did not end the view")
	}
	admin.do("GET", "/admin", nil)
	if auditCount(t, e, "view_as_ended") != 2 {
		t.Fatal("one view's end was audited twice")
	}
}

// Signing out in a view ends the view first, audited; a session deleted
// any other way with a view open (a new password) still ends it in the
// audit log.
func TestViewAsEndsWithTheSession(t *testing.T) {
	e, admin, _, custID := viewSetup(t)
	beginView(t, admin, custID)
	tok := admin.csrf("/account")
	if rec := admin.do("POST", "/signout", url.Values{"csrf": {tok}}); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/signin" {
		t.Fatalf("sign out in a view: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if auditCount(t, e, "view_as_ended") != 1 || auditCount(t, e, "signout") != 1 {
		t.Fatal("signing out did not end the view first")
	}
	var detail string
	e.store.db.QueryRow(`SELECT detail FROM audit WHERE action = 'view_as_ended'`).Scan(&detail)
	if !strings.Contains(detail, "signed out") {
		t.Fatalf("ended as %q", detail)
	}

	admin.mustSignIn("admin@example.test", "a long test password")
	beginView(t, admin, custID)
	acct, err := e.store.AccountByEmail("admin@example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.ChangePassword(acct.ID, "x", "", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if auditCount(t, e, "view_as_ended") != 2 {
		t.Fatal("a session deleted with its view open left the view unended")
	}
}

// The Exit button works on a page drawn without a form token of its own:
// the refusal of a page a view may not open.
func TestViewAsExitOnRefusal(t *testing.T) {
	e, admin, _, custID := viewSetup(t)
	beginView(t, admin, custID)
	rec := admin.do("GET", "/billing/return", nil)
	m := csrfField.FindStringSubmatch(rec.Body.String())
	if rec.Code != http.StatusForbidden || m == nil || m[1] == "" {
		t.Fatalf("the refusal page has no working Exit: %d", rec.Code)
	}
	if rec := admin.do("POST", viewAsExitPath, url.Values{"csrf": {m[1]}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("exit from the refusal page: %d", rec.Code)
	}
	if auditCount(t, e, "view_as_ended") != 1 {
		t.Fatal("the exit was not audited")
	}
}

// A site admin's account, and one's own, cannot be viewed.
func TestViewAsRefusesAdmins(t *testing.T) {
	e, admin, _, _ := viewSetup(t)
	other := e.addAccount("admin2@example.test", "a long test password", true)
	tok := admin.csrf("/admin")
	if rec := admin.do("POST", "/admin/accounts/"+itoa(other)+"/view-as", url.Values{"csrf": {tok}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("viewing another admin: %d", rec.Code)
	}
	if auditCount(t, e, "view_as_started") != 0 {
		t.Fatal("a view of an admin started")
	}
}
