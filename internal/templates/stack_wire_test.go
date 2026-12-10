package templates_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// wired is an app stack whose later apps take values from the first: the
// chat app its address, the mailing list its API token, the hub its API
// token as a credential.
const wired = `template: 1
name: shop
kind: app-stack
title: Wired kit
summary: Apps that take values from each other.
components:
  - name: docs
    recipe: anythingllm
  - name: chat
    recipe: open-webui
    wire:
      openai_base_url: docs.url
  - name: mail
    recipe: listmonk
    wire:
      admin_password: docs.api_token
  - name: hub
    recipe: hub
    wire:
      docs.value: docs.api_token
ai:
  tools: [apps]
`

// wireCatalog is the shipped catalog plus hub: open-webui with a need of a
// generic API key, which an API token fits.
func wireCatalog(t *testing.T) map[string]*recipes.Recipe {
	t.Helper()
	cat := catalog(t)
	hub := *cat["open-webui"]
	hub.Name = "hub"
	hub.Needs = append(slices.Clone(hub.Needs), recipes.Need{Type: "generic.api_key", As: "docs", Env: map[string]string{"DOCS_KEY": "value"}})
	cat["hub"] = &hub
	return cat
}

func TestAppStackWires(t *testing.T) {
	tp, vs := parse(t, wired)
	if vs != nil {
		t.Fatal(vs)
	}
	cat := wireCatalog(t)
	if vs := templates.CheckCatalog(tp, cat); len(vs) > 0 {
		t.Fatal(vs)
	}
	p, err := tp.Plan(templates.PlanInput{Name: "team", Domain: "example.com", Catalog: cat, MaxApps: 200})
	if err != nil {
		t.Fatal(err)
	}
	// The hub's docs key is wired, so it is not asked for; every app's
	// OpenAI key still is.
	var creds []string
	for _, s := range p.Steps {
		if s.Kind == templates.StepCredential {
			creds = append(creds, s.Credential.Component+":"+s.Credential.Type)
		}
	}
	if want := []string{"docs:openai.api_key", "chat:openai.api_key", "hub:openai.api_key"}; !slices.Equal(creds, want) {
		t.Fatalf("credential steps %v, want %v", creds, want)
	}
	apps := p.StackApps()
	if len(apps) != 4 {
		t.Fatalf("%d apps", len(apps))
	}
	chat, mail, hub := apps[1], apps[2], apps[3]
	if chat.Config["openai_base_url"] != "http://team-docs.app-team-docs.svc:3001" {
		t.Fatalf("chat's address setting: %v", chat.Config)
	}
	if len(chat.Wires) != 1 || chat.Wires[0].To != "config.openai_base_url" || chat.Wires[0].FromApp != "team-docs" || chat.Wires[0].Value != "url" {
		t.Fatalf("chat's wires %+v", chat.Wires)
	}
	if !mail.WiredSetting("admin_password") || mail.WiredSetting("admin_user") || mail.Wires[0].To != "settings.admin_password" || mail.Wires[0].Address != "" {
		t.Fatalf("mail's wires %+v", mail.Wires)
	}
	if !hub.WiredNeed("docs") || hub.WiredNeed("openai") || hub.Wires[0].To != "docs.value" {
		t.Fatalf("hub's wires %+v", hub.Wires)
	}
	title := p.Steps[len(p.Steps)-1].Title
	if !strings.Contains(title, "takes the API token of team-docs, so you are not asked for them") {
		t.Errorf("hub's step: %s", title)
	}
	for _, s := range p.Steps {
		if s.Kind == templates.StepApp && strings.Contains(s.Title, "_") {
			t.Errorf("a step speaks code: %s", s.Title)
		}
	}
}

func TestAppStackWireRules(t *testing.T) {
	cases := []struct {
		name, old, new string
		rule, msg      string
	}{
		{"later app", "openai_base_url: docs.url", "openai_base_url: mail.url", templates.RuleWire, "written after it"},
		{"itself", "openai_base_url: docs.url", "openai_base_url: chat.url", templates.RuleWire, "from itself"},
		{"no such app", "openai_base_url: docs.url", "openai_base_url: nope.url", templates.RuleWire, "no component nope"},
		{"not a source", "openai_base_url: docs.url", "openai_base_url: docs", templates.RuleWire, "not <component>.<value>"},
		{"bad key", "openai_base_url: docs.url", "Openai: docs.url", templates.RuleWire, "not a place"},
		{"settings prefix", "admin_password: docs.api_token", "settings.admin_password: docs.api_token", templates.RuleWire, "setting's name alone"},
		{"project", "kind: app-stack\n", "", templates.RuleWire, "a project sets"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := strings.Replace(wired, c.old, c.new, 1)
			if src == wired {
				t.Fatalf("replacement %q not found", c.old)
			}
			_, vs := parse(t, src)
			for _, v := range vs {
				if v.Rule == c.rule && strings.Contains(v.Msg, c.msg) {
					return
				}
			}
			t.Errorf("want %s %q, got %v", c.rule, c.msg, vs)
		})
	}
}

func TestAppStackWireCatalogRules(t *testing.T) {
	cases := []struct{ name, old, new, msg string }{
		{"not an output", "admin_password: docs.api_token", "admin_password: docs.session", "gives no session"},
		{"admin password", "admin_password: docs.api_token", "admin_password: docs.admin_password", "admin login goes only"},
		{"token in a plain setting", "openai_base_url: docs.url", "openai_base_url: docs.api_token", "takes only an address"},
		{"token into the wrong type", "docs.value: docs.api_token", "openai.key: docs.api_token", "does not fit"},
		{"no such setting", "openai_base_url: docs.url", "nope: docs.url", "no setting nope"},
		{"set twice", "    wire:\n      openai_base_url: docs.url", "    config: { openai_base_url: \"https://example.com/v1\" }\n    wire:\n      openai_base_url: docs.url", "set in config too"},
		{"manual setup", "    recipe: anythingllm\n", "    recipe: uptime-kuma\n", "set up by hand"},
		{"partly wired", "    recipe: listmonk\n    wire:\n      admin_password: docs.api_token", "    recipe: ghost\n    wire:\n      mail.host: docs.host", "only partly wired"},
	}
	cat := wireCatalog(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := strings.Replace(wired, c.old, c.new, 1)
			if src == wired {
				t.Fatalf("replacement %q not found", c.old)
			}
			tp, vs := parse(t, src)
			if vs != nil {
				t.Fatal(vs)
			}
			for _, v := range templates.CheckCatalog(tp, cat) {
				if v.Rule == templates.RuleWire && strings.Contains(v.Msg, c.msg) {
					return
				}
			}
			t.Errorf("want %q, got %v", c.msg, templates.CheckCatalog(tp, cat))
		})
	}
}

// stackWith is an app stack of two apps, mail and crm, with extra written
// under crm's recipe line (indented as a field of crm).
func stackWith(extra string) string {
	return `template: 1
name: kit
kind: app-stack
title: Two apps
summary: Apps that work together.
components:
  - name: mail
    recipe: listmonk
  - name: crm
    recipe: anythingllm
    ` + extra + `
ai:
  tools: [apps]
`
}

// check is the parse-time violations of src, nil when it parses.
func check(src string) templates.Violations {
	_, err := templates.Parse("kit/template.yaml", []byte(src), recipes.BuiltinTypes)
	var vs templates.Violations
	if errors.As(err, &vs) {
		return vs
	}
	return nil
}

func TestSaysBesideWire(t *testing.T) {
	ok := stackWith(`wire: {email.api_key: mail.api_token}` + "\n    says: {mail: {uses: sends email through, used_by: sends the email for}}")
	if problems := check(ok); len(problems) != 0 {
		t.Fatal(problems)
	}
	tp, err := templates.Parse("kit/template.yaml", []byte(ok), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	if got := tp.Components[1].Says["mail"]; got != (templates.WireSays{Uses: "sends email through", UsedBy: "sends the email for"}) {
		t.Fatalf("says %+v", got)
	}
	long := strings.Repeat("a", templates.MaxSays+1)
	for name, bad := range map[string]string{
		"no wire":      `says: {mail: {uses: a, used_by: b}}`,
		"unknown part": `wire: {email.api_key: mail.api_token}` + "\n    says: {docs: {uses: a, used_by: b}}",
		"markup":       `wire: {email.api_key: mail.api_token}` + "\n    says: {mail: {uses: \"<b>x</b>\", used_by: b}}",
		"missing side": `wire: {email.api_key: mail.api_token}` + "\n    says: {mail: {uses: a}}",
		"too long":     `wire: {email.api_key: mail.api_token}` + "\n    says: {mail: {uses: a, used_by: " + long + "}}",
	} {
		vs := check(stackWith(bad))
		if len(vs) == 0 {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !slices.ContainsFunc(vs, func(v templates.Violation) bool { return v.Rule == templates.RuleWire }) {
			t.Errorf("%s: no %s violation in %v", name, templates.RuleWire, vs)
		}
	}
}
