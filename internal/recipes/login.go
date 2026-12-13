package recipes

// The login block: how people sign in to an app (design: per-member app
// accounts). shared, the default, is the one admin login Hatchyard makes;
// oidc gives each member their own account through "Sign in with
// Hatchyard", the app's own OpenID Connect sign-in; provisioned is for apps
// whose accounts are made through their API. The gateway reads the block
// to render the app's settings and to switch a person off; the console
// checks only its shape here.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Login methods.
const (
	LoginShared      = "shared"
	LoginOIDC        = "oidc"
	LoginProvisioned = "provisioned"
)

// MaxLoginRedirectPaths and MaxLoginRedirectPath bound an app's sign-in
// redirect paths: the console takes the same (PUT /api/door/app-client).
const (
	MaxLoginRedirectPaths = 4
	MaxLoginRedirectPath  = 200
)

// LoginScopes are the scopes an app's sign-in may ask for.
var LoginScopes = []string{"openid", "email", "profile", "hatchyard:app"}

// LoginRoleClaims are the claims an app may read the person's role from.
var LoginRoleClaims = []string{"groups", "hatchyard_app_role", "immich_role"}

// Login is a recipe's login block.
type Login struct {
	// Method is shared (the default), oidc or provisioned.
	Method string `yaml:"method"`
	// Scopes are what the app asks for at sign-in.
	Scopes []string `yaml:"scopes"`
	// RedirectPaths are the app's own sign-in callback paths; required
	// for oidc.
	RedirectPaths []string `yaml:"redirect_paths"`
	// RoleClaim is the claim the app reads the person's role from.
	RoleClaim string `yaml:"role_claim"`
	// Disable is how the gateway switches a person off in the app
	// (LoginDisable, read with DisableCalls). The console does not read it.
	Disable map[string]any `yaml:"disable"`
	// Env are the environment variables the app gets while personal
	// sign-in is on, on top of (and over) run.env. Values may use
	// ${login.client_id}, ${login.client_secret}, ${login.issuer},
	// ${login.discovery_url}, ${config.*} and ${app.*}. They all go to the
	// app's Secret, never the pod spec.
	Env map[string]string `yaml:"env"`
	// StartPath is the app's own "sign in with Hatchyard" address, where
	// Open sends a person while personal sign-in is on.
	StartPath string `yaml:"start_path"`
}

// The parts of an app's sign-in client a login.env value may read.
const (
	LoginClientID     = "client_id"
	LoginClientSecret = "client_secret"
	LoginIssuer       = "issuer"
	// LoginDiscoveryURL is the issuer's OpenID Connect discovery
	// document: issuer + /.well-known/openid-configuration.
	LoginDiscoveryURL = "discovery_url"
)

// LoginDisable is how the gateway switches one person off in an app, with
// the admin login the app's bootstrap made: it signs in, finds the
// person's account by email, then makes each call in order with the
// account's id. Nothing in it comes from a person: the email is matched
// exactly against what the app answers, and the id goes into the path
// escaped.
type LoginDisable struct {
	// Port names the run.ports entry the calls go to, inside the cluster.
	Port   string      `json:"port"`
	SignIn LoginSignIn `json:"sign_in"`
	Find   LoginFind   `json:"find"`
	Calls  []LoginCall `json:"calls"`
}

// LoginSignIn signs in as the app's admin: POST Path with the JSON
// {UserField: admin_username, PasswordField (pw_field): admin_password}; the answer's
// field named by Token (answer_field) is the bearer token for the other calls.
type LoginSignIn struct {
	Path          string `json:"path"`
	UserField     string `json:"user_field"`
	PasswordField string `json:"pw_field"`
	Token         string `json:"answer_field"`
}

// LoginFind finds a person's account: GET Path?Query=<email>; the
// answer's List field is a list of accounts, each with ID and Email
// fields. Only an account whose email is the person's, ignoring case,
// counts.
type LoginFind struct {
	Path  string `json:"path"`
	Query string `json:"query"`
	List  string `json:"list"`
	ID    string `json:"id"`
	Email string `json:"email"`
}

// LoginCall is one call that switches the account off. "{id}" in Path is
// the account's id; JSON, when set, is sent as the body.
type LoginCall struct {
	Method string         `json:"method"`
	Path   string         `json:"path"`
	JSON   map[string]any `json:"json,omitempty"`
}

// MaxLoginDisableCalls bounds a disable's calls.
const MaxLoginDisableCalls = 4

var (
	loginFieldRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	loginMethods = []string{"POST", "PUT", "PATCH", "DELETE"}
)

// DisableCalls reads the login block's disable, or nil when it has none.
func (l *Login) DisableCalls() (*LoginDisable, error) {
	if l == nil || len(l.Disable) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(l.Disable)
	if err != nil {
		return nil, errors.New("login.disable cannot be read")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var d LoginDisable
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("login.disable is port, sign_in {path, user_field, pw_field, answer_field}, find {path, query, list, id, email} and calls [{method, path, json}]: %v", err)
	}
	disablePath := func(p string, id bool) bool {
		if id {
			p = strings.ReplaceAll(p, "{id}", "x")
		}
		return LoginRedirectPathOK(p) && !strings.ContainsAny(p, "{}")
	}
	switch {
	case d.Port == "":
		return nil, errors.New("login.disable.port names the port the calls go to")
	case !disablePath(d.SignIn.Path, false) || !disablePath(d.Find.Path, false):
		return nil, errors.New("login.disable's sign_in and find paths start with / and have no .., ?, #, % or spaces")
	case !loginFieldRe.MatchString(d.SignIn.UserField) || !loginFieldRe.MatchString(d.SignIn.PasswordField) || !loginFieldRe.MatchString(d.SignIn.Token):
		return nil, errors.New("login.disable.sign_in names user_field, pw_field and answer_field: lower-case words")
	case !loginFieldRe.MatchString(d.Find.Query) || !loginFieldRe.MatchString(d.Find.List) || !loginFieldRe.MatchString(d.Find.ID) || !loginFieldRe.MatchString(d.Find.Email):
		return nil, errors.New("login.disable.find names query, list, id and email: lower-case words")
	case len(d.Calls) == 0 || len(d.Calls) > MaxLoginDisableCalls:
		return nil, fmt.Errorf("login.disable has 1 to %d calls", MaxLoginDisableCalls)
	}
	for _, c := range d.Calls {
		if !slices.Contains(loginMethods, c.Method) {
			return nil, errors.New("a login.disable call's method is POST, PUT, PATCH or DELETE")
		}
		if !disablePath(c.Path, true) || !strings.Contains(c.Path, "{id}") {
			return nil, errors.New("a login.disable call's path starts with /, names the account as {id}, and has no .., ?, #, % or spaces")
		}
	}
	return &d, nil
}

// LoginMethod is r's login method: shared when the recipe has no login
// block or names none.
func (r *Recipe) LoginMethod() string {
	if r.Login == nil || r.Login.Method == "" {
		return LoginShared
	}
	return r.Login.Method
}

// LoginRedirectPathOK says whether p may be an app's sign-in redirect
// path: it starts with "/", is at most 200 printable ASCII characters with
// no whitespace, and has no "..", "?", "#", "\" or "%" (so no encoded dot
// either), no "/./" and no "/." at its end.
func LoginRedirectPathOK(p string) bool {
	if !strings.HasPrefix(p, "/") || len(p) > MaxLoginRedirectPath {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x21 || p[i] > 0x7e {
			return false
		}
	}
	return !strings.Contains(p, "..") && !strings.ContainsAny(p, "?#\\%") &&
		!strings.Contains(p, "/./") && !strings.HasSuffix(p, "/.")
}

// checkLogin checks the login block.
func (p *parser) checkLogin(r *Recipe) {
	l := r.Login
	if l == nil {
		return
	}
	switch l.Method {
	case "", LoginShared, LoginOIDC, LoginProvisioned:
	default:
		p.at(RuleLogin, "login.method is shared, oidc or provisioned", "login", "method")
	}
	seen := map[string]bool{}
	for i, s := range l.Scopes {
		if !slices.Contains(LoginScopes, s) {
			p.at(RuleLogin, "a login scope is one of "+strings.Join(LoginScopes, ", "), "login", "scopes", fmt.Sprint(i))
		}
		if seen[s] {
			p.at(RuleDuplicate, "login scope "+s+" is listed twice", "login", "scopes", fmt.Sprint(i))
		}
		seen[s] = true
	}
	if len(l.Scopes) > 0 && !seen["openid"] {
		p.at(RuleLogin, "login.scopes must include openid", "login", "scopes")
	}
	if l.Method == LoginOIDC && len(l.RedirectPaths) == 0 {
		p.at(RuleLogin, "login.method oidc needs the app's sign-in callback in login.redirect_paths", "login")
	}
	if len(l.RedirectPaths) > MaxLoginRedirectPaths {
		p.at(RuleLogin, fmt.Sprintf("at most %d login.redirect_paths", MaxLoginRedirectPaths), "login", "redirect_paths")
	}
	paths := map[string]bool{}
	for i, rp := range l.RedirectPaths {
		if !LoginRedirectPathOK(rp) {
			p.at(RuleLogin, fmt.Sprintf("a login redirect path starts with /, is at most %d characters, and has no spaces, .., /./, ?, #, %% or \\", MaxLoginRedirectPath),
				"login", "redirect_paths", fmt.Sprint(i))
		}
		if paths[rp] {
			p.at(RuleDuplicate, "login redirect path "+rp+" is listed twice", "login", "redirect_paths", fmt.Sprint(i))
		}
		paths[rp] = true
	}
	if l.RoleClaim != "" && !slices.Contains(LoginRoleClaims, l.RoleClaim) {
		p.at(RuleLogin, "login.role_claim is one of "+strings.Join(LoginRoleClaims, ", "), "login", "role_claim")
	}
	if l.Method != LoginOIDC && (len(l.Env) > 0 || l.StartPath != "" || len(l.Disable) > 0) {
		p.at(RuleLogin, "login.env, login.start_path and login.disable are for login.method oidc", "login")
	}
	for _, k := range sortedKeys(l.Env) {
		if !envNameRe.MatchString(k) {
			p.at(RuleEnvName, fmt.Sprintf("%q is not an environment variable name: letters, digits and underscores, not starting with a digit", k), "login", "env", k)
		}
	}
	if l.StartPath != "" && !LoginRedirectPathOK(l.StartPath) {
		p.at(RuleLogin, "login.start_path starts with / and has no spaces, .., ?, #, % or \\", "login", "start_path")
	}
	d, err := l.DisableCalls()
	if err != nil {
		p.at(RuleLogin, err.Error(), "login", "disable")
	} else if d != nil {
		if _, ok := r.port(d.Port); !ok {
			p.at(RulePortRef, fmt.Sprintf("login.disable.port %q is not in run.ports", d.Port), "login", "disable", "port")
		}
		if r.Bootstrap == nil || !r.Bootstrap.HasLogin() {
			p.at(RuleLogin, "login.disable signs in with the admin login, so the bootstrap must keep admin_username and admin_password in its outputs", "login", "disable")
		}
	}
}
