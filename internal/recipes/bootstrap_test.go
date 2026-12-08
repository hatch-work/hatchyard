package recipes_test

import (
	"encoding/json"
	"strings"
	"testing"

	recipesfs "github.com/hatch-work/hatchyard/recipes"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// boot is a bootstrap added to base.
const boot = `bootstrap:
  port: http
  generate:
    admin_email: { value: "admin@${app.name}.local" }
    admin_password: { length: 24 }
  steps:
    - name: signup
      method: POST
      path: /api/signup
      json: { email: "${boot.admin_email}", password: "${boot.admin_password}", tags: ["${config.greeting}"], n: 1 }
      expect: [200, 201]
      capture: { login: data.token }
    - method: POST
      path: /api/keys/${boot.login}
      headers: { Authorization: "Bearer ${boot.login}" }
      capture: { key: key }
  outputs:
    admin_username: ${boot.admin_email}
    admin_password: ${boot.admin_password}
    api_token: ${boot.key}
`

func withBoot(old, new string) string {
	return strings.Replace(base+boot, old, new, 1)
}

func TestBootstrapIsValid(t *testing.T) {
	r, vs := parse(t, base+boot)
	if vs != nil {
		t.Fatal(vs)
	}
	b := r.Bootstrap
	if !b.Automatic() || b.Manual || !b.HasLogin() || len(b.Steps) != 2 || b.Port != "http" {
		t.Fatalf("bootstrap %+v", b)
	}
	if !b.Steps[0].Expect.OK(201) || b.Steps[0].Expect.OK(204) || !b.Steps[1].Expect.OK(204) || b.Steps[1].Expect.OK(302) {
		t.Fatal("expect")
	}
	if got := strings.Join(b.OutputNames(), ","); got != "admin_password,admin_username,api_token" {
		t.Fatal(got)
	}
}

func TestBootstrapManual(t *testing.T) {
	r, vs := parse(t, base+"bootstrap: manual\n")
	if vs != nil {
		t.Fatal(vs)
	}
	if !r.Bootstrap.Manual || r.Bootstrap.Automatic() {
		t.Fatalf("%+v", r.Bootstrap)
	}
	// Manual needs a public port: without one there is nothing to keep private.
	_, vs = parse(t, strings.Replace(base, "port: 8080, public: true", "port: 8080", 1)+"bootstrap: manual\n")
	if !hasBootRule(vs, recipes.RuleBootstrap, "no public port") {
		t.Fatal(vs)
	}
	_, vs = parse(t, base+"bootstrap: later\n")
	if vs == nil {
		t.Fatal("bootstrap: later passed")
	}
}

func hasBootRule(vs recipes.Violations, rule, contain string) bool {
	for _, v := range vs {
		if v.Rule == rule && strings.Contains(v.Msg, contain) {
			return true
		}
	}
	return false
}

func TestBootstrapRules(t *testing.T) {
	cases := []struct {
		name, old, new, rule, contain string
	}{
		{"unknown port", "  port: http", "  port: web", recipes.RulePortRef, "not in run.ports"},
		{"no outputs", "  outputs:\n    admin_username: ${boot.admin_email}\n    admin_password: ${boot.admin_password}\n    api_token: ${boot.key}\n", "  outputs: {}\n", recipes.RuleBootstrap, "at least one output"},
		{"login half", "    admin_username: ${boot.admin_email}\n", "", recipes.RuleBootstrap, "go together"},
		{"boot before capture", "path: /api/keys/${boot.login}", "path: /api/keys/${boot.key}", recipes.RuleRefUndeclared, "not generated and not captured by an earlier step"},
		{"boot unknown", "${boot.admin_password}\", tags", "${boot.nothing}\", tags", recipes.RuleRefUndeclared, "boot.nothing"},
		{"cred in a step", "${config.greeting}\"]", "${cred.openai.key}\"]", recipes.RuleRefPlace, "a bootstrap may use"},
		{"boot outside", "    GREETING: ${config.greeting}", "    GREETING: ${boot.admin_email}", recipes.RuleRefPlace, "cannot be used here"},
		{"boot in generate", "value: \"admin@${app.name}.local\"", "value: \"${boot.admin_password}\"", recipes.RuleRefPlace, "a bootstrap may use"},
		{"length and value", "admin_password: { length: 24 }", "admin_password: { length: 24, value: x }", recipes.RuleBootstrap, "exactly one"},
		{"short length", "admin_password: { length: 24 }", "admin_password: { length: 8 }", recipes.RuleBound, "16 to 128"},
		{"name taken by a secret", "admin_password: { length: 24 }", "session: { length: 24 }", recipes.RuleDuplicate, "already a secret"},
		{"reserved name", "admin_password: { length: 24 }", "setup_confirmed: { length: 24 }", recipes.RuleIdent, "kept for Hatchyard"},
		{"dotdot path", "path: /api/signup", "path: /api/../admin", recipes.RulePath, "no .."},
		{"double slash", "path: /api/signup", "path: //evil.example.com/x", recipes.RulePath, "one /"},
		{"host header", "headers: { Authorization:", "headers: { Host: x, Authorization:", recipes.RuleBootstrap, "sets Host itself"},
		{"bad status", "expect: [200, 201]", "expect: [200, 900]", recipes.RuleBootstrap, "not an HTTP status"},
		{"bad capture", "capture: { login: data.token }", "capture: { login: \"data[0]\" }", recipes.RuleBootstrap, "joined by dots"},
		{"ref in a key", "json: { email:", "json: { \"${boot.admin_email}\": x, email:", recipes.RuleRefPlace, "a key cannot hold"},
		{"body on GET", "    - method: POST\n      path: /api/keys", "    - method: GET\n      json: { a: b }\n      path: /api/keys", recipes.RuleBootstrap, "sends no body"},
		{"secret literal", "json: { email:", "json: { k: sk-abcdefghijklmnopqrstuvwxyz123456, email:", recipes.RuleSecretLiteral, "real credential"},
		{"no steps", "  steps:\n", "  steps: []\n  old_steps:\n", recipes.RuleSchema, "old_steps"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			text := withBoot(c.old, c.new)
			if text == base+boot {
				t.Fatalf("the case changed nothing: %q", c.old)
			}
			_, vs := parse(t, text)
			if !hasBootRule(vs, c.rule, c.contain) {
				t.Fatalf("want %s %q, got:\n%v", c.rule, c.contain, vs)
			}
		})
	}
}

func TestToolsFromAnOutput(t *testing.T) {
	text := strings.Replace(base+boot, "tools: none\n", "tools:\n  openapi: { path: /openapi.json, port: http, auth: { header: Authorization, prefix: \"Bearer \", from: output.api_token } }\n", 1)
	if _, vs := parse(t, text); vs != nil {
		t.Fatal(vs)
	}
	text = strings.Replace(text, "output.api_token", "output.missing", 1)
	if _, vs := parse(t, text); !hasBootRule(vs, recipes.RuleTools, "names no output") {
		t.Fatal(vs)
	}
}

func TestBootRequestsAndOutputs(t *testing.T) {
	r, vs := parse(t, base+boot)
	if vs != nil {
		t.Fatal(vs)
	}
	in := recipes.Inputs{App: "demo", Namespace: "app-demo", Domain: "example.com", Size: "small", InstallID: "id",
		Secrets: map[string]string{"session": "s"}, Creds: map[string]map[string]string{"openai": {"key": "k"}},
		Config: map[string]string{"greeting": `hi", "role": "admin`}}
	res, err := recipes.Resolve(r, in)
	if err != nil {
		t.Fatal(err)
	}
	vals, err := res.NewBootValues(nil)
	if err != nil {
		t.Fatal(err)
	}
	if vals["admin_email"] != "admin@demo.local" || len(vals["admin_password"]) != 24 {
		t.Fatalf("values %v", vals)
	}
	// Kept values are not made again.
	again, _ := res.NewBootValues(map[string]string{"admin_password": "kept"})
	if again["admin_password"] != "kept" {
		t.Fatal("a kept value was replaced")
	}

	req, err := res.BootRequest(0, vals)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(req.Body, &body); err != nil {
		t.Fatal(err)
	}
	// A value with quotes stays one string: it cannot add a field.
	if body["email"] != "admin@demo.local" || body["password"] != vals["admin_password"] || body["role"] != nil ||
		body["tags"].([]any)[0] != `hi", "role": "admin` || body["n"] != float64(1) {
		t.Fatalf("body %s", req.Body)
	}
	if _, err := res.BootRequest(1, vals); err == nil {
		t.Fatal("step 2 built before its capture")
	}
	vals["login"] = "a/b?c"
	req, err = res.BootRequest(1, vals)
	if err != nil {
		t.Fatal(err)
	}
	if req.Path != "/api/keys/a%2Fb%3Fc" || req.Headers["Authorization"] != "Bearer a/b?c" || req.Body != nil {
		t.Fatalf("request %+v", req)
	}
	vals["login"] = "x\r\nEvil: 1"
	if _, err := res.BootRequest(1, vals); err == nil {
		t.Fatal("a header took a line break")
	}

	if _, err := res.BootOutputs(vals); err == nil {
		t.Fatal("outputs without the key")
	}
	vals["key"] = "the-key"
	out, err := res.BootOutputs(vals)
	if err != nil {
		t.Fatal(err)
	}
	if out["admin_username"] != "admin@demo.local" || out["api_token"] != "the-key" || len(out) != 3 {
		t.Fatalf("outputs %v", out)
	}
}

func TestCapture(t *testing.T) {
	answer := []byte(`{"data":{"token":"t1","n":42,"ok":true,"list":["a","b"],"obj":{},"empty":""}}`)
	for path, want := range map[string]string{"data.token": "t1", "data.n": "42", "data.ok": "true", "data.list.1": "b"} {
		if got, err := recipes.Capture(answer, path); err != nil || got != want {
			t.Errorf("%s = %q, %v", path, got, err)
		}
	}
	for _, path := range []string{"data.missing", "data.obj", "data.list.5", "data.token.x", "data.empty"} {
		if _, err := recipes.Capture(answer, path); err == nil {
			t.Errorf("%s captured", path)
		}
	}
	if _, err := recipes.Capture([]byte("<html>"), "a"); err == nil {
		t.Error("captured from HTML")
	}
}

func TestShippedBootstraps(t *testing.T) {
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	// open-webui gives the AI no tools, so its setup makes the admin and no
	// API key; paperless-ngx has tools and keeps an API token.
	if b := all["open-webui"].Bootstrap; !b.Automatic() || !b.HasLogin() || b.Outputs[recipes.OutputAPIToken] != "" {
		t.Fatalf("open-webui bootstrap %+v", b)
	}
	if b := all["paperless-ngx"].Bootstrap; b == nil || !b.Automatic() || b.Outputs[recipes.OutputAPIToken] == "" {
		t.Fatalf("paperless-ngx bootstrap %+v", b)
	}
	if b := all["uptime-kuma"].Bootstrap; b == nil || !b.Manual || b.SetupCheck == nil || all["open-webui"].Bootstrap.OnConflict == nil {
		t.Fatalf("uptime-kuma bootstrap %+v", b)
	}
	if all["postgres"].Bootstrap != nil {
		t.Fatal("postgres has a bootstrap; it has no public port and its password is generated")
	}
}
