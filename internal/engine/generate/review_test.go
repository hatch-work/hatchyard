package generate_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/podsecurity"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

func openWebUI(t *testing.T, in recipes.Inputs) *recipes.Resolved {
	t.Helper()
	pg := resolve(t, shipped(t)["postgres"], recipes.Inputs{App: recipes.DependencyApp("chat", "db"), Namespace: "chat"})
	in.App, in.Namespace = "chat", "chat"
	in.Creds = map[string]map[string]string{"openai": {"key": "k"}}
	in.Deps = map[string]map[string]recipes.Export{"db": pg.Exports}
	return resolve(t, shipped(t)["open-webui"], in)
}

func find(t *testing.T, objs []generate.Object, kind, name string) map[string]any {
	t.Helper()
	for _, o := range objs {
		if o.GetKind() == kind && (name == "" || o.GetName() == name) {
			return o.Object
		}
	}
	t.Fatalf("no %s %s", kind, name)
	return nil
}

// A user value full of YAML and reference syntax stays one string in one
// field: it never adds objects or keys, and ${...} in it is not expanded.
func TestValuesCannotChangeStructure(t *testing.T) {
	nasty := "x\"y'z\n---\nkind: Secret\nmetadata: {name: evil}\n${secret.session_key} {{ .Creds }} $${app.name}: \\"
	res := openWebUI(t, recipes.Inputs{Config: map[string]string{"default_models": nasty}})
	objs, err := generate.Generate(res, generate.App{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := generate.YAML(objs)
	ds := docs(t, b)
	if len(ds) != len(objs) {
		t.Fatalf("%d documents, want %d", len(ds), len(objs))
	}
	var found bool
	for _, d := range ds {
		if d["kind"] == "ConfigMap" {
			found = true
			if got := podsecurity.Nested(d, "data", "DEFAULT_MODELS"); got != nasty {
				t.Errorf("value changed:\n%q\nwant\n%q", got, nasty)
			}
		}
		if podsecurity.Nested(d, "metadata", "name") == "evil" {
			t.Error("the value made an object")
		}
	}
	if !found {
		t.Fatal("no ConfigMap")
	}
}

// A config pattern stops a value from re-pointing the URL built from it.
func TestConfigPatternGuardsExports(t *testing.T) {
	_, err := recipes.Resolve(shipped(t)["postgres"], recipes.Inputs{
		App: "db", Namespace: "db", Domain: "example.com", Size: "small", InstallID: "i",
		Secrets: map[string]string{"password": "p"}, Config: map[string]string{"user": "x@evil.host:5432/db?"},
	})
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("got %v", err)
	}
}

func egressExcept(t *testing.T, objs []generate.Object) []string {
	t.Helper()
	np := find(t, objs, "NetworkPolicy", "")
	var out []string
	for _, rule := range podsecurity.List(podsecurity.Nested(np, "spec", "egress")) {
		for _, to := range podsecurity.List(podsecurity.Nested(rule, "to")) {
			for _, e := range podsecurity.List(podsecurity.Nested(to, "ipBlock", "except")) {
				out = append(out, e.(string))
			}
		}
	}
	return out
}

func TestEgressBlocksNodeAndPrivateRanges(t *testing.T) {
	res := resolve(t, shipped(t)["uptime-kuma"], recipes.Inputs{App: "status"})
	objs, err := generate.Generate(res, generate.App{})
	if err != nil {
		t.Fatal(err)
	}
	except := egressExcept(t, objs)
	for _, want := range []string{"0.0.0.0/8", "10.0.0.0/8", "169.254.0.0/16", "127.0.0.0/8", "240.0.0.0/4", "fe80::/10", "fc00::/7"} {
		if !slices.Contains(except, want) {
			t.Errorf("egress does not block %s", want)
		}
	}
	objs, err = generate.Generate(res, generate.App{NodeIPs: []string{"203.0.113.7", "2001:db8::7"}})
	if err != nil {
		t.Fatal(err)
	}
	except = egressExcept(t, objs)
	for _, want := range []string{"203.0.113.7/32", "2001:db8::7/128"} {
		if !slices.Contains(except, want) {
			t.Errorf("egress does not block the node address %s", want)
		}
	}
	if _, err := generate.Generate(res, generate.App{NodeIPs: []string{"not-an-ip"}}); err == nil {
		t.Error("a bad node address was accepted")
	}
}

// An app's objects and its dependency's never share a name, even when the
// app has a volume named like the dependency's.
func TestNamesDoNotCollideWithDependencies(t *testing.T) {
	webui := openWebUI(t, recipes.Inputs{})
	pg := resolve(t, shipped(t)["postgres"], recipes.Inputs{App: recipes.DependencyApp("chat", "db"), Namespace: "chat"})
	a, err := generate.Generate(webui, generate.App{Deps: []*recipes.Resolved{pg}})
	if err != nil {
		t.Fatal(err)
	}
	b, err := generate.Generate(pg, generate.App{Dependency: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := generate.CheckNames(a, b); err != nil {
		t.Fatal(err)
	}
	if find(t, b, "PersistentVolumeClaim", "chat-d-db-v-data") == nil || find(t, a, "PersistentVolumeClaim", "chat-v-data") == nil {
		t.Fatal("volume names")
	}
	// The same objects twice collide.
	if err := generate.CheckNames(a, a); err == nil || !strings.Contains(err.Error(), "two objects") {
		t.Errorf("duplicate names accepted: %v", err)
	}
	// A name past 63 characters is refused.
	long := resolve(t, shipped(t)["postgres"], recipes.Inputs{App: strings.Repeat("a", 60), Namespace: "x"})
	if _, err := generate.Generate(long, generate.App{}); err == nil || !strings.Contains(err.Error(), "longer than 63") {
		t.Errorf("long name accepted: %v", err)
	}
}

func TestNamespaceObject(t *testing.T) {
	res := resolve(t, shipped(t)["uptime-kuma"], recipes.Inputs{App: "status", Namespace: "team-a"})
	objs, err := generate.Generate(res, generate.App{})
	if err != nil {
		t.Fatal(err)
	}
	if objs[0].GetKind() != "Namespace" || objs[0].GetName() != "team-a" {
		t.Fatalf("first object is %s %s", objs[0].GetKind(), objs[0].GetName())
	}
	l := objs[0].GetLabels()
	if l["pod-security.kubernetes.io/enforce"] != "baseline" || l["pod-security.kubernetes.io/warn"] != "restricted" ||
		l["app.kubernetes.io/managed-by"] != "hatchyard" || l[generate.LabelApp] != "status" {
		t.Errorf("labels %v", l)
	}
}

func TestEphemeralStorage(t *testing.T) {
	res := resolve(t, shipped(t)["postgres"], recipes.Inputs{App: "db", Size: "medium"})
	objs, err := generate.Generate(res, generate.App{})
	if err != nil {
		t.Fatal(err)
	}
	spec := podsecurity.PodSpec(find(t, objs, "Deployment", "db"))
	ct := podsecurity.List(spec["containers"])[0]
	if got := podsecurity.Nested(ct, "resources", "limits", "ephemeral-storage"); got != "2Gi" {
		t.Errorf("medium ephemeral limit %v, want 2Gi", got)
	}
	for _, v := range podsecurity.List(spec["volumes"]) {
		if ed := podsecurity.Nested(v, "emptyDir"); ed != nil && podsecurity.Nested(ed, "sizeLimit") != "2Gi" {
			t.Errorf("emptyDir sizeLimit %v", podsecurity.Nested(ed, "sizeLimit"))
		}
	}
	lr := find(t, objs, "LimitRange", "")
	if podsecurity.Nested(podsecurity.List(podsecurity.Nested(lr, "spec", "limits"))[0], "max", "ephemeral-storage") == nil {
		t.Error("the LimitRange does not cap ephemeral storage")
	}
	q := find(t, objs, "ResourceQuota", "")
	if podsecurity.Nested(q, "spec", "hard", "limits.ephemeral-storage") == nil {
		t.Error("the quota does not cap ephemeral storage")
	}
}

func TestUserNamespacesOption(t *testing.T) {
	res := resolve(t, shipped(t)["uptime-kuma"], recipes.Inputs{App: "status"})
	for _, on := range []bool{false, true} {
		objs, err := generate.Generate(res, generate.App{UserNamespaces: on})
		if err != nil {
			t.Fatal(err)
		}
		spec := podsecurity.PodSpec(find(t, objs, "Deployment", "status"))
		if got := spec["hostUsers"]; (got == false) != on {
			t.Errorf("UserNamespaces=%v: hostUsers %v", on, got)
		}
	}
}

// The config hash is keyed by the install id: the same values give a
// different hash for another install.
func TestConfigHashIsKeyed(t *testing.T) {
	r := shipped(t)["postgres"]
	hash := func(id string) any {
		res := resolve(t, r, recipes.Inputs{App: "db", InstallID: id})
		objs, err := generate.Generate(res, generate.App{})
		if err != nil {
			t.Fatal(err)
		}
		return podsecurity.Nested(find(t, objs, "Deployment", "db"), "spec", "template", "metadata", "annotations", generate.AnnotConfigHash)
	}
	if hash("one") == hash("two") {
		t.Error("the hash does not depend on the install id")
	}
}
