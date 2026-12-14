package templates_test

import (
	"errors"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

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
	all, err := templates.LoadShipped(templatesfs.FS, catalog(t), recipes.BuiltinTypes)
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
needs_platform: [gitea, registry, argocd, rollouts]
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
  tools: [gitea, builds, argocd, apps]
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
		{"platform unknown", "[gitea, registry, argocd, rollouts]", "[gitea, registry, argocd, rollouts, helm]", templates.RulePlatform, 5},
		{"platform implied", "[gitea, registry, argocd, rollouts]", "[gitea, argocd, rollouts]", templates.RulePlatform, 5},
		{"both sources", "{ starter: starter }", "{ starter: starter, git: https://x.example/a.git }", templates.RuleSource, 6},
		{"git branch", "{ starter: starter }", "{ git: https://x.example/a.git, ref: main }", templates.RuleSource, 6},
		{"secret default", "stripe_key: { secret: true }", "stripe_key: { secret: true, default: x }", templates.RuleInput, 9},
		{"secret-sounding input", "title: { default: \"My shop\" }", "api_token: { default: \"x\" }", templates.RuleInput, 8},
		{"recipe and build", "    recipe: postgres\n", "    recipe: postgres\n    build: { from: source }\n", templates.RuleComponent, 11},
		{"reserved host", "expose: { port: 3000 }", "expose: { port: 3000, host: gitea }", templates.RuleHost, 16},
		{"www is reserved too", "expose: { port: 3000 }", "expose: { port: 3000, host: www }", templates.RuleHost, 16},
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
		{"credential type twice", "SMTP_PASSWORD: password } }", "SMTP_PASSWORD: password } }\n  - { type: smtp, for: web, env: { MAIL_HOST: host } }", templates.RuleCredential, 0},
		{"pipeline", "credentials:", "pipeline: { on_push: [deploy] }\ncredentials:", templates.RulePipeline, 21},
		{"ai tool", "[gitea, builds, argocd, apps]", "[gitea, shell]", templates.RuleAI, 24},
		{"builds needs the registry", "[gitea, registry, argocd, rollouts]", "[gitea, argocd, rollouts]", templates.RuleAI, 24},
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
		"unknown recipe": {"recipe: postgres", "recipe: nosuchdb"},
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

// A missing building block brings what it requires along, each before
// what needs it, and an installed one gets no step.
func TestPlanInstallsRequiresFirst(t *testing.T) {
	tp := shipped(t)["website"]
	requires := map[string][]string{"argocd": {"gitea", "rollouts"}, "jenkins": {"gitea", "argocd", "registry"}}
	p, err := tp.Plan(templates.PlanInput{Name: "acme", Domain: "acme.example", Installed: []string{"gitea"}, Requires: requires, Catalog: catalog(t)})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(kinds(p)[:3], " ")
	if want := "platform:registry platform:rollouts platform:argocd"; got != want {
		t.Fatalf("steps: got %s, want %s", got, want)
	}
	if !strings.Contains(p.Steps[0].Title, "registry") {
		t.Errorf("title %q", p.Steps[0].Title)
	}
	// The order holds whatever order needs and requires list them in.
	order := templates.PlatformOrder([]string{"jenkins", "rollouts"}, map[string][]string{"jenkins": {"registry", "argocd", "gitea"}, "argocd": {"rollouts", "gitea"}})
	if got := strings.Join(order, " "); got != "gitea registry rollouts argocd jenkins" {
		t.Fatalf("order %s", got)
	}
	// A cycle (never in a checked catalog) still lists each piece once.
	if got := templates.PlatformOrder([]string{"gitea"}, map[string][]string{"gitea": {"argocd"}, "argocd": {"gitea"}}); len(got) != 2 {
		t.Fatalf("cycle %v", got)
	}
}

func TestWebsitePlan(t *testing.T) {
	tp := shipped(t)["website"]
	p, err := tp.Plan(templates.PlanInput{Name: "acme", Domain: "acme.example", Installed: []string{"gitea"}, Available: []string{"gitea", "jenkins", "argocd", "registry"}, Catalog: catalog(t)})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(kinds(p), " ")
	want := "platform:registry platform:rollouts platform:argocd namespace repo deploy hosts build"
	if got != want {
		t.Fatalf("steps\n got %s\nwant %s", got, want)
	}
	if p.Steps[1].Blocked == "" || p.Steps[0].Blocked != "" || p.Steps[2].Blocked != "" {
		t.Error("rollouts is not in the catalog, so its step (and only its) must say it is blocked")
	}
	if p.Hosts["web"] != "acme.acme.example" {
		t.Errorf("host %q", p.Hosts["web"])
	}
	repo := p.Steps[4].Repo
	ns := p.Steps[3].Namespace
	spec := ns.Project["spec"].(map[string]any)
	if ns.Namespace != "app-acme" || len(spec["clusterResourceWhitelist"].([]any)) != 0 || spec["destinations"].([]any)[0].(map[string]any)["namespace"] != "app-acme" {
		t.Errorf("namespace step %+v", ns)
	}
	if ns.QuotaPods != 2 || ns.QuotaMemory != "512Mi" {
		t.Errorf("quota %+v", ns)
	}
	if repo.Org != "yard" || repo.Name != "site" || repo.Starter != "starter" {
		t.Errorf("repo %+v", repo)
	}
	for _, f := range []string{"deploy/kustomization.yaml", "deploy/rollout.yaml", "deploy/service.yaml", "deploy/README.md"} {
		if repo.Files[f] == "" {
			t.Errorf("no %s in %v", f, keys(repo.Files))
		}
	}
	// Hatchyard owns the hosts: no Ingress in Git, none allowed by the
	// AppProject, and the README says how to add a domain.
	for f, body := range repo.Files {
		if strings.Contains(body, "kind: Ingress") {
			t.Errorf("%s holds an Ingress", f)
		}
	}
	if !strings.Contains(repo.Files["deploy/README.md"], "Domains page") {
		t.Error("the deploy README does not say how to add a domain")
	}
	for _, k := range spec["namespaceResourceWhitelist"].([]any) {
		if k.(map[string]any)["kind"] == "Ingress" {
			t.Error("the AppProject lets Git make an Ingress")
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
	for _, s := range []string{"image: registry.registry.svc.cluster.local:5000/yard/site", "runAsUser: 65532", "readOnlyRootFilesystem: true", "mountPath: /var/log/nginx", "previewService: acme-preview", "name: web-env",
		"ephemeral-storage: 1Gi", "sizeLimit: 256Mi", "livenessProbe:", "privileged: false", "runAsNonRoot: true", "drop:"} {
		if !strings.Contains(rf, s) {
			t.Errorf("rollout lacks %q:\n%s", s, rf)
		}
	}
	// A new install loads the part's own environment Secret, optional
	// (it starts before any variable is saved; Hatchyard never changes
	// it).
	if !regexp.MustCompile(`name: web-vars\n\s+optional: true\n`).MatchString(rf) || strings.Count(rf, "optional: true") != 2 {
		t.Errorf("rollout does not load web-vars as optional:\n%s", rf)
	}
	hs := p.Steps[6].Hosts
	if hs == nil || hs.Service != "acme" || hs.Namespace != "app-acme" || len(hs.Hosts) != 1 || hs.Hosts[0] != "acme.acme.example" ||
		!strings.Contains(hs.Ingresses, "host: acme.acme.example") || !strings.Contains(hs.Ingresses, "kind: Ingress") {
		t.Errorf("hosts step %+v", hs)
	}
	d := p.Steps[5].Deploy
	if d.App != "yard-site" || d.SourceRepo != "yard/site" || d.Project != "app-acme" || d.Path != "deploy" || d.Namespace != "app-acme" || d.RepoURL != "https://gitea.acme.example/yard/site.git" {
		t.Errorf("deploy %+v", d)
	}
	if b := p.Steps[7].Build; b.Repo != "yard/site" || b.App != "yard-site" {
		t.Errorf("build %+v", b)
	}
	if !strings.HasPrefix(p.Done, "Your website with a build is live at https://acme.acme.example.") || !strings.Contains(p.Done, "homepage") {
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
	if got := strings.Join(kinds(p), " "); got != "namespace repo components deploy hosts build" {
		t.Fatalf("steps %s", got)
	}
	cs := p.Steps[2].Components
	if cs.Namespace != "app-guests" || len(cs.Apps) != 1 || cs.Apps[0].App != "guests-d-db" || cs.Apps[0].Recipe != "postgres" || cs.Apps[0].Config["database"] != "app" {
		t.Fatalf("components %+v", cs)
	}
	env := cs.Env[0]
	if env.Secret != "web-env" || env.Env["DATABASE_URL"] != "${dep.db.url}" || env.Env["PUBLIC_URL"] != "https://guests.d.example" {
		t.Fatalf("env %+v", env)
	}
	// The names the plan sets are the part's reserved names.
	if got := strings.Join(tp.WiredEnvNames("web"), " "); !strings.Contains(got, "DATABASE_URL") || !strings.Contains(got, "PUBLIC_URL") {
		t.Fatalf("wired names %s", got)
	}
	if bc := tp.BuiltComponents(); len(bc) != 1 || bc[0].Name != "web" || tp.DeployDir("web") != "deploy" {
		t.Fatalf("built %+v dir %s", bc, tp.DeployDir("web"))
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
	src = strings.Replace(src, "[gitea, registry, argocd, rollouts]", "[gitea, registry, argocd]", 1)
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

func TestPlanRefusesReservedAndTakenNames(t *testing.T) {
	tp := shipped(t)["website"]
	base := templates.PlanInput{Domain: "acme.example", Catalog: catalog(t)}
	for _, name := range []string{"console", "gitea", "yard", "hatchyard-x", "www"} {
		in := base
		in.Name = name
		if _, err := tp.Plan(in); err == nil {
			t.Errorf("install name %s was accepted", name)
		}
	}
	in := base
	in.Name = "acme"
	in.Taken = templates.Taken{Apps: []string{"acme"}}
	if _, err := tp.Plan(in); err == nil {
		t.Error("an install over an existing app was accepted")
	}
	in.Taken = templates.Taken{ArgoApps: []string{"yard-site"}}
	if p, err := tp.Plan(in); err != nil || len(p.Notes) == 0 {
		t.Errorf("a taken application of the template's repository did not fall back to the install's own: %v", err)
	}
	in.Taken = templates.Taken{ArgoApps: []string{"yard-site", "yard-acme"}}
	if _, err := tp.Plan(in); err == nil {
		t.Error("an existing ArgoCD application was reused")
	}
	in.Taken = templates.Taken{Hosts: []string{"*.acme.example"}}
	if _, err := tp.Plan(in); err == nil {
		t.Error("a host under a served wildcard was accepted")
	}
	in.Domain = "bad domain"
	in.Taken = templates.Taken{}
	if _, err := tp.Plan(in); err == nil {
		t.Error("a bad domain was accepted")
	}
}

func TestSecondWebsiteInstallTakesItsOwnNames(t *testing.T) {
	tp := shipped(t)["website"]
	p, err := tp.Plan(templates.PlanInput{Name: "blog", Domain: "acme.example", Catalog: catalog(t),
		Taken: templates.Taken{Apps: []string{"acme"}, Repos: []string{"site"}, Hosts: []string{"www.acme.example", "acme.acme.example"}}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Hosts["web"] != "blog.acme.example" || len(p.Notes) != 1 {
		t.Fatalf("hosts %v notes %v", p.Hosts, p.Notes)
	}
	for _, s := range p.Steps {
		if s.Repo != nil && (s.Repo.Name != "blog" || !strings.Contains(s.Repo.Files["deploy/rollout.yaml"], "yard/blog")) {
			t.Errorf("repo %s", s.Repo.Name)
		}
	}
	if _, err := tp.Plan(templates.PlanInput{Name: "blog", Domain: "acme.example", Catalog: catalog(t),
		Taken: templates.Taken{Repos: []string{"site", "blog"}}}); err == nil {
		t.Error("a taken fallback repository was accepted")
	}
}

// A built component's public host is the install's name. A template may
// fix another label (expose.host); that belongs to the first install only,
// and a later one falls back to its own name.
func TestPlanHostIsTheInstallName(t *testing.T) {
	for _, c := range []struct {
		name, expose string
		taken        []string
		want         string
		notes        int
	}{
		{"default", "expose: { port: 3000 }", nil, "acme.acme.example", 0},
		{"fixed label", "expose: { port: 3000, host: store }", nil, "store.acme.example", 0},
		{"fixed label taken", "expose: { port: 3000, host: store }", []string{"store.acme.example"}, "acme.acme.example", 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			tp, vs := parse(t, strings.Replace(base, "expose: { port: 3000 }", c.expose, 1))
			if vs != nil {
				t.Fatal(vs)
			}
			p, err := tp.Plan(templates.PlanInput{Name: "acme", Domain: "acme.example", Catalog: catalog(t), Taken: templates.Taken{Hosts: c.taken}})
			if err != nil {
				t.Fatal(err)
			}
			if p.Hosts["web"] != c.want || len(p.Notes) != c.notes {
				t.Errorf("hosts %v notes %v", p.Hosts, p.Notes)
			}
		})
	}
}

// deploy/ takes what the install's AppProject lets ArgoCD create, and its
// kustomization; never an Ingress or a cluster-wide kind.
func TestDeployKindAllowed(t *testing.T) {
	for _, k := range [][2]string{{"apps/v1", "Deployment"}, {"argoproj.io/v1alpha1", "Rollout"}, {"v1", "Service"},
		{"v1", "ConfigMap"}, {"v1", "PersistentVolumeClaim"}, {"kustomize.config.k8s.io/v1beta1", "Kustomization"}} {
		if !templates.DeployKindAllowed(k[0], k[1]) {
			t.Errorf("%s %s refused", k[0], k[1])
		}
	}
	for _, k := range [][2]string{{"networking.k8s.io/v1", "Ingress"}, {"extensions/v1beta1", "Ingress"}, {"v1", "Secret"},
		{"rbac.authorization.k8s.io/v1", "ClusterRoleBinding"}, {"apps/v1", "Service"}, {"v1", "Deployment"}} {
		if templates.DeployKindAllowed(k[0], k[1]) {
			t.Errorf("%s %s allowed", k[0], k[1])
		}
	}
}

func TestPlanExtraHostsChecked(t *testing.T) {
	tp := shipped(t)["website"]
	in := templates.PlanInput{Name: "acme", Domain: "acme.example", Catalog: catalog(t), ExtraHosts: map[string][]string{"web": {"shop.acme.org"}}}
	p, err := tp.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range p.Steps {
		if s.Hosts != nil {
			found = strings.Contains(s.Hosts.Ingresses, "host: shop.acme.org") && strings.Contains(s.Hosts.Ingresses, "name: acme-2")
		}
	}
	if !found {
		t.Error("the extra host has no Ingress")
	}
	for _, bad := range []string{"localhost", "x.acme.example", "*.acme.org"} {
		in.ExtraHosts = map[string][]string{"web": {bad}}
		if _, err := tp.Plan(in); err == nil {
			t.Errorf("extra host %s accepted", bad)
		}
	}
	in.ExtraHosts = map[string][]string{"web": {"shop.acme.org"}}
	in.Taken = templates.Taken{Hosts: []string{"shop.acme.org"}}
	if _, err := tp.Plan(in); err == nil {
		t.Error("a served extra host was accepted")
	}
}

func TestLiteralDollarBraceStaysLiteral(t *testing.T) {
	src := strings.Replace(base, "  web.env.TITLE: ${input.title}\n", "  web.env.TITLE: ${input.title}\n  web.env.NOTE: \"show $${dep.db.password} and ${url.web}\"\n", 1)
	tp, vs := parse(t, src)
	if vs != nil {
		t.Fatal(vs)
	}
	p, err := tp.Plan(templates.PlanInput{Name: "shop", Domain: "x.example", Catalog: catalog(t), Vault: []string{"smtp"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Steps {
		if s.Components != nil {
			got := s.Components.Env[0].Env["NOTE"]
			if got != "show $${dep.db.password} and https://shop.x.example" {
				t.Fatalf("NOTE = %q", got)
			}
			refs, _ := templates.ParseRefs(got)
			if len(refs) != 0 {
				t.Fatalf("the literal became a reference: %v", refs)
			}
		}
	}
}

func TestVerifiedOnlyWhenShipped(t *testing.T) {
	_, vs := parse(t, base+"listing:\n  publisher: { name: Someone }\n  verified: true\n")
	if vs == nil || vs[0].Rule != templates.RuleListing {
		t.Fatalf("self-declared verified: %v", vs)
	}
	all, err := templates.LoadShipped(templatesfs.FS, catalog(t), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	if !all["website"].Verified() {
		t.Error("a shipped template is not verified")
	}
	// The same files loaded as anyone's template: not verified, and the
	// publisher name is refused.
	if _, err := templates.LoadAll(templatesfs.FS, catalog(t), recipes.BuiltinTypes); err == nil || !strings.Contains(err.Error(), "kept for the templates that ship") {
		t.Errorf("LoadAll took the shipped publisher: %v", err)
	}
}

func TestReservedPublisher(t *testing.T) {
	for _, n := range []string{"Hatch", "hatch work", "Hatch  Work", "hatch-work", "HatchWork", "Hatchyard", "HATCH YARD", " hatch_yard "} {
		if !templates.ReservedPublisher(n) {
			t.Errorf("%q is not reserved", n)
		}
	}
	for _, n := range []string{"Hatchery Labs", "Acme", "Thatch", "Hatch Works Inc"} {
		if templates.ReservedPublisher(n) {
			t.Errorf("%q is reserved", n)
		}
	}
	tpl := strings.Replace(base, "name: shop", "name: shop", 1) + "listing:\n  publisher: { name: Hatch-Work }\n"
	fsys := fstest.MapFS{"shop/template.yaml": {Data: []byte(tpl)}, "shop/starter/Dockerfile": {Data: []byte("FROM scratch\n")}}
	if _, err := templates.Load(fsys, "shop", recipes.BuiltinTypes); err == nil || !strings.Contains(err.Error(), "publisher") {
		t.Errorf("a local template named its publisher Hatch-Work: %v", err)
	}
}

func TestGitSourceMustBePublic(t *testing.T) {
	for _, git := range []string{"https://user:tok@github.com/a/b.git", "https://10.0.0.5/x.git", "https://localhost/x.git",
		"https://gitea.internal/x.git", "https://github.com/a/b.git?x=1", "http://github.com/a/b.git", "https://intranet/x.git", "https://github.com:8443/a.git"} {
		src := strings.Replace(base, "{ starter: starter }", "{ git: \""+git+"\", ref: "+strings.Repeat("a", 40)+" }", 1)
		if _, vs := parse(t, src); vs == nil {
			t.Errorf("%s accepted", git)
		}
	}
	src := strings.Replace(base, "{ starter: starter }", "{ git: https://github.com/a/b.git, ref: "+strings.Repeat("a", 40)+" }", 1)
	if _, vs := parse(t, src); vs != nil {
		t.Errorf("a public repository refused: %v", vs)
	}
}

func TestStarterDockerfilesPinned(t *testing.T) {
	tpl := strings.Replace(base, "name: shop", "name: shop", 1)
	fsys := fstest.MapFS{
		"shop/template.yaml":          {Data: []byte(tpl)},
		"shop/starter/Dockerfile":     {Data: []byte("FROM node:22 AS build\nRUN make\nFROM build\nFROM scratch\nFROM node AS node\n")},
		"shop/starter/api.Dockerfile": {Data: []byte("FROM ${BASE}\n")},
	}
	_, err := templates.Load(fsys, "shop", recipes.BuiltinTypes)
	var vs templates.Violations
	if !errors.As(err, &vs) || len(vs) != 3 || vs[0].Rule != templates.RuleBaseImage {
		t.Fatalf("%v", err)
	}
	fsys["shop/starter/Dockerfile"] = &fstest.MapFile{Data: []byte("FROM node:22@sha256:" + strings.Repeat("b", 64) + " AS build\nFROM build\n")}
	fsys["shop/starter/api.Dockerfile"] = &fstest.MapFile{Data: []byte("FROM --platform=linux/amd64 x/y:1@sha256:" + strings.Repeat("c", 64) + "\n")}
	if _, err := templates.Load(fsys, "shop", recipes.BuiltinTypes); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"website", "web-app-postgres"} {
		if _, err := templates.LoadShippedTemplate(templatesfs.FS, name, recipes.BuiltinTypes); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestInputCaps(t *testing.T) {
	_, vs := parse(t, strings.Replace(base, "title: Shop", "title: "+strings.Repeat("x", 81), 1))
	if vs == nil {
		t.Error("a long title passed")
	}
	_, vs = parse(t, base+strings.Repeat("#", templates.MaxFile))
	if vs == nil {
		t.Error("a huge file passed")
	}
	_, vs = parse(t, strings.Replace(base, "[gitea, builds, argocd, apps]", "[gitea, gitea, builds, argocd, apps]", 1))
	if vs == nil {
		t.Error("a duplicate tool group passed")
	}
}
