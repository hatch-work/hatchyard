package generate_test

import (
	"bytes"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/podsecurity"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func shipped(t *testing.T) map[string]*recipes.Recipe {
	t.Helper()
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func examples(t *testing.T) map[string]*recipes.Recipe {
	t.Helper()
	all, err := recipes.LoadAll(os.DirFS("../../recipes/testdata/examples"), recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// fixedSecrets gives every declared secret a fixed value, for goldens.
func fixedSecrets(r *recipes.Recipe) map[string]string {
	out := map[string]string{}
	for _, s := range r.Secrets {
		out[s.Name] = "generated-" + s.Name
	}
	return out
}

func resolve(t *testing.T, r *recipes.Recipe, in recipes.Inputs) *recipes.Resolved {
	t.Helper()
	if in.Namespace == "" {
		in.Namespace = in.App
	}
	if in.Domain == "" {
		in.Domain = "yard.example.com"
	}
	if in.Size == "" {
		in.Size = "small"
	}
	if in.InstallID == "" {
		in.InstallID = "install-" + in.App
	}
	if in.Secrets == nil {
		in.Secrets = fixedSecrets(r)
	}
	res, err := recipes.Resolve(r, in)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// cases are the golden apps: the shipped recipes and the spec's examples.
func cases(t *testing.T) []struct {
	name string
	res  *recipes.Resolved
	app  generate.App
} {
	s, e := shipped(t), examples(t)
	pg := resolve(t, s["postgres"], recipes.Inputs{App: recipes.DependencyApp("chat", "db"), Namespace: "chat"})
	pgExports := map[string]map[string]recipes.Export{"db": pg.Exports}
	examplePG := resolve(t, e["postgres"], recipes.Inputs{App: recipes.DependencyApp("team-chat", "db"), Namespace: "team-chat"})
	// Postiz: three dependencies, one of which (temporal) has its own.
	socialDB := resolve(t, s["postgres"], recipes.Inputs{App: recipes.DependencyApp("social", "db"), Namespace: "social"})
	socialQueue := resolve(t, s["valkey"], recipes.Inputs{App: recipes.DependencyApp("social", "queue"), Namespace: "social"})
	flowApp := recipes.DependencyApp("social", "flow")
	flowDB := resolve(t, s["postgres"], recipes.Inputs{App: recipes.DependencyApp(flowApp, "db"), Namespace: "social"})
	flow := resolve(t, s["temporal"], recipes.Inputs{App: flowApp, Namespace: "social",
		Deps: map[string]map[string]recipes.Export{"db": flowDB.Exports}})
	return []struct {
		name string
		res  *recipes.Resolved
		app  generate.App
	}{
		{"uptime-kuma", resolve(t, s["uptime-kuma"], recipes.Inputs{App: "status"}), generate.App{}},
		// No shipped recipe runs as root; the example one keeps that path covered.
		{"uptime-kuma-root", resolve(t, e["uptime-kuma"], recipes.Inputs{App: "status"}), generate.App{}},
		{"postgres-dependency", pg, generate.App{Dependency: true}},
		{"open-webui", resolve(t, s["open-webui"], recipes.Inputs{
			App: "chat", Size: "medium",
			Creds: map[string]map[string]string{"openai": {"key": "sk-test-placeholder"}},
			Deps:  pgExports,
		}), generate.App{Deps: []*recipes.Resolved{pg}}},
		{"chat-ui-bluegreen", resolve(t, e["chat-ui"], recipes.Inputs{
			App: "team-chat", Size: "medium",
			Creds: map[string]map[string]string{"openai": {"key": "sk-test-placeholder"}},
			Deps:  map[string]map[string]recipes.Export{"db": examplePG.Exports},
		}), generate.App{Deps: []*recipes.Resolved{examplePG}}},
		{"temporal-dependency", flow, generate.App{Dependency: true}},
		{"postiz", resolve(t, s["postiz"], recipes.Inputs{
			App: "social",
			Deps: map[string]map[string]recipes.Export{
				"db": socialDB.Exports, "queue": socialQueue.Exports, "flow": flow.Exports,
			},
		}), generate.App{Deps: []*recipes.Resolved{socialDB, socialQueue, flowDB, flow}}},
		// Lean servers: the app reads the shared instance's address and
		// may reach its port; the shared instances themselves.
		{"open-webui-shared-db", resolve(t, s["open-webui"], recipes.Inputs{
			App: "chat", Size: "medium",
			Creds: map[string]map[string]string{"openai": {"key": "sk-test-placeholder"}},
			Deps:  map[string]map[string]recipes.Export{"db": sharedExports(t, s)},
		}), generate.App{Shared: []string{"postgres"}}},
		{"postgres-shared", sharedInstance(t, shareddb.Postgres, s), generate.App{Dependency: true}},
		{"mysql-shared", sharedInstance(t, shareddb.MySQL, s), generate.App{Dependency: true}},
		{"linkding-build", resolve(t, e["linkding"], recipes.Inputs{
			App: "links", Image: "registry.yard.example.com/links@sha256:4444444444444444444444444444444444444444444444444444444444444444",
		}), generate.App{}},
	}
}

func TestGolden(t *testing.T) {
	for _, c := range cases(t) {
		t.Run(c.name, func(t *testing.T) {
			objs, err := generate.Generate(c.res, c.app)
			if err != nil {
				t.Fatal(err)
			}
			got, err := generate.YAML(objs)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join("testdata", c.name+".golden.yaml")
			if *update {
				if err := os.WriteFile(file, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(file)
			if err != nil {
				t.Fatalf("%v (run go test -update)", err)
			}
			if !bytes.Equal(bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")), got) {
				t.Errorf("output differs from %s; run go test ./internal/engine/generate -update and review the diff", file)
			}
			// Same input, same output.
			again, _ := generate.Generate(c.res, c.app)
			if b, _ := generate.YAML(again); !bytes.Equal(b, got) {
				t.Error("output is not deterministic")
			}
		})
	}
}

// docs decodes a YAML stream into plain maps.
func docs(t *testing.T, b []byte) []map[string]any {
	t.Helper()
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(b), 4096)
	var out []map[string]any
	for {
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			if errors.Is(err, io.EOF) {
				return out
			}
			t.Fatal(err)
		}
		if m != nil {
			out = append(out, m)
		}
	}
}

func TestSecurityProperties(t *testing.T) {
	for _, c := range cases(t) {
		t.Run(c.name, func(t *testing.T) {
			objs, err := generate.Generate(c.res, c.app)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := generate.YAML(objs)
			kinds := map[string]int{}
			var pods int
			for _, d := range docs(t, b) {
				kind, _ := d["kind"].(string)
				kinds[kind]++
				if ns := podsecurity.Nested(d, "metadata", "namespace"); ns != c.res.Namespace && kind != "Namespace" {
					t.Errorf("%s in namespace %v, want %s", kind, ns, c.res.Namespace)
				}
				spec := podsecurity.PodSpec(d)
				if spec == nil {
					continue
				}
				pods++
				opts := podsecurity.Options{AllowRoot: c.res.Recipe.RunsAsRoot(), AllowedAdds: []string{"NET_BIND_SERVICE"}}
				for _, msg := range podsecurity.Check(spec, opts) {
					t.Error(msg)
				}
				// A recipe that does not run as root meets restricted, so
				// a template install's namespace can run it.
				if !c.res.Recipe.RunsAsRoot() {
					for _, msg := range podsecurity.Restricted(spec) {
						t.Errorf("restricted: %s", msg)
					}
				}
				if spec["automountServiceAccountToken"] != false {
					t.Error("pod mounts a service account token")
				}
				if !c.res.Recipe.RunsAsRoot() && podsecurity.Nested(spec, "securityContext", "runAsNonRoot") != true {
					t.Error("pod is not runAsNonRoot")
				}
				for _, ct := range podsecurity.List(spec["containers"]) {
					for _, res := range []string{"cpu", "memory", "ephemeral-storage"} {
						if podsecurity.Nested(ct, "resources", "limits", res) == nil {
							t.Errorf("container has no %s limit", res)
						}
					}
					adds := podsecurity.List(podsecurity.Nested(ct, "securityContext", "capabilities", "add"))
					if len(adds) > 0 && !c.res.RunsAsRoot {
						t.Error("a non-root container gets a capability")
					}
				}
				for _, v := range podsecurity.List(spec["volumes"]) {
					if ed, ok := podsecurity.Nested(v, "emptyDir").(map[string]any); ok && ed["sizeLimit"] == nil {
						t.Error("an emptyDir has no sizeLimit")
					}
				}
				rootLabel := podsecurity.Nested(d, "spec", "template", "metadata", "labels", generate.LabelRunsAsRoot)
				if (rootLabel == "true") != c.res.RunsAsRoot {
					t.Errorf("runs-as-root label %v for root=%v", rootLabel, c.res.RunsAsRoot)
				}
			}
			if pods != 1 {
				t.Errorf("%d workloads, want 1", pods)
			}
			if !c.app.Dependency && kinds["Namespace"] != 1 {
				t.Error("no Namespace")
			}
			if c.app.Dependency && kinds["Namespace"] != 0 {
				t.Error("a dependency must not bring the Namespace")
			}
			if kinds["NetworkPolicy"] != 1 {
				t.Error("no NetworkPolicy")
			}
			if !c.app.Dependency && (kinds["ResourceQuota"] != 1 || kinds["LimitRange"] != 1) {
				t.Error("no ResourceQuota or LimitRange")
			}
			if c.app.Dependency && kinds["ResourceQuota"] != 0 {
				t.Error("a dependency must not bring its own quota")
			}
			// Ruling E3: volumes mean recreate, so no Rollout. A recipe
			// without volumes may still ask for recreate (temporal).
			wantRollout := len(c.res.Volumes) == 0 && c.res.Recipe.Strategy() != "recreate"
			if (kinds["Rollout"] == 1) != wantRollout || (kinds["Deployment"] == 1) == wantRollout {
				t.Errorf("volumes=%d: got kinds %v", len(c.res.Volumes), kinds)
			}
			if kinds["Ingress"] != len(c.res.Hosts) {
				t.Errorf("%d ingresses for %d hosts", kinds["Ingress"], len(c.res.Hosts))
			}
			// Secrets never reach a ConfigMap or the pod spec in clear.
			for _, d := range docs(t, b) {
				if d["kind"] == "Secret" {
					continue
				}
				y, _ := generate.YAML([]generate.Object{{Object: d}})
				for _, v := range c.res.Secrets {
					if strings.Contains(string(y), v) {
						t.Errorf("%s holds a generated secret", d["kind"])
					}
				}
				if strings.Contains(string(y), "sk-test-placeholder") {
					t.Errorf("%s holds a credential", d["kind"])
				}
			}
		})
	}
}

// The internal-only postgres has no Ingress and lets Traefik in nowhere.
func TestInternalAppHasNoRoute(t *testing.T) {
	pg := resolve(t, shipped(t)["postgres"], recipes.Inputs{App: "db"})
	objs, err := generate.Generate(pg, generate.App{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := generate.YAML(objs)
	if strings.Contains(string(b), "kind: Ingress") || strings.Contains(string(b), "traefik\n") {
		t.Error("postgres is reachable from outside")
	}
}

// A size's reserve is the memory request; without one the request is half
// the limit, and a reserve is never above the limit.
func TestRequestsReserve(t *testing.T) {
	cpu, mem := resource.MustParse("500m"), resource.MustParse("1Gi")
	for _, c := range []struct{ reserve, want string }{
		{"", "512Mi"},
		{"256Mi", "256Mi"},
		{"2Gi", "1Gi"},
		{"nonsense", "512Mi"},
	} {
		gotC, gotM := generate.Requests(cpu, mem, c.reserve)
		if gotC.MilliValue() != 50 {
			t.Errorf("reserve %q: cpu %s, want 50m", c.reserve, gotC.String())
		}
		if want := resource.MustParse(c.want); gotM.Cmp(want) != 0 {
			t.Errorf("reserve %q: memory %s, want %s", c.reserve, gotM.String(), c.want)
		}
	}
}
