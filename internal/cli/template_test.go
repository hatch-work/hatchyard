package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTemplateCheckShipped(t *testing.T) {
	for _, n := range []string{"website", "web-app-postgres"} {
		code, out, errs := runCLI("template", "check", filepath.Join("..", "..", "templates", n))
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
	for _, want := range []string{"Create repository yard/site", "deploy/rollout.yaml", "Deploy web with ArgoCD (blue/green)",
		"Your website is live at https://www.acme.example", "The AI gets the gitea, jenkins, argocd, apps tools"} {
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
	if code != 1 || !strings.Contains(out, "TODO-pin-digest") || !strings.Contains(out, "TODO-https-homepage") {
		t.Errorf("check passed a draft with TODOs: code %d\n%s", code, out)
	}
}
