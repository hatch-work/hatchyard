package templates_test

import (
	"errors"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

func catalog(t *testing.T) map[string]*recipes.Recipe {
	t.Helper()
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func shipped(t *testing.T) map[string]*templates.Template {
	t.Helper()
	all, err := templates.LoadAll(templatesfs.FS, catalog(t), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func TestShippedTemplatesLoad(t *testing.T) {
	all := shipped(t)
	for _, n := range []string{"website", "web-app-postgres"} {
		if all[n] == nil {
			t.Errorf("template %s is not shipped", n)
		}
	}
}

const base = `template: 1
name: shop
title: Shop
summary: A shop.
needs_platform: [gitea, jenkins, argocd, rollouts]
source: { starter: starter }
inputs:
  title: { default: "My shop" }
  stripe_key: { secret: true }
components:
  - name: db
    recipe: postgres
    config: { database: shop }
  - name: web
    build: { from: source, dockerfile: Dockerfile, context: . }
    expose: { port: 3000 }
wiring:
  web.env.DATABASE_URL: ${dep.db.url}
  web.env.STRIPE_KEY: ${input.stripe_key}
  web.env.TITLE: ${input.title}
credentials:
  - { type: smtp, for: web, env: { SMTP_HOST: host, SMTP_PASSWORD: password } }
ai:
  tools: [gitea, jenkins, argocd, apps]
  first_prompt_suggestions: [Add a product page.]
`

func parse(t *testing.T, src string) (*templates.Template, templates.Violations) {
	t.Helper()
	tp, err := templates.Parse("shop/template.yaml", []byte(src), recipes.BuiltinTypes)
	var vs templates.Violations
	if errors.As(err, &vs) {
		return nil, vs
	}
	if err != nil {
		t.Fatal(err)
	}
	return tp, nil
}

func TestBaseIsValid(t *testing.T) {
	tp, vs := parse(t, base)
	if vs != nil {
		t.Fatal(vs)
	}
	if vs := templates.CheckCatalog(tp, catalog(t)); len(vs) > 0 {
		t.Fatal(vs)
	}
}

func TestRules(t *testing.T) {
	cases := []struct {
		name, old, new, rule string
		line                 int
	}{
		{"unknown field", "title: Shop\n", "title: Shop\nstars: 5\n", templates.RuleSchema, 4},
		{"bad name", "name: shop", "name: Shop", templates.RuleName, 2},
		{"folder", "name: shop", "name: store", templates.RuleFolder, 2},
		{"platform unknown", "[gitea, jenkins, argocd, rollouts]", "[gitea, jenkins, argocd, rollouts, helm]", templates.RulePlatform, 5},
		{"platform implied", "[gitea, jenkins, argocd, rollouts]", "[gitea, jenkins, argocd]", templates.RulePlatform, 5},
		{"both sources", "{ starter: starter }", "{ starter: starter, git: https://x.example/a.git }", templates.RuleSource, 6},
		{"git branch", "{ starter: starter }", "{ git: https://x.example/a.git, ref: main }", templates.RuleSource, 6},
		{"secret default", "stripe_key: { secret: true }", "stripe_key: { secret: true, default: x }", templates.RuleInput, 9},
		{"secret-sounding input", "title: { default: \"My shop\" }", "api_token: { default: \"x\" }", templates.RuleInput, 8},
		{"recipe and build", "    recipe: postgres\n", "    recipe: postgres\n    build: { from: source }\n", templates.RuleComponent, 11},
		{"reserved host", "expose: { port: 3000 }", "expose: { port: 3000, host: gitea }", templates.RuleHost, 16},
		{"low port", "expose: { port: 3000 }", "expose: { port: 80 }", templates.RuleExpose, 16},
		{"root user", "expose: { port: 3000 }", "expose: { port: 3000 }\n    run: { user: 0 }", templates.RuleComponent, 17},
		{"wiring target", "web.env.TITLE", "api.env.TITLE", templates.RuleWiring, 20},
		{"env on recipe", "web.env.TITLE", "db.env.TITLE", templates.RuleWiring, 20},
		{"unknown ref", "${input.title}", "${config.title}", templates.RuleRef, 20},
		{"undeclared input", "${input.title}", "${input.nope}", templates.RuleRef, 20},
		{"dep of built", "${dep.db.url}", "${dep.web.url}", templates.RuleRef, 18},
		{"literal secret", "${input.stripe_key}", "sk_live_abcdefghijklmnop", templates.RuleSecret, 19},
		{"fixed secret by name", "${input.stripe_key}", "hunter2", templates.RuleSecret, 19},
		{"credential type", "type: smtp", "type: stripe.key", templates.RuleCredential, 22},
		{"credential field", "SMTP_PASSWORD: password", "SMTP_PASSWORD: pass", templates.RuleCredential, 22},
		{"pipeline", "credentials:", "pipeline: { on_push: [deploy] }\ncredentials:", templates.RulePipeline, 21},
		{"ai tool", "[gitea, jenkins, argocd, apps]", "[gitea, shell]", templates.RuleAI, 24},
		{"todo", "recipe: postgres", "recipe: TODO-pick-a-recipe", templates.RuleTODO, 12},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src := strings.Replace(base, c.old, c.new, 1)
			if src == base {
				t.Fatalf("replacement %q not found", c.old)
			}
			_, vs := parse(t, src)
			for _, v := range vs {
				if v.Rule == c.rule {
					if c.line != 0 && v.Line != c.line {
						t.Errorf("rule %s at line %d, want %d: %s", v.Rule, v.Line, c.line, v.Msg)
					}
					return
				}
			}
			t.Fatalf("want rule %s, got %v", c.rule, vs)
		})
	}
}

func TestCatalogRules(t *testing.T) {
	cases := map[string][2]string{
		"unknown recipe": {"recipe: postgres", "recipe: mysql"},
		"version":        {"recipe: postgres\n", "recipe: postgres\n    version: \">=18\"\n"},
		"export":         {"${dep.db.url}", "${dep.db.uri}"},
		"setting":        {"{ database: shop }", "{ databse: shop }"},
	}
	want := map[string]string{"unknown recipe": templates.RuleRecipe, "version": templates.RuleRecipeVer, "export": templates.RuleExport, "setting": templates.RuleRecipeField}
	for name, r := range cases {
		tp, vs := parse(t, strings.Replace(base, r[0], r[1], 1))
		if vs != nil {
			t.Fatalf("%s: %v", name, vs)
		}
		got := templates.CheckCatalog(tp, catalog(t))
		if len(got) == 0 || got[0].Rule != want[name] {
			t.Errorf("%s: want %s, got %v", name, want[name], got)
		}
	}
}

func kinds(p *templates.Plan) []string {
	var out []string
	for _, s := range p.Steps {
		k := string(s.Kind)
		if s.Bundle != "" {
			k += ":" + s.Bundle
		}
		out = append(out, k)
	}
	return out
}

func TestWebsitePlan(t *testing.T) {
	tp := shipped(t)["website"]
	p, err := tp.Plan(templates.PlanInput{Name: "acme", Domain: "acme.example", Installed: []string{"gitea"}, Available: []string{"gitea", "jenkins", "argocd", "registry"}, Catalog: catalog(t)})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(kinds(p), " ")
	want := "platform:registry platform:jenkins platform:argocd platform:rollouts repo components deploy build"
	if got != want {
		t.Fatalf("steps\n got %s\nwant %s", got, want)
	}
	if p.Steps[3].Blocked == "" {
		t.Error("rollouts is not in the catalog, so its step must say it is blocked")
	}
	if p.Hosts["web"] != "www.acme.example" {
		t.Errorf("host %q", p.Hosts["web"])
	}
	repo := p.Steps[4].Repo
	if repo.Org != "yard" || repo.Name != "site" || repo.Starter != "starter" {
		t.Errorf("repo %+v", repo)
	}
	for _, f := range []string{"deploy/kustomization.yaml", "deploy/rollout.yaml", "deploy/service.yaml", "deploy/ingress.yaml"} {
		if repo.Files[f] == "" {
			t.Errorf("no %s in %v", f, keys(repo.Files))
		}
	}
	var ro map[string]any
	if err := yaml.Unmarshal([]byte(repo.Files["deploy/rollout.yaml"]), &ro); err != nil {
		t.Fatal(err)
	}
	if ro["kind"] != "Rollout" {
		t.Errorf("kind %v", ro["kind"])
	}
	rf := repo.Files["deploy/rollout.yaml"]
	for _, s := range []string{"image: gitea.acme.example/yard/site", "runAsUser: 65532", "readOnlyRootFilesystem: true", "mountPath: /var/log/nginx", "previewService: acme-preview", "name: web-env"} {
		if !strings.Contains(rf, s) {
			t.Errorf("rollout lacks %q:\n%s", s, rf)
		}
	}
	if !strings.Contains(repo.Files["deploy/ingress.yaml"], "www.acme.example") {
		t.Error("ingress lacks the host")
	}
	d := p.Steps[6].Deploy
	if d.App != "acme" || d.Path != "deploy" || d.Namespace != "app-acme" || d.RepoURL != "https://gitea.acme.example/yard/site.git" {
		t.Errorf("deploy %+v", d)
	}
	if b := p.Steps[7].Build; b.Repo != "yard/site" || b.App != "acme" {
		t.Errorf("build %+v", b)
	}
	if !strings.HasPrefix(p.Done, "Your website is live at https://www.acme.example.") || !strings.Contains(p.Done, "homepage") {
		t.Errorf("done %q", p.Done)
	}
}

func TestWebAppPostgresPlan(t *testing.T) {
	tp := shipped(t)["web-app-postgres"]
	all := []string{"gitea", "registry", "jenkins", "argocd", "rollouts"}
	p, err := tp.Plan(templates.PlanInput{Name: "guests", Domain: "d.example", Installed: all, Catalog: catalog(t)})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(kinds(p), " "); got != "repo components deploy build" {
		t.Fatalf("steps %s", got)
	}
	cs := p.Steps[1].Components
	if cs.Namespace != "app-guests" || len(cs.Apps) != 1 || cs.Apps[0].App != "guests-d-db" || cs.Apps[0].Recipe != "postgres" || cs.Apps[0].Config["database"] != "app" {
		t.Fatalf("components %+v", cs)
	}
	env := cs.Env[0]
	if env.Secret != "web-env" || env.Env["DATABASE_URL"] != "${dep.db.url}" || env.Env["PUBLIC_URL"] != "https://guests.d.example" {
		t.Fatalf("env %+v", env)
	}
}

func TestPlanBlocksOnMissingCredential(t *testing.T) {
	tp, vs := parse(t, base)
	if vs != nil {
		t.Fatal(vs)
	}
	p, err := tp.Plan(templates.PlanInput{Name: "shop", Domain: "x.example", Catalog: catalog(t)})
	if err != nil {
		t.Fatal(err)
	}
	var cred *templates.Step
	for i := range p.Steps {
		if p.Steps[i].Kind == templates.StepCredential {
			cred = &p.Steps[i]
		}
	}
	if cred == nil || cred.Blocked == "" || !strings.Contains(cred.Blocked, "smtp") {
		t.Fatalf("credential step %+v", cred)
	}
	p, _ = tp.Plan(templates.PlanInput{Name: "shop", Domain: "x.example", Catalog: catalog(t), Vault: []string{"smtp"}})
	for _, s := range p.Steps {
		if s.Kind == templates.StepCredential && s.Blocked != "" {
			t.Fatal("still blocked with smtp in the vault")
		}
		if s.Kind == templates.StepComponents && s.Components.Env[0].Creds["SMTP_PASSWORD"] != "smtp.password" {
			t.Fatalf("creds %+v", s.Components.Env[0].Creds)
		}
	}
}

func TestRecreateWritesDeployment(t *testing.T) {
	src := strings.Replace(base, "credentials:", "pipeline: { strategy: recreate }\ncredentials:", 1)
	src = strings.Replace(src, "[gitea, jenkins, argocd, rollouts]", "[gitea, jenkins, argocd]", 1)
	tp, vs := parse(t, src)
	if vs != nil {
		t.Fatal(vs)
	}
	p, err := tp.Plan(templates.PlanInput{Name: "shop", Domain: "x.example", Catalog: catalog(t), Vault: []string{"smtp"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Steps {
		if s.Repo != nil {
			if s.Repo.Files["deploy/deployment.yaml"] == "" || s.Repo.Files["deploy/rollout.yaml"] != "" {
				t.Fatalf("files %v", keys(s.Repo.Files))
			}
			if strings.Contains(s.Repo.Files["deploy/service.yaml"], "preview") {
				t.Fatal("recreate has no preview service")
			}
		}
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
