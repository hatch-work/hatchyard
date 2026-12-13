package livetest

// This file has no build tag: the pure parts of the app sign-in helper
// (signinflow.go) run with plain go test ./... The whole sign-in against a
// fake console and app is in appsignin_test.go, under the live tag.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestRedactURL(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"https://app.example.test/callback?code=abc123&state=xyz789&iss=https%3A%2F%2Fyard.example.test",
			"https://app.example.test/callback?code=[redacted]&state=[redacted]&iss=https%3A%2F%2Fyard.example.test"},
		{"https://yard.example.test/oauth/authorize?client_id=gitea&redirect_uri=https%3A%2F%2Fgit.example.test%2Fcb&response_type=code&scope=openid&state=s1&nonce=n1&code_challenge=c1&code_challenge_method=S256",
			"https://yard.example.test/oauth/authorize?client_id=gitea&redirect_uri=https%3A%2F%2Fgit.example.test%2Fcb&response_type=code&scope=openid&state=[redacted]&nonce=[redacted]&code_challenge=[redacted]&code_challenge_method=[redacted]"},
		{"https://ai.example.test/auth#token=eyJhbGciOi", "https://ai.example.test/auth#[redacted]"},
		{"https://user:pw@app.example.test/x?access_token=t&id_token=i&_csrf=c&session_state=s&error=access_denied",
			"https://[redacted]@app.example.test/x?access_token=[redacted]&id_token=[redacted]&_csrf=[redacted]&session_state=[redacted]&error=access_denied"},
		{"https://yard.example.test/signin?next=%2Foauth%2Fcontinue", "https://yard.example.test/signin?next=%2Foauth%2Fcontinue"},
		{"https://app.example.test/login?next=%2Fcb%3Fcode%3Dsecretcode%26page%3D2",
			"https://app.example.test/login?next=%2Fcb%3Fcode%3D%5Bredacted%5D%26page%3D2"},
		{"https://app.example.test/plain?flag", "https://app.example.test/plain?flag"},
		{"https://yard.example.test/oauth/authorize?redirect_uri=https%3A%2F%2Fu%3Apw%40git.example.test%2Fcb&login_hint=pat%40example.test",
			"https://yard.example.test/oauth/authorize?redirect_uri=https%3A%2F%2F%5Bredacted%5D%40git.example.test%2Fcb&login_hint=[redacted]"},
	} {
		if got := redactURL(mustURL(t, c.in)); got != c.want {
			t.Errorf("redactURL(%s)\n got %s\nwant %s", c.in, got, c.want)
		}
	}
	if strings.Contains(redactURL(mustURL(t, "https://app.example.test/login?next=%2Fcb%3Fcode%3Dsecretcode")), "secretcode") {
		t.Errorf("a code inside next was shown")
	}
}

func TestRedactErrHidesTheAddressQuery(t *testing.T) {
	err := &url.Error{Op: "Get", URL: "https://app.example.test/cb?code=topsecret", Err: errors.New("connection refused")}
	got := redactErr(err)
	if strings.Contains(got, "topsecret") || !strings.Contains(got, "connection refused") || !strings.Contains(got, "code=[redacted]") {
		t.Fatalf("redactErr: %q", got)
	}
}

// consoleSignInHTML is the console's sign-in page as
// internal/console/templates/signin.html and base.html render it.
const consoleSignInHTML = `<!doctype html><html><head><title>Sign in · Hatchyard</title></head>
<body class="auth"><div class="auth-split"><div class="auth-side">
<header class="auth-top"><a class="auth-home" href="/">Back to the homepage</a></header>
<div class="auth-box"><main class="auth-card" id="main">
<h1>Sign in</h1><p class="lead">Sign in to manage your workspaces, apps and credentials.</p>
<p class="error" role="alert" id="form-error">That email or password is wrong.</p>
<form method="post" action="/signin" class="form">
  <input type="hidden" name="csrf" value="tok-123">
  <input type="hidden" name="next" value="/oauth/continue">
  <div class="field"><label for="email">Email</label>
  <input id="email" name="email" type="email" autocomplete="username" required value="old@example.test" aria-describedby="form-error"></div>
  <div class="field"><label for="password">Password</label>
  <input id="password" name="password" type="password" autocomplete="current-password" required autofocus aria-describedby="form-error">
  <p class="help"><a href="/password/forgot">Forgot your password?</a></p></div>
  <button type="submit">Sign in</button>
</form></main></div></div></div>
<script>var x = "not text";</script></body></html>`

func TestParsePageAndFillTheConsoleForm(t *testing.T) {
	base := mustURL(t, "https://yard.example.test/signin?next=%2Foauth%2Fcontinue")
	pg := parsePage([]byte(consoleSignInHTML), base)
	if pg.Title != "Sign in · Hatchyard" || pg.H1 != "Sign in" || pg.Alert != "That email or password is wrong." {
		t.Fatalf("page: %+v", pg)
	}
	if strings.Contains(pg.Main, "tok-123") || strings.Contains(pg.Main, "old@example.test") || strings.Contains(pg.Main, "not text") {
		t.Fatalf("the page text holds input values or script: %q", pg.Main)
	}
	f, ok := pg.signInForm()
	if !ok || f.Method != http.MethodPost || f.Action.String() != "https://yard.example.test/signin" {
		t.Fatalf("form: %+v %v", f, ok)
	}
	v, err := f.fill(Person{Email: "pat@example.test", Password: "a long password"})
	if err != nil {
		t.Fatal(err)
	}
	want := url.Values{"csrf": {"tok-123"}, "next": {"/oauth/continue"}, "email": {"pat@example.test"}, "password": {"a long password"}}
	if v.Encode() != want.Encode() {
		t.Fatalf("filled: %s, want %s", v.Encode(), want.Encode())
	}
}

func TestFillNeedsBothFields(t *testing.T) {
	pg := parsePage([]byte(`<form method="post"><input name="q"><input type="password" name="pw"></form>
<form method="post"><input type="email" name="e"></form>`), mustURL(t, "https://yard.example.test/x"))
	f, ok := pg.signInForm()
	if !ok {
		t.Fatal("no form with a password")
	}
	if _, err := f.fill(Person{Email: "a@example.test", Password: "p"}); err == nil || !strings.Contains(err.Error(), "email") {
		t.Fatalf("fill without an email field: %v", err)
	}
	if _, ok := parsePage([]byte(`<p>no form</p>`), nil).signInForm(); ok {
		t.Fatal("found a form in a page with none")
	}
	// Unchecked boxes and buttons are not sent; a form with no method is GET.
	pg = parsePage([]byte(`<form action="/s"><input type="checkbox" name="a"><input type="checkbox" name="b" value="on" checked>
<input type="submit" name="go"><input name="username"><input type="password" name="password"></form>`), mustURL(t, "https://yard.example.test/"))
	f, _ = pg.signInForm()
	v, err := f.fill(Person{Email: "a@example.test", Password: "p"})
	if err != nil || f.Method != http.MethodGet || v.Has("a") || v.Get("b") != "on" || v.Has("go") || v.Get("username") != "a@example.test" {
		t.Fatalf("form %+v filled %v err %v", f, v, err)
	}
}

func TestClassifyEnd(t *testing.T) {
	console := mustURL(t, "https://yard.example.test")
	app := mustURL(t, "https://git.example.test/user/oauth2/hatchyard")
	authorize := mustURL(t, "https://yard.example.test/oauth/authorize?state=s")
	authorizeNone := mustURL(t, "https://yard.example.test/oauth/authorize?state=s&prompt=none")
	signin := mustURL(t, "https://yard.example.test/signin?next=%2Foauth%2Fcontinue")
	cont := mustURL(t, "https://yard.example.test/oauth/continue")
	cb := mustURL(t, "https://git.example.test/user/oauth2/hatchyard/callback?code=c&state=s")
	cbDenied := mustURL(t, "https://git.example.test/user/oauth2/hatchyard/callback?error=access_denied&state=s")
	cbBad := mustURL(t, "https://git.example.test/user/oauth2/hatchyard/callback?error=invalid_request&state=s")
	gLogin := mustURL(t, "https://git.example.test/user/login")
	home := mustURL(t, "https://git.example.test/")
	page := func(html string, at *url.URL) pageInfo { return parsePage([]byte(html), at) }
	signInAgain := page(consoleSignInHTML, signin)
	full := []*url.URL{app, authorize, signin, signin, cont}
	with := func(us ...*url.URL) []*url.URL { return append(append([]*url.URL{}, full...), us...) }
	consolePage := func(h string) pageInfo {
		return page(`<title>`+h+` · Hatchyard</title><main><h1>`+h+`</h1><p>Ask a team admin.</p></main>`, cont)
	}
	for _, c := range []struct {
		name    string
		e       endState
		refused func(*url.URL, int, string) string
		outcome string
		stage   string
		reason  string
	}{
		{name: "back at the app", e: endState{Final: home, Status: 200, Submitted: true, Visited: with(cb, home)}},
		{name: "wrong password", outcome: OutcomeError, stage: StageConsoleSignIn, reason: "did not take the test person's email and password: That email or password is wrong.",
			e: endState{Final: signin, Status: 401, Page: signInAgain, Submitted: true, Visited: []*url.URL{app, authorize, signin, signin}}},
		{name: "401 before submit", outcome: OutcomeError, stage: StageConsoleSignIn, reason: "with 401 before the form was sent",
			e: endState{Final: signin, Status: 401, Page: signInAgain, Visited: []*url.URL{app, authorize, signin}}},
		{name: "sign-in limit", outcome: OutcomeError, stage: StageConsoleSignIn, reason: "could not check the password (429)",
			e: endState{Final: signin, Status: 429, Page: signInAgain, Submitted: true, Visited: []*url.URL{app, authorize, signin, signin}}},
		{name: "csrf refusal of the form", outcome: OutcomeError, stage: StageConsoleSignIn, reason: "Please try again",
			e: endState{Final: signin, Status: 403, Page: page(`<main><h1>Please try again</h1><p>This page was out of date.</p></main>`, signin), Submitted: true, Visited: []*url.URL{app, authorize, signin, signin}}},
		{name: "access ended", outcome: OutcomeRefused, stage: StageConsoleAuthorize, reason: "the console refused: Your access has ended. Ask a team admin.",
			e: endState{Final: cont, Status: 403, Submitted: true, Visited: full, Page: consolePage("Your access has ended")}},
		{name: "not your team's app", outcome: OutcomeRefused, stage: StageConsoleAuthorize, reason: "Not your team's app",
			e: endState{Final: cont, Status: 403, Submitted: true, Visited: full, Page: consolePage("Not your team's app")}},
		{name: "not on the list", outcome: OutcomeRefused, stage: StageConsoleAuthorize, reason: "Not on this app's list",
			e: endState{Final: cont, Status: 403, Submitted: true, Visited: full, Page: consolePage("Not on this app's list")}},
		{name: "a 403 that is not a refusal", outcome: OutcomeError, stage: StageConsoleAuthorize, reason: "Try again in a minute",
			e: endState{Final: cont, Status: 403, Submitted: true, Visited: full, Page: consolePage("Try again in a minute")}},
		{name: "refusal heading without 403", outcome: OutcomeError, stage: StageConsoleAuthorize, reason: "with 200",
			e: endState{Final: cont, Status: 200, Submitted: true, Visited: full, Page: consolePage("Your access has ended")}},
		{name: "link not right", outcome: OutcomeError, stage: StageConsoleAuthorize, reason: "the sign-in stopped at the console's /oauth/authorize with 400: Sign-in link not right",
			e: endState{Final: authorize, Status: 400, Visited: []*url.URL{app, authorize},
				Page: page(`<main><h1>Sign-in link not right</h1><p>This sign-in link is not right.</p></main>`, authorize)}},
		{name: "plan gate", outcome: OutcomeError, stage: StageConsoleAuthorize, reason: "Choose a plan",
			e: endState{Final: mustURL(t, "https://yard.example.test/billing/plans"), Status: 200, Submitted: true, Visited: full}},
		{name: "access_denied at the callback", outcome: OutcomeRefused, stage: StageAppCallback, reason: "the console refused: it sent error=access_denied to Gitea's callback /user/oauth2/hatchyard/callback",
			e: endState{Final: gLogin, Status: 200, Submitted: true, Visited: with(cbDenied, gLogin)}},
		{name: "access_denied at prompt=none", outcome: OutcomeRefused, stage: StageAppCallback, reason: "error=access_denied",
			e: endState{Final: gLogin, Status: 200, Visited: []*url.URL{app, authorizeNone, cbDenied, gLogin}}},
		{name: "access_denied with nobody signed in", outcome: OutcomeError, stage: StageAppCallback, reason: "before anyone signed in",
			e: endState{Final: gLogin, Status: 200, Visited: []*url.URL{app, authorize, cbDenied, gLogin}}},
		{name: "invalid_request at the callback", outcome: OutcomeError, stage: StageAppCallback, reason: "error=invalid_request",
			e: endState{Final: gLogin, Status: 200, Submitted: true, Visited: with(cbBad, gLogin)}},
		{name: "app's own error=", outcome: OutcomeError, stage: StageAppCallback, reason: "Gitea ended its sign-in with error=You do not have permission at /auth",
			e: endState{Final: mustURL(t, "https://git.example.test/auth?error=You+do+not+have+permission"), Status: 200, Submitted: true,
				Visited: with(cb, mustURL(t, "https://git.example.test/auth?error=You+do+not+have+permission"))}},
		{name: "error on the app before the console", outcome: OutcomeError, stage: StageAppLogin, reason: "never sent the browser to the console",
			e: endState{Final: mustURL(t, "https://git.example.test/login?error=x"), Status: 200, Visited: []*url.URL{mustURL(t, "https://git.example.test/login?error=x")}}},
		{name: "app 403", outcome: OutcomeError, stage: StageAppCallback, reason: "Gitea answered 403 at /user/oauth2/hatchyard/callback (page \"Forbidden\")",
			e: endState{Final: cb, Status: 403, Page: page(`<title>Forbidden</title>`, cb), Submitted: true, Visited: with(cb)}},
		{name: "app token exchange fails", outcome: OutcomeError, stage: StageAppCallback, reason: "Gitea answered 500",
			e: endState{Final: cb, Status: 500, Submitted: true, Visited: with(cb)}},
		{name: "app's own refusal page", outcome: OutcomeRefused, stage: StageAppCallback, reason: "prohibited",
			refused: func(_ *url.URL, _ int, title string) string {
				if title == "Sign In Prohibited" {
					return "prohibited"
				}
				return ""
			},
			e: endState{Final: cb, Status: 200, Page: page(`<title>Sign In Prohibited</title>`, cb), Submitted: true, Visited: with(cb)}},
		{name: "another site", outcome: OutcomeError, stage: StageAppCallback, reason: "ended at another site, https://elsewhere.example.test/",
			e: endState{Final: mustURL(t, "https://elsewhere.example.test/"), Status: 200, Submitted: true, Visited: with(mustURL(t, "https://elsewhere.example.test/"))}},
	} {
		c.e.Console, c.e.App, c.e.AppName = console, app, "Gitea"
		got := classifyEnd(c.e, c.refused)
		if c.outcome == "" {
			if !got.landing {
				t.Errorf("%s: got %s at %s %q, want the landing check", c.name, got.outcome, got.stage, got.reason)
			}
			continue
		}
		if got.landing || got.outcome != c.outcome || got.stage != c.stage || !strings.Contains(got.reason, c.reason) {
			t.Errorf("%s: got %s at %s %q (landing %v), want %s at %s containing %q", c.name, got.outcome, got.stage, got.reason, got.landing, c.outcome, c.stage, c.reason)
		}
	}
}

func TestNoEmails(t *testing.T) {
	got := noEmails("Ask a team admin of pat.lee+x@example.test (or ops@sub.example.test).")
	if strings.Contains(got, "@") || strings.Count(got, "[email]") != 2 {
		t.Fatalf("noEmails: %q", got)
	}
}

func TestWalkerFollowsAndRecordsRedacted(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/a", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: "cookie-value-1", Path: "/"})
		http.Redirect(w, r, "/b?code=c0de&keep=1", http.StatusFound)
	})
	mux.HandleFunc("/b", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("sid"); err != nil || c.Value != "cookie-value-1" {
			http.Error(w, "no cookie", http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "/c", http.StatusSeeOther)
	})
	mux.HandleFunc("/c", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<title>C</title>")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	w, err := newWalker(flowConfig{base: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	r, err := w.do(context.Background(), http.MethodGet, mustURL(t, srv.URL+"/a"), nil, nil)
	if err == nil {
		r, err = w.follow(context.Background(), r)
	}
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != 200 || r.URL.Path != "/c" || len(w.visited()) != 3 {
		t.Fatalf("ended at %s %d after %d", r.URL, r.Status, len(w.visited()))
	}
	want := []string{"GET " + srv.URL + "/a -> 302", "GET " + srv.URL + "/b?code=[redacted]&keep=1 -> 303", "GET " + srv.URL + "/c -> 200"}
	if strings.Join(w.hops, "\n") != strings.Join(want, "\n") {
		t.Fatalf("hops:\n%s\nwant:\n%s", strings.Join(w.hops, "\n"), strings.Join(want, "\n"))
	}

	w, _ = newWalker(flowConfig{maxHops: 2})
	r, err = w.do(context.Background(), http.MethodGet, mustURL(t, srv.URL+"/a"), nil, nil)
	if err == nil {
		_, err = w.follow(context.Background(), r)
	}
	if !errors.Is(err, errTooManyHops) || len(w.hops) != 2 {
		t.Fatalf("with 2 hops at most: %v after %d", err, len(w.hops))
	}
}

func TestRunSignInRefusesBadAddresses(t *testing.T) {
	console := mustURL(t, "https://yard.example.test")
	for _, c := range []struct {
		console *url.URL
		login   string
		reason  string
	}{
		{nil, "https://app.example.test/login", "console's address"},
		{mustURL(t, "/relative"), "https://app.example.test/login", "console's address"},
		{console, "/login", "not an absolute address"},
		{console, "https://yard.example.test/login", "console's own origin"},
	} {
		res := runSignIn(context.Background(), flowConfig{}, c.console, Person{}, AppProbe{Name: "App", LoginURL: c.login})
		if res.Outcome != OutcomeError || !strings.Contains(res.Reason, c.reason) || len(res.Hops) != 0 {
			t.Errorf("%v %s: got %s %q with %d hops", c.console, c.login, res.Outcome, res.Reason, len(res.Hops))
		}
	}
}

func TestRolesFromTheApps(t *testing.T) {
	if r := jenkinsRole([]string{"authenticated", "reader", "Developer"}); r != "developer" {
		t.Errorf("jenkins: %q", r)
	}
	if r := jenkinsRole([]string{"authenticated"}); r != "" {
		t.Errorf("jenkins with no group: %q", r)
	}
	team := func(name, org string) giteaTeam {
		tm := giteaTeam{Name: name}
		tm.Organization = &struct {
			Name     string `json:"name"`
			UserName string `json:"username"`
		}{UserName: org}
		return tm
	}
	for _, c := range []struct {
		admin bool
		teams []giteaTeam
		want  string
	}{
		{true, nil, "admin"},
		{false, []giteaTeam{team("readers", "yard"), team("developers", "yard")}, "developer"},
		{false, []giteaTeam{team("Readers", "Yard")}, "reader"},
		{false, []giteaTeam{team("developers", "other")}, ""},
		{false, []giteaTeam{{Name: "developers"}}, ""},
	} {
		if got := giteaRole(c.admin, c.teams, "yard"); got != c.want {
			t.Errorf("giteaRole(%v, %d teams) = %q, want %q", c.admin, len(c.teams), got, c.want)
		}
	}
}

func TestGiteaTokenPage(t *testing.T) {
	tok := strings.Repeat("ab12", 10)
	page := []byte(`<div class="ui info message flash-message flash-info">
		<p>` + tok + `</p>
	</div>
<div class="flex-item"><span class="flex-item-title">other</span><button data-id="3"></button></div>
<div class="flex-item"><span class="flex-item-title">hy-livetest-1a2b</span>
<button class="ui red tiny button delete-button" data-modal-id="delete-token" data-url="/user/settings/applications/delete" data-id="7"></button></div>`)
	if got, ok := giteaTokenFrom(page); !ok || got != tok {
		t.Errorf("token: %q %v", got, ok)
	}
	if id, ok := giteaTokenID(page, "hy-livetest-1a2b"); !ok || id != "7" {
		t.Errorf("id: %q %v", id, ok)
	}
	if _, ok := giteaTokenID(page, "missing"); ok {
		t.Errorf("found an id for a missing name")
	}
	if _, ok := giteaTokenFrom([]byte(`<p>` + tok + `</p>`)); ok {
		t.Errorf("found a token outside the info flash")
	}
}
