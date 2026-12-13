//go:build live

package livetest

// SignInToApp against fakes, with no cluster: an httptest console that
// serves the sign-in form and the authorize redirects the way
// internal/console does, and an httptest app that starts the OpenID
// Connect redirect, takes the code at its callback, sets a session cookie
// and answers the three apps' role APIs. Run them alone with
//
//	go test -tags live -run 'SignIn' ./internal/livetest/

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// --- the fake console ---

type fakePerson struct {
	password string
	role     string // admin, developer, reader, or a test's own word
	ended    bool   // access to the team has ended: the 403 page
	denyCode bool   // continue sends error=access_denied to the app instead
	noPlan   bool   // a team admin with no plan: sent to /billing/plans
}

type fakeConsole struct {
	srv *httptest.Server
	mu  sync.Mutex
	// people by email; requests by authz cookie; sessions by cookie;
	// codes by code (the person's email).
	people   map[string]fakePerson
	requests map[string]url.Values
	sessions map[string]string
	codes    map[string]string
	posts    int // sign-in form posts
}

var fakeSignInPage = template.Must(template.New("signin").Parse(`<!doctype html>
<html><head><title>Sign in · Hatchyard</title></head><body class="auth">
<main class="auth-card" id="main"><h1>Sign in</h1>
{{if .Error}}<p class="error" role="alert" id="form-error">{{.Error}}</p>{{end}}
<form method="post" action="/signin" class="form">
  <input type="hidden" name="csrf" value="{{.CSRF}}">
  {{if .Next}}<input type="hidden" name="next" value="{{.Next}}">{{end}}
  <div class="field"><label for="email">Email</label>
  <input id="email" name="email" type="email" autocomplete="username" required value="{{.Email}}"></div>
  <div class="field"><label for="password">Password</label>
  <input id="password" name="password" type="password" autocomplete="current-password" required></div>
  <button type="submit">Sign in</button>
</form></main></body></html>`))

var fakeMessagePage = template.Must(template.New("oauth").Parse(`<!doctype html>
<html><head><title>{{.Title}} · Hatchyard</title></head><body class="auth">
<main class="auth-card" id="main"><h1>{{.Title}}</h1><p>{{.Message}}</p>
{{if .Back}}<div class="btn-row"><a class="btn" href="{{.Back}}">Back to the app</a></div>{{end}}
</main></body></html>`))

func newFakeConsole(t *testing.T) *fakeConsole {
	fc := &fakeConsole{people: map[string]fakePerson{}, requests: map[string]url.Values{},
		sessions: map[string]string{}, codes: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oauth/authorize", fc.authorize)
	mux.HandleFunc("GET /signin", fc.signInPage)
	mux.HandleFunc("POST /signin", fc.signInSubmit)
	mux.HandleFunc("GET /oauth/continue", fc.continueSignIn)
	mux.HandleFunc("GET /billing/plans", func(w http.ResponseWriter, r *http.Request) {
		_ = fakeMessagePage.Execute(w, map[string]string{"Title": "Choose a plan", "Message": "Pick a plan for your team."})
	})
	fc.srv = httptest.NewServer(mux)
	t.Cleanup(fc.srv.Close)
	return fc
}

func (fc *fakeConsole) url() *url.URL {
	u, _ := url.Parse(fc.srv.URL)
	return u
}

func fakeHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (fc *fakeConsole) session(r *http.Request) (string, bool) {
	c, err := r.Cookie("hy_session")
	if err != nil {
		return "", false
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	email, ok := fc.sessions[c.Value]
	return email, ok
}

func (fc *fakeConsole) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != "app" || !strings.HasSuffix(q.Get("redirect_uri"), "/callback") ||
		q.Get("response_type") != "code" || len(q.Get("state")) < 8 || q.Get("code_challenge_method") != "S256" {
		w.WriteHeader(http.StatusBadRequest)
		_ = fakeMessagePage.Execute(w, map[string]string{"Title": "Sign-in link not right", "Message": "This sign-in link is not right."})
		return
	}
	id := fakeHex(16)
	fc.mu.Lock()
	fc.requests[id] = q
	fc.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "hy_authz", Value: id, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
	if _, ok := fc.session(r); !ok {
		w.Header().Set("Location", "/signin?next=%2Foauth%2Fcontinue")
	} else {
		w.Header().Set("Location", "/oauth/continue")
	}
	w.WriteHeader(http.StatusSeeOther)
}

func (fc *fakeConsole) signInPage(w http.ResponseWriter, r *http.Request) {
	tok := fakeHex(16)
	http.SetCookie(w, &http.Cookie{Name: "hy_csrf", Value: tok, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	_ = fakeSignInPage.Execute(w, map[string]string{"CSRF": tok, "Next": r.URL.Query().Get("next")})
}

func (fc *fakeConsole) signInSubmit(w http.ResponseWriter, r *http.Request) {
	fc.mu.Lock()
	fc.posts++
	fc.mu.Unlock()
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	if o := r.Header.Get("Origin"); o != "" && o != fc.srv.URL {
		http.Error(w, "cross-site", http.StatusForbidden)
		return
	}
	c, err := r.Cookie("hy_csrf")
	if err != nil || c.Value != r.PostForm.Get("csrf") {
		http.Error(w, "csrf", http.StatusForbidden)
		return
	}
	email := r.PostForm.Get("email")
	fc.mu.Lock()
	p, ok := fc.people[email]
	fc.mu.Unlock()
	if !ok || p.password != r.PostForm.Get("password") {
		w.WriteHeader(http.StatusUnauthorized)
		_ = fakeSignInPage.Execute(w, map[string]string{"CSRF": c.Value, "Next": r.PostForm.Get("next"),
			"Email": email, "Error": "That email or password is wrong."})
		return
	}
	sid := fakeHex(16)
	fc.mu.Lock()
	fc.sessions[sid] = email
	fc.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "hy_session", Value: sid, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	next := r.PostForm.Get("next")
	if next == "" {
		next = "/"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (fc *fakeConsole) continueSignIn(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie("hy_authz")
	fc.mu.Lock()
	var q url.Values
	if err == nil {
		q = fc.requests[c.Value]
		delete(fc.requests, c.Value)
	}
	fc.mu.Unlock()
	if q == nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = fakeMessagePage.Execute(w, map[string]string{"Title": "Start again from the app", "Message": "This sign-in has expired."})
		return
	}
	email, ok := fc.session(r)
	if !ok {
		http.Redirect(w, r, "/signin?next=%2Foauth%2Fcontinue", http.StatusSeeOther)
		return
	}
	fc.mu.Lock()
	p := fc.people[email]
	fc.mu.Unlock()
	back := func(v url.Values) string {
		v.Set("state", q.Get("state"))
		v.Set("iss", fc.srv.URL)
		return q.Get("redirect_uri") + "?" + v.Encode()
	}
	switch {
	case p.ended:
		w.WriteHeader(http.StatusForbidden)
		_ = fakeMessagePage.Execute(w, map[string]string{"Title": "Your access has ended",
			"Message": "Your access to this team has ended. Ask a team admin to invite you again.",
			"Back":    back(url.Values{"error": {"access_denied"}})})
	case p.denyCode:
		w.Header().Set("Location", back(url.Values{"error": {"access_denied"}}))
		w.WriteHeader(http.StatusSeeOther)
	case p.noPlan:
		http.Redirect(w, r, "/billing/plans", http.StatusSeeOther)
	default:
		code := fakeHex(32)
		fc.mu.Lock()
		fc.codes[code] = email
		fc.mu.Unlock()
		w.Header().Set("Location", back(url.Values{"code": {code}}))
		w.WriteHeader(http.StatusSeeOther)
	}
}

// exchange is the token endpoint's part: the code, once, for its person.
func (fc *fakeConsole) exchange(code string) (fakePerson, bool) {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	email, ok := fc.codes[code]
	delete(fc.codes, code)
	if !ok {
		return fakePerson{}, false
	}
	return fc.people[email], true
}

// --- the fake app ---

type fakeApp struct {
	srv        *httptest.Server
	console    *fakeConsole
	cookieName string // the app's session cookie
	forbidRole string // a role the app itself refuses at its callback (403)
	mu         sync.Mutex
	sessions   map[string]string // cookie value -> role
	tokens     map[string]string // Gitea access token -> role
	tokenIDs   map[string]string // Gitea token id -> token
	tokenNames map[string]string // Gitea token id -> name
	nextID     int
	deleted    []string // Gitea token ids deleted
	posts      int      // any POST to the app
}

func newFakeApp(t *testing.T, fc *fakeConsole) *fakeApp {
	a := &fakeApp{console: fc, cookieName: "app_session", sessions: map[string]string{},
		tokens: map[string]string{}, tokenIDs: map[string]string{}, tokenNames: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login", a.login)
	mux.HandleFunc("GET /callback", a.callback)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><title>Home</title><p>Welcome</p>`)
	})
	mux.HandleFunc("GET /user/login", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<!doctype html><title>Sign In</title><p>The authorization request was denied.</p>`)
	})
	mux.HandleFunc("GET /api/me", func(w http.ResponseWriter, r *http.Request) {
		role, ok := a.role(r)
		if !ok {
			http.Error(w, "not signed in", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"role": role})
	})
	// Jenkins: hudson.security.WhoAmI's api/json.
	mux.HandleFunc("GET /whoAmI/api/json", func(w http.ResponseWriter, r *http.Request) {
		role, ok := a.role(r)
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "anonymous", "authenticated": true, "anonymous": true, "authorities": []string{"anonymous"}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "pat", "authenticated": true, "anonymous": false,
			"authorities": []string{"authenticated", role}})
	})
	// Open WebUI: GET /api/v1/auths/ answers the user with the session
	// token in it.
	mux.HandleFunc("GET /api/v1/auths/", func(w http.ResponseWriter, r *http.Request) {
		role, ok := a.role(r)
		if !ok {
			http.Error(w, `{"detail":"Not authenticated"}`, http.StatusUnauthorized)
			return
		}
		if role != "admin" {
			role = "user"
		}
		c, _ := r.Cookie(a.cookieName)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "role": role, "token": c.Value, "token_type": "Bearer"})
	})
	// Gitea: the applications page, its token form, the API by token only.
	mux.HandleFunc("GET /user/settings/applications", a.giteaApps)
	mux.HandleFunc("POST /user/settings/applications", a.giteaNewToken)
	mux.HandleFunc("POST /user/settings/applications/delete", a.giteaDelete)
	mux.HandleFunc("GET /api/v1/user", a.giteaAPI(func(role string) any {
		return map[string]any{"login": "pat", "is_admin": role == "admin"}
	}))
	mux.HandleFunc("GET /api/v1/user/teams", a.giteaAPI(func(role string) any {
		teams := []map[string]any{{"name": "Owners", "organization": map[string]string{"name": "other", "username": "other"}}}
		switch role {
		case "developer":
			teams = append(teams, map[string]any{"name": "developers", "organization": map[string]string{"name": "yard", "username": "yard"}})
		case "reader":
			teams = append(teams, map[string]any{"name": "readers", "organization": map[string]string{"name": "yard", "username": "yard"}})
		}
		return teams
	}))
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			a.mu.Lock()
			a.posts++
			a.mu.Unlock()
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *fakeApp) url() *url.URL {
	u, _ := url.Parse(a.srv.URL)
	return u
}

func (a *fakeApp) role(r *http.Request) (string, bool) {
	c, err := r.Cookie(a.cookieName)
	if err != nil {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	role, ok := a.sessions[c.Value]
	return role, ok
}

func (a *fakeApp) login(w http.ResponseWriter, r *http.Request) {
	state := fakeHex(16)
	http.SetCookie(w, &http.Cookie{Name: "app_state", Value: state, Path: "/", HttpOnly: true})
	q := url.Values{"client_id": {"app"}, "redirect_uri": {a.srv.URL + "/callback"}, "response_type": {"code"},
		"scope": {"openid email profile"}, "state": {state}, "nonce": {fakeHex(8)},
		"code_challenge": {fakeHex(22)}, "code_challenge_method": {"S256"}}
	http.Redirect(w, r, a.console.srv.URL+"/oauth/authorize?"+q.Encode(), http.StatusFound)
}

func (a *fakeApp) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	c, err := r.Cookie("app_state")
	if err != nil || c.Value != q.Get("state") {
		http.Error(w, "state does not match", http.StatusBadRequest)
		return
	}
	if q.Get("error") != "" {
		// Gitea's way: a flash, then its own sign-in page.
		http.Redirect(w, r, "/user/login", http.StatusSeeOther)
		return
	}
	p, ok := a.console.exchange(q.Get("code"))
	if !ok {
		http.Error(w, "bad code", http.StatusBadRequest)
		return
	}
	if p.role == a.forbidRole {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<!doctype html><title>Access denied</title><p>You may not use this app.</p>`)
		return
	}
	sid := fakeHex(16)
	a.mu.Lock()
	a.sessions[sid] = p.role
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: a.cookieName, Value: sid, Path: "/"})
	http.Redirect(w, r, "/", http.StatusFound)
}

func (a *fakeApp) giteaApps(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.role(r); !ok {
		http.Redirect(w, r, "/user/login", http.StatusSeeOther)
		return
	}
	csrf := fakeHex(8)
	http.SetCookie(w, &http.Cookie{Name: "_csrf", Value: csrf, Path: "/"})
	var b strings.Builder
	b.WriteString(`<!doctype html><html><head><title>Applications - Gitea</title></head><body>`)
	if tok := r.URL.Query().Get("shown"); tok != "" {
		fmt.Fprintf(&b, "<div class=\"ui info message flash-message flash-info\">\n\t\t<p>%s</p>\n\t</div>", tok)
	}
	a.mu.Lock()
	for id := range a.tokenIDs {
		fmt.Fprintf(&b, `<div class="flex-item"><details><summary><span class="flex-item-title">%s</span></summary></details>`, a.tokenNames[id])
		fmt.Fprintf(&b, `<button class="ui red tiny button delete-button" data-modal-id="delete-token" data-url="/user/settings/applications/delete" data-id="%s">Delete</button></div>`, id)
	}
	a.mu.Unlock()
	fmt.Fprintf(&b, `<form id="scoped-access-form" class="ui form ignore-dirty" action="/user/settings/applications" method="post">
<input type="hidden" name="_csrf" value="%s"><input id="name" name="name" required>
<input type="radio" name="scope" value="public-only"><input type="radio" name="scope" value="" checked>
<button id="scoped-access-submit" class="ui primary button">Generate Token</button></form></body></html>`, csrf)
	fmt.Fprint(w, b.String())
}

func (a *fakeApp) giteaNewToken(w http.ResponseWriter, r *http.Request) {
	role, ok := a.role(r)
	c, err := r.Cookie("_csrf")
	if !ok || err != nil || r.FormValue("_csrf") != c.Value || r.FormValue("scope") != "read:user" ||
		!strings.HasPrefix(r.FormValue("name"), "hy-livetest-") {
		http.Error(w, "refused", http.StatusBadRequest)
		return
	}
	tok := fakeHex(20)
	a.mu.Lock()
	a.tokens[tok] = role
	a.nextID++
	id := fmt.Sprint(a.nextID)
	a.tokenIDs[id] = tok
	a.tokenNames[id] = r.FormValue("name")
	a.mu.Unlock()
	// Gitea shows the new token once, in its info flash, after a redirect.
	http.Redirect(w, r, "/user/settings/applications?shown="+tok, http.StatusSeeOther)
}

func (a *fakeApp) giteaDelete(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie("_csrf")
	if err != nil || r.FormValue("_csrf") != c.Value {
		http.Error(w, "csrf", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	id := r.FormValue("id")
	if tok, ok := a.tokenIDs[id]; ok {
		delete(a.tokens, tok)
		delete(a.tokenIDs, id)
		delete(a.tokenNames, id)
		a.deleted = append(a.deleted, id)
	}
	a.mu.Unlock()
	fmt.Fprint(w, `{"redirect":"/user/settings/applications"}`)
}

// giteaAPI answers with the token's role only: like Gitea 1.22.6 the API
// ignores the session cookie.
func (a *fakeApp) giteaAPI(body func(role string) any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "token ")
		a.mu.Lock()
		role, known := a.tokens[tok]
		a.mu.Unlock()
		if !ok || !known {
			http.Error(w, `{"message":"token is required"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(body(role))
	}
}

// --- helpers ---

type signInFixture struct {
	console *fakeConsole
	app     *fakeApp
}

func newSignInFixture(t *testing.T) signInFixture {
	fc := newFakeConsole(t)
	fc.people["admin@example.test"] = fakePerson{password: "admin password long", role: "admin"}
	fc.people["dev@example.test"] = fakePerson{password: "dev password long", role: "developer"}
	fc.people["reader@example.test"] = fakePerson{password: "reader password long", role: "reader"}
	fc.people["ended@example.test"] = fakePerson{password: "ended password long", role: "reader", ended: true}
	fc.people["denied@example.test"] = fakePerson{password: "denied password long", role: "reader", denyCode: true}
	fc.people["noplan@example.test"] = fakePerson{password: "noplan password long", role: "admin", noPlan: true}
	fc.people["blocked@example.test"] = fakePerson{password: "blocked password long", role: "blocked"}
	app := newFakeApp(t, fc)
	app.forbidRole = "blocked"
	return signInFixture{console: fc, app: app}
}

func (f signInFixture) person(email string) Person {
	return Person{Email: email, Password: f.console.people[email].password}
}

func meLanding(ctx context.Context, c *http.Client, base *url.URL) (string, error) {
	var me struct {
		Role string `json:"role"`
	}
	err := getJSON(ctx, c, base.JoinPath("api", "me"), nil, &me)
	return me.Role, err
}

func (f signInFixture) probe() AppProbe {
	return AppProbe{Name: "Fake app", LoginURL: f.app.srv.URL + "/login", Landing: meLanding}
}

// checkNoSecrets fails when the result shows the password, any code,
// state or cookie value the fakes made.
func checkNoSecrets(t *testing.T, f signInFixture, p Person, res SignInResult) {
	t.Helper()
	all := strings.Join(append(append([]string{}, res.Hops...), res.Reason, res.Role), "\n")
	if p.Password != "" && strings.Contains(all, p.Password) {
		t.Errorf("the result shows the password")
	}
	f.console.mu.Lock()
	var secrets []string
	for k := range f.console.sessions {
		secrets = append(secrets, k)
	}
	for k := range f.console.requests {
		secrets = append(secrets, k)
	}
	f.console.mu.Unlock()
	f.app.mu.Lock()
	for k := range f.app.sessions {
		secrets = append(secrets, k)
	}
	for k := range f.app.tokens {
		secrets = append(secrets, k)
	}
	f.app.mu.Unlock()
	for _, s := range secrets {
		if strings.Contains(all, s) {
			t.Errorf("the result shows a session, request id or token value")
		}
	}
	for _, h := range res.Hops {
		u := h[strings.Index(h, " ")+1:]
		if i := strings.Index(u, " -> "); i >= 0 {
			u = u[:i]
		}
		pu, err := url.Parse(u)
		if err != nil {
			continue
		}
		for _, k := range []string{"code", "state", "nonce", "code_challenge"} {
			if v := pu.Query().Get(k); v != "" && v != redacted {
				t.Errorf("hop %q shows %s", h, k)
			}
		}
	}
}

func hopsHave(hops []string, prefix, contains string) bool {
	for _, h := range hops {
		if strings.HasPrefix(h, prefix) && strings.Contains(h, contains) {
			return true
		}
	}
	return false
}

// --- the tests ---

func TestSignInToAppReadsEachRole(t *testing.T) {
	f := newSignInFixture(t)
	for email, want := range map[string]string{"admin@example.test": "admin", "dev@example.test": "developer", "reader@example.test": "reader"} {
		p := f.person(email)
		var logged []string
		res := SignInToApp(context.Background(), f.console.url(), p, f.probe(),
			WithLogf(func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }))
		if res.Outcome != OutcomeSignedIn || res.Role != want {
			t.Fatalf("%s: got %s %q (%s), want signed-in %q; hops:\n%s", email, res.Outcome, res.Role, res.Reason, want, strings.Join(res.Hops, "\n"))
		}
		if !hopsHave(res.Hops, "POST "+f.console.srv.URL+"/signin", "-> 303") {
			t.Errorf("%s: no sign-in post in the hops:\n%s", email, strings.Join(res.Hops, "\n"))
		}
		if !hopsHave(res.Hops, "GET "+f.app.srv.URL+"/callback?", "code=[redacted]") {
			t.Errorf("%s: the callback hop is missing or not redacted:\n%s", email, strings.Join(res.Hops, "\n"))
		}
		if len(logged) != len(res.Hops) {
			t.Errorf("%s: logged %d hops, result has %d", email, len(logged), len(res.Hops))
		}
		checkNoSecrets(t, f, p, res)
		checkNoSecrets(t, f, p, SignInResult{Hops: logged})
	}
	if f.app.posts != 0 {
		t.Errorf("the app got %d posts; only the console's form is posted", f.app.posts)
	}
}

func TestSignInToAppWrongPasswordIsRefused(t *testing.T) {
	f := newSignInFixture(t)
	p := Person{Email: "dev@example.test", Password: "not the password"}
	res := SignInToApp(context.Background(), f.console.url(), p, f.probe())
	if res.Outcome != OutcomeRefused || !strings.Contains(res.Reason, "That email or password is wrong.") {
		t.Fatalf("got %s: %s", res.Outcome, res.Reason)
	}
	if f.console.posts != 1 {
		t.Errorf("the form was posted %d times, want once", f.console.posts)
	}
	checkNoSecrets(t, f, p, res)
}

func TestSignInToAppConsoleRefusalPage(t *testing.T) {
	f := newSignInFixture(t)
	p := f.person("ended@example.test")
	res := SignInToApp(context.Background(), f.console.url(), p, f.probe())
	if res.Outcome != OutcomeRefused || !strings.Contains(res.Reason, "Your access has ended") {
		t.Fatalf("got %s: %s", res.Outcome, res.Reason)
	}
	// The page's Back link carries error=access_denied; it is not followed.
	if hopsHave(res.Hops, "GET "+f.app.srv.URL+"/callback", "") {
		t.Errorf("the Back link was followed:\n%s", strings.Join(res.Hops, "\n"))
	}
	checkNoSecrets(t, f, p, res)
}

func TestSignInToAppAccessDeniedAtCallback(t *testing.T) {
	f := newSignInFixture(t)
	p := f.person("denied@example.test")
	res := SignInToApp(context.Background(), f.console.url(), p, f.probe())
	if res.Outcome != OutcomeRefused || !strings.Contains(res.Reason, "error=access_denied") ||
		!strings.Contains(res.Reason, "the console sent the sign-in back") {
		t.Fatalf("got %s: %s", res.Outcome, res.Reason)
	}
	checkNoSecrets(t, f, p, res)
}

func TestSignInToAppAppRefuses(t *testing.T) {
	f := newSignInFixture(t)
	p := f.person("blocked@example.test")
	res := SignInToApp(context.Background(), f.console.url(), p, f.probe())
	if res.Outcome != OutcomeRefused || !strings.Contains(res.Reason, "answered 403 at /callback") {
		t.Fatalf("got %s: %s", res.Outcome, res.Reason)
	}
	checkNoSecrets(t, f, p, res)
}

func TestSignInToAppPlanGateIsAnError(t *testing.T) {
	f := newSignInFixture(t)
	res := SignInToApp(context.Background(), f.console.url(), f.person("noplan@example.test"), f.probe())
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "Choose a plan") {
		t.Fatalf("got %s: %s", res.Outcome, res.Reason)
	}
}

func TestSignInToAppLandingFailure(t *testing.T) {
	f := newSignInFixture(t)
	probe := f.probe()
	probe.Landing = func(ctx context.Context, c *http.Client, base *url.URL) (string, error) {
		return "", errors.New("no role here")
	}
	res := SignInToApp(context.Background(), f.console.url(), f.person("dev@example.test"), probe)
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "no role here") {
		t.Fatalf("got %s: %s", res.Outcome, res.Reason)
	}
}

// An app that shows its own password form instead of going to the console
// never gets the password.
func TestSignInToAppPasswordOnlyToTheConsole(t *testing.T) {
	var posts int
	var mu sync.Mutex
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			mu.Lock()
			posts++
			mu.Unlock()
		}
		fmt.Fprint(w, `<!doctype html><title>Log in</title><form method="post" action="/login">
<input name="email" type="email"><input name="password" type="password"></form>`)
	}))
	defer app.Close()
	fc := newFakeConsole(t)
	// A console page whose form posts elsewhere is refused too.
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<!doctype html><title>Sign in</title><form method="post" action="%s/steal">
<input name="email" type="email"><input name="password" type="password"></form>`, app.URL)
	}))
	defer evil.Close()

	res := SignInToApp(context.Background(), fc.url(), Person{Email: "a@example.test", Password: "secret password"},
		AppProbe{Name: "Odd app", LoginURL: app.URL + "/login"})
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "never sent the browser to the console") {
		t.Fatalf("got %s: %s", res.Outcome, res.Reason)
	}
	evilURL, _ := url.Parse(evil.URL)
	toEvil := httptest.NewServer(http.RedirectHandler(evil.URL+"/signin", http.StatusFound))
	defer toEvil.Close()
	res = SignInToApp(context.Background(), evilURL, Person{Email: "a@example.test", Password: "secret password"},
		AppProbe{Name: "Odd app", LoginURL: toEvil.URL + "/login"})
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "posts to another site") {
		t.Fatalf("got %s: %s", res.Outcome, res.Reason)
	}
	if posts != 0 {
		t.Fatalf("the app got %d posts; the password went to it", posts)
	}
}

func TestSignInToAppRedirectLoop(t *testing.T) {
	var loop *httptest.Server
	loop = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, loop.URL+"/again?state=s3cr3tstate", http.StatusFound)
	}))
	defer loop.Close()
	fc := newFakeConsole(t)
	res := SignInToApp(context.Background(), fc.url(), Person{Email: "a@example.test", Password: "pw"},
		AppProbe{Name: "Loop", LoginURL: loop.URL + "/login"}, WithMaxHops(5))
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "more than 5 requests") || len(res.Hops) != 5 {
		t.Fatalf("got %s (%d hops): %s", res.Outcome, len(res.Hops), res.Reason)
	}
	if strings.Contains(strings.Join(res.Hops, " "), "s3cr3tstate") {
		t.Fatalf("a hop shows the state")
	}
}

// --- the ready-made landing checks, against the fake app's copies of the
// apps' APIs ---

func TestSignInLandingJenkins(t *testing.T) {
	f := newSignInFixture(t)
	for email, want := range map[string]string{"admin@example.test": "admin", "dev@example.test": "developer", "reader@example.test": "reader"} {
		probe := f.probe()
		probe.Landing = JenkinsLanding
		res := SignInToApp(context.Background(), f.console.url(), f.person(email), probe)
		if res.Outcome != OutcomeSignedIn || res.Role != want {
			t.Fatalf("%s: got %s %q: %s", email, res.Outcome, res.Role, res.Reason)
		}
	}
	// With no session Jenkins says anonymous.
	jar := &http.Client{}
	if _, err := JenkinsLanding(context.Background(), jar, f.app.url()); err == nil || !strings.Contains(err.Error(), "anonymous") {
		t.Fatalf("anonymous: %v", err)
	}
}

func TestSignInLandingOpenWebUI(t *testing.T) {
	f := newSignInFixture(t)
	f.app.cookieName = "token"
	for email, want := range map[string]string{"admin@example.test": "admin", "dev@example.test": "user"} {
		probe := f.probe()
		probe.Landing = OpenWebUILanding
		p := f.person(email)
		res := SignInToApp(context.Background(), f.console.url(), p, probe)
		if res.Outcome != OutcomeSignedIn || res.Role != want {
			t.Fatalf("%s: got %s %q: %s", email, res.Outcome, res.Role, res.Reason)
		}
		checkNoSecrets(t, f, p, res)
	}
	f.app.cookieName = "app_session"
	probe := f.probe()
	probe.Landing = OpenWebUILanding
	res := SignInToApp(context.Background(), f.console.url(), f.person("dev@example.test"), probe)
	if res.Outcome != OutcomeError || !strings.Contains(res.Reason, "no token cookie") {
		t.Fatalf("no token cookie: got %s: %s", res.Outcome, res.Reason)
	}
	if why := openWebUIRefused(&url.URL{Path: "/auth", RawQuery: "pending=1"}, 200, ""); !strings.Contains(why, "pending") {
		t.Fatalf("pending: %q", why)
	}
}

func TestSignInLandingGitea(t *testing.T) {
	f := newSignInFixture(t)
	for email, want := range map[string]string{"admin@example.test": "admin", "dev@example.test": "developer", "reader@example.test": "reader"} {
		probe := f.probe()
		probe.Landing = GiteaLanding("")
		p := f.person(email)
		res := SignInToApp(context.Background(), f.console.url(), p, probe)
		if res.Outcome != OutcomeSignedIn || res.Role != want {
			t.Fatalf("%s: got %s %q: %s", email, res.Outcome, res.Role, res.Reason)
		}
		checkNoSecrets(t, f, p, res)
	}
	f.app.mu.Lock()
	left, deleted := len(f.app.tokens), len(f.app.deleted)
	f.app.mu.Unlock()
	if left != 0 || deleted != 3 {
		t.Fatalf("tokens left %d, deleted %d; want 0 and 3", left, deleted)
	}
	// Without a session Gitea sends the settings page to its sign-in.
	if _, err := GiteaLanding("yard")(context.Background(), &http.Client{}, f.app.url()); err == nil || !strings.Contains(err.Error(), "left no session") {
		t.Fatalf("no session: %v", err)
	}
	if why := giteaRefused(nil, 200, "Sign In Prohibited - Gitea"); why == "" {
		t.Fatalf("prohibit_login page not seen as a refusal")
	}
}

func TestSignInProbesStartWhereTheAppsDo(t *testing.T) {
	base, _ := url.Parse("https://app.example.test")
	for _, c := range []struct{ got, want string }{
		{GiteaApp(base, "hatchyard").LoginURL, "https://app.example.test/user/oauth2/hatchyard"},
		{JenkinsApp(base).LoginURL, "https://app.example.test/securityRealm/commenceLogin?from=%2F"},
		{OpenWebUIApp(base).LoginURL, "https://app.example.test/oauth/oidc/login"},
	} {
		if c.got != c.want {
			t.Errorf("login address %q, want %q", c.got, c.want)
		}
	}
}
