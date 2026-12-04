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
	notesHave(t, out, "POSTGRES_PASSWORD is not copied", "catalog recipe postgres", "DJANGO_SECRET_KEY holds a secret. Its compose value was not copied", "ALLOWED_HOSTS is an input now")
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
	for _, s := range []string{"recipe: redis", "worker.env.REDIS_URL: redis://${dep.redis.host}:6379/0", "worker.env.QUEUES: ${input.queues}", "dockerfile: worker/Dockerfile"} {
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
			if s.Repo.Files["deploy/deployment.yaml"] == "" || strings.Contains(s.Repo.Files["deploy/kustomization.yaml"], "ingress") {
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

// TestImportNeverCopiesSecrets runs the review's compose file: passwords
// with "$$", a DSN key, a base64 key under a plain name, a bearer header,
// an Erlang cookie, and passwords on command lines and health checks.
func TestImportNeverCopiesSecrets(t *testing.T) {
	out := importFile(t, "secrets.yml", nil)
	all := string(out.Template)
	for _, r := range out.Recipes {
		all += string(r)
	}
	for _, secret := range []string{"pa$word", "pa$$word", "0123456789abcdef0123456789abcdef", "Zm9vYmFy", "Bearer", "abc.def.ghi",
		"cookievalue123", "s3cr3tpw", "guest", "hello-world"} {
		if strings.Contains(all, secret) {
			t.Errorf("%q reached the draft", secret)
		}
	}
	for _, s := range []string{
		"app.env.AMQP_URL: amqp://${input.amqp_url_user}:${input.amqp_url_password}@${dep.rabbit.host}:5672/",
		"app.env.REDIS_URL: redis://:${input.redis_url_password}@${dep.cache.host}:6379/0",
		"app.env.CACHE_HOST: ${dep.cache.host}",
		"app.env.WORKERS: \"4\"", "app.env.NODE_ENV: production",
		"app.env.SENTRY: ${input.sentry}", "app.env.JWT_SIGNING: ${input.jwt_signing}", "app.env.AUTH: ${input.auth}",
	} {
		if !strings.Contains(all, s) {
			t.Errorf("draft lacks %q", s)
		}
	}
	if !strings.Contains(string(out.Recipes["cache"]), "--requirepass, TODO-value-removed") || !strings.Contains(string(out.Recipes["cache"]), "- TODO-value-removed") {
		t.Errorf("the redis password on the command line or health check was not removed:\n%s", out.Recipes["cache"])
	}
	tp, err := templates.Parse("draft/template.yaml", out.Template, recipes.BuiltinTypes)
	if err != nil {
		t.Fatalf("the draft does not validate:\n%v", err)
	}
	if !tp.Inputs["amqp_url_password"].Secret || !tp.Inputs["sentry"].Secret || !tp.Inputs["jwt_signing"].Secret || !tp.Inputs["auth"].Secret {
		t.Errorf("secret inputs not marked secret: %+v", tp.Inputs)
	}
	notesHave(t, out, "with a login in it", "TODO-value-removed", "RABBITMQ_ERLANG_COOKIE holds a secret", "GREETING is an input now")
}

// TestImportCommandLines runs the re-review's command lines: only plainly
// safe words are copied, and check finds every password on its own too.
func TestImportCommandLines(t *testing.T) {
	out := importFile(t, "cmdline.yml", nil)
	all := string(out.Template)
	for _, r := range out.Recipes {
		all += string(r)
	}
	for _, secret := range []string{"myRootPW9", "hunter22", "mailPW55", "cliPW88", "hcPW777", "hdrKey123", "hunter2hunter2", "ZZZsecretZZZ", "entryPW123", "inlinePW3", "-uroot", "64M"} {
		if strings.Contains(all, secret) {
			t.Errorf("%q reached the draft", secret)
		}
	}
	for name, want := range map[string][]string{
		"db":  {"--innodb-buffer-pool-size=TODO-value-removed", "mysqladmin ping -h localhost TODO-value-removed TODO-value-removed"},
		"api": {"args: [./api, --db-password, TODO-value-removed, --smtp-pass=TODO-value-removed, -u, TODO-value-removed, serve]", "- curl", "- -f", "http://localhost:8080/h"},
		"web": {"curl -u TODO-value-removed http://localhost:8080/health", "--port 8080", "--password=TODO-value-removed"},
		"w":   {"TODO-value-removed psql -h TODO-value-removed"},
	} {
		for _, s := range want {
			if !strings.Contains(string(out.Recipes[name]), s) {
				t.Errorf("recipe %s lacks %q:\n%s", name, s, out.Recipes[name])
			}
		}
	}
	// The check, independently of the importer, on the same shapes.
	for _, line := range []string{
		"args: [./api, --db-password, hunter22]",
		"args: [./api, --smtp-pass=mailPW55]",
		"args: [curl, -u, 'admin:hcPW777', http://localhost/h]",
		"args: [mysqladmin, ping, -pmyRootPW9]",
		"exec: [sh, -c, 'mysqladmin ping -h localhost -uroot -pmyRootPW9']",
		"exec: [sh, -c, 'curl -u admin:hcPW777 http://localhost:8080/health']",
		"args: [x, --session-cookie, c00kieVal]",
		"args: [x, --auth-key=abc]",
		"args: [x, --url, 'https://u:pw@example.com/']",
	} {
		if len(templates.ScanSecrets([]byte(line+"\n"))) == 0 {
			t.Errorf("check misses %s", line)
		}
	}
	for _, line := range []string{
		"args: [redis-server, --requirepass, '${config.password}', --port, '6379']",
		"args: [mysqladmin, ping, '-p${config.password}']",
		"args: [x, --token=TODO-value-removed]",
		"args: [nginx, -g, 'daemon off;']",
		"args: [x, -u, '${input.user}:${input.password}']",
		"args: [x, --cookie-secure, 'true']",
	} {
		if got := templates.ScanSecrets([]byte(line + "\n")); len(got) > 0 {
			t.Errorf("check flags %s: %+v", line, got)
		}
	}
}

// TestShippedFilesScanClean makes sure the command-line check has no false
// alarms on the recipes and templates that ship.
func TestShippedFilesScanClean(t *testing.T) {
	for _, dir := range []string{"../../recipes", "../../templates"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			for _, f := range []string{"recipe.yaml", "template.yaml"} {
				data, err := os.ReadFile(dir + "/" + e.Name() + "/" + f)
				if err != nil {
					continue
				}
				if got := templates.ScanSecrets(data); len(got) > 0 {
					t.Errorf("%s/%s/%s: %+v", dir, e.Name(), f, got)
				}
			}
		}
	}
}

func TestImportLocalRecipeNeverShadowsCatalog(t *testing.T) {
	compose := []byte("services:\n  postgres:\n    image: bitnami/postgresql:16\n")
	out, err := templates.Import(context.Background(), templates.ImportInput{Name: "d", File: "c.yml", Compose: compose, Catalog: catalog(t)})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out.Recipes["postgres"]; ok {
		t.Fatal("the draft replaces the catalog's postgres")
	}
	if out.Recipes["postgres-local"] == nil || !strings.Contains(string(out.Template), "recipe: postgres-local") {
		t.Fatalf("recipes %v\n%s", keysB(out.Recipes), out.Template)
	}
}

func keysB(m map[string][]byte) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestScanSecrets(t *testing.T) {
	src := `run:
  env:
    RABBITMQ_ERLANG_COOKIE: cookievalue123
    JWT: Zm9vYmFyYmF6cXV4cXV1eDEyMzQ1Njc4OTBhYmNkZWY=
    DSN: https://0123456789abcdef@o1.ingest.sentry.io/1
    MODE: production
    PASSWORD_REF: ${secret.password}
  args: [redis-server, --requirepass, hunter22, --port, "6379"]
health:
  exec: [mysqladmin, --password=topsecret, ping]
needs:
  - { type: smtp, env: { SMTP_PASSWORD: password } }
source:
  image: docker.io/library/redis:7@sha256:` + strings.Repeat("a", 64) + `
`
	got := templates.ScanSecrets([]byte(src))
	lines := map[int]bool{}
	for _, f := range got {
		lines[f.Line] = true
	}
	for _, l := range []int{3, 4, 5, 8, 10} {
		if !lines[l] {
			t.Errorf("line %d not flagged: %+v", l, got)
		}
	}
	for _, l := range []int{6, 7, 12, 14} {
		if lines[l] {
			t.Errorf("line %d flagged: %+v", l, got)
		}
	}
}

func TestRegistryRefusesPrivateAndUnknownHosts(t *testing.T) {
	for _, img := range []string{"localhost:5000/x", "10.0.0.5/x:1", "169.254.169.254/x", "registry.corp.internal/x:1", "[::1]:5000/x"} {
		if _, err := (templates.Registry{}).Resolve(context.Background(), img); err == nil || !strings.Contains(err.Error(), "not a public registry") {
			t.Errorf("%s: %v", img, err)
		}
	}
	if _, err := (templates.Registry{}).Resolve(context.Background(), "ghcr.io/../../x:1"); err == nil {
		t.Error("a path-escaping repository resolved")
	}
}

func TestRegistryRefusesForeignRealmAndRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/library/a/manifests/1":
			w.Header().Set("Www-Authenticate", `Bearer realm="https://metadata.internal/token",service="x"`)
			w.WriteHeader(http.StatusUnauthorized)
		case "/v2/library/b/manifests/1":
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
		}
	}))
	defer srv.Close()
	reg := templates.Registry{Client: srv.Client(), Base: func(string) string { return srv.URL }}
	if _, err := reg.Resolve(context.Background(), "a:1"); err == nil || !strings.Contains(err.Error(), "does not ask") {
		t.Errorf("foreign realm: %v", err)
	}
	if _, err := reg.Resolve(context.Background(), "b:1"); err == nil {
		t.Error("a redirect was followed")
	}
}
