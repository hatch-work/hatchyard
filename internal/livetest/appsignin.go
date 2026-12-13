//go:build live

package livetest

// SignInToApp signs a console member in to an app with "Sign in with
// Hatchyard" and reports what the app made of them, for the live test's
// role checks. It drives the login the way a browser does, at the HTTP
// level, with no browser and no JavaScript: the three apps (Open WebUI,
// Gitea, Jenkins with oic-auth) do their OpenID Connect login with
// server-side redirects only.
//
// The console's side, as internal/console has it: the app sends the
// browser to GET /oauth/authorize, which keeps the request under the Lax
// cookie __Host-hy_authz and, for a browser with no session, answers 303
// /signin?next=%2Foauth%2Fcontinue. The sign-in page is one form (POST
// /signin) with a hidden csrf field (its value also in the __Host-hy_csrf
// cookie), a hidden next, email and password; there is no second step (no
// mailed code, no two-factor). A good password answers 303 to next, and
// /oauth/continue answers 303 to the app's redirect_uri with code, state
// and iss. Apps are first-party, so there is no consent page. The
// console decides against a person in two ways only, and only these are
// "refused": a 403 page headed "Your access has ended", "Not your team's
// app" or "Not on this app's list" (consoleRefusals), or
// error=access_denied sent to the app's redirect_uri. A wrong test
// password (the sign-in page again with 401), the stale-form 403 ("Please
// try again"), any other error= code and Choose a plan (/billing/plans,
// for a team admin of a team with no plan while billing is on) are errors.
//
// The engine (hop walking, form filling, classifying the end) is in
// signinflow.go, which has no build tag so plain go test checks it.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SignInOption changes how SignInToApp signs in.
type SignInOption func(*flowConfig)

// WithHTTPClient makes the sign-in use c's Transport (to trust the live
// test's CA, say) and its Timeout per request. c's jar and redirect
// policy are not used: each sign-in has a jar of its own and follows
// redirects itself.
func WithHTTPClient(c *http.Client) SignInOption {
	return func(cfg *flowConfig) { cfg.base = c }
}

// WithMaxHops sets the most requests one sign-in may make before it is
// called a loop (default 20).
func WithMaxHops(n int) SignInOption {
	return func(cfg *flowConfig) { cfg.maxHops = n }
}

// WithLogf logs each hop as it is made (redacted, as in
// SignInResult.Hops), with t.Logf say.
func WithLogf(logf func(format string, args ...any)) SignInOption {
	return func(cfg *flowConfig) { cfg.logf = logf }
}

// SignInToApp opens app.LoginURL in a fresh cookie jar, follows the
// redirects to the console at console, signs in there as p (the password
// goes only to a form on the console's own origin), follows the console
// back to the app and, when the app's own page is reached with no sign of
// refusal, runs app.Landing to read the role. It never returns or logs a
// password, code, token or cookie value.
func SignInToApp(ctx context.Context, console *url.URL, p Person, app AppProbe, opts ...SignInOption) SignInResult {
	var cfg flowConfig
	for _, o := range opts {
		o(&cfg)
	}
	return runSignIn(ctx, cfg, console, p, app)
}

// --- ready-made probes ---

// GiteaApp is the probe for Gitea 1.22 at base whose OpenID Connect
// authentication source is named provider: its login starts at
// /user/oauth2/{provider} (routers/web/web.go, v1.22.6:
// https://github.com/go-gitea/gitea/blob/v1.22.6/routers/web/web.go). The
// role is read by GiteaLanding with the yard organisation's teams.
func GiteaApp(base *url.URL, provider string) AppProbe {
	return AppProbe{
		Name:     "Gitea",
		LoginURL: base.JoinPath("user", "oauth2", provider).String(),
		Landing:  GiteaLanding("yard"),
		Refused:  giteaRefused,
	}
}

// giteaRefused is Gitea's own refusal page: an account that may not sign
// in gets the prohibit_login page, titled "Sign In Prohibited", with 200
// (routers/web/auth/oauth.go SignInOAuthCallback and
// options/locale/locale_en-US.ini, v1.22.6).
func giteaRefused(final *url.URL, status int, title string) string {
	if strings.Contains(title, "Sign In Prohibited") {
		return "Gitea refused the sign-in: its page says Sign In Prohibited"
	}
	return ""
}

// JenkinsApp is the probe for Jenkins at base with the oic-auth plugin as
// its security realm: its login starts at
// /securityRealm/commenceLogin?from=/ (OicSecurityRealm.doCommenceLogin).
// The role is read by JenkinsLanding(job): job is a parameterized job the
// permission check may use (see JenkinsLanding).
func JenkinsApp(base *url.URL, job string) AppProbe {
	u := base.JoinPath("securityRealm", "commenceLogin")
	u.RawQuery = url.Values{"from": {"/"}}.Encode()
	return AppProbe{Name: "Jenkins", LoginURL: u.String(), Landing: JenkinsLanding(job)}
}

// OpenWebUIApp is the probe for Open WebUI v0.13.5 at base with its OIDC
// provider (OAUTH_PROVIDER_NAME aside, the provider key is "oidc"): its
// login starts at /oauth/oidc/login (backend/open_webui/main.py,
// @app.get('/oauth/{provider}/login')). The role is read by
// OpenWebUILanding: "admin" or "user", which is what the live test
// compares against (Open WebUI has no developer or reader).
func OpenWebUIApp(base *url.URL) AppProbe {
	return AppProbe{
		Name:     "Open WebUI",
		LoginURL: base.JoinPath("oauth", "oidc", "login").String(),
		Landing:  OpenWebUILanding,
		Refused:  openWebUIRefused,
	}
}

// openWebUIRefused: Open WebUI's callback sends a person whose account
// awaits an admin's approval (role pending) to /auth?pending=1 with no
// token cookie (backend/open_webui/utils/oauth.py, handle_callback,
// v0.13.5). That is Open WebUI deciding against the person. Its
// /auth?error=... is not counted as a refusal: it uses the same message
// (ERROR_MESSAGES.ACCESS_PROHIBITED) for a role that is not allowed and
// for a token with no readable roles claim, which is a fault.
func openWebUIRefused(final *url.URL, status int, title string) string {
	if final.Path == "/auth" && final.Query().Get("pending") != "" {
		return "Open WebUI refused: it put the account on pending, so an Open WebUI admin must approve it before it can be used"
	}
	return ""
}

// giteaCleanupTimeout bounds deleting the check's Gitea token.
const giteaCleanupTimeout = 30 * time.Second

// --- landing checks ---

// GiteaLanding reads the role from Gitea's own API. Gitea 1.22.6's API
// does not accept the web session cookie: buildAuthGroup in
// routers/api/v1/api.go has OAuth2, HTTPSign, Basic (and the optional
// reverse proxy and SSPI), no Session
// (https://github.com/go-gitea/gitea/blob/v1.22.6/routers/api/v1/api.go).
// So the check does what the person could do in their browser: with the
// session it makes an access token with the scope read:user on
// /user/settings/applications (the form's _csrf, name and scope; Gitea
// shows the token once in its info flash), reads GET /api/v1/user
// (is_admin) and GET /api/v1/user/teams (m.Get("/teams",
// org.ListUserTeams) in the /user group, scope category user, same file),
// then deletes the token (POST /user/settings/applications/delete with
// id) and checks it is gone from the list. Once the token may exist it is
// always deleted: its id is found by its name, on the page the create
// answered with or on the list fetched again. A token that cannot be
// found or deleted makes the check fail, naming the token, so it is seen.
// The role: "admin" for a site admin, "developer" for a member of org's
// developers team, "reader" for its readers team, else "". org "" means
// "yard".
func GiteaLanding(org string) func(ctx context.Context, c *http.Client, base *url.URL) (string, error) {
	if org == "" {
		org = "yard"
	}
	return func(ctx context.Context, c *http.Client, base *url.URL) (role string, err error) {
		apps := base.JoinPath("user", "settings", "applications")
		body, final, err := fetchPage(ctx, c, apps)
		if err != nil {
			return "", err
		}
		if final.Path != apps.Path {
			return "", fmt.Errorf("Gitea did not show the signed-in settings page (it went to %s), so the sign-in left no session", final.EscapedPath())
		}
		csrf, ok := giteaCSRF(parsePage(body, final), apps)
		if !ok {
			return "", errors.New("Gitea's applications page has no token form with a _csrf field")
		}
		name, err := randomName("hy-livetest-")
		if err != nil {
			return "", err
		}
		created, _, postErr := postForm(ctx, c, apps, url.Values{"_csrf": {csrf}, "name": {name}, "scope": {"read:user"}})
		// From here the token may exist, even when the post failed on the
		// way back: it is always deleted, and a failed delete is reported.
		defer func() {
			// The cleanup outlives a cancelled ctx, but not a hung Gitea.
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), giteaCleanupTimeout)
			defer cancel()
			if derr := giteaDeleteToken(cctx, c, apps, name, created, postErr == nil); derr != nil {
				role = ""
				if err == nil {
					err = derr
				} else {
					err = fmt.Errorf("%v; also, %v", err, derr)
				}
			}
		}()
		if postErr != nil {
			return "", fmt.Errorf("Gitea did not make the access token: %v", postErr)
		}
		token, ok := giteaTokenFrom(created)
		if !ok {
			return "", errors.New("Gitea's message with the new access token could not be read, so its API could not be asked")
		}
		hdr := http.Header{"Authorization": {"token " + token}}
		var user struct {
			Login   string `json:"login"`
			IsAdmin bool   `json:"is_admin"`
		}
		if err := getJSON(ctx, c, base.JoinPath("api", "v1", "user"), hdr, &user); err != nil {
			return "", err
		}
		if user.IsAdmin {
			return "admin", nil
		}
		var teams []giteaTeam
		u := base.JoinPath("api", "v1", "user", "teams")
		u.RawQuery = "limit=50"
		if err := getJSON(ctx, c, u, hdr, &teams); err != nil {
			return "", err
		}
		return giteaRole(false, teams, org), nil
	}
}

// giteaDeleteToken deletes the access token named name. page is what the
// create answered with (maybe nil); made says the create post succeeded,
// so the token must be on the list. Its id and a _csrf are read from page
// or, failing that, from the list fetched again; after the delete the list
// must no longer show the name.
func giteaDeleteToken(ctx context.Context, c *http.Client, apps *url.URL, name string, page []byte, made bool) error {
	id, idOK := giteaTokenID(page, name)
	csrf, csrfOK := giteaCSRF(parsePage(page, apps), apps)
	if !idOK || !csrfOK {
		list, _, err := fetchPage(ctx, c, apps)
		if err != nil {
			return fmt.Errorf("the access token %s could not be looked up to delete it (%v); delete it in Gitea", name, err)
		}
		if id, idOK = giteaTokenID(list, name); !idOK {
			if !made {
				return nil // never made
			}
			return fmt.Errorf("the access token %s was made but is not on Gitea's list, so it was not deleted; check Gitea for it", name)
		}
		if csrf, csrfOK = giteaCSRF(parsePage(list, apps), apps); !csrfOK {
			return fmt.Errorf("the access token %s could not be deleted: the applications page has no _csrf; delete it in Gitea", name)
		}
	}
	if _, _, err := postForm(ctx, c, apps.JoinPath("delete"), url.Values{"_csrf": {csrf}, "id": {id}}); err != nil {
		return fmt.Errorf("the access token %s could not be deleted (%v); delete it in Gitea", name, err)
	}
	list, _, err := fetchPage(ctx, c, apps)
	if err != nil {
		return fmt.Errorf("could not check that the access token %s was deleted (%v); check Gitea for it", name, err)
	}
	if _, still := giteaTokenID(list, name); still {
		return fmt.Errorf("the access token %s is still on Gitea's list after its delete; delete it in Gitea", name)
	}
	return nil
}

// giteaCSRF is the _csrf value of the page's form that posts to apps.
func giteaCSRF(pg pageInfo, apps *url.URL) (string, bool) {
	for _, f := range pg.Forms {
		if f.Method != http.MethodPost || f.Action == nil || f.Action.Path != apps.Path {
			continue
		}
		for _, fl := range f.Fields {
			if fl.Name == "_csrf" && fl.Value != "" {
				return fl.Value, true
			}
		}
	}
	return "", false
}

// JenkinsLanding reads the role from what Jenkins lets the person do, and
// checks it against the groups Jenkins took from the ID token.
//
//   - Groups: GET /whoAmI/api/json, hudson.security.WhoAmI, an
//     UnprotectedRootAction exporting name, authenticated, anonymous and
//     authorities
//     (https://github.com/jenkinsci/jenkins/blob/jenkins-2.580.3/core/src/main/java/hudson/security/WhoAmI.java).
//     oic-auth adds one authority per entry of the groups claim, so the
//     claimed role is the strongest of admin, developer and reader.
//   - Admin: GET /manage, not following redirects. ManageJenkinsAction has
//     a URL only for a user with Jenkins.MANAGE or SYSTEM_READ
//     (core/src/main/java/hudson/model/ManageJenkinsAction.java), so 200 is
//     admin and 403 or 404 is not.
//   - Developer or reader: the job's Job/Build permission, which the
//     matrix decides. POST /job/{job}/build with the crumb and no form:
//     ParameterizedJobMixIn.doBuild (jenkins/model/ParameterizedJobMixIn.java,
//     2.580.3) checks Item.BUILD (BuildAuthorizationToken.checkPermission)
//     before anything else for a parameterized job, then
//     ParametersDefinitionProperty._doBuild reads the submitted form
//     (req.getSubmittedForm), which fails with no form, so no build is
//     queued. A 403 for the missing Job/Build permission (header
//     X-Required-Permission: hudson.model.Item.Build, from
//     hudson/security/AccessDeniedException3.java) is reader; a 400 or 500
//     is developer. Any other 403 (a crumb problem) is an error.
//     On a job with no parameters that same post would queue a build, so
//     the check first reads the job (api/json, property
//     parameterDefinitions) and refuses to post unless it has parameters.
//     job "" means there is no safe check, and the landing fails for a
//     non-admin rather than trust the groups alone.
//
// The role is what the permissions show; groups that say otherwise make
// the check fail.
func JenkinsLanding(job string) func(ctx context.Context, c *http.Client, base *url.URL) (string, error) {
	return func(ctx context.Context, c *http.Client, base *url.URL) (string, error) {
		var who struct {
			Name          string   `json:"name"`
			Authenticated bool     `json:"authenticated"`
			Anonymous     bool     `json:"anonymous"`
			Authorities   []string `json:"authorities"`
		}
		if err := getJSON(ctx, c, base.JoinPath("whoAmI", "api", "json"), nil, &who); err != nil {
			return "", err
		}
		if who.Anonymous || !who.Authenticated {
			return "", errors.New("Jenkins sees an anonymous user, so the sign-in left no session")
		}
		claimed := jenkinsRole(who.Authorities)
		nf := noFollow(c)
		st, _, _, err := ask(ctx, nf, http.MethodGet, base.JoinPath("manage"), nil, nil)
		if err != nil {
			return "", err
		}
		var shown string
		switch {
		case st == http.StatusOK:
			shown = "admin"
		case st == http.StatusForbidden || st == http.StatusNotFound:
			if job == "" {
				return "", fmt.Errorf("Jenkins: no job was given for the Job/Build check, so developer and reader cannot be told apart by permission (the groups say %q)", claimed)
			}
			build, err := jenkinsCanBuild(ctx, c, nf, base, job)
			if err != nil {
				return "", err
			}
			shown = "reader"
			if build {
				shown = "developer"
			}
		default:
			return "", fmt.Errorf("Jenkins answered %d at /manage; want 200, 403 or 404", st)
		}
		if claimed != shown {
			return "", fmt.Errorf("Jenkins's groups say %q but its permissions show %q", claimed, shown)
		}
		return shown, nil
	}
}

// jenkinsCanBuild reports whether the person has Job/Build on job, which
// must have parameters (see JenkinsLanding). nf does not follow redirects.
func jenkinsCanBuild(ctx context.Context, c, nf *http.Client, base *url.URL, job string) (bool, error) {
	jobURL := base.JoinPath("job", job)
	info := jobURL.JoinPath("api", "json")
	info.RawQuery = "tree=buildable,property[parameterDefinitions[name]]"
	var j struct {
		Buildable *bool `json:"buildable"`
		Property  []struct {
			ParameterDefinitions []struct {
				Name string `json:"name"`
			} `json:"parameterDefinitions"`
		} `json:"property"`
	}
	if err := getJSON(ctx, c, info, nil, &j); err != nil {
		return false, fmt.Errorf("Jenkins job %s could not be read for the Job/Build check: %v", job, err)
	}
	params := false
	for _, p := range j.Property {
		if len(p.ParameterDefinitions) > 0 {
			params = true
		}
	}
	if !params {
		return false, fmt.Errorf("Jenkins job %s has no parameters, so posting to its build address could start a build; the Job/Build check was not made. Give a parameterized job", job)
	}
	if j.Buildable != nil && !*j.Buildable {
		return false, fmt.Errorf("Jenkins job %s is disabled, so the Job/Build check cannot be made", job)
	}
	hdr := http.Header{}
	var crumb struct {
		Field string `json:"crumbRequestField"`
		Crumb string `json:"crumb"`
	}
	cst, _, cbody, err := ask(ctx, c, http.MethodGet, base.JoinPath("crumbIssuer", "api", "json"), nil, nil)
	if err != nil {
		return false, err
	}
	switch cst {
	case http.StatusOK:
		if json.Unmarshal(cbody, &crumb) != nil || crumb.Field == "" || crumb.Crumb == "" {
			return false, errors.New("Jenkins's crumb issuer gave no crumb")
		}
		hdr.Set(crumb.Field, crumb.Crumb)
	case http.StatusNotFound: // no crumb issuer: no crumb needed
	default:
		return false, fmt.Errorf("Jenkins's crumb issuer answered %d", cst)
	}
	st, rh, body, err := ask(ctx, nf, http.MethodPost, jobURL.JoinPath("build"), hdr, url.Values{})
	if err != nil {
		return false, err
	}
	// AccessDeniedException3 (hudson/security, 2.580.3) answers a missing
	// permission with the header X-Required-Permission and the message
	// "<user> is missing the Job/Build permission".
	missingBuild := rh.Get("X-Required-Permission") == "hudson.model.Item.Build" || bytes.Contains(body, []byte("missing the Job/Build permission"))
	switch {
	case st == http.StatusForbidden && missingBuild:
		return false, nil
	case st == http.StatusForbidden:
		return false, errors.New("Jenkins answered 403 to the Job/Build check without naming Job/Build (a crumb problem?)")
	case st == http.StatusBadRequest || st == http.StatusInternalServerError:
		return true, nil
	case st < 400:
		return false, fmt.Errorf("Jenkins answered %d to the Job/Build check: a build of %s may have been queued; check Jenkins", st, job)
	}
	return false, fmt.Errorf("Jenkins answered %d to the Job/Build check", st)
}

// OpenWebUILanding reads GET /api/v1/auths/ (routers/auths.py,
// get_session_user, v0.13.5), which takes the session from the token
// cookie the OAuth callback sets (utils/oauth.py handle_callback sets
// 'token'; utils/auth.py get_current_user reads request.cookies 'token'):
// https://github.com/open-webui/open-webui/blob/v0.13.5/backend/open_webui/utils/oauth.py.
// The role is "admin" or "user"; the live test compares against those.
// "pending" is refused before this check (openWebUIRefused), so seeing it
// here, or any other role, fails the check. The answer also carries the
// session token, which is never kept or shown.
func OpenWebUILanding(ctx context.Context, c *http.Client, base *url.URL) (string, error) {
	has := false
	if c.Jar != nil {
		for _, ck := range c.Jar.Cookies(base) {
			if ck.Name == "token" {
				has = true
			}
		}
	}
	if !has {
		return "", errors.New("Open WebUI set no token cookie, so the sign-in left no session")
	}
	var me struct {
		Role string `json:"role"`
	}
	if err := getJSON(ctx, c, base.JoinPath("api", "v1", "auths/"), nil, &me); err != nil {
		return "", err
	}
	switch me.Role {
	case "admin", "user":
		return me.Role, nil
	case "pending":
		return "", errors.New("Open WebUI shows the account as pending, but its sign-in did not end at /auth?pending=1")
	}
	return "", fmt.Errorf("Open WebUI gave the role %q; want admin or user", shownValue(me.Role))
}

// --- small HTTP helpers for the landing checks; errors never carry a
// body, a header or a token ---

// noFollow is c without following redirects.
func noFollow(c *http.Client) *http.Client {
	nf := *c
	nf.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &nf
}

// ask makes one request and returns its status and up to maxBody of its
// body, whatever the status. form, when set, is posted urlencoded.
func ask(ctx context.Context, c *http.Client, method string, u *url.URL, hdr http.Header, form url.Values) (int, http.Header, []byte, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", origin(u))
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, nil, errors.New(redactErr(err))
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%s %s: %s", method, u.EscapedPath(), redactErr(err))
	}
	return resp.StatusCode, resp.Header, b, nil
}

func fetchPage(ctx context.Context, c *http.Client, u *url.URL) ([]byte, *url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	return send(c, req, u)
}

func postForm(ctx context.Context, c *http.Client, u *url.URL, v url.Values) ([]byte, *url.URL, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(v.Encode()))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", origin(u))
	req.Header.Set("Referer", u.Scheme+"://"+u.Host+u.EscapedPath())
	return send(c, req, u)
}

func send(c *http.Client, req *http.Request, u *url.URL) ([]byte, *url.URL, error) {
	resp, err := c.Do(req)
	if err != nil {
		return nil, nil, errors.New(redactErr(err))
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, nil, fmt.Errorf("%s %s: %s", req.Method, u.EscapedPath(), redactErr(err))
	}
	if resp.StatusCode >= 400 {
		return nil, nil, fmt.Errorf("%s %s answered %d", req.Method, u.EscapedPath(), resp.StatusCode)
	}
	return b, resp.Request.URL, nil
}

// getJSON reads u into out. A status other than 200 is an error naming
// the path and status only.
func getJSON(ctx context.Context, c *http.Client, u *url.URL, hdr http.Header, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return errors.New(redactErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
		return fmt.Errorf("GET %s answered %d", u.EscapedPath(), resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(out); err != nil {
		return fmt.Errorf("GET %s did not answer the JSON expected", u.EscapedPath())
	}
	return nil
}

func randomName(prefix string) (string, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b), nil
}
