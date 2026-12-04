package recipes_test

import (
	"strings"
	"testing"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// The reviewer's attack: a recipe named yard, with a second public port
// given the prefix gitea, must not load.
func TestHostTakeoverRefused(t *testing.T) {
	text := strings.Replace(base, "name: demo", "name: yard", 1)
	text = strings.Replace(text, "    - { name: http, port: 8080, public: true }",
		"    - { name: http, port: 8080, public: true }\n    - { name: admin, port: 9090, public: true }", 1)
	text = strings.Replace(text, "tools: none", "hosts:\n  - { port: admin, prefix: gitea }\ntools: none", 1)
	_, err := recipes.Parse("yard/recipe.yaml", []byte(text), fakeTypes)
	if err == nil {
		t.Fatal("a recipe named yard with prefix gitea loaded")
	}
	for _, rule := range []string{recipes.RuleNameReserved, recipes.RuleHostReserved} {
		if !strings.Contains(err.Error(), ": "+rule+": ") {
			t.Errorf("no %s violation in:\n%v", rule, err)
		}
	}
}

// The app name is the default prefix, so Resolve refuses reserved app names
// even for a valid recipe.
func TestResolveRefusesReservedAppName(t *testing.T) {
	r, vs := parse(t, base)
	if vs != nil {
		t.Fatal(vs)
	}
	for _, app := range []string{"yard", "gitea", "jenkins", "argocd", "console", "registry", "hatchyard-x"} {
		_, err := recipes.Resolve(r, recipes.Inputs{
			App: app, Namespace: "apps", Domain: "example.com", Size: "small", InstallID: "id",
			Secrets: map[string]string{"session": "s"}, Creds: map[string]map[string]string{"openai": {"key": "k"}},
		})
		if err == nil || !strings.Contains(err.Error(), "keeps for itself") {
			t.Errorf("app %s: %v", app, err)
		}
	}
}

// Every host a platform bundle serves is reserved, so the list cannot drift
// from the bundles.
func TestBundleHostsAreReserved(t *testing.T) {
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range c.Names() {
		if !recipes.IsReservedHost(name) {
			t.Errorf("bundle %s is not a reserved host", name)
		}
		m, _, err := c.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range m.Hosts {
			if !recipes.IsReservedHost(h.Name) {
				t.Errorf("bundle %s serves host %s, which is not reserved", name, h.Name)
			}
		}
	}
	for _, s := range []string{"yard", "www", "api", "admin", "mail", "hatchyard", "hatchyard-anything"} {
		if !recipes.IsReservedHost(s) {
			t.Errorf("%s is not reserved", s)
		}
	}
}

func TestCheckHosts(t *testing.T) {
	r, vs := parse(t, base)
	if vs != nil {
		t.Fatal(vs)
	}
	res, err := recipes.Resolve(r, recipes.Inputs{
		App: "demo", Namespace: "demo", Domain: "example.com", Size: "small", InstallID: "id",
		Secrets: map[string]string{"session": "s"}, Creds: map[string]map[string]string{"openai": {"key": "k"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := res.CheckHosts([]string{"other.example.com", "yard.example.com"}); err != nil {
		t.Errorf("free host refused: %v", err)
	}
	if err := res.CheckHosts([]string{"Demo.Example.com."}); err == nil || !strings.Contains(err.Error(), "already served") {
		t.Errorf("taken host accepted: %v", err)
	}
}
