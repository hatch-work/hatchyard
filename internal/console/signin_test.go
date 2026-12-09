package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// A signed-out browser that opens a page behind sign-in comes back to that
// page after signing in, with its query kept.
func TestSignInReturnsToTheProtectedPage(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("bo@example.test", "a long test password", false)
	anon := e.browser("192.0.2.81")

	rec := anon.do("GET", "/search?q=alpha", nil)
	want := "/signin?next=" + url.QueryEscape("/search?q=alpha")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want {
		t.Fatalf("GET /search signed out: %d %q, want 303 %q", rec.Code, rec.Header().Get("Location"), want)
	}
	form := anon.do("GET", want, nil).Body.String()
	if !strings.Contains(form, `name="next" value="/search?q=alpha"`) {
		t.Fatalf("the sign-in form does not carry next: %s", form)
	}
	tok := anon.csrf(want)
	rec = anon.do("POST", "/signin", url.Values{"csrf": {tok}, "email": {"bo@example.test"}, "password": {"a long test password"}, "next": {"/search?q=alpha"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/search?q=alpha" {
		t.Fatalf("sign in: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

// Only a page a browser can open again is remembered: a signed-out form
// post goes to the plain sign-in page.
func TestSignInRedirectSkipsPosts(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.82")
	tok := anon.csrf("/signin")
	rec := anon.do("POST", "/account/password", url.Values{"csrf": {tok}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/signin" {
		t.Fatalf("POST signed out: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

// The sign-in page puts the cursor where typing starts, says plainly that
// accounts are by invite, and links back to the homepage.
func TestSignInPageBasics(t *testing.T) {
	e := newEnv(t, "")
	anon := e.browser("192.0.2.83")
	body := anon.do("GET", "/signin", nil).Body.String()
	for _, s := range []string{
		`id="email" name="email" type="email" autocomplete="username" required autofocus`,
		`Hatchyard is invite only. Ask your team admin for an invite.`,
		`href="/">Back to the homepage</a>`,
	} {
		if !strings.Contains(body, s) {
			t.Errorf("the sign-in page lacks %q", s)
		}
	}
	if strings.Count(body, "autofocus") != 1 {
		t.Errorf("want exactly one autofocus, got %d", strings.Count(body, "autofocus"))
	}

	// After a wrong password the email is kept, so the cursor goes to the
	// password, and the error is tied to the fields.
	tok := anon.csrf("/signin")
	rec := anon.do("POST", "/signin", url.Values{"csrf": {tok}, "email": {"bo@example.test"}, "password": {"wrong password here"}})
	body = rec.Body.String()
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", rec.Code)
	}
	for _, s := range []string{
		`value="bo@example.test"`,
		`role="alert"`,
		`autocomplete="current-password" required autofocus`,
		`<p class="error" role="alert" id="form-error">`,
		`aria-describedby="form-error"`,
	} {
		if !strings.Contains(body, s) {
			t.Errorf("after a failed sign-in the page lacks %q", s)
		}
	}
	if strings.Count(body, "autofocus") != 1 {
		t.Errorf("after a failed sign-in, want exactly one autofocus, got %d", strings.Count(body, "autofocus"))
	}
}

// The other signed-out pages link back to the homepage too.
func TestSignedOutPagesLinkHome(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	anon := e.browser("192.0.2.84")
	if body := anon.do("GET", "/setup", nil).Body.String(); !strings.Contains(body, `href="/">Back to the homepage</a>`) {
		t.Errorf("the setup page has no link back to the homepage")
	}
}
