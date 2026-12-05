package recipes_test

import (
	"strings"
	"testing"

	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

const recoverSteps = `  on_conflict:
    steps:
      - method: POST
        path: /api/signin
        json: { email: "${boot.admin_email}", password: "${boot.admin_password}" }
        capture: { login: token }
      - method: POST
        path: /api/keys/${boot.login}
        capture: { key: key }
`

func TestOnConflict(t *testing.T) {
	text := strings.Replace(base+boot, "  outputs:\n", recoverSteps+"  outputs:\n", 1)
	r, vs := parse(t, text)
	if vs != nil {
		t.Fatal(vs)
	}
	if len(r.Bootstrap.OnConflict.Steps) != 2 {
		t.Fatalf("%+v", r.Bootstrap.OnConflict)
	}
	// Every output must be made by the recovery too.
	bad := strings.Replace(text, "        capture: { key: key }\n", "", 1)
	if _, vs := parse(t, bad); !hasBootRule(vs, recipes.RuleRefUndeclared, "(after on_conflict)") {
		t.Fatal(vs)
	}
	// A recovery capture may not take a generated value's name.
	bad = strings.Replace(text, "capture: { login: token }", "capture: { admin_password: token }", 1)
	if _, vs := parse(t, bad); !hasBootRule(vs, recipes.RuleDuplicate, "admin_password") {
		t.Fatal(vs)
	}
}

func TestManualWithSetupCheck(t *testing.T) {
	text := base + "bootstrap:\n  manual: true\n  port: http\n  setup_check: { path: /api/entry-page, all: [{ field: type, not: [setup] }] }\n"
	r, vs := parse(t, text)
	if vs != nil {
		t.Fatal(vs)
	}
	c := r.Bootstrap.SetupCheck
	if !r.Bootstrap.Manual || r.Bootstrap.Automatic() || c == nil {
		t.Fatalf("%+v", r.Bootstrap)
	}
	if done, err := c.SetupDone(200, []byte(`{"type":"setup"}`)); err != nil || done {
		t.Fatal("setup page read as done")
	}
	if done, err := c.SetupDone(200, []byte(`{"type":"entryPage"}`)); err != nil || !done {
		t.Fatal("entry page read as not done")
	}
	// A null field is none of the values, like a missing one.
	if done, err := c.SetupDone(200, []byte(`{"type":null}`)); err != nil || !done {
		t.Fatalf("null field: done %v (%v)", done, err)
	}
	if _, err := c.SetupDone(500, []byte(`{}`)); err == nil {
		t.Fatal("a 500 read as an answer")
	}
	eq := recipes.SetupCheck{All: []recipes.Condition{{Field: "state", Equals: "done"}}}
	for answer, want := range map[string]bool{`{"state":"done"}`: true, `{"state":"new"}`: false, `{}`: false, `{"state":null}`: false} {
		if done, err := eq.SetupDone(200, []byte(answer)); err != nil || done != want {
			t.Errorf("equals on %s: %v %v", answer, done, err)
		}
	}
	for _, bad := range []string{
		strings.Replace(text, "port: http", "port: web", 1),
		strings.Replace(text, "path: /api/entry-page", "path: /api/${config.greeting}", 1),
		text + "  steps: [{ method: GET, path: / }]\n",
		strings.Replace(text, "not: [setup]", "not: [setup], equals: x", 1),
		strings.Replace(text, "all: [{ field: type, not: [setup] }]", "all: []", 1),
	} {
		if _, vs := parse(t, bad); vs == nil {
			t.Fatalf("passed:\n%s", bad)
		}
	}
}

// Uptime Kuma 2's answers to GET /api/entry-page. 2.5.13 answers
// {"type":"entryPage","entryPage":null} once its database is chosen until
// someone saves its settings, so that answer must not stop publishing.
func TestUptimeKumaSetupCheck(t *testing.T) {
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	c := all["uptime-kuma"].Bootstrap.SetupCheck
	for answer, want := range map[string]bool{
		`{"type":"setup-database"}`:                               false, // no database chosen yet
		`{"type":"entryPage","entryPage":"setup"}`:                false, // no admin yet
		`{"type":"entryPage","entryPage":"dashboard"}`:            true,  // set up
		`{"type":"entryPage","entryPage":null}`:                   true,  // 2.5.13, database chosen
		`{"type":"statusPageMatchedDomain","statusPageSlug":"x"}`: true,
	} {
		if done, err := c.SetupDone(200, []byte(answer)); err != nil || done != want {
			t.Errorf("%s: done %v (%v), want %v", answer, done, err, want)
		}
	}
}

func TestBootstrapMinorRules(t *testing.T) {
	cases := []struct{ name, old, new, rule, contain string }{
		{"header control character", "Authorization: \"Bearer ${boot.login}\"", "Authorization: \"Bearer \\u0001${boot.login}\"", recipes.RuleBootstrap, "character a header may not"},
		{"non-string key", "json: { email:", "json: { 1: x, email:", recipes.RuleBootstrap, "every key must be a string"},
		{"reserved legacy name", "admin_password: { length: 24 }", "setup_legacy: { length: 24 }", recipes.RuleIdent, "kept for Hatchyard"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			text := withBoot(c.old, c.new)
			if text == base+boot {
				t.Fatalf("the case changed nothing: %q", c.old)
			}
			if _, vs := parse(t, text); !hasBootRule(vs, c.rule, c.contain) {
				t.Fatalf("want %s %q, got:\n%v", c.rule, c.contain, vs)
			}
		})
	}
}

func TestBootPathEscapesTheQuery(t *testing.T) {
	text := withBoot("path: /api/keys/${boot.login}", "path: /api/keys/${boot.login}?for=${boot.login}")
	r, vs := parse(t, text)
	if vs != nil {
		t.Fatal(vs)
	}
	res, err := recipes.Resolve(r, recipes.Inputs{App: "demo", Namespace: "app-demo", Domain: "example.com", Size: "small", InstallID: "id",
		Secrets: map[string]string{"session": "s"}, Creds: map[string]map[string]string{"openai": {"key": "k"}}})
	if err != nil {
		t.Fatal(err)
	}
	req, err := res.BootRequest(1, map[string]string{"login": "a/b&admin=1"})
	if err != nil {
		t.Fatal(err)
	}
	if req.Path != "/api/keys/a%2Fb&admin=1?for=a%2Fb%26admin%3D1" {
		t.Fatal(req.Path)
	}
	if _, err := res.StepRequest(recipes.BootStep{Method: "TRACE", Path: "/"}, nil); err == nil {
		t.Fatal("TRACE allowed")
	}
}

func TestCaptureIsCapped(t *testing.T) {
	big := `{"t":"` + strings.Repeat("a", recipes.MaxBootValue+1) + `"}`
	if _, err := recipes.Capture([]byte(big), "t"); err == nil {
		t.Fatal("a capture over the cap")
	}
}
