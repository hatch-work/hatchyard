package catalog_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hatch-work/hatchyard/internal/catalog"
	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// fixture is a recipe with a name, image digest letter, sizes and extra
// lines.
func fixture(name, digest, sizes, extra string) string {
	return `recipe: 1
name: ` + name + `
version: "1.0.0"
revision: 1
title: ` + name + `
summary: A test app.
homepage: https://example.com
license: MIT
source:
  image: docker.io/example/` + name + `:1.0.0@sha256:` + strings.Repeat(digest, 64) + `
run:
  user: 1000
` + extra + `sizes:
` + sizes + `health:
  tcp: { port: http }
tools: none
`
}

func load(t *testing.T, files map[string]string) (map[string]*recipes.Recipe, fstest.MapFS) {
	t.Helper()
	fsys := fstest.MapFS{}
	for n, text := range files {
		fsys[n+"/recipe.yaml"] = &fstest.MapFile{Data: []byte(text)}
	}
	all, err := recipes.LoadAll(fsys, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	return all, fsys
}

func scanOf(digest string, critical, high int) string {
	return "listing:\n  publisher: { name: Someone }\n  scan: { scanner: trivy, date: 2026-12-01, digest: \"sha256:" + strings.Repeat(digest, 64) +
		"\", critical: " + itoa(critical) + ", high: " + itoa(high) + " }\n"
}

func itoa(n int) string { return string(rune('0' + n)) }

// Resources follow the engine: each required recipe is its own copy at
// its require's size, the same size, or small when it has no such size;
// replicas multiply CPU and memory; fixed volumes count as written.
func TestResourcesAddUpEveryCopy(t *testing.T) {
	ports := "  ports:\n    - { name: http, port: 8080 }\n"
	all, fsys := load(t, map[string]string{
		"app": fixture("app", "a", "  small: { cpu: 250m, memory: 256Mi, storage: 1Gi }\n  medium: { cpu: 500m, memory: 512Mi, storage: 2Gi }\n",
			"  replicas: 2\n"+ports+`requires:
  - { recipe: db, as: db, size: large }
  - { recipe: cache, as: one, size: medium }
  - { recipe: cache, as: two }
`),
		// db has no large size: its copy runs at small.
		"db": fixture("db", "b", "  small: { cpu: 100m, memory: 128Mi, storage: 3Gi }\n",
			ports+"  volumes:\n    - { name: data, path: /data, size: \"${size.storage}\" }\n    - { name: logs, path: /logs, size: 5Gi }\n"),
		"cache": fixture("cache", "c", "  small: { cpu: 50m, memory: 64Mi }\n  medium: { cpu: 100m, memory: 128Mi }\n", ports),
	})
	e, err := catalog.FromRecipe(all["app"], all, fsys)
	if err != nil {
		t.Fatal(err)
	}
	// app 2 x (250m, 256Mi); db 100m, 128Mi, 3Gi + 5Gi; cache at medium
	// (100m, 128Mi) and at small (50m, 64Mi).
	want := catalog.Resources{Size: "medium", CPU: "750m", Memory: "832Mi", Storage: "8Gi"}
	if e.Resources != want {
		t.Errorf("resources %+v, want %+v", e.Resources, want)
	}
	// Three images, each once, in the order they run.
	if len(e.Images) != 3 || e.Images[0].Ref != "docker.io/example/app:1.0.0" || e.Images[1].Ref != "docker.io/example/db:1.0.0" || e.Images[2].Ref != "docker.io/example/cache:1.0.0" {
		t.Errorf("images %+v", e.Images)
	}
	if !e.Facts.KeepsData || e.Facts.PublicWeb || e.Facts.RunsAsRoot || e.Facts.BuildsFromSource {
		t.Errorf("facts %+v", e.Facts)
	}
	// Components name each required recipe once per require.
	if len(e.Components) != 4 || e.Components[0].Role != "app" || e.Components[1].Recipe != "db" || e.Components[1].Role != "dependency" {
		t.Errorf("components %+v", e.Components)
	}
}

// Scan is the worst of the images' scans, and absent while any image is
// unscanned.
func TestScanIsTheWorstOfItsImages(t *testing.T) {
	ports := "  ports:\n    - { name: http, port: 8080 }\n"
	sizes := "  small: { cpu: 100m, memory: 128Mi }\n"
	req := "requires:\n  - { recipe: db, as: db }\n"
	cases := []struct {
		name     string
		app, db  string
		want     *listing.Scan
		wantNone bool
	}{
		{"db is worse", scanOf("a", 0, 3), scanOf("b", 1, 0), &listing.Scan{Critical: 1}, false},
		{"app is worse", scanOf("a", 0, 3), scanOf("b", 0, 2), &listing.Scan{High: 3}, false},
		{"db unscanned", scanOf("a", 0, 0), "", nil, true},
		{"nothing scanned", "", "", nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fsys := fstest.MapFS{
				"app/recipe.yaml": {Data: []byte(fixture("app", "a", sizes, ports+req) + c.app)},
				"db/recipe.yaml":  {Data: []byte(fixture("db", "b", sizes, ports) + c.db)},
			}
			all, err := recipes.LoadAll(fsys, recipes.BuiltinTypes)
			if err != nil {
				t.Fatal(err)
			}
			e, err := catalog.FromRecipe(all["app"], all, fsys)
			if err != nil {
				t.Fatal(err)
			}
			if c.wantNone {
				if e.Scan != nil {
					t.Fatalf("scan %+v, want none", e.Scan)
				}
				return
			}
			if e.Scan == nil || e.Scan.Critical != c.want.Critical || e.Scan.High != c.want.High {
				t.Fatalf("scan %+v, want %+v", e.Scan, c.want)
			}
		})
	}
}

// Credentials are each type once, required when anything requires it.
func TestCredentialsAreMerged(t *testing.T) {
	ports := "  ports:\n    - { name: http, port: 8080 }\n"
	sizes := "  small: { cpu: 100m, memory: 128Mi }\n"
	all, fsys := load(t, map[string]string{
		"app": fixture("app", "a", sizes, ports+`needs:
  - { type: smtp, as: mail, optional: true, env: { SMTP_HOST: host } }
  - { type: github.token, as: gh, optional: true, env: { GH_TOKEN: token } }
requires:
  - { recipe: db, as: db }
`),
		"db": fixture("db", "b", sizes, ports+"needs:\n  - { type: smtp, as: mail, env: { SMTP_HOST: host } }\n"),
	})
	e, err := catalog.FromRecipe(all["app"], all, fsys)
	if err != nil {
		t.Fatal(err)
	}
	want := []catalog.Credential{{Type: "smtp", Required: true}, {Type: "github.token", Required: false}}
	if len(e.Credentials) != 2 || e.Credentials[0] != want[0] || e.Credentials[1] != want[1] {
		t.Errorf("credentials %+v, want %+v", e.Credentials, want)
	}
}
