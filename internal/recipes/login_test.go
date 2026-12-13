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
		"login:\n  method: oidc\n  scopes: [openid, email, profile, hatchyard:app]\n  redirect_paths: [/oauth/oidc/callback]\n  role_claim: immich_role\n",
		"login:\n  method: oidc\n  redirect_paths: [/cb]\n  start_path: /login\n  env: { ID: '${login.client_id}', SECRET: '${login.client_secret}', DISCOVERY: '${login.discovery_url}', BACK: '${app.url}/cb', G: '${config.greeting}' }\n",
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
		// login.env: only for oidc, a real name, and the client only there.
		"login: { method: shared, env: { A: b } }\n":                                        "login",
		"login: { method: oidc, redirect_paths: [/a], env: { 1A: b } }\n":                   "env-name",
		"login: { method: oidc, redirect_paths: [/a], env: { A: '${secret.session}' } }\n":  "ref-place",
		"login: { method: oidc, redirect_paths: [/a], env: { A: '${cred.openai.key}' } }\n": "ref-place",
		"login: { method: oidc, redirect_paths: [/a], env: { A: '${login.password}' } }\n":  "ref",
		"login: { method: oidc, redirect_paths: [/a], start_path: /a/../b }\n":              "login",
		"login: { method: oidc, redirect_paths: [/a], disable: { call: { path: /x } } }\n":  "login",
		"login: { method: oidc, redirect_paths: [/a], disable: { port: http } }\n":          "login",
		"login: { method: shared, disable: { port: http } }\n":                              "login",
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
	r := rs["open-webui"]
	if r.Login.StartPath != "/oauth/oidc/login" {
		t.Fatalf("start path %q", r.Login.StartPath)
	}
	d, err := r.Login.DisableCalls()
	if err != nil || d == nil {
		t.Fatalf("disable %+v %v", d, err)
	}
	if d.Port != "http" || d.SignIn.Path != "/api/v1/auths/signin" || d.Find.Path != "/api/v1/users/" || d.Find.Query != "query" || d.Find.List != "users" ||
		len(d.Calls) != 2 || d.Calls[0].Path != "/api/v1/users/{id}/update" || d.Calls[0].JSON["role"] != "pending" || d.Calls[1].Path != "/api/v1/users/{id}/sessions/revoke" {
		t.Fatalf("disable %+v", d)
	}
}

// With the sign-in client, Open WebUI gets the login settings, every one
// in the Secret and sign-up off; without it, none of them.
func TestOpenWebUILoginEnv(t *testing.T) {
	rs, err := recipes.LoadShipped(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	r := rs["open-webui"]
	in := recipes.Inputs{App: "chat", InstallID: "i1", Namespace: "app-chat", Domain: "example.com", Size: "small",
		Secrets: map[string]string{"session_key": strings.Repeat("s", 48)},
		Creds:   map[string]map[string]string{"openai": {"key": "sk-test"}},
		Deps:    map[string]map[string]recipes.Export{"db": {"url": {Value: "postgres://db.example.test/x", Secret: true}}}}
	env := func(res *recipes.Resolved) map[string]recipes.EnvVar {
		out := map[string]recipes.EnvVar{}
		for _, e := range res.Env {
			out[e.Name] = e
		}
		return out
	}
	off, err := recipes.Resolve(r, in)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"OAUTH_CLIENT_ID", "OAUTH_CLIENT_SECRET", "OPENID_PROVIDER_URL", "ENABLE_OAUTH_SIGNUP"} {
		if _, ok := env(off)[k]; ok {
			t.Errorf("%s is set while sign-in is off", k)
		}
	}
	in.Login = map[string]string{recipes.LoginClientID: "a10", recipes.LoginClientSecret: "the-secret", recipes.LoginIssuer: "https://console.example.com"}
	on, err := recipes.Resolve(r, in)
	if err != nil {
		t.Fatal(err)
	}
	e := env(on)
	want := map[string]string{
		"OAUTH_CLIENT_ID":               "a10",
		"OAUTH_CLIENT_SECRET":           "the-secret",
		"OPENID_PROVIDER_URL":           "https://console.example.com/.well-known/openid-configuration",
		"OPENID_REDIRECT_URI":           "https://chat.example.com/oauth/oidc/callback",
		"OAUTH_MERGE_ACCOUNTS_BY_EMAIL": "false",
		"ENABLE_SIGNUP":                 "false",
		"ENABLE_OAUTH_SIGNUP":           "true",
		"OAUTH_SCOPES":                  "openid email profile hatchyard:app",
		"OAUTH_ROLES_CLAIM":             "groups",
		"OAUTH_ADMIN_ROLES":             "admin",
		"OAUTH_ALLOWED_ROLES":           "admin,developer,reader",
		"ENABLE_OAUTH_ROLE_MANAGEMENT":  "true",
	}
	for k, v := range want {
		if e[k].Value != v || !e[k].Secret {
			t.Errorf("%s = %+v, want %q in the Secret", k, e[k], v)
		}
	}
	n := 0
	for _, x := range on.Env {
		if x.Name == "ENABLE_SIGNUP" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("ENABLE_SIGNUP set %d times", n)
	}
}
