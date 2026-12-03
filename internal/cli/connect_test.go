package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// A small Swagger 2.0 document, the shape Gitea publishes.
const swaggerDoc = `{
  "swagger": "2.0", "info": {"title": "t", "version": "1"}, "basePath": "/api/v1",
  "paths": {
    "/repos/{owner}/{repo}": {"get": {"operationId": "repoGet", "summary": "Get a repository",
      "parameters": [{"name": "owner", "in": "path", "required": true, "type": "string"}, {"name": "repo", "in": "path", "required": true, "type": "string"}],
      "responses": {"200": {"description": "ok"}}}},
    "/orgs/{org}/repos": {"post": {"operationId": "createOrgRepo", "summary": "Create a repository in an organization",
      "parameters": [{"name": "org", "in": "path", "required": true, "type": "string"},
        {"name": "body", "in": "body", "schema": {"type": "object", "properties": {"name": {"type": "string"}, "private": {"type": "boolean"}}, "required": ["name"]}}],
      "responses": {"201": {"description": "created"}}}},
    "/user": {"get": {"operationId": "userGetCurrent", "summary": "Who am I", "responses": {"200": {"description": "ok"}}}}
  }
}`

func specServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/swagger.v1.json" {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(swaggerDoc))
			return
		}
		w.WriteHeader(404)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestConnectRegistersAnOpenAPIToolAsABundle(t *testing.T) {
	g := cliHarness(t)
	spec := specServer(t)
	code, out, errOut := run(t, "connect", "gitea", "--openapi", spec.URL+"/swagger.v1.json", "--base", spec.URL+"/api/v1",
		"--auth-header", "Authorization", "--auth-prefix", "token ", "--secret", "api-token",
		"--include", "repoGet,createOrgRepo,userGetCurrent", "--scope", "read=repoGet,userGetCurrent", "--scope", "write=createOrgRepo")
	if code != 0 {
		t.Fatalf("connect: exit %d, %s", code, errOut)
	}
	for _, want := range []string{"gitea.repo_get", "gitea.create_org_repo", "gitea.user_get_current", "read", "write", "3 tools"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q: %s", want, out)
		}
	}
	tool, ok := g.Tool("gitea.create_org_repo")
	if !ok || !strings.Contains(string(tool.Upstream), `"kind":"openapi"`) || !strings.Contains(string(tool.Upstream), `"secret":"api-token"`) || !strings.Contains(string(tool.Upstream), spec.URL+"/api/v1") {
		t.Fatalf("upstream = %s", tool.Upstream)
	}
	bs := g.Bundles()
	var gitea *struct{ scopes map[string][]string }
	for _, b := range bs {
		if b.Name == "gitea" {
			gitea = &struct{ scopes map[string][]string }{b.Scopes}
		}
	}
	if gitea == nil || len(gitea.scopes["read"]) != 2 || len(gitea.scopes["write"]) != 1 || gitea.scopes["write"][0] != "gitea.create_org_repo" {
		t.Fatalf("scopes = %+v", gitea)
	}
	// A key can now be granted the new scopes.
	if code, _, errOut := run(t, "keys", "create", "--name", "claude", "--grant", "gitea:read,write"); code != 0 {
		t.Fatalf("keys create after connect: %s", errOut)
	}
}

func TestConnectDefaultsScopesByMethodAndNamesBadIncludes(t *testing.T) {
	g := cliHarness(t)
	spec := specServer(t)
	code, out, _ := run(t, "connect", "gitea", "--openapi", spec.URL+"/swagger.v1.json", "--base", spec.URL+"/api/v1", "--include", "repoGet,createOrgRepo")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, b := range g.Bundles() {
		if b.Name == "gitea" {
			if len(b.Scopes["read"]) != 1 || b.Scopes["read"][0] != "gitea.repo_get" || len(b.Scopes["write"]) != 1 {
				t.Fatalf("default scopes = %v", b.Scopes)
			}
		}
	}
	code, _, errOut := run(t, "connect", "gitea", "--openapi", spec.URL+"/swagger.v1.json", "--base", spec.URL+"/api/v1", "--include", "repoGet,noSuchOp")
	if code != 1 || !strings.Contains(errOut, "noSuchOp") {
		t.Fatalf("bad include: exit %d, %q", code, errOut)
	}
	code, _, errOut = run(t, "connect", "Gitea", "--openapi", spec.URL+"/swagger.v1.json", "--base", spec.URL+"/api/v1", "--include", "repoGet")
	if code != 1 || !strings.Contains(errOut, "name") {
		t.Fatalf("bad name: exit %d, %q", code, errOut)
	}
	code, _, errOut = run(t, "connect", "gitea", "--include", "repoGet")
	if code != 2 || !strings.Contains(errOut, "--openapi") {
		t.Fatalf("missing flags: exit %d, %q", code, errOut)
	}
}

func TestSecretsSetReadsStdinAndDelete(t *testing.T) {
	g := cliHarness(t)
	spec := specServer(t)
	run(t, "connect", "gitea", "--openapi", spec.URL+"/swagger.v1.json", "--base", spec.URL+"/api/v1", "--include", "repoGet")
	old := Stdin
	Stdin = strings.NewReader("tok-from-stdin\n")
	t.Cleanup(func() { Stdin = old })
	code, out, errOut := run(t, "secrets", "set", "gitea", "api-token")
	if code != 0 || strings.Contains(out, "tok-from-stdin") || strings.Contains(errOut, "tok-from-stdin") {
		t.Fatalf("set: exit %d out=%q err=%q", code, out, errOut)
	}
	if !strings.Contains(out, "stored") {
		t.Fatalf("set output = %q", out)
	}
	ctx := context.Background()
	operator, _, _ := g.CreateKey(ctx, "ops2", []string{"operator"})
	c := client.New(gatewayURLFromEnv(t), operator)
	v, err := c.GetSecret(ctx, "gitea", "api-token")
	if err != nil || string(v) != "tok-from-stdin" {
		t.Fatalf("stored value = %q %v", v, err)
	}
	Stdin = strings.NewReader("\n")
	if code, _, errOut := run(t, "secrets", "set", "gitea", "api-token"); code != 1 || !strings.Contains(errOut, "empty") {
		t.Fatalf("empty value: exit %d %q", code, errOut)
	}
	if code, _, _ := run(t, "secrets", "delete", "gitea", "api-token"); code != 0 {
		t.Fatal("delete failed")
	}
	if _, err := c.GetSecret(ctx, "gitea", "api-token"); err == nil {
		t.Fatal("secret survived delete")
	}
	if code, _, errOut := run(t, "secrets", "frob"); code != 2 || !strings.Contains(errOut, "set or delete") {
		t.Fatalf("bad subcommand: %d %q", code, errOut)
	}
}

func gatewayURLFromEnv(t *testing.T) string {
	t.Helper()
	u := os.Getenv("HATCHYARD_GATEWAY")
	if u == "" {
		t.Fatal("HATCHYARD_GATEWAY not set by the harness")
	}
	return u
}
