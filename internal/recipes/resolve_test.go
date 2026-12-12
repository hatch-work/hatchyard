package recipes_test

import (
	"os"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

func chatUI(t *testing.T) *recipes.Recipe {
	t.Helper()
	r, err := recipes.LoadWith(os.DirFS("testdata/examples"), "chat-ui", fakeTypes)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func chatInputs() recipes.Inputs {
	return recipes.Inputs{
		App: "chat", Namespace: "chat", Domain: "yard.example.com", Size: "medium", InstallID: "id",
		Secrets: map[string]string{"session_key": "s3"},
		Creds:   map[string]map[string]string{"openai": {"key": "k"}},
		Deps:    map[string]map[string]recipes.Export{"db": {"url": {Value: "postgres://u:p@h/d", Secret: true}}},
	}
}

func env(res *recipes.Resolved, name string) (recipes.EnvVar, bool) {
	for _, e := range res.Env {
		if e.Name == name {
			return e, true
		}
	}
	return recipes.EnvVar{}, false
}

func TestResolve(t *testing.T) {
	r := chatUI(t)
	res, err := recipes.Resolve(r, chatInputs())
	if err != nil {
		t.Fatal(err)
	}
	// Size config overrides the default; the user overrides the size.
	if e, _ := env(res, "MAX_UPLOAD_MB"); e.Value != "50" || e.Secret {
		t.Errorf("MAX_UPLOAD_MB = %+v", e)
	}
	in := chatInputs()
	in.Config = map[string]string{"max_upload_mb": "7"}
	res2, err := recipes.Resolve(r, in)
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := env(res2, "MAX_UPLOAD_MB"); e.Value != "7" {
		t.Errorf("user config ignored: %+v", e)
	}
	// Dependency exports that are secret stay secret; credentials are secret.
	if e, _ := env(res, "DATABASE_URL"); !e.Secret || e.Value != "postgres://u:p@h/d" {
		t.Errorf("DATABASE_URL = %+v", e)
	}
	if e, _ := env(res, "OPENAI_API_KEY"); !e.Secret || e.Value != "k" {
		t.Errorf("OPENAI_API_KEY = %+v", e)
	}
	if e, _ := env(res, "PUBLIC_ORIGIN"); e.Value != "https://chat.yard.example.com" || e.Secret {
		t.Errorf("PUBLIC_ORIGIN = %+v", e)
	}
	// The optional smtp need is not bound, so its variables are left out.
	if _, ok := env(res, "SMTP_HOST"); ok {
		t.Error("unbound optional credential set SMTP_HOST")
	}
	if res.Strategy != "bluegreen" || res.Replicas != 2 || res.CPU != "1" {
		t.Errorf("strategy %s replicas %d cpu %s", res.Strategy, res.Replicas, res.CPU)
	}
	if len(res.Tmp) != 2 || res.Tmp[0] != "/tmp" {
		t.Errorf("tmp %v", res.Tmp)
	}
}

// In the Docker edition's local mode apps are named under localhost; a
// domain of the app's own must still be a public one.
func TestResolveLocalhost(t *testing.T) {
	in := chatInputs()
	in.Domain = "localhost"
	res, err := recipes.Resolve(chatUI(t), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hosts) == 0 || !strings.HasSuffix(res.Hosts[0].Host, ".localhost") {
		t.Errorf("hosts %+v", res.Hosts)
	}
	in.ExtraHosts = []string{"chat.localhost"}
	if _, err := recipes.Resolve(chatUI(t), in); err == nil {
		t.Error("localhost was taken as a domain of the app's own")
	}
	in.ExtraHosts, in.Domain = nil, "local"
	if _, err := recipes.Resolve(chatUI(t), in); err == nil {
		t.Error("a one-part domain other than localhost was taken")
	}
}

func TestResolveRefuses(t *testing.T) {
	r := chatUI(t)
	cases := map[string]func(*recipes.Inputs){
		"needs a openai.api_key": func(in *recipes.Inputs) { delete(in.Creds, "openai") },
		"requires postgres":      func(in *recipes.Inputs) { in.Deps = nil },
		"is not one of":          func(in *recipes.Inputs) { in.Config = map[string]string{"default_model": "gpt-9"} },
		"above the maximum":      func(in *recipes.Inputs) { in.Config = map[string]string{"max_upload_mb": "999"} },
		"has no config":          func(in *recipes.Inputs) { in.Config = map[string]string{"nope": "1"} },
		"has no size":            func(in *recipes.Inputs) { in.Size = "huge" },
		"NewSecrets":             func(in *recipes.Inputs) { in.Secrets = nil },
		"uses for itself":        func(in *recipes.Inputs) { in.Namespace = "kube-system" },
		"app name":               func(in *recipes.Inputs) { in.App = "Chat" },
		"install id":             func(in *recipes.Inputs) { in.InstallID = "" },
		"keeps for itself":       func(in *recipes.Inputs) { in.Prefixes = map[string]string{"http": "yard"} },
		"keeps for itself.":      func(in *recipes.Inputs) { in.Prefixes = map[string]string{"http": "hatchyard-console"} },
	}
	for want, mutate := range cases {
		in := chatInputs()
		mutate(&in)
		if _, err := recipes.Resolve(r, in); err == nil || !strings.Contains(err.Error(), strings.TrimSuffix(want, ".")) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestNewSecrets(t *testing.T) {
	r := chatUI(t)
	s, err := recipes.NewSecrets(r, map[string]string{"keep": "me"})
	if err != nil {
		t.Fatal(err)
	}
	if len(s["session_key"]) != 48 || s["keep"] != "me" {
		t.Errorf("%v", s)
	}
	again, _ := recipes.NewSecrets(r, s)
	if again["session_key"] != s["session_key"] {
		t.Error("an existing secret was replaced")
	}
}
