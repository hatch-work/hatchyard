package console

import (
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// The sign-up fixture: newOIDCEnv's Hatch client and member (the admin of
// its own team, so it can make team invites).
const (
	hatchAfterSignup = "https://hatch.example.test/auth/hatchyard/start"
	signUpPassword   = "a new sign-up password"
	termsSentence    = "I agree to the Terms of Service, Privacy Policy and Acceptable Use Policy"
)

var signUpTagRE = regexp.MustCompile(`<[^>]*>`)

// plainText is a body with its tags taken out, entities decoded and runs of
// white space made one space.
func plainText(body string) string {
	return strings.Join(strings.Fields(html.UnescapeString(signUpTagRE.ReplaceAllString(body, ""))), " ")
}

// siteInvite stores a site invite (a new team) made by the console's admin
// and returns its token.
func (e *oidcEnv) siteInvite(lock string) string {
	e.t.Helper()
	tok, _ := randomToken()
	now := e.clock.Now()
	if err := e.store.CreateInvite(hashToken(tok), lock, e.acct, now, now.Add(inviteLife)); err != nil {
		e.t.Fatal(err)
	}
	return tok
}

// teamInvite stores an invite into the member's team with role.
func (e *oidcEnv) teamInvite(role Role) string {
	e.t.Helper()
	tok, _ := randomToken()
	now := e.clock.Now()
	if err := e.store.CreateTeamInvite(hashToken(tok), "", e.acct, teamOf(e.t, e.testEnv, e.acct), role, 0, now, now.Add(inviteLife)); err != nil {
		e.t.Fatal(err)
	}
	return tok
}

// signUpForm is a complete sign-up from Hatch; mod changes it.
func signUpForm(csrf, invite string, mod func(url.Values)) url.Values {
	f := url.Values{"csrf": {csrf}, "client_id": {"hatch"}, "email": {"baker@example.test"}, "password": {signUpPassword},
		"team_name": {"Example Bakery"}, "invite": {invite}, "terms": {"yes"}}
	if mod != nil {
		mod(f)
	}
	return f
}

func (e *oidcEnv) inviteUsed(tok string) bool {
	e.t.Helper()
	var used bool
	if err := e.store.db.QueryRow(`SELECT used_at IS NOT NULL FROM invites WHERE token_hash = ?`, hashToken(tok)).Scan(&used); err != nil {
		e.t.Fatal(err)
	}
	return used
}

func (e *oidcEnv) returnClientOf(b *browser) string {
	e.t.Helper()
	var rc *string
	if err := e.store.db.QueryRow(`SELECT return_client FROM sessions WHERE id_hash = ?`, hashToken(b.cookies[sessionCookie].Value)).Scan(&rc); err != nil {
		e.t.Fatal(err)
	}
	if rc == nil {
		return ""
	}
	return *rc
}

func TestInviteTokenFrom(t *testing.T) {
	tok := strings.Repeat("A", 43)
	for _, in := range []string{tok, " " + tok + " ", "https://console.example.com/invite/" + tok,
		"https://console.example.com/invite/" + tok + "/", "https://console.example.com/invite/" + tok + "?x=1",
		"https://console.example.com/invite/" + tok + "#top", "https://console.example.com/invite/" + tok + "?a=b/c#d/e"} {
		if got := inviteTokenFrom(in); got != tok {
			t.Errorf("%q → %q", in, got)
		}
	}
	for _, in := range []string{"", "/", strings.Repeat("A", 42), tok + "!", strings.Repeat("A", 44), "https://console.example.com/invite/"} {
		if inviteTokenFrom(in) != "" {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestSignUpWithClientEndsOnAfterSignupURL(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.140")
	rec := b.do("GET", "/signup?client_id=hatch&next=https://evil.example.net", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`name="email"`, `name="password"`, `name="team_name"`, `name="invite"`, `name="terms"`,
		`name="client_id" value="hatch"`, `href="https://hatch.example.test/terms"`, `href="https://hatch.example.test/privacy"`,
		`href="https://hatch.example.test/acceptable-use"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if !strings.Contains(plainText(body), termsSentence) {
		t.Errorf("the page lacks %q", termsSentence)
	}
	if strings.Contains(body, "evil.example.net") {
		t.Error("the page holds the query's next")
	}
	if strings.Contains(body, "style=") || strings.Contains(body, "<script>") {
		t.Error("inline style or script")
	}
	if got, want := rec.Header().Get("Content-Security-Policy"), cspWith(hatchOrigin); got != want {
		t.Errorf("CSP %q, want %q", got, want)
	}
	tok := csrfField.FindStringSubmatch(body)[1]
	inv := e.siteInvite("")
	rec = b.do("POST", "/signup", signUpForm(tok, inv, nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hatchAfterSignup {
		t.Fatalf("POST: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != cspWith(hatchOrigin) {
		t.Errorf("POST CSP %q", got)
	}
	acct, err := e.store.AccountByEmail("baker@example.test")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.store.MembershipOf(acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if m.TeamName != "Example Bakery" || m.TeamShortName != "example-bakery" || m.Role != RoleAdmin {
		t.Errorf("membership %+v", m)
	}
	if acct.Admin {
		t.Error("a sign-up made a site admin")
	}
	if !e.inviteUsed(inv) {
		t.Error("the invite is still open")
	}
	if got := e.returnClientOf(b); got != "" {
		t.Errorf("return_client = %q after the redirect", got)
	}
	var n int
	e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'signup' AND detail = 'client hatch' AND account_id = ?`, acct.ID).Scan(&n)
	if n != 1 {
		t.Errorf("%d signup audit lines", n)
	}
	if !b.signedIn() {
		t.Error("not signed in after sign-up")
	}
}

func TestSignUpUnknownOrDisabledClientIsPlain(t *testing.T) {
	e := newOIDCEnv(t)
	e.addClient(NewClient{ID: "offline", Name: "Offline", RedirectURIs: []string{"https://offline.example.test/cb"},
		AfterSignupURI: "https://offline.example.test/start"})
	if err := e.store.SetClientDisabled("offline", true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"nosuchclient", "offline", "<b>x</b>"} {
		b := e.browser("192.0.2.150")
		rec := b.do("GET", "/signup?client_id="+url.QueryEscape(id), nil)
		body := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", id, rec.Code)
		}
		if strings.Contains(body, `name="terms"`) || strings.Contains(body, `name="client_id"`) || strings.Contains(body, "offline.example.test") {
			t.Errorf("%s: the plain page shows a client", id)
		}
		if strings.Contains(body, id) || strings.Contains(body, html.EscapeString(id)) {
			t.Errorf("%s: the client id is echoed", id)
		}
		if got := rec.Header().Get("Content-Security-Policy"); got != csp {
			t.Errorf("%s: CSP %q", id, got)
		}
		tok := csrfField.FindStringSubmatch(body)[1]
		inv := e.siteInvite("")
		rec = b.do("POST", "/signup", signUpForm(tok, inv, func(f url.Values) {
			f.Set("client_id", id)
			f.Del("terms")
			f.Set("email", "plain"+string(rune('a'+i))+"@example.test")
		}))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
			t.Errorf("%s: POST %d %q %s", id, rec.Code, rec.Header().Get("Location"), rec.Body.String())
		}
	}
}

func TestSignUpTeamInviteJoinsTheTeam(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.141")
	tok := b.csrf("/signup?client_id=hatch")
	inv := e.teamInvite(RoleDeveloper)
	rec := b.do("POST", "/signup", signUpForm(tok, testPublicURL+"/invite/"+inv, func(f url.Values) { f.Set("team_name", "Ignored Team") }))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hatchAfterSignup {
		t.Fatalf("POST: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	acct, err := e.store.AccountByEmail("baker@example.test")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.store.MembershipOf(acct.ID)
	if err != nil {
		t.Fatal(err)
	}
	if m.TeamID != teamOf(t, e.testEnv, e.acct) || m.Role != RoleDeveloper {
		t.Errorf("membership %+v", m)
	}
	var teams int
	e.store.db.QueryRow(`SELECT count(*) FROM teams WHERE name = 'Ignored Team'`).Scan(&teams)
	if teams != 0 {
		t.Error("a team invite made a team")
	}
}

func TestSignUpOneSentence(t *testing.T) {
	e := newOIDCEnv(t)
	locked := e.siteInvite("someone@example.test")
	open := e.siteInvite("")
	for i, c := range []struct {
		name string
		mod  func(url.Values)
	}{
		{"bad code", func(f url.Values) { f.Set("invite", strings.Repeat("Z", 43)) }},
		{"malformed code", func(f url.Values) { f.Set("invite", "not a code") }},
		{"taken email", func(f url.Values) { f.Set("invite", open); f.Set("email", memberEmail) }},
		{"email lock", func(f url.Values) { f.Set("invite", locked) }},
	} {
		b := e.browser("192.0.2.14" + string(rune('2'+i)))
		tok := b.csrf("/signup?client_id=hatch")
		rec := b.do("POST", "/signup", signUpForm(tok, "", c.mod))
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: status %d", c.name, rec.Code)
		}
		if got := errorText(rec); got != signUpRefused {
			t.Errorf("%s: %q", c.name, got)
		}
	}
	if e.inviteUsed(open) || e.inviteUsed(locked) {
		t.Error("a refused sign-up used an invite")
	}
}

// errorText is the page's error line.
func errorText(rec *httptest.ResponseRecorder) string {
	m := regexp.MustCompile(`(?s)<p class="error"[^>]*>(.*?)</p>`).FindStringSubmatch(rec.Body.String())
	if m == nil {
		return ""
	}
	return html.UnescapeString(m[1])
}

func TestSignUpWithoutAnInvite(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.147")
	rec := b.do("GET", "/signup?client_id=hatch", nil)
	if !strings.Contains(plainText(rec.Body.String()), "Sign-up is by invite") {
		t.Error("the page does not say sign-up is by invite")
	}
	tok := csrfField.FindStringSubmatch(rec.Body.String())[1]
	rec = b.do("POST", "/signup", signUpForm(tok, "", nil))
	if rec.Code != http.StatusForbidden || errorText(rec) != signUpByInvite {
		t.Errorf("no invite: %d %q", rec.Code, errorText(rec))
	}
	if _, err := e.store.AccountByEmail("baker@example.test"); err == nil {
		t.Error("an account was made without an invite")
	}
}

func TestSignUpNeedsTeamNameForSiteInvite(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.148")
	tok := b.csrf("/signup?client_id=hatch")
	inv := e.siteInvite("")
	for _, name := range []string{"", "   "} {
		rec := b.do("POST", "/signup", signUpForm(tok, inv, func(f url.Values) { f.Set("team_name", name) }))
		if rec.Code != http.StatusBadRequest || errorText(rec) != "Enter your team's name." {
			t.Errorf("%q: %d %q", name, rec.Code, errorText(rec))
		}
	}
	rec := b.do("POST", "/signup", signUpForm(tok, inv, func(f url.Values) { f.Set("team_name", strings.Repeat("x", maxTeamName+1)) }))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("long name: %d", rec.Code)
	}
	// Hidden and direction-changing characters, as for a person's name
	// (review Task 8 M3).
	const hidden = "Your team's name can only hold letters, numbers, spaces and punctuation."
	rec = b.do("POST", "/signup", signUpForm(tok, inv, func(f url.Values) { f.Set("team_name", "Example\u202eBakery") }))
	if rec.Code != http.StatusBadRequest || errorText(rec) != hidden {
		t.Errorf("right-to-left override: %d %q", rec.Code, errorText(rec))
	}
	for _, name := range []string{"Example\u202eBakery", "Example\u2028Bakery", "Example\u2029Bakery", "Example\u200bBakery"} {
		if got := teamNameProblem(name); got != hidden {
			t.Errorf("teamNameProblem(%q) = %q", name, got)
		}
	}
	if got := teamNameProblem("Zoë's Bakery"); got != "" {
		t.Errorf("a plain name: %q", got)
	}
	if e.inviteUsed(inv) {
		t.Error("the invite was used")
	}
}

func TestSignUpNeedsTerms(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.149")
	tok := b.csrf("/signup?client_id=hatch")
	inv := e.siteInvite("")
	rec := b.do("POST", "/signup", signUpForm(tok, inv, func(f url.Values) { f.Del("terms") }))
	if rec.Code != http.StatusBadRequest || errorText(rec) != "Agree to the terms to create your account." {
		t.Errorf("%d %q", rec.Code, errorText(rec))
	}
	if e.inviteUsed(inv) {
		t.Error("the invite was used")
	}
}

func TestSignUpPasswordRule(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.151")
	tok := b.csrf("/signup?client_id=hatch")
	inv := e.siteInvite("")
	rec := b.do("POST", "/signup", signUpForm(tok, inv, func(f url.Values) { f.Set("password", "elevenchars") }))
	if rec.Code != http.StatusBadRequest || errorText(rec) != passwordRule {
		t.Errorf("%d %q", rec.Code, errorText(rec))
	}
	if strings.Contains(rec.Body.String(), "elevenchars") || strings.Contains(rec.Body.String(), inv) {
		t.Error("the page echoes the password or the invite code")
	}
}

func TestSignUpRateLimited(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.152")
	tok := b.csrf("/signup?client_id=hatch")
	for i := 0; i < 10; i++ {
		rec := b.do("POST", "/signup", signUpForm(tok, strings.Repeat("Z", 43), nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("try %d: %d", i+1, rec.Code)
		}
	}
	inv := e.siteInvite("")
	rec := b.do("POST", "/signup", signUpForm(tok, inv, nil))
	if rec.Code != http.StatusTooManyRequests || errorText(rec) != "Too many sign-ups from this address. Please try again later." {
		t.Fatalf("11th: %d %q", rec.Code, errorText(rec))
	}
	if e.inviteUsed(inv) {
		t.Error("a limited sign-up used the invite")
	}
	other := e.browser("192.0.2.153")
	tok2 := other.csrf("/signup?client_id=hatch")
	if rec := other.do("POST", "/signup", signUpForm(tok2, inv, nil)); rec.Code != http.StatusSeeOther {
		t.Errorf("another address: %d", rec.Code)
	}
}

func TestSignUpSignedInGoesToClient(t *testing.T) {
	e := newOIDCEnv(t)
	// Arriving from Hatch, a real browser sends only the Lax sign-in cookie.
	b := e.ssoOnly("192.0.2.154")
	rec := b.do("GET", "/signup?client_id=hatch", nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hatchAfterSignup {
		t.Fatalf("sso only: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	full := e.browser("192.0.2.155")
	full.mustSignIn(memberEmail, memberPassword)
	if rec := full.do("GET", "/signup?client_id=hatch", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hatchAfterSignup {
		t.Errorf("signed in: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := full.do("GET", "/signup", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Errorf("signed in, no client: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	// A post from a signed-in browser makes nothing.
	tok := full.csrf("/account")
	inv := e.siteInvite("")
	if rec := full.do("POST", "/signup", signUpForm(tok, inv, nil)); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != hatchAfterSignup {
		t.Errorf("signed-in post: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if e.inviteUsed(inv) {
		t.Error("a signed-in post used the invite")
	}
}

func TestSignUpBackIntoPendingRequest(t *testing.T) {
	e := newOIDCEnv(t)
	b := e.browser("192.0.2.156")
	if rec := b.do("GET", authorizeQuery(nil), nil); rec.Code != http.StatusSeeOther {
		t.Fatalf("authorize: %d", rec.Code)
	}
	rec := b.do("GET", "/signup", nil)
	if got := rec.Header().Get("Content-Security-Policy"); got != cspWith(hatchOrigin) {
		t.Errorf("CSP %q", got)
	}
	if !strings.Contains(rec.Body.String(), `name="terms"`) {
		t.Error("the pending request's client terms are missing")
	}
	tok := csrfField.FindStringSubmatch(rec.Body.String())[1]
	inv := e.siteInvite("")
	rec = b.do("POST", "/signup", signUpForm(tok, inv, func(f url.Values) { f.Del("client_id") }))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != continuePath {
		t.Fatalf("POST: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	if got := e.returnClientOf(b); got != "" {
		t.Errorf("return_client = %q", got)
	}
	if q := clientAnswer(t, b.do("GET", continuePath, nil)); q.Get("code") == "" {
		t.Error("no code")
	}
}

func TestInviteLinkOpenedDirectlyShowsOpenHatch(t *testing.T) {
	e := newOIDCEnv(t)
	e.addClient(NewClient{ID: "offline", Name: "Offline", RedirectURIs: []string{"https://offline.example.test/cb"},
		AfterSignupURI: "https://offline.example.test/start"})
	if err := e.store.SetClientDisabled("offline", true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.addClient(NewClient{ID: "hatch-dev", Name: "Hatch dev", Dev: true, RedirectURIs: []string{"http://localhost:3100/cb"},
		AfterSignupURI: "http://localhost:3100/start"})
	inv := e.siteInvite("")
	b := e.browser("192.0.2.157")
	tok := b.csrf("/invite/" + inv)
	rec := b.do("POST", "/invite/"+inv, url.Values{"csrf": {tok}, "email": {"direct@example.test"}, "password": {signUpPassword}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("invite: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	body := b.do("GET", "/", nil).Body.String()
	if !strings.Contains(body, `href="`+hatchAfterSignup+`"`) || !strings.Contains(plainText(body), "Open Hatch") {
		t.Error("no Open Hatch link")
	}
	for _, bad := range []string{"offline.example.test", "localhost:3100", "Hatch dev"} {
		if strings.Contains(body, bad) {
			t.Errorf("the start page shows %s", bad)
		}
	}
	// With dev clients on, the dev client is listed too.
	e.srv.devClients = true
	if links := e.srv.openClients(); len(links) != 2 || links[0].Name != "Hatch" || links[1].Name != "Hatch dev" {
		t.Errorf("openClients = %+v", links)
	}
}

// With billing on, a sign-up from Hatch that makes a new team goes to
// Choose a plan, and the session keeps Hatch to go back to once paid.
func TestSignUpPlanGateHook(t *testing.T) {
	e := newBillingEnv(t).oidc()
	b := e.browser("192.0.2.158")
	tok := b.csrf("/signup?client_id=hatch")
	rec := b.do("POST", "/signup", signUpForm(tok, e.siteInvite(""), nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing/plans" {
		t.Fatalf("%d %q", rec.Code, rec.Header().Get("Location"))
	}
	if got := e.returnClientOf(b); got != "hatch" {
		t.Errorf("return_client = %q, want hatch", got)
	}
	a, err := e.store.AccountByEmail("baker@example.test")
	if err != nil {
		t.Fatal(err)
	}
	m, err := e.store.MembershipOf(a.ID)
	if err != nil || m.Role != RoleAdmin {
		t.Fatalf("membership %+v, %v", m, err)
	}
	if unplaced, err := e.srv.teamUnplaced(m.TeamID); err != nil || !unplaced {
		t.Errorf("teamUnplaced = %v, %v; want true for a new team", unplaced, err)
	}
	// Choose a plan opens for the new admin.
	if rec := b.do("GET", "/billing/plans", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), plansTitle) {
		t.Errorf("Choose a plan: %d", rec.Code)
	}
}

func TestTermsLinks(t *testing.T) {
	c := OAuthClient{AfterSignupURI: "https://hatch.example.test:8443/auth/start?x=1"}
	terms, privacy, aup, ok := termsLinks(c)
	if !ok || terms != "https://hatch.example.test:8443/terms" || privacy != "https://hatch.example.test:8443/privacy" || aup != "https://hatch.example.test:8443/acceptable-use" {
		t.Errorf("%q %q %q %v", terms, privacy, aup, ok)
	}
	if _, _, _, ok := termsLinks(OAuthClient{}); ok {
		t.Error("no after-sign-up address gave terms")
	}
}
