package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTemplateCheckShipped(t *testing.T) {
	for _, n := range []string{"website", "web-app-postgres"} {
		code, out, errs := runCLI("template", "check", n)
		if code != 0 || !strings.Contains(out, "is a valid template") {
			t.Errorf("%s: code %d\n%s%s", n, code, out, errs)
		}
	}
}

func TestTemplatePlanShipped(t *testing.T) {
	code, out, errs := runCLI("template", "plan", "website", "--name", "acme", "--domain", "acme.example", "--installed", "gitea")
	if code != 0 {
		t.Fatalf("code %d: %s%s", code, out, errs)
	}
	for _, want := range []string{"Create repository yard/site", "deploy/rollout.yaml", "Create the ArgoCD application for web (blue/green)", "Prepare namespace app-acme",
		"Your website with a build is live at https://www.acme.example", "The AI gets the gitea, jenkins, argocd, apps tools"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Install Gitea") {
		t.Error("gitea is installed; the plan must not install it again")
	}
}

func TestTemplateImportThenCheck(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "jobs")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join("..", "templates", "testdata", "compose", "redis-worker.yml"))
	if err != nil {
		t.Fatal(err)
	}
	compose := filepath.Join(dir, "docker-compose.yml")
	if err := os.WriteFile(compose, src, 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := runCLI("template", "import", "--offline", compose)
	if code != 0 {
		t.Fatalf("code %d: %s%s", code, out, errs)
	}
	for _, want := range []string{"template.yaml", "recipe.yaml", "What to look at:", "privileged", "Next: hatchyard template check"} {
		if !strings.Contains(out, want) {
			t.Errorf("import output lacks %q:\n%s", want, out)
		}
	}
	if code, _, _ := runCLI("template", "import", "--offline", compose); code == 0 {
		t.Error("a second import replaced template.yaml without --force")
	}
	code, out, _ = runCLI("template", "check", dir)
	if code != 1 || !strings.Contains(out, "worker/Dockerfile is named by a build but is not in the starter") {
		t.Errorf("check passed a build with no Dockerfile: code %d\n%s", code, out)
	}
	if err := os.MkdirAll(filepath.Join(dir, "worker"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "worker", "Dockerfile"), []byte("FROM python:3.13-slim\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ = runCLI("template", "check", dir)
	if code != 1 || !strings.Contains(out, "is not pinned by digest") {
		t.Errorf("check passed an unpinned base image: code %d\n%s", code, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "worker", "Dockerfile"), []byte("FROM python:3.13-slim@sha256:"+strings.Repeat("a", 64)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ = runCLI("template", "check", dir)
	if code != 1 || !strings.Contains(out, "TODO-pin-digest") || !strings.Contains(out, "TODO-https-homepage") {
		t.Errorf("check passed a draft with TODOs: code %d\n%s", code, out)
	}
}

func TestTemplateCheckRefusesShadowAndSecrets(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shop")
	src, err := os.ReadFile(filepath.Join("..", "..", "templates", "web-app-postgres", "template.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	tpl := strings.Replace(string(src), "name: web-app-postgres", "name: shop", 1)
	tpl = strings.Replace(tpl, "starter: starter", "starter: .", 1)
	tpl = strings.Replace(tpl, "name: Hatch Work", "name: Shop Co", 1)
	icon, err := os.ReadFile(filepath.Join("..", "..", "templates", "web-app-postgres", "icon.svg"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"template.yaml":                tpl,
		"icon.svg":                     string(icon),
		"Dockerfile":                   "FROM x/y:1@sha256:" + strings.Repeat("a", 64) + "\n",
		"recipes/postgres/recipe.yaml": "recipe: 1\nname: postgres\n",
		"recipes/mq/recipe.yaml":       "recipe: 1\nname: mq\nrun:\n  env:\n    RABBITMQ_ERLANG_COOKIE: cookievalue123\n  args: [server, --password, hunter22]\n",
	}
	for f, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	code, out, _ := runCLI("template", "check", dir)
	for _, want := range []string{"recipe-shadow: postgres is a built-in recipe", "recipes/mq/recipe.yaml:5: secret-literal", "recipes/mq/recipe.yaml:6: secret-literal"} {
		if code != 1 || !strings.Contains(out, want) {
			t.Errorf("check output lacks %q (code %d):\n%s", want, code, out)
		}
	}
}
