package templates_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

const stack = `template: 1
name: shop
kind: app-stack
title: Shop kit
summary: A shop's apps.
components:
  - name: mail
    recipe: listmonk
    version: ">=6 <7"
  - name: blog
    recipe: ghost
    size: medium
    note: your articles
ai:
  tools: [apps]
  first_prompt_suggestions: ["Are my apps running?"]
`

func TestAppStackIsValid(t *testing.T) {
	tp, vs := parse(t, stack)
	if vs != nil {
		t.Fatal(vs)
	}
	if !tp.AppStack() {
		t.Fatal("kind app-stack is not an app stack")
	}
	if vs := templates.CheckCatalog(tp, catalog(t)); len(vs) > 0 {
		t.Fatal(vs)
	}
}

func TestAppStackRules(t *testing.T) {
	cases := []struct {
		name, old, new, rule string
	}{
		{"unknown kind", "kind: app-stack", "kind: bundle", templates.RuleKind},
		{"source", "components:", "source: { starter: starter }\ncomponents:", templates.RuleAppStack},
		{"platform", "components:", "needs_platform: [gitea]\ncomponents:", templates.RuleAppStack},
		{"inputs", "components:", "inputs:\n  title: { default: x }\ncomponents:", templates.RuleAppStack},
		{"wiring", "ai:", "wiring:\n  mail.config.timezone: Europe/Berlin\nai:", templates.RuleAppStack},
		{"credentials", "ai:", "credentials:\n  - { type: smtp, for: blog }\nai:", templates.RuleAppStack},
		{"pipeline", "ai:", "pipeline: { strategy: recreate }\nai:", templates.RuleAppStack},
		{"build", "    recipe: ghost\n", "    build: { from: source }\n", templates.RuleAppStack},
		{"setup none", "    size: medium\n", "    size: medium\n    setup: none\n", templates.RuleAppStack},
		{"setup recipe", "    size: medium\n", "    size: medium\n    setup: recipe\n", templates.RuleAppStack},
		{"platform tools", "tools: [apps]", "tools: [apps, gitea]", templates.RuleAppStack},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := strings.Replace(stack, c.old, c.new, 1)
			if src == stack {
				t.Fatalf("replacement %q not found", c.old)
			}
			_, vs := parse(t, src)
			for _, v := range vs {
				if v.Rule == c.rule {
					return
				}
			}
			t.Errorf("want rule %s, got %v", c.rule, vs)
		})
	}
}

func TestAppStackCatalogRules(t *testing.T) {
	cat := catalog(t)
	tp, vs := parse(t, stack)
	if vs != nil {
		t.Fatal(vs)
	}
	// A recipe whose requires the catalog cannot give.
	broken := map[string]*recipes.Recipe{}
	for k, v := range cat {
		broken[k] = v
	}
	delete(broken, "mysql")
	got := templates.CheckCatalog(tp, broken)
	if len(got) != 1 || got[0].Rule != templates.RuleRecipe || !strings.Contains(got[0].Msg, "ghost requires mysql, which is not in the catalog") {
		t.Errorf("unresolved requires: %v", got)
	}
	// A secret setting is the person's to set, never the stack's.
	tp, vs = parse(t, strings.Replace(stack, `version: ">=6 <7"`, `version: ">=6 <7"`+"\n    config: { admin_password: x }", 1))
	if vs != nil {
		if vs[0].Rule != templates.RuleSecret {
			t.Errorf("secret setting: %v", vs)
		}
		return
	}
	if got := templates.CheckCatalog(tp, cat); len(got) != 1 || got[0].Rule != templates.RuleRecipeField {
		t.Errorf("secret setting: %v", got)
	}
}

func TestAppStackPlan(t *testing.T) {
	tp, vs := parse(t, stack)
	if vs != nil {
		t.Fatal(vs)
	}
	p, err := tp.Plan(templates.PlanInput{Name: "acme", Domain: "example.com", Catalog: catalog(t), MaxApps: 200,
		Taken: templates.Taken{Apps: []string{"acme"}}})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := kinds(p), []string{"credential", "app", "app"}; !slices.Equal(got, want) {
		t.Fatalf("steps %v, want %v", got, want)
	}
	if p.Namespace != "" || len(p.Hosts) != 0 {
		t.Errorf("an app stack has no namespace or hosts of its own: %q %v", p.Namespace, p.Hosts)
	}
	cr := p.Steps[0].Credential
	if cr.Type != "smtp" || cr.Component != "blog" || cr.Required || p.Steps[0].Blocked != "" {
		t.Errorf("ghost's optional mail: %+v blocked %q", cr, p.Steps[0].Blocked)
	}
	apps := p.StackApps()
	mail, blog := apps[0], apps[1]
	if mail.App != "acme-mail" || mail.Recipe != "listmonk" || mail.Size != "small" || mail.Version != ">=6 <7" || mail.Setup != "manual" {
		t.Errorf("mail: %+v", mail)
	}
	if !slices.Equal(mail.Brings, []string{"postgres"}) {
		t.Errorf("listmonk brings %v", mail.Brings)
	}
	if blog.App != "acme-blog" || blog.Size != "medium" || blog.Setup != "automatic" || !slices.Equal(blog.Brings, []string{"mysql"}) {
		t.Errorf("blog: %+v", blog)
	}
	if title := p.Steps[2].Title; !strings.Contains(title, "Install Ghost as acme-blog, with its own MySQL") || !strings.Contains(title, "admin is made before it gets its address") {
		t.Errorf("title: %s", title)
	}
	if !strings.Contains(p.Done, "acme-mail and acme-blog") || !strings.Contains(p.Done, "Are my apps running?") {
		t.Errorf("done: %s", p.Done)
	}
	if _, err := templates.PlanWork(p); err == nil || !strings.Contains(err.Error(), "app stack") {
		t.Errorf("PlanWork of an app stack: %v", err)
	}
}

func TestAppStackPlanRefuses(t *testing.T) {
	tp, vs := parse(t, stack)
	if vs != nil {
		t.Fatal(vs)
	}
	cat := catalog(t)
	cases := []struct {
		name string
		in   templates.PlanInput
		want string
	}{
		{"taken app", templates.PlanInput{Name: "acme", Catalog: cat, Taken: templates.Taken{Apps: []string{"acme-blog"}}}, "already an app named acme-blog"},
		{"too long", templates.PlanInput{Name: "a-very-long-install-name-here", Catalog: cat}, "longer than 30 characters"},
		{"full", templates.PlanInput{Name: "acme", Catalog: cat, MaxApps: 3, Taken: templates.Taken{Apps: []string{"a", "b"}}}, "past its limit of 3 apps, which guards against runaway installs. An operator can raise it"},
		{"reserved", templates.PlanInput{Name: "gitea", Catalog: cat}, "keeps for itself"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := tp.Plan(c.in)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err %v, want %q", err, c.want)
			}
		})
	}
}

func TestAppStackBlocksOnRequiredCredential(t *testing.T) {
	all := shipped(t)
	tp := all["private-ai-workspace"]
	p, err := tp.Plan(templates.PlanInput{Name: "team", Catalog: catalog(t)})
	if err != nil {
		t.Fatal(err)
	}
	var blocked []string
	for _, s := range p.Steps {
		if s.Blocked != "" {
			blocked = append(blocked, s.Blocked)
		}
	}
	if len(blocked) != 1 || !strings.Contains(blocked[0], "openai.api_key") || !strings.Contains(blocked[0], "chat needs one") {
		t.Errorf("blocked %v", blocked)
	}
	p, err = tp.Plan(templates.PlanInput{Name: "team", Catalog: catalog(t), Vault: []string{"openai.api_key"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Steps {
		if s.Blocked != "" {
			t.Errorf("blocked with the key in the vault: %s", s.Blocked)
		}
	}
}

func TestShippedAppStacks(t *testing.T) {
	all := shipped(t)
	want := map[string][]string{
		"ad-studio":            {"postiz", "umami", "listmonk"},
		"automation-hub":       {"activepieces"},
		"marketing-kit":        {"listmonk", "umami", "ghost"},
		"private-ai-workspace": {"open-webui", "anythingllm"},
	}
	for name, recs := range want {
		tp := all[name]
		if tp == nil {
			t.Errorf("%s is not shipped", name)
			continue
		}
		if !tp.AppStack() || tp.Verified() {
			t.Errorf("%s: app stack %t, verified %t; want an unverified app stack", name, tp.AppStack(), tp.Verified())
		}
		if tp.Version != "1.0.0" || tp.Revision != 1 {
			t.Errorf("%s: version %s revision %d", name, tp.Version, tp.Revision)
		}
		var got []string
		for _, c := range tp.Components {
			got = append(got, c.Recipe)
		}
		if !slices.Equal(got, recs) {
			t.Errorf("%s: recipes %v, want %v", name, got, recs)
		}
		p, err := tp.Plan(templates.PlanInput{Name: name, Catalog: catalog(t), Vault: []string{"openai.api_key", "smtp"}})
		var vs templates.Violations
		if errors.As(err, &vs) || err != nil {
			t.Errorf("%s: plan: %v", name, err)
			continue
		}
		if len(p.StackApps()) != len(recs) {
			t.Errorf("%s: %d apps", name, len(p.StackApps()))
		}
	}
	if b := all["automation-hub"].Components[0]; b.Recipe != "activepieces" {
		t.Fatal(b)
	}
	p, _ := all["automation-hub"].Plan(templates.PlanInput{Name: "hub", Catalog: catalog(t)})
	if a := p.StackApps()[0]; !slices.Equal(a.Brings, []string{"pgvector", "valkey"}) {
		t.Errorf("activepieces brings %v", a.Brings)
	}
}

// An app of a stack that upgrades blue/green (Umami in the marketing kit)
// runs on Argo Rollouts. On a workspace without it, the plan installs Argo
// Rollouts first, before any app, so Umami's first try works; on one that
// has it, nothing extra is planned.
func TestAppStackInstallsRolloutsFirst(t *testing.T) {
	tp := shipped(t)["marketing-kit"]
	cat := catalog(t)
	if cat["umami"].Strategy() != "bluegreen" {
		t.Fatal("umami no longer upgrades blue/green; pick another app for this test")
	}
	p, err := tp.Plan(templates.PlanInput{Name: "promo", Catalog: cat, Vault: []string{"smtp"}})
	if err != nil {
		t.Fatal(err)
	}
	first := p.Steps[0]
	if first.Kind != templates.StepPlatform || first.Bundle != "rollouts" || first.Blocked != "" {
		t.Fatalf("first step %+v, want installing rollouts", first)
	}
	var kinds []string
	for _, s := range p.Steps {
		kinds = append(kinds, string(s.Kind))
		if s.Kind == templates.StepPlatform && s.Bundle != "rollouts" {
			t.Errorf("an extra building block %s", s.Bundle)
		}
	}
	if i, j := slices.Index(kinds, string(templates.StepPlatform)), slices.Index(kinds, string(templates.StepApp)); i < 0 || j < i {
		t.Fatalf("steps %v: rollouts must come before every app", kinds)
	}

	p, err = tp.Plan(templates.PlanInput{Name: "promo", Catalog: cat, Vault: []string{"smtp"}, Installed: []string{"rollouts"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Steps {
		if s.Kind == templates.StepPlatform {
			t.Errorf("with rollouts installed, the plan still installs %s", s.Bundle)
		}
	}

	// A stack whose apps all upgrade by recreate needs no building block.
	plain, vs := parse(t, stack)
	if vs != nil {
		t.Fatal(vs)
	}
	p, err = plain.Plan(templates.PlanInput{Name: "shop", Catalog: cat, Vault: []string{"smtp"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Steps {
		if s.Kind == templates.StepPlatform {
			t.Errorf("listmonk and ghost upgrade by recreate, yet the plan installs %s", s.Bundle)
		}
	}
}

func TestRecipeBlocks(t *testing.T) {
	cat := catalog(t)
	if got := cat["umami"].Blocks(cat); !slices.Equal(got, []string{recipes.RolloutsBlock}) {
		t.Errorf("umami needs %v", got)
	}
	if got := cat["ghost"].Blocks(cat); len(got) != 0 {
		t.Errorf("ghost needs %v", got)
	}
	// Through a requires: an app that recreates but requires one that
	// upgrades blue/green needs Rollouts too.
	top := &recipes.Recipe{Name: "top", Upgrade: recipes.Upgrade{Strategy: "recreate"}, Requires: []recipes.Require{{Recipe: "umami", As: "stats"}}}
	if got := top.Blocks(cat); !slices.Equal(got, []string{recipes.RolloutsBlock}) {
		t.Errorf("an app requiring umami needs %v", got)
	}
}

// A stack whose app's default address is served already gets a free one
// for that app, says so in plain words, and keeps the recipe's for the
// others. Two apps of one recipe in the stack get two addresses.
func TestAppStackPlanPicksAFreeAddress(t *testing.T) {
	tp, vs := parse(t, stack)
	if vs != nil {
		t.Fatal(vs)
	}
	p, err := tp.Plan(templates.PlanInput{Name: "acme", Domain: "example.com", Catalog: catalog(t), MaxApps: 200,
		Taken: templates.Taken{Hosts: []string{"blog.example.com"}}})
	if err != nil {
		t.Fatal(err)
	}
	apps := p.StackApps()
	mail, blog := apps[0], apps[1]
	if mail.Prefixes["http"] != "lists" {
		t.Errorf("mail prefixes %v, want the recipe's lists", mail.Prefixes)
	}
	if blog.Prefixes["http"] != "acme-blog" {
		t.Errorf("blog prefixes %v, want acme-blog: blog.example.com is taken", blog.Prefixes)
	}
	if !slices.ContainsFunc(p.Notes, func(n string) bool {
		return strings.Contains(n, "blog.example.com is used by another app already, so acme-blog will be at acme-blog.example.com")
	}) {
		t.Errorf("notes %v", p.Notes)
	}

	twice, vs := parse(t, `template: 1
name: shop
kind: app-stack
title: Two sites
summary: Analytics for two sites.
components:
  - name: shop
    recipe: umami
  - name: docs
    recipe: umami
ai:
  tools: [apps]
`)
	if vs != nil {
		t.Fatal(vs)
	}
	p, err = twice.Plan(templates.PlanInput{Name: "acme", Domain: "example.com", Catalog: catalog(t), MaxApps: 200})
	if err != nil {
		t.Fatal(err)
	}
	apps = p.StackApps()
	if apps[0].Prefixes["http"] != "stats" || apps[1].Prefixes["http"] != "acme-docs" {
		t.Errorf("prefixes %v and %v, want stats and acme-docs", apps[0].Prefixes, apps[1].Prefixes)
	}
}
