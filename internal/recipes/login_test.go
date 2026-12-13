package recipes_test

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

func TestLoginBlock(t *testing.T) {
	good := []string{
		"",
		"login: { method: shared }\n",
		"login: { method: provisioned }\n",
		"login:\n  method: oidc\n  scopes: [openid, email, profile, hatchyard:app]\n  redirect_paths: [/oauth/oidc/callback]\n  role_claim: immich_role\n  disable: { call: { method: POST, path: /x } }\n",
		"login: { method: oidc, redirect_paths: [/a, /b, /c, /d], role_claim: hatchyard_app_role }\n",
		"login: { method: oidc, redirect_paths: [/" + strings.Repeat("p", 199) + "] }\n",
	}
	for _, b := range good {
		if _, vs := parse(t, base+b); vs != nil {
			t.Errorf("%q: %v", b, vs)
		}
	}
	bad := map[string]string{
		"login: { method: saml }\n":                                                         "schema",
		"login: { method: oidc }\n":                                                         "login",
		"login: { method: oidc, redirect_paths: [cb] }\n":                                   "login",
		"login: { method: oidc, redirect_paths: [/a/../b] }\n":                              "login",
		"login: { method: oidc, redirect_paths: ['/a?b'] }\n":                               "login",
		"login: { method: oidc, redirect_paths: ['/a#b'] }\n":                               "login",
		"login: { method: oidc, redirect_paths: ['/a\\b'] }\n":                              "login",
		"login: { method: oidc, redirect_paths: ['/a b'] }\n":                               "login",
		"login: { method: oidc, redirect_paths: ['/a/%2e%2e/b'] }\n":                        "login",
		"login: { method: oidc, redirect_paths: [/a/./b] }\n":                               "login",
		"login: { method: oidc, redirect_paths: [/a, /a] }\n":                               "duplicate",
		"login: { method: oidc, redirect_paths: [/a, /b, /c, /d, /e] }\n":                   "schema",
		"login: { method: oidc, redirect_paths: [/" + strings.Repeat("p", 200) + "] }\n":    "schema",
		"login: { method: oidc, redirect_paths: [/a], scopes: [email] }\n":                  "login",
		"login: { method: oidc, redirect_paths: [/a], scopes: [openid, hatchyard:team] }\n": "schema",
		"login: { method: oidc, redirect_paths: [/a], scopes: [openid, openid] }\n":         "duplicate",
		"login: { method: oidc, redirect_paths: [/a], role_claim: role }\n":                 "schema",
		"login: { method: oidc, redirect_paths: [/a], extra: 1 }\n":                         "schema",
	}
	for b, rule := range bad {
		_, vs := parse(t, base+b)
		found := false
		for _, v := range vs {
			found = found || v.Rule == rule
		}
		if !found {
			t.Errorf("%q: %v, want rule %s", b, vs, rule)
		}
	}
}

func TestLoginRedirectPathOK(t *testing.T) {
	for _, p := range []string{"/", "/oauth/oidc/callback", "/a.b/c-d_e~f", "/.well-known/cb", "/a/.b", "/" + strings.Repeat("p", 199)} {
		if !recipes.LoginRedirectPathOK(p) {
			t.Errorf("%q refused", p)
		}
	}
	for _, p := range []string{"", "cb", "/a/../b", "/a..b", "/a?b", "/a#b", "/a\\b", "/a b", "/a\tb", "/a\nb", "/é", "/" + strings.Repeat("p", 200),
		"/a/%2e%2e/b", "/a/.%2e/b", "/a/%2E%2E", "/cb%20", "/a/./b", "/a/.", "/.", "/./"} {
		if recipes.LoginRedirectPathOK(p) {
			t.Errorf("%q taken", p)
		}
	}
}

func TestLoginMethodDefaultsToShared(t *testing.T) {
	r, vs := parse(t, base)
	if vs != nil {
		t.Fatal(vs)
	}
	if r.LoginMethod() != recipes.LoginShared {
		t.Fatalf("method %q", r.LoginMethod())
	}
}

// Open WebUI signs people in with its own OpenID Connect callback; no
// other recipe has a login block yet.
func TestOpenWebUILogin(t *testing.T) {
	rs, err := recipes.LoadShipped(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	for name, r := range rs {
		switch {
		case name == "open-webui":
			l := r.Login
			if r.LoginMethod() != recipes.LoginOIDC || l.RoleClaim != "groups" || len(l.RedirectPaths) == 0 || l.RedirectPaths[0] != "/oauth/oidc/callback" ||
				strings.Join(l.Scopes, " ") != "openid email profile hatchyard:app" {
				t.Fatalf("open-webui login %+v", l)
			}
		case r.Login != nil:
			t.Errorf("%s has a login block; only open-webui has one so far", name)
		}
	}
	if rs["open-webui"] == nil {
		t.Fatal("open-webui is not shipped")
	}
}
