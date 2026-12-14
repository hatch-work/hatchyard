package generate

import (
	"reflect"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/ingress"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// tunnelSets is an app's Ingresses as the generator makes them: two sets
// (the app and a dependency), each on the public entry point.
func tunnelSets(t *testing.T) [][]Object {
	t.Helper()
	var sets [][]Object
	for _, s := range []ingress.Spec{
		{Name: "web", Namespace: "app-wiki", Host: "wiki.example.com", Service: "web", Port: 80, Class: "traefik"},
		{Name: "api", Namespace: "app-wiki", Host: "api-wiki.example.com", Service: "api", Port: 8080, Class: "traefik"},
	} {
		o, err := IngressObject(ingress.Build(s))
		if err != nil {
			t.Fatal(err)
		}
		sets = append(sets, []Object{o})
	}
	return sets
}

func ingressesOf(sets [][]Object) []Object {
	var out []Object
	for _, set := range sets {
		for _, o := range set {
			if o.GetKind() == "Ingress" {
				out = append(out, o)
			}
		}
	}
	return out
}

var wikiTunnel = Tunnel{Workspace: "hatchyard", Block: "100.96.7.0/24"}

// With the block known, every Ingress is on the tunnel entry point only,
// behind the workspace's allow list (a copy in the app's namespace), then
// the door; nothing is left on the public entry point.
func TestTunnelAppRoutedOnTheTunnelEntryPoint(t *testing.T) {
	sets, err := Reach("app-wiki", "wiki", model.AllowTunnel, []string{"203.0.113.0/24"}, model.AccessMembers, wikiTunnel, tunnelSets(t))
	if err != nil {
		t.Fatal(err)
	}
	mw := sets[0][0]
	if mw.GetKind() != "Middleware" || mw.GetName() != "tunnel-only-hatchyard" || mw.GetNamespace() != "app-wiki" {
		t.Fatalf("first object %s %s/%s", mw.GetKind(), mw.GetNamespace(), mw.GetName())
	}
	ip, _, _ := unstructuredMap(mw.Object, "spec", "ipAllowList")
	if got := toStrings(ip["sourceRange"]); !reflect.DeepEqual(got, []string{"100.96.7.0/24"}) {
		t.Fatalf("sourceRange %v", got)
	}
	if _, set := ip["ipStrategy"]; set {
		t.Fatal("the tunnel allow list must check the PROXY client, not a header")
	}
	if sets[0][1].GetName() != DoorAuthName || sets[0][2].GetName() != DoorStripName {
		t.Fatalf("the door's Middlewares follow: %s %s", sets[0][1].GetName(), sets[0][2].GetName())
	}
	for _, set := range sets {
		for _, o := range set {
			if o.GetName() == AllowListName {
				t.Fatal("the public allow list is rendered for a tunnel app")
			}
		}
	}
	want := "app-wiki-tunnel-only-hatchyard@kubernetescrd,app-wiki-hatchyard-door@kubernetescrd,app-wiki-hatchyard-door-strip@kubernetescrd"
	ings := ingressesOf(sets)
	if len(ings) != 2 {
		t.Fatalf("%d Ingresses", len(ings))
	}
	for _, o := range ings {
		ann := o.GetAnnotations()
		if got := ann[ingress.EntrypointsAnnotation]; got != "tunnel" {
			t.Fatalf("%s: entry points %q, want exactly tunnel", o.GetName(), got)
		}
		if got := ann[MiddlewaresAnnotation]; got != want {
			t.Fatalf("%s: middlewares %q", o.GetName(), got)
		}
		if ann["traefik.ingress.kubernetes.io/router.tls.certresolver"] != ingress.Resolver {
			t.Fatalf("%s: the certificate resolver went: %v", o.GetName(), ann)
		}
		tls, _, _ := unstructuredSlice(o.Object, "spec", "tls")
		if len(tls) != 1 {
			t.Fatalf("%s: TLS hosts went: %v", o.GetName(), o.Object["spec"])
		}
	}
	// Open to anyone on the network: the allow list alone.
	sets, err = Reach("app-wiki", "wiki", model.AllowTunnel, nil, model.AccessAnyone, wikiTunnel, tunnelSets(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range ingressesOf(sets) {
		if got := o.GetAnnotations()[MiddlewaresAnnotation]; got != "app-wiki-tunnel-only-hatchyard@kubernetescrd" {
			t.Fatalf("%s: %q", o.GetName(), got)
		}
	}
}

// Without the block, the render is exactly what it was before the tunnel
// entry point existed: public entry point, nobody let in.
func TestTunnelAppWithoutBlockStaysClosed(t *testing.T) {
	before, err := Reach("app-wiki", "wiki", model.AllowTunnel, nil, model.AccessMembers, Tunnel{}, tunnelSets(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tun := range []Tunnel{{Workspace: "hatchyard"}} {
		got, err := Reach("app-wiki", "wiki", model.AllowTunnel, nil, model.AccessMembers, tun, tunnelSets(t))
		if err != nil || !reflect.DeepEqual(got, before) {
			t.Fatalf("%+v: %v\n%v\n%v", tun, err, got, before)
		}
	}
	if before[0][0].GetName() != AllowListName {
		t.Fatalf("first %s", before[0][0].GetName())
	}
	ip, _, _ := unstructuredMap(before[0][0].Object, "spec", "ipAllowList")
	if got := toStrings(ip["sourceRange"]); !reflect.DeepEqual(got, []string{NobodyRange}) {
		t.Fatalf("sourceRange %v", got)
	}
	for _, o := range ingressesOf(before) {
		if got := o.GetAnnotations()[ingress.EntrypointsAnnotation]; got != ingress.PublicEntryPoint {
			t.Fatalf("%s on %q", o.GetName(), got)
		}
	}
}

// A block or workspace Hatchyard would not make is refused, and nothing
// is rendered.
func TestTunnelAppBadBlockRefused(t *testing.T) {
	for _, tun := range []Tunnel{
		{Workspace: "hatchyard", Block: "0.0.0.0/0"},
		{Workspace: "hatchyard", Block: "100.96.7.1/24"},
		{Workspace: "hatchyard", Block: "100.96.0.0/16"},
		{Workspace: "hatchyard", Block: "100.96.7.0/25"},
		{Workspace: "hatchyard", Block: "::/0"},
		{Workspace: "hatchyard", Block: "fd00::/24"},
		{Workspace: "hatchyard", Block: "100.96.7.0"},
		{Workspace: "hatchyard", Block: "everyone"},
		{Workspace: "", Block: "100.96.7.0/24"},
		{Workspace: "Team_A", Block: "100.96.7.0/24"},
		{Workspace: "team-a,app-x-other", Block: "100.96.7.0/24"},
		{Workspace: strings.Repeat("a", 64), Block: "100.96.7.0/24"},
	} {
		sets, err := Reach("app-wiki", "wiki", model.AllowTunnel, nil, model.AccessAnyone, tun, tunnelSets(t))
		if err == nil || sets != nil {
			t.Fatalf("%+v accepted: %v", tun, sets)
		}
	}
}

// The tunnel is looked at for tunnel mode only.
func TestTunnelIgnoredForOtherModes(t *testing.T) {
	for _, mode := range []string{model.AllowAnyone, model.AllowNetworks, ""} {
		cidrs := []string{"203.0.113.0/24"}
		want, err := Reach("app-wiki", "wiki", mode, cidrs, model.AccessMembers, Tunnel{}, tunnelSets(t))
		if err != nil {
			t.Fatal(err)
		}
		got, err := Reach("app-wiki", "wiki", mode, cidrs, model.AccessMembers, wikiTunnel, tunnelSets(t))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%q: %v", mode, err)
		}
		for _, o := range ingressesOf(got) {
			if o.GetAnnotations()[ingress.EntrypointsAnnotation] != ingress.PublicEntryPoint {
				t.Fatalf("%q: %s left the public entry point", mode, o.GetName())
			}
		}
	}
}

func TestTunnelBlockBitsMatchTheTunnel(t *testing.T) {
	if TunnelBlockBits != tunnel.WorkspaceBits {
		t.Fatalf("TunnelBlockBits %d, tunnel.WorkspaceBits %d", TunnelBlockBits, tunnel.WorkspaceBits)
	}
}

func unstructuredSlice(o map[string]any, path ...string) ([]any, bool, error) {
	m, ok, _ := unstructuredMap(o, path[:len(path)-1]...)
	if !ok {
		return nil, false, nil
	}
	s, ok := m[path[len(path)-1]].([]any)
	return s, ok, nil
}
