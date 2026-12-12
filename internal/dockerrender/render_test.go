package dockerrender_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
	"github.com/hatch-work/hatchyard/internal/dockerrender"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

const (
	appID  = "0123456789abcdef0123456789abcdef"
	domain = "example.com"
	// ownImage stands for Hatchyard's own image in the goldens.
	ownImage = "ghcr.io/hatch-work/hatchyard-docker@sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

func shipped(t *testing.T) map[string]*recipes.Recipe {
	t.Helper()
	all, err := recipes.LoadShipped(recipesfs.FS, recipes.BuiltinTypes)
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

// planner resolves an app the way the engine does (internal/engine
// resolve): requirements the gateway would record as shared get a
// database on the shared instance, the rest are installed for the app,
// dependencies first.
type planner struct {
	t      *testing.T
	all    map[string]*recipes.Recipe
	nodes  []*recipes.Resolved
	shared []string
}

func (pl *planner) resolve(rec *recipes.Recipe, name, ns, size string, depth int) *recipes.Resolved {
	t := pl.t
	deps := map[string]map[string]recipes.Export{}
	for _, q := range rec.Requires {
		if depth == 0 {
			if ch := shareddb.Decide(q, pl.all); ch.Shared {
				in, _ := shareddb.ByName(ch.Instance)
				db, err := shareddb.DatabaseName(appID, q.As)
				if err != nil {
					t.Fatal(err)
				}
				exports, err := in.Exports(pl.all[in.Recipe], shareddb.Database{Name: db, Password: strings.Repeat("P", shareddb.PasswordLength)}, domain)
				if err != nil {
					t.Fatal(err)
				}
				deps[q.As] = exports
				if !contains(pl.shared, in.Name) {
					pl.shared = append(pl.shared, in.Name)
				}
				continue
			}
		}
		dep := pl.all[q.Recipe]
		depSize := q.Size
		if depSize == "" || depSize == "inherit" {
			depSize = size
		}
		if _, ok := dep.Sizes[depSize]; !ok {
			depSize = "small"
		}
		deps[q.As] = pl.resolve(dep, recipes.DependencyApp(name, q.As), ns, depSize, depth+1).Exports
	}
	in := recipes.Inputs{
		App: name, InstallID: "install-" + name, Namespace: ns, Domain: domain, Size: size,
		Secrets: fixedSecrets(rec), Creds: map[string]map[string]string{}, Deps: deps,
	}
	for as, fields := range rec.CredentialFields() {
		if as == recipes.SettingsNeed {
			if depth == 0 {
				in.Settings = map[string]string{}
				for _, f := range fields {
					in.Settings[f] = "placeholder-setting-" + f
				}
			}
			continue
		}
		vals := map[string]string{}
		for _, f := range fields {
			vals[f] = "placeholder-" + f
		}
		in.Creds[as] = vals
	}
	res, err := recipes.Resolve(rec, in)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	pl.nodes = append(pl.nodes, res)
	return res
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func planFor(t *testing.T, all map[string]*recipes.Recipe, name string) dockerrender.Plan {
	t.Helper()
	pl := &planner{t: t, all: all}
	pl.resolve(all[name], name, name, "small", 0)
	return dockerrender.Plan{AppID: appID, Nodes: pl.nodes, Shared: pl.shared, Publish: true}
}

// golden is what a golden file holds: the set, and the volume-prepare
// containers its prepare runs become.
type golden struct {
	*dockerrender.Set
	PrepareContainers []dockerrender.Container `json:"prepareContainers,omitempty"`
}

func render(t *testing.T, set *dockerrender.Set, err error, app string) []byte {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	g := golden{Set: set}
	for _, pr := range set.Prepare {
		c, err := dockerrender.PrepareContainer(app, pr, ownImage)
		if err != nil {
			t.Fatal(err)
		}
		g.PrepareContainers = append(g.PrepareContainers, c)
	}
	b, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(b, '\n')
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	file := filepath.Join("testdata", name+".json")
	if *update {
		if err := os.WriteFile(file, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/dockerrender -update)", err)
	}
	if !bytes.Equal(bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")), got) {
		t.Errorf("output differs from %s; run go test ./internal/dockerrender -update and review the diff", file)
	}
}

// TestGolden renders every recipe in the catalog, so each one is proven to
// render and pass the guard, and a recipe change shows up as a diff.
func TestGolden(t *testing.T) {
	all := shipped(t)
	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			p := planFor(t, all, name)
			set, err := dockerrender.Render(p)
			got := render(t, set, err, appID)
			checkGolden(t, name, got)
			again, err := dockerrender.Render(p)
			if b := render(t, again, err, appID); !bytes.Equal(b, got) {
				t.Error("output is not deterministic")
			}
			checkSet(t, set)
		})
	}
	// One golden per recipe, and none for a recipe that is gone.
	files, _ := filepath.Glob(filepath.Join("testdata", "*.json"))
	for _, f := range files {
		base := strings.TrimSuffix(filepath.Base(f), ".json")
		if _, ok := all[base]; !ok && !strings.HasPrefix(base, "shared-") {
			t.Errorf("%s has no recipe; delete it", f)
		}
	}
}

func TestGoldenShared(t *testing.T) {
	all := shipped(t)
	for _, in := range shareddb.Instances {
		t.Run(in.Name, func(t *testing.T) {
			res, err := in.Resolve(all[in.Recipe], shareddb.Admin{Password: strings.Repeat("A", 32), Key: "shared-key"}, domain)
			if err != nil {
				t.Fatal(err)
			}
			set, err := dockerrender.RenderShared(in, res)
			got := render(t, set, err, dockerrender.SharedApp(in.Name))
			checkGolden(t, "shared-"+in.Name, got)
			checkSet(t, set)
			// Apps reach it by the address in their exports.
			al := set.Containers[0].Spec.NetworkingConfig.EndpointsConfig[set.Network.Name].Aliases
			if !contains(al, in.Host()) {
				t.Errorf("aliases %v lack %s", al, in.Host())
			}
		})
	}
}

// checkSet holds the properties every rendered set must have.
func checkSet(t *testing.T, set *dockerrender.Set) {
	t.Helper()
	vols := map[string]bool{}
	for _, v := range set.Volumes {
		vols[v.Name] = true
		if v.Labels[dockerguard.LabelManaged] != dockerguard.ManagedValue || v.Labels[dockerguard.LabelApp] == "" {
			t.Errorf("volume %s labels %v", v.Name, v.Labels)
		}
	}
	if set.Network.Labels[dockerguard.LabelManaged] != dockerguard.ManagedValue {
		t.Error("network is not labelled")
	}
	names := map[string]bool{}
	for _, c := range set.Containers {
		if err := dockerguard.Check(c.Spec, c.Profile); err != nil {
			t.Error(err)
		}
		if names[c.Spec.Name] {
			t.Errorf("container name %s used twice", c.Spec.Name)
		}
		names[c.Spec.Name] = true
		h := c.Spec.HostConfig
		if h.Memory <= 0 || h.NanoCPUs <= 0 || h.MemorySwap != h.Memory {
			t.Errorf("%s limits %d %d %d", c.Spec.Name, h.Memory, h.NanoCPUs, h.MemorySwap)
		}
		if c.Spec.User == "" || c.Spec.User == "0:0" {
			t.Errorf("%s runs as %q; no shipped recipe runs as root", c.Spec.Name, c.Spec.User)
		}
		if c.Spec.Healthcheck == nil {
			t.Errorf("%s has no health check", c.Spec.Name)
		}
		for _, m := range h.Mounts {
			if m.Type == "volume" && m.Source != dockerguard.ProbeVolume && !vols[m.Source] {
				t.Errorf("%s mounts %s, which the set does not make", c.Spec.Name, m.Source)
			}
		}
		if _, ok := h.Tmpfs["/tmp"]; !ok {
			t.Errorf("%s has no /tmp", c.Spec.Name)
		}
	}
	for _, r := range set.Routes {
		host, _, _ := strings.Cut(r.Upstream, ":")
		if !names[host] {
			t.Errorf("route %s goes to %s, which the set does not make", r.Host, r.Upstream)
		}
	}
	// The app comes last: it waits for what it requires.
	if n := len(set.Containers); n > 0 && set.Containers[n-1].Spec.Labels[dockerguard.LabelRole] == dockerguard.RoleDependency {
		t.Error("a dependency is the last container")
	}
}

func TestSharedDatabase(t *testing.T) {
	all := shipped(t)
	set, err := dockerrender.Render(planFor(t, all, "ghost"))
	if err != nil {
		t.Fatal(err)
	}
	// Ghost's MySQL is the shared one: no container of its own, the
	// instance joins Ghost's network by the name Ghost's settings use.
	if len(set.Containers) != 1 || len(set.Shared) != 1 || set.Shared[0].Instance != "mysql" {
		t.Fatalf("containers %d shared %+v", len(set.Containers), set.Shared)
	}
	env := strings.Join(set.Containers[0].Spec.Env, "\n")
	if !strings.Contains(env, "database__connection__host="+shareddb.MySQL.Host()) || !contains(set.Shared[0].Aliases, shareddb.MySQL.Host()) {
		t.Errorf("ghost reaches %v, env:\n%s", set.Shared[0].Aliases, env)
	}
}

func TestDependencies(t *testing.T) {
	all := shipped(t)
	set, err := dockerrender.Render(planFor(t, all, "postiz"))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range set.Containers {
		got = append(got, c.Spec.Name+" "+c.Spec.Labels[dockerguard.LabelRole])
	}
	want := []string{
		"hy-" + appID + "-d-queue dependency",
		"hy-" + appID + "-d-flow-d-db dependency",
		"hy-" + appID + "-d-flow dependency",
		"hy-" + appID + " app",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("containers\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Postiz's own postgres is shared; the one temporal requires is its own.
	if len(set.Shared) != 1 || set.Shared[0].Instance != "postgres" {
		t.Errorf("shared %+v", set.Shared)
	}
	// Each dependency is reachable by the address in its exports.
	for _, c := range set.Containers {
		al := c.Spec.NetworkingConfig.EndpointsConfig[set.Network.Name].Aliases
		node := c.Spec.Labels[dockerguard.LabelNode]
		if !contains(al, node+".postiz.svc") {
			t.Errorf("%s aliases %v", c.Spec.Name, al)
		}
	}
}

func TestNotPublished(t *testing.T) {
	all := shipped(t)
	p := planFor(t, all, "uptime-kuma")
	p.Publish = false
	set, err := dockerrender.Render(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Routes) != 0 {
		t.Errorf("routes before publish: %+v", set.Routes)
	}
}

func TestRefusals(t *testing.T) {
	all := shipped(t)
	good := func() dockerrender.Plan { return planFor(t, all, "uptime-kuma") }
	cases := map[string]func(*dockerrender.Plan){
		"bad app id": func(p *dockerrender.Plan) { p.AppID = "Uptime" },
		"no nodes":   func(p *dockerrender.Plan) { p.Nodes = nil },
		"unknown shared instance": func(p *dockerrender.Plan) {
			p.Shared = []string{"oracle"}
		},
		"credential files": func(p *dockerrender.Plan) {
			r := *p.Nodes[0]
			r.Files = []recipes.CredFile{{Path: "/run/key", Key: "file.x.0", Value: "v"}}
			p.Nodes = []*recipes.Resolved{&r}
		},
		"replicas": func(p *dockerrender.Plan) {
			r := *p.Nodes[0]
			r.Replicas = 2
			p.Nodes = []*recipes.Resolved{&r}
		},
		"image by tag": func(p *dockerrender.Plan) {
			r := *p.Nodes[0]
			r.Image = "docker.io/louislam/uptime-kuma:2"
			p.Nodes = []*recipes.Resolved{&r}
		},
		"dependency of another app": func(p *dockerrender.Plan) {
			r := *p.Nodes[0]
			r.App = "other-d-db"
			p.Nodes = []*recipes.Resolved{&r, p.Nodes[0]}
		},
		"health on a missing port": func(p *dockerrender.Plan) {
			r := *p.Nodes[0]
			r.Health = recipes.Health{TCP: &recipes.TCPCheck{Port: "nope"}}
			p.Nodes = []*recipes.Resolved{&r}
		},
		"nul in env": func(p *dockerrender.Plan) {
			r := *p.Nodes[0]
			r.Env = append([]recipes.EnvVar{{Name: "X", Value: "a\x00b"}}, r.Env...)
			p.Nodes = []*recipes.Resolved{&r}
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			p := good()
			mut(&p)
			if _, err := dockerrender.Render(p); err == nil {
				t.Fatal("rendered")
			}
		})
	}
}

func TestPrepareContainer(t *testing.T) {
	pr := dockerrender.Prepare{Name: "hy-" + appID + "-prepare", Node: "status", Volumes: []string{"hy-" + appID + "-v-data"}, UID: 1000}
	c, err := dockerrender.PrepareContainer(appID, pr, ownImage)
	if err != nil {
		t.Fatal(err)
	}
	if c.Spec.HostConfig.NetworkMode != "none" || strings.Join(c.Spec.HostConfig.CapAdd, ",") != "CHOWN,FOWNER" {
		t.Errorf("prepare %+v", c.Spec.HostConfig)
	}
	if _, err := dockerrender.PrepareContainer(appID, dockerrender.Prepare{Name: pr.Name, Node: "x", UID: 0}, ownImage); err == nil {
		t.Error("prepare for root")
	}
	if _, err := dockerrender.PrepareContainer(appID, pr, "hatchyard:latest"); err == nil {
		t.Error("prepare with an image by tag")
	}
}
