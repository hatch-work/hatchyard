package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/catalog/bump"
	"github.com/hatch-work/hatchyard/internal/templates"
)

const bumpRecipe = `recipe: 1
name: demo
version: "1.0.0"
revision: 3
title: Demo
summary: A demo app.
homepage: https://example.com
license: MIT
source:
  image: docker.io/example/demo:1.0.0@sha256:%s
run:
  user: 1000
  ports:
    - { name: http, port: 8080, public: true }
sizes:
  small: { cpu: 250m, memory: 256Mi, storage: 1Gi }
health:
  http: { port: http, path: / }
tools: none
update:
  watch: github-releases
  repo: example/demo
  tag: '^v(\d+\.\d+\.\d+)$'
`

// bumpFixture writes a catalog with one recipe and points the bot at a
// fake GitHub and registry on 127.0.0.1. digests maps tag -> digest hex.
func bumpFixture(t *testing.T, released time.Duration, digests map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "recipes", "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "recipes", "demo", "recipe.yaml"), fmt.Appendf(nil, bumpRecipe, strings.Repeat("a", 64)), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/example/demo/releases":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"tag_name": "v1.1.0", "published_at": time.Now().Add(-released).UTC().Format(time.RFC3339),
				"html_url": "https://github.com/example/demo/releases/tag/v1.1.0",
			}})
		case strings.HasPrefix(r.URL.Path, "/v2/example/demo/manifests/"):
			d, ok := digests[strings.TrimPrefix(r.URL.Path, "/v2/example/demo/manifests/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Docker-Content-Digest", "sha256:"+d)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := catalogBumpOptions
	catalogBumpOptions = func(o bump.Options) bump.Options {
		o.Registry = templates.Registry{Client: srv.Client(), Base: func(string) string { return srv.URL }}
		o.GitHub = bump.GitHub{Client: srv.Client(), Base: srv.URL}
		return o
	}
	t.Cleanup(func() { catalogBumpOptions = old })
	return dir
}

func TestCatalogBumpDryRunThenWrite(t *testing.T) {
	dir := bumpFixture(t, 10*24*time.Hour, map[string]string{"1.0.0": strings.Repeat("a", 64), "1.1.0": strings.Repeat("b", 64)})
	file := filepath.Join(dir, "recipes", "demo", "recipe.yaml")
	before, _ := os.ReadFile(file)

	code, out, errOut := run(t, "catalog", "bump", "--dir", dir, "--dry-run")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	for _, want := range []string{
		"demo (app): would update from 1.0.0 to 1.1.0, revision 1.",
		"Released ",
		"https://github.com/example/demo/releases/tag/v1.1.0",
		"recipes/demo/recipe.yaml: docker.io/example/demo 1.0.0@sha256:aaaaaaaaaaaa -> 1.1.0@sha256:bbbbbbbbbbbb",
		"1 would be updated. Cooling-off: 7 days (2 days for a security fix).",
		"(10 days old): https://github.com/example/demo/releases/tag/v1.1.0.",
		"Cooling-off for this entry: 7 days.",
		"Nothing was written (--dry-run).",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if after, _ := os.ReadFile(file); string(after) != string(before) {
		t.Fatal("--dry-run changed the recipe")
	}

	code, out, _ = run(t, "catalog", "bump", "--dir", dir, "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	var rs []bump.Result
	if err := json.Unmarshal([]byte(out), &rs); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if len(rs) != 1 || rs[0].Name != "demo" || rs[0].Status != bump.StatusUpdated || rs[0].ToVersion != "1.1.0" || rs[0].Files[0] != "recipes/demo/recipe.yaml" {
		t.Fatalf("results %+v", rs)
	}
	after, _ := os.ReadFile(file)
	if !strings.Contains(string(after), "demo:1.1.0@sha256:"+strings.Repeat("b", 64)) || !strings.Contains(string(after), "revision: 1\n") {
		t.Errorf("recipe not bumped:\n%s", after)
	}
}

func TestCatalogBumpWaitsThenOverride(t *testing.T) {
	dir := bumpFixture(t, time.Hour, map[string]string{"1.0.0": strings.Repeat("a", 64), "1.1.0": strings.Repeat("b", 64)})
	code, out, _ := run(t, "catalog", "bump", "--dir", dir, "--dry-run")
	if code != 0 || !strings.Contains(out, "demo (app): stays at 1.0.0 for now.") || !strings.Contains(out, "1.1.0 came out on") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	code, out, _ = run(t, "catalog", "bump", "--dir", dir, "--dry-run", "--cooling-off", "0")
	if code != 0 || !strings.Contains(out, "would update from 1.0.0 to 1.1.0") || !strings.Contains(out, "Cooling-off: none.") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestCatalogBumpSwapExitsOne(t *testing.T) {
	dir := bumpFixture(t, time.Hour, map[string]string{"1.0.0": strings.Repeat("c", 64)})
	code, out, _ := run(t, "catalog", "bump", "--dir", dir)
	if code != 1 || !strings.Contains(out, "POSSIBLE IMAGE SWAP at 1.0.0. Nothing was changed.") || !strings.Contains(out, "A possible image swap needs a person") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestCatalogBumpUsage(t *testing.T) {
	if code, _, errOut := run(t, "catalog"); code != 2 || !strings.Contains(errOut, "catalog needs a verb: bump") {
		t.Errorf("no verb: %d %s", code, errOut)
	}
	if code, _, errOut := run(t, "catalog", "bump", "somewhere"); code != 2 || !strings.Contains(errOut, "use --dir") {
		t.Errorf("positional: %d %s", code, errOut)
	}
	if code, _, errOut := run(t, "catalog", "bump", "--cooling-off", "-1h"); code != 2 || !strings.Contains(errOut, "cannot be negative") {
		t.Errorf("negative: %d %s", code, errOut)
	}
	if code, _, errOut := run(t, "catalog", "bump", "--security-cooling-off", "0"); code != 2 || !strings.Contains(errOut, "must be more than 0") {
		t.Errorf("zero security wait: %d %s", code, errOut)
	}
	empty := t.TempDir()
	if code, out, _ := run(t, "catalog", "bump", "--dir", empty); code != 0 || !strings.Contains(out, "nothing to check") {
		t.Errorf("empty: %d %s", code, out)
	}
}
