package templates_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
)

func importFile(t *testing.T, name string, resolve func(context.Context, string) (string, error)) *templates.Imported {
	t.Helper()
	data, err := os.ReadFile("testdata/compose/" + name)
	if err != nil {
		t.Fatal(err)
	}
	out, err := templates.Import(context.Background(), templates.ImportInput{Name: "draft", File: name, Compose: data, Catalog: catalog(t), Resolve: resolve})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("template.yaml:\n%s", out.Template)
	for n, r := range out.Recipes {
		t.Logf("recipes/%s/recipe.yaml:\n%s", n, r)
	}
	t.Logf("notes:\n%s", strings.Join(out.Notes, "\n"))
	return out
}

func notesHave(t *testing.T, out *templates.Imported, subs ...string) {
	t.Helper()
	all := strings.Join(out.Notes, "\n")
	for _, s := range subs {
		if !strings.Contains(all, s) {
			t.Errorf("no note says %q:\n%s", s, all)
		}
	}
}

// draftCatalog is the catalog plus the drafted recipes that validate.
func draftCatalog(t *testing.T, out *templates.Imported) map[string]*recipes.Recipe {
	cat := catalog(t)
	for n, data := range out.Recipes {
		r, err := recipes.Parse(n+"/recipe.yaml", data, recipes.BuiltinTypes)
		if err == nil {
			cat[n] = r
		}
	}
	return cat
}

func TestImportWebPostgres(t *testing.T) {
	out := importFile(t, "web-postgres.yml", nil)
	src := string(out.Template)
	for _, s := range []string{"recipe: postgres", "build: {from: source, dockerfile: Dockerfile, context: .}", "port: 8000",
		"web.env.DATABASE_URL: ${dep.db.url}", "web.env.DJANGO_SECRET_KEY: ${input.django_secret_key}", "type: openai.api_key",
		"path: /health/", "starter: .", "database: app"} {
		if !strings.Contains(src, s) {
			t.Errorf("template lacks %q", s)
		}
	}
	for _, secret := range []string{"s3cretpw", "django-insecure"} {
		if strings.Contains(src, secret) {
			t.Errorf("the literal secret %q was copied", secret)
		}
	}
	if len(out.Recipes) != 0 {
		t.Errorf("postgres is in the catalog; no recipe should be drafted: %v", out.Recipes)
	}
	notesHave(t, out, "POSTGRES_PASSWORD is not copied", "catalog recipe postgres", "DJANGO_SECRET_KEY had a value")
	tp, err := templates.Parse("draft/template.yaml", out.Template, recipes.BuiltinTypes)
	if err != nil {
		t.Fatalf("the draft does not validate:\n%v", err)
	}
	if vs := templates.CheckCatalog(tp, catalog(t)); len(vs) > 0 {
		t.Fatal(vs)
	}
}

func TestImportNodeBuild(t *testing.T) {
	out := importFile(t, "node-build.yml", nil)
	src := string(out.Template)
	for _, s := range []string{"context: app", "dockerfile: app/Dockerfile", "port: 3000", "app.env.PORT: ${input.port}", "default: \"3000\"",
		"app.env.SESSION_SECRET: ${input.session_secret}", "app.env.STRIPE_API_KEY: ${input.stripe_api_key}", "type: smtp", "SMTP_PASSWORD: password"} {
		if !strings.Contains(src, s) {
			t.Errorf("template lacks %q", s)
		}
	}
	for _, secret := range []string{"keyboard-cat", "sk_test_"} {
		if strings.Contains(src, secret) {
			t.Errorf("the literal secret %q was copied", secret)
		}
	}
	notesHave(t, out, "build args", "only 3000 is public", "./uploads", "user \"node\"", "env_file", "read the host's environment")
	if _, err := templates.Parse("draft/template.yaml", out.Template, recipes.BuiltinTypes); err != nil {
		t.Fatalf("the draft does not validate:\n%v", err)
	}
}

func TestImportRedisWorker(t *testing.T) {
	pinned := "docker.io/library/redis:7.4-alpine@sha256:" + strings.Repeat("a", 64)
	out := importFile(t, "redis-worker.yml", func(_ context.Context, image string) (string, error) {
		if image != "redis:7.4-alpine" {
			t.Errorf("resolve %q", image)
		}
		return pinned, nil
	})
	src := string(out.Template)
	for _, s := range []string{"recipe: redis", "worker.env.REDIS_URL: redis://${dep.redis.host}:6379/0", "worker.env.QUEUES: default,mail", "dockerfile: worker/Dockerfile"} {
		if !strings.Contains(src, s) {
			t.Errorf("template lacks %q", s)
		}
	}
	if strings.Contains(src, "expose") {
		t.Error("the worker publishes no port; it must have no expose")
	}
	r := string(out.Recipes["redis"])
	for _, s := range []string{"image: " + pinned, "user: 999", "path: /data", "strategy: recreate", "- redis-cli", "port: \"6379\"", "args: [redis-server, --appendonly, \"yes\"]"} {
		if !strings.Contains(r, s) {
			t.Errorf("recipe lacks %q", s)
		}
	}
	notesHave(t, out, "privileged", "background worker")
	// The drafted recipe still has TODOs (homepage, licence); the recipe
	// validator refuses the homepage until it is filled.
	if _, err := recipes.Parse("redis/recipe.yaml", out.Recipes["redis"], recipes.BuiltinTypes); err == nil {
		t.Error("a recipe with TODO-https-homepage validated")
	}
	filled := strings.Replace(r, "TODO-https-homepage", "https://redis.io", 1)
	filled = strings.Replace(filled, "TODO-spdx-licence", "BSD-3-Clause", 1)
	rr, err := recipes.Parse("redis/recipe.yaml", []byte(filled), recipes.BuiltinTypes)
	if err != nil {
		t.Fatalf("the filled recipe does not validate:\n%v", err)
	}
	tp, err := templates.Parse("draft/template.yaml", out.Template, recipes.BuiltinTypes)
	if err != nil {
		t.Fatalf("the draft does not validate:\n%v", err)
	}
	cat := catalog(t)
	cat["redis"] = rr
	if vs := templates.CheckCatalog(tp, cat); len(vs) > 0 {
		t.Fatal(vs)
	}
	p, err := tp.Plan(templates.PlanInput{Name: "jobs", Domain: "x.example", Catalog: cat})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Steps {
		if s.Repo != nil {
			if s.Repo.Files["deploy/deployment.yaml"] == "" || s.Repo.Files["deploy/ingress.yaml"] != "" {
				t.Errorf("worker files %v", keys(s.Repo.Files))
			}
		}
	}
}

func TestImportUnpinnedIsRefused(t *testing.T) {
	out := importFile(t, "redis-worker.yml", func(context.Context, string) (string, error) { return "", errors.New("offline") })
	if !strings.Contains(string(out.Recipes["redis"]), "TODO-pin-digest redis:7.4-alpine") {
		t.Fatal("no TODO marker for the digest")
	}
	notesHave(t, out, "could not be pinned", "pin redis:7.4-alpine by digest")
	filled := strings.Replace(string(out.Recipes["redis"]), "TODO-https-homepage", "https://redis.io", 1)
	_, err := recipes.Parse("redis/recipe.yaml", []byte(filled), recipes.BuiltinTypes)
	var vs recipes.Violations
	if !errors.As(err, &vs) {
		t.Fatalf("an unpinned image validated: %v", err)
	}
}

func TestRegistryResolve(t *testing.T) {
	digest := "sha256:" + strings.Repeat("b", 64)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			if r.URL.Query().Get("scope") != "repository:library/postgres:pull" {
				t.Errorf("scope %q", r.URL.RawQuery)
			}
			w.Write([]byte(`{"token":"t0k"}`))
		case "/v2/library/postgres/manifests/16":
			if r.Header.Get("Authorization") != "Bearer t0k" {
				w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="registry.docker.io"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if !strings.Contains(r.Header.Get("Accept"), "image.index") {
				t.Error("no index in Accept")
			}
			w.Header().Set("Docker-Content-Digest", digest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	reg := templates.Registry{Client: srv.Client(), Base: func(string) string { return srv.URL }}
	got, err := reg.Resolve(context.Background(), "postgres:16")
	if err != nil {
		t.Fatal(err)
	}
	if got != "docker.io/library/postgres:16@"+digest {
		t.Fatalf("got %s", got)
	}
	if _, err := reg.Resolve(context.Background(), "postgres:15"); err == nil {
		t.Fatal("a missing tag resolved")
	}
}

func TestSplitImage(t *testing.T) {
	for in, want := range map[string][3]string{
		"postgres":                      {"docker.io", "library/postgres", "latest"},
		"bitnami/redis:7":               {"docker.io", "bitnami/redis", "7"},
		"ghcr.io/acme/app:1.2":          {"ghcr.io", "acme/app", "1.2"},
		"localhost:5000/x/y":            {"localhost:5000", "x/y", "latest"},
		"quay.io/a/b:2@sha256:" + "abc": {"quay.io", "a/b", "2"},
	} {
		h, r, tg := templates.SplitImage(in)
		if [3]string{h, r, tg} != want {
			t.Errorf("%s: %s %s %s", in, h, r, tg)
		}
	}
}
