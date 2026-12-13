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
// console's refusals: the sign-in page again with 401 ("That email or
// password is wrong."), a 403 page ("Your access has ended", "Not your
// team's app"), or error=access_denied sent to the app's redirect_uri at
// prompt=none. A team admin of a team with no plan is sent to
// /billing/plans first when billing is on; that ends as an error.
//
// The engine (hop walking, form filling, classifying the end) is in
// signinflow.go, which has no build tag so plain go test checks it.

import (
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
// The role is read by JenkinsLanding.
func JenkinsApp(base *url.URL) AppProbe {
	u := base.JoinPath("securityRealm", "commenceLogin")
	u.RawQuery = url.Values{"from": {"/"}}.Encode()
	return AppProbe{Name: "Jenkins", LoginURL: u.String(), Landing: JenkinsLanding}
}

// OpenWebUIApp is the probe for Open WebUI v0.13.5 at base with its OIDC
// provider (OAUTH_PROVIDER_NAME aside, the provider key is "oidc"): its
// login starts at /oauth/oidc/login (backend/open_webui/main.py,
// @app.get('/oauth/{provider}/login')). The role is read by
// OpenWebUILanding.
func OpenWebUIApp(base *url.URL) AppProbe {
	return AppProbe{
		Name:     "Open WebUI",
		LoginURL: base.JoinPath("oauth", "oidc", "login").String(),
		Landing:  OpenWebUILanding,
		Refused:  openWebUIRefused,
	}
}

// openWebUIRefused: Open WebUI's callback sends a person whose account
// awaits an admin's approval to /auth?pending=1 with no token cookie
// (backend/open_webui/utils/oauth.py, handle_callback, v0.13.5). Its other
// refusals come back as /auth?error=..., which SignInToApp reads itself.
func openWebUIRefused(final *url.URL, status int, title string) string {
	if final.Path == "/auth" && final.Query().Get("pending") != "" {
		return "Open WebUI put the account on pending: an Open WebUI admin must approve it before it can be used"
	}
	return ""
}

// --- landing checks ---

// GiteaLanding reads the role from Gitea's own API. Gitea 1.22.6's API
// does not accept the web session cookie: buildAuthGroup in
// routers/api/v1/api.go has OAuth2, HTTPSign, Basic (and the optional
// reverse proxy and SSPI), no Session
// (https://github.com/go-gitea/gitea/blob/v1.22.6/routers/api/v1/api.go).
// So the check does what the person could do in their browser: with the
// session it makes a short-lived access token with the scope read:user on
// /user/settings/applications (the form's _csrf, name and scope; Gitea
// shows the token once in its info flash), reads GET /api/v1/user
// (is_admin) and GET /api/v1/user/teams (m.Get("/teams",
// org.ListUserTeams) in the /user group, scope category user, same file),
// then deletes the token (POST /user/settings/applications/delete with
// id). The role: "admin" for a site admin, "developer" for a member of
// org's developers team, "reader" for its readers team, else "". org ""
// means "yard".
func GiteaLanding(org string) func(ctx context.Context, c *http.Client, base *url.URL) (string, error) {
	if org == "" {
		org = "yard"
	}
	return func(ctx context.Context, c *http.Client, base *url.URL) (string, error) {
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
		body, _, err = postForm(ctx, c, apps, url.Values{"_csrf": {csrf}, "name": {name}, "scope": {"read:user"}})
		if err != nil {
			return "", err
		}
		token, ok := giteaTokenFrom(body)
		if !ok {
			return "", errors.New("Gitea did not show the new access token after the form was posted")
		}
		// The token is deleted again whatever the reads below find. One whose
		// id cannot be found on the page stays (Gitea tokens do not expire);
		// its name starts hy-livetest-, so it can be found and removed.
		if id, ok := giteaTokenID(body, name); ok {
			if csrf2, ok := giteaCSRF(parsePage(body, apps), apps); ok {
				csrf = csrf2
			}
			defer func() {
				_, _, _ = postForm(context.WithoutCancel(ctx), c, apps.JoinPath("delete"), url.Values{"_csrf": {csrf}, "id": {id}})
			}()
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

// JenkinsLanding reads GET /whoAmI/api/json: hudson.security.WhoAmI, an
// UnprotectedRootAction whose exported fields are name, authenticated,
// anonymous and authorities
// (https://github.com/jenkinsci/jenkins/blob/jenkins-2.580.3/core/src/main/java/hudson/security/WhoAmI.java).
// oic-auth adds one authority per entry of the groups claim
// (OicSecurityRealm, groupsFieldName), so the role is the strongest of
// admin, developer and reader among them, else "".
func JenkinsLanding(ctx context.Context, c *http.Client, base *url.URL) (string, error) {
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
	return jenkinsRole(who.Authorities), nil
}

// OpenWebUILanding reads GET /api/v1/auths/ (routers/auths.py,
// get_session_user, v0.13.5), which takes the session from the token
// cookie the OAuth callback sets (utils/oauth.py handle_callback sets
// 'token'; utils/auth.py get_current_user reads request.cookies 'token'):
// https://github.com/open-webui/open-webui/blob/v0.13.5/backend/open_webui/utils/oauth.py.
// The role is Open WebUI's own: "admin", "user" or "pending". The answer
// also carries the session token, which is never kept or shown.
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
	if me.Role == "" {
		return "", errors.New("Open WebUI's /api/v1/auths/ gave no role")
	}
	return me.Role, nil
}

// --- small HTTP helpers for the landing checks; errors never carry a
// body, a header or a token ---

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
