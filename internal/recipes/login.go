package recipes

// The login block: how people sign in to an app (design: per-member app
// accounts). shared, the default, is the one admin login Hatchyard makes;
// oidc gives each member their own account through "Sign in with
// Hatchyard", the app's own OpenID Connect sign-in; provisioned is for apps
// whose accounts are made through their API. The gateway reads the block
// to render the app's settings and to switch a person off; the console
// checks only its shape here.

import (
	"fmt"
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
	// Disable is how the gateway switches a person off in the app. Its
	// shape is the gateway's to read; the console does not check it.
	Disable map[string]any `yaml:"disable"`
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
}
