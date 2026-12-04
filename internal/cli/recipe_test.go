package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runCLI(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Run(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestRecipeCheckShipped(t *testing.T) {
	for _, n := range []string{"uptime-kuma", "open-webui", "postgres"} {
		code, out, errs := runCLI("recipe", "check", filepath.Join("..", "..", "recipes", n))
		if code != 0 || !strings.Contains(out, "is a valid recipe") {
			t.Errorf("%s: code %d\n%s%s", n, code, out, errs)
		}
	}
}

func TestRecipeCheckViolations(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "demo")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(filepath.Join("..", "..", "recipes", "postgres", "recipe.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "recipe.yaml"), src, 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ := runCLI("recipe", "check", dir)
	if code != 1 || !strings.Contains(out, "demo/recipe.yaml:2: name-matches-folder:") {
		t.Errorf("code %d, out:\n%s", code, out)
	}
}

func TestRecipeRender(t *testing.T) {
	code, out, errs := runCLI("recipe", "render", filepath.Join("..", "..", "recipes", "open-webui"),
		"--name", "chat", "--domain", "yard.example.com", "--size", "small", "--set", "enable_signup=true",
		"--node-ip", "203.0.113.7", "--node-ip", "2001:db8::7")
	if code != 0 {
		t.Fatalf("code %d: %s", code, errs)
	}
	for _, want := range []string{
		"kind: Deployment", "host: chat.yard.example.com", "OPENAI_API_KEY: <openai.api_key key>",
		"DATABASE_URL: <postgres url>", "ENABLE_SIGNUP: \"true\"", "kind: NetworkPolicy",
		"Installed with it, as their own apps: postgres (as db)",
		"- 203.0.113.7/32", "- 2001:db8::7/128", "kind: Namespace",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("render output lacks %q", want)
		}
	}
	code, _, errs = runCLI("recipe", "render", filepath.Join("..", "..", "recipes", "open-webui"), "--set", "enable_signup=maybe")
	if code != 1 || !strings.Contains(errs, "not true or false") {
		t.Errorf("bad --set: code %d, %s", code, errs)
	}
}
