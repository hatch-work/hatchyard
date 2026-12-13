package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// A session signed in just now may set a secret value.
func TestStepUpFreshSessionSetsSecret(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	if page := f.admin.do("GET", path, nil).Body.String(); strings.Contains(page, "Sign in again") || strings.Contains(page, "data-env-stepup") {
		t.Fatal("a fresh session is asked to confirm")
	}
	if r := envPost(f.admin, path, url.Values{"value.1": {"sk_new"}}); r.code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", r.code, r.body)
	}
	if p := f.g.envPatches(); len(p) != 1 || p[0].Patch.Set["STRIPE_SECRET_KEY"].Value == nil {
		t.Fatalf("patches %+v", p)
	}
}

// Two hours after sign-in, plain values still save, but a secret value
// is refused by the console whatever the page sent, and the page disables
// the secret inputs with a way to confirm.
func TestStepUpStaleSessionRefusesSecretValues(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	f.e.clock.Advance(2 * time.Hour)
	page := f.admin.do("GET", path, nil).Body.String()
	assertCustomerPage(t, "stale", page, stepUpText, "Sign in again")
	for _, want := range []string{`href="` + stepUpHref(path) + `"`, "data-env-stepup", `placeholder="Leave empty to keep it" disabled`,
		`<input type="hidden" name="secret.1" value="on">`} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if r := envPost(f.admin, path, url.Values{"value.0": {"New title"}}); r.code != http.StatusSeeOther {
		t.Fatalf("plain save: %d %s", r.code, r.body)
	}
	for name, change := range map[string]url.Values{
		"change a secret":      {"value.1": {"sk_new"}},
		"add a secret":         {"name.3": {"NEW_TOKEN"}, "value.3": {"v"}, "secret.3": {"on"}},
		"make plain secret":    {"value.0": {"other"}, "secret.0": {"on"}},
		"overwrite as plain":   {"value.1": {"plain now"}, "secret.1": nil},
		"fill a needed secret": {"value.2": {"https://key@example.test/1"}},
	} {
		r := envPost(f.admin, path, change)
		if r.code != http.StatusForbidden || !strings.Contains(r.body, "Confirm it&#39;s you to change secret values.") {
			t.Errorf("%s: %d", name, r.code)
		}
	}
	if n := len(f.g.envPatches()); n != 1 {
		t.Fatalf("%d patches sent", n)
	}
	// Adding a secret with no value yet, or making a plain value secret
	// without changing it, carries no secret value.
	if r := envPost(f.admin, path, url.Values{"base": {"4"}, "name.3": {"LATER_KEY"}, "secret.3": {"on"}}); r.code != http.StatusSeeOther {
		t.Fatalf("a secret with no value: %d %s", r.code, r.body)
	}
}

// Confirm it's you: a wrong password is refused and counted; the right
// one moves the session's time forward and goes back to the page, where
// a secret value saves again.
func TestStepUpConfirmRoundTrip(t *testing.T) {
	f := newAppTeam(t)
	_, path := envApp(t, f)
	f.e.clock.Advance(2 * time.Hour)
	confirm := stepUpHref(path)
	page := f.admin.do("GET", confirm, nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `name="next" value="`+path+`"`) {
		t.Fatalf("confirm page: %d", page.Code)
	}
	csrf := f.admin.csrf(confirm)
	bad := f.admin.do("POST", stepUpPath, url.Values{"csrf": {csrf}, "next": {path}, "password": {"not it"}})
	if bad.Code != http.StatusForbidden || f.auditCount("session_confirm_failed", "") != 1 {
		t.Fatalf("wrong password: %d", bad.Code)
	}
	// Somewhere off this console is never where it goes.
	good := f.admin.do("POST", stepUpPath, url.Values{"csrf": {csrf}, "next": {"//example.com/x"}, "password": {"a long test password"}})
	if good.Code != http.StatusSeeOther || good.Header().Get("Location") != "/account" {
		t.Fatalf("off-site next: %d %q", good.Code, good.Header().Get("Location"))
	}
	f.e.clock.Advance(2 * time.Hour)
	good = f.admin.do("POST", stepUpPath, url.Values{"csrf": {csrf}, "next": {path}, "password": {"a long test password"}})
	if good.Code != http.StatusSeeOther || good.Header().Get("Location") != path {
		t.Fatalf("confirm: %d %q", good.Code, good.Header().Get("Location"))
	}
	if f.auditCount("session_confirmed", "") != 2 {
		t.Fatal("not audited")
	}
	if strings.Contains(f.admin.do("GET", path, nil).Body.String(), "Sign in again") {
		t.Fatal("still asked to confirm")
	}
	if r := envPost(f.admin, path, url.Values{"value.1": {"sk_new"}}); r.code != http.StatusSeeOther {
		t.Fatalf("save after confirming: %d %s", r.code, r.body)
	}
	// The window runs out again.
	f.e.clock.Advance(SecretStepUpWindow + time.Minute)
	if r := envPost(f.admin, path, url.Values{"value.1": {"sk_newer"}}); r.code != http.StatusForbidden {
		t.Fatalf("after the window: %d", r.code)
	}
}

// Confirming counts against the sign-in limits like any password guess.
func TestStepUpConfirmIsLimited(t *testing.T) {
	f := newAppTeam(t)
	csrf := f.admin.csrf(stepUpPath)
	var last int
	for range signInPerAccount + 1 {
		last = f.admin.do("POST", stepUpPath, url.Values{"csrf": {csrf}, "password": {"wrong one"}}).Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("after %d wrong passwords: %d", signInPerAccount+1, last)
	}
	if rec := f.admin.do("POST", stepUpPath, url.Values{"csrf": {csrf}, "password": {"a long test password"}}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("the right password inside the limit: %d", rec.Code)
	}
}
