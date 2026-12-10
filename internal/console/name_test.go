package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const nameRefused = "Use at most 100 characters, without line breaks."

func TestCleanPersonName(t *testing.T) {
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{"", "", true},
		{"  Ada Example  ", "Ada Example", true},
		{"Zoë Ōta", "Zoë Ōta", true},
		{strings.Repeat("a", 100), strings.Repeat("a", 100), true},
		{strings.Repeat("é", 100), strings.Repeat("é", 100), true},
		{strings.Repeat("a", 101), "", false},
		{"Ada\nExample", "", false},
		{"Ada\x00", "", false},
		{"Ada\u0085Example", "", false},
		{"Ada\u200bExample", "", false},
		{"Ada\u200fExample", "", false},
		{"Ada\u202eExample", "", false},
		{"Ada\u2066Example", "", false},
		{"Ada\u2069Example", "", false},
		{"Ada\u2028Example", "", false},
		{"Ada\u2029Example", "", false},
		{"Ada\ufeffExample", "", false},
		{"Ada\xffExample", "", false},
	} {
		got, ok := cleanPersonName(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("cleanPersonName(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestNameClaimFallsBackToEmail(t *testing.T) {
	e := newTokenEnv(t)
	tb := e.signInTokens()
	if c := e.idClaims(tb.IDToken); c["name"] != memberEmail {
		t.Errorf("ID token name %v, want the email", c["name"])
	}
	if got := e.userinfo(tb.AccessToken); got["name"] != memberEmail {
		t.Errorf("userinfo name %v, want the email", got["name"])
	}
	if err := e.store.SetName(e.acct, "Ada Example"); err != nil {
		t.Fatal(err)
	}
	if got := e.userinfo(tb.AccessToken); got["name"] != "Ada Example" {
		t.Errorf("userinfo name %v, want the name, live", got["name"])
	}
	next := e.refresh(tb.RefreshToken)
	if c := e.idClaims(next.IDToken); c["name"] != "Ada Example" {
		t.Errorf("refreshed ID token name %v", c["name"])
	}
	if err := e.store.SetName(e.acct, ""); err != nil {
		t.Fatal(err)
	}
	if got := e.userinfo(next.AccessToken); got["name"] != memberEmail {
		t.Errorf("a cleared name gives %v, want the email", got["name"])
	}
}

func TestAccountPageSetsName(t *testing.T) {
	e := newEnv(t, "")
	id := e.addAccount("ada@example.test", "a long test password", false)
	b := e.browser("192.0.2.171")
	b.mustSignIn("ada@example.test", "a long test password")
	read := func() string {
		a, err := e.store.AccountByID(id)
		if err != nil {
			t.Fatal(err)
		}
		return a.Name
	}
	post := func(name string) int {
		return b.do("POST", "/account/name", url.Values{"csrf": {b.csrf("/account")}, "name": {name}}).Code
	}
	if code := post("Ada <b>Example</b>"); code != http.StatusOK {
		t.Fatalf("a good name: %d", code)
	}
	body := b.last.Body.String()
	if !strings.Contains(body, "Your name was saved.") {
		t.Error("no notice")
	}
	if strings.Contains(body, "<b>Example</b>") || !strings.Contains(body, "Ada &lt;b&gt;Example&lt;/b&gt;") {
		t.Error("the name is not escaped on the page")
	}
	if read() != "Ada <b>Example</b>" {
		t.Fatalf("stored %q", read())
	}
	for _, bad := range []string{strings.Repeat("a", 101), "Ada\nExample", "Ada\u202eExample", "Ada\u200bExample"} {
		if code := post(bad); code != http.StatusBadRequest || !strings.Contains(b.last.Body.String(), nameRefused) {
			t.Errorf("%.20q: %d", bad, code)
		}
		if read() != "Ada <b>Example</b>" {
			t.Fatalf("a refused name changed the account to %q", read())
		}
	}
	if code := post("   "); code != http.StatusOK || read() != "" {
		t.Errorf("an empty name: %d, stored %q", code, read())
	}
	// Without the token nothing changes.
	if code := b.do("POST", "/account/name", url.Values{"name": {"Mallory"}}).Code; code == http.StatusOK || read() != "" {
		t.Errorf("no CSRF: %d, stored %q", code, read())
	}
}

func TestSignUpTakesOptionalName(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.141")
	rec := b.do("GET", "/signup?client_id=hatch", nil)
	if !strings.Contains(rec.Body.String(), "Your name (optional)") || !strings.Contains(rec.Body.String(), `name="name"`) {
		t.Fatal("the page lacks the optional name")
	}
	tok := csrfField.FindStringSubmatch(rec.Body.String())[1]
	if rec = b.do("POST", "/signup", signUpForm(tok, e.siteInvite(""), func(f url.Values) { f.Set("name", "  Baker Example ") })); rec.Code != http.StatusSeeOther {
		t.Fatalf("with a name: %d %s", rec.Code, rec.Body.String())
	}
	a, err := e.store.AccountByEmail("baker@example.test")
	if err != nil || a.Name != "Baker Example" {
		t.Fatalf("stored %q, %v", a.Name, err)
	}
	// A bad name is refused before the invite is used.
	b2 := e.browser("192.0.2.142")
	rec = b2.do("GET", "/signup?client_id=hatch", nil)
	tok = csrfField.FindStringSubmatch(rec.Body.String())[1]
	inv := e.siteInvite("")
	rec = b2.do("POST", "/signup", signUpForm(tok, inv, func(f url.Values) { f.Set("email", "c@example.test"); f.Set("name", "A\u200bB") }))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), nameRefused) || e.inviteUsed(inv) {
		t.Errorf("a bad name: %d, invite used %v", rec.Code, e.inviteUsed(inv))
	}
	// No name: stored empty.
	rec = b2.do("GET", "/signup?client_id=hatch", nil)
	tok = csrfField.FindStringSubmatch(rec.Body.String())[1]
	if rec = b2.do("POST", "/signup", signUpForm(tok, inv, func(f url.Values) { f.Set("email", "d@example.test") })); rec.Code != http.StatusSeeOther {
		t.Fatalf("no name: %d %s", rec.Code, rec.Body.String())
	}
	if a, err := e.store.AccountByEmail("d@example.test"); err != nil || a.Name != "" {
		t.Errorf("stored %q, %v", a.Name, err)
	}
}

// A name that cannot be saved does not undo the sign-up: the account exists
// and the invite is spent, so the person is signed in as usual.
func TestSignUpNameSaveFailureIsNotFatal(t *testing.T) {
	e := newOIDCEnv(t)
	if _, err := e.store.db.Exec(`CREATE TRIGGER no_names BEFORE UPDATE OF name ON accounts BEGIN SELECT RAISE(ABORT, 'no names'); END`); err != nil {
		t.Fatal(err)
	}
	b := e.browser("192.0.2.143")
	rec := b.do("GET", "/signup?client_id=hatch", nil)
	tok := csrfField.FindStringSubmatch(rec.Body.String())[1]
	inv := e.siteInvite("")
	rec = b.do("POST", "/signup", signUpForm(tok, inv, func(f url.Values) { f.Set("name", "Baker Example") }))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hatchAfterSignup {
		t.Fatalf("POST: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if !e.inviteUsed(inv) {
		t.Error("the invite is not used")
	}
	a, err := e.store.AccountByEmail("baker@example.test")
	if err != nil || a.Name != "" {
		t.Fatalf("account %q, %v", a.Name, err)
	}
}
