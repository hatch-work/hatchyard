package recipes_test

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// withAdminPassword adds a secret setting to base.
func withAdminPassword(extra string) string {
	return strings.Replace(base, "  level: { type: enum", "  admin_password: { type: string, secret: true, env: ADMIN_PASSWORD"+extra+" }\n  level: { type: enum", 1)
}

func TestSecretSettingRules(t *testing.T) {
	r, vs := parse(t, withAdminPassword(""))
	if vs != nil {
		t.Fatal(vs)
	}
	if got := r.SecretSettings(); len(got) != 1 || got[0] != "admin_password" {
		t.Fatalf("secret settings %v", got)
	}
	if f := r.CredentialFields()[recipes.SettingsNeed]; len(f) != 1 || f[0] != "admin_password" {
		t.Fatalf("credential fields %v", r.CredentialFields())
	}
	if f := r.RequiredCredentialFields()[recipes.SettingsNeed]; len(f) != 1 {
		t.Fatal("a secret setting is not required")
	}
	for _, c := range []struct{ name, text, want string }{
		{"default", withAdminPassword(", default: hunter2hunter2"), "cannot have a default"},
		{"not a string", strings.Replace(withAdminPassword(""), "admin_password: { type: string", "admin_password: { type: int", 1), "must be a string"},
		{"unmarked by name", strings.Replace(base, "  level: { type: enum", "  admin_pass: { type: string }\n  level: { type: enum", 1), "mark it secret: true"},
		{"unmarked by env", strings.Replace(base, "  level: { type: enum", "  dsn_url: { type: string, env: SENTRY_DSN }\n  level: { type: enum", 1), "mark it secret: true"},
		{"in a command", strings.Replace(withAdminPassword(""), "  user: 1000", "  user: 1000\n  args: [\"--pw=${config.admin_password}\"]", 1), "secret setting and cannot be used here"},
		{"set by a size", strings.Replace(withAdminPassword(""), "storage: 1Gi }", "storage: 1Gi, config: { admin_password: x } }", 1), "comes only from the user"},
		{"settings need name", strings.Replace(base, "as: openai", "as: settings", 1), "kept for the app's secret settings"},
	} {
		_, vs := parse(t, c.text)
		if vs == nil || !strings.Contains(vs.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, vs, c.want)
		}
	}
}

func TestSecretSettingsResolveOnlyIntoTheSecret(t *testing.T) {
	r, vs := parse(t, withAdminPassword(""))
	if vs != nil {
		t.Fatal(vs)
	}
	in := recipes.Inputs{App: "demo", Namespace: "demo", Domain: "example.com", Size: "small", InstallID: "i",
		Secrets: map[string]string{"session": "s"}, Creds: map[string]map[string]string{"openai": {"key": "k"}}}
	if _, err := recipes.Resolve(r, in); err == nil || !strings.Contains(err.Error(), "needs a value") {
		t.Fatalf("no value: %v", err)
	}
	const pw = "the-admin-password"
	in.Config = map[string]string{"admin_password": pw}
	if _, err := recipes.Resolve(r, in); err == nil || !strings.Contains(err.Error(), "secret settings") || strings.Contains(err.Error(), pw) {
		t.Fatalf("in config: %v", err)
	}
	in.Config, in.Settings = nil, map[string]string{"admin_password": pw}
	res, err := recipes.Resolve(r, in)
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := env(res, "ADMIN_PASSWORD"); e.Value != pw || !e.Secret {
		t.Fatalf("ADMIN_PASSWORD = %+v", e)
	}
	if _, ok := res.Config["admin_password"]; ok {
		t.Fatal("the secret setting is in the effective config")
	}
	// The install checks refuse it in config and never quote it.
	if err := recipes.CheckInputs(r, "small", map[string]string{"admin_password": pw}); err == nil || strings.Contains(err.Error(), pw) {
		t.Fatalf("CheckInputs: %v", err)
	}
	if err := recipes.CheckSetting(r, "admin_password", pw); err != nil {
		t.Fatal(err)
	}
	if err := recipes.CheckSetting(r, "greeting", "x"); err == nil {
		t.Fatal("a plain setting passed as secret")
	}
}
