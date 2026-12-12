package generate

import (
	"net/netip"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func ingressObj(name string, ann map[string]string) Object {
	o := Object{Object: map[string]any{"apiVersion": "networking.k8s.io/v1", "kind": "Ingress"}}
	o.SetName(name)
	if ann != nil {
		o.SetAnnotations(ann)
	}
	return o
}

func sourceRange(t *testing.T, o Object) []string {
	t.Helper()
	got, ok, err := unstructured.NestedStringSlice(o.Object, "spec", "ipAllowList", "sourceRange")
	if err != nil || !ok {
		t.Fatalf("no sourceRange: %v", o.Object)
	}
	return got
}

func TestAllowList(t *testing.T) {
	o, ref, err := AllowList("app-soap", "soap", []string{"203.0.113.0/24", "2001:db8::/48", "198.51.100.7/32"})
	if err != nil {
		t.Fatal(err)
	}
	if ref != "app-soap-hatchyard-allow@kubernetescrd" || o.GetKind() != "Middleware" || o.GetAPIVersion() != "traefik.io/v1alpha1" || o.GetNamespace() != "app-soap" || o.GetName() != AllowListName {
		t.Fatalf("%s %v", ref, o.Object)
	}
	if o.GetLabels()["app.kubernetes.io/managed-by"] != "hatchyard" {
		t.Fatalf("labels %v", o.GetLabels())
	}
	if got := sourceRange(t, o); !slices.Equal(got, []string{"203.0.113.0/24", "2001:db8::/48", "198.51.100.7/32"}) {
		t.Fatalf("sourceRange %v", got)
	}
	// No ipStrategy: Traefik matches the connection's address, never a
	// header a client can write.
	if _, ok, _ := unstructured.NestedMap(o.Object, "spec", "ipAllowList", "ipStrategy"); ok {
		t.Fatal("an ipStrategy was set")
	}
}

// Restricted with nothing listed refuses everyone: Traefik does not build
// an ipAllowList with an empty sourceRange, so the list is the IPv6 discard
// prefix, which holds no address any client comes from.
func TestAllowListLockedRefusesEveryone(t *testing.T) {
	o, _, err := AllowList("app-soap", "soap", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := sourceRange(t, o)
	if len(got) != 1 || got[0] != NobodyRange {
		t.Fatalf("locked sourceRange %v", got)
	}
	p := netip.MustParsePrefix(NobodyRange)
	for _, a := range []string{"203.0.113.5", "127.0.0.1", "10.42.0.1", "::1", "2001:db8::1", "fe80::1", "::ffff:203.0.113.5"} {
		if p.Contains(netip.MustParseAddr(a)) {
			t.Errorf("the nobody range holds %s", a)
		}
	}
}

func TestAllowListRefusesWhatTheGatewayNeverKeeps(t *testing.T) {
	for _, c := range []string{"0.0.0.0/0", "::/0", "203.0.113.5/24", "203.0.113.5", "::ffff:203.0.113.0/120", "fe80::/64%eth0", "garbage"} {
		if _, _, err := AllowList("app-soap", "soap", []string{c}); err == nil {
			t.Errorf("%q was accepted", c)
		}
	}
	if _, _, err := AllowList("", "soap", nil); err == nil {
		t.Error("no namespace was accepted")
	}
}

func TestAttachMiddlewareKeepsTheOthers(t *testing.T) {
	ref := "app-soap-hatchyard-allow@kubernetescrd"
	objs := []Object{
		ingressObj("a", nil),
		ingressObj("b", map[string]string{MiddlewaresAnnotation: "kube-system-other@kubernetescrd", "keep": "me"}),
		ingressObj("c", map[string]string{MiddlewaresAnnotation: ref + ", x@file"}),
		{Object: map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "s"}}},
	}
	AttachMiddleware(objs, ref)
	for i, want := range []string{ref, ref + ",kube-system-other@kubernetescrd", ref + ",x@file"} {
		if got := objs[i].GetAnnotations()[MiddlewaresAnnotation]; got != want {
			t.Errorf("%s: %q, want %q", objs[i].GetName(), got, want)
		}
	}
	if objs[1].GetAnnotations()["keep"] != "me" {
		t.Error("another annotation was lost")
	}
	if len(objs[3].GetAnnotations()) != 0 {
		t.Error("a Service was annotated")
	}
}

func TestRestrict(t *testing.T) {
	sets := [][]Object{{ingressObj("dep", nil)}, {ingressObj("top", nil), ingressObj("dom", nil)}}
	got, err := Restrict("app-soap", "soap", "anyone", []string{"203.0.113.0/24"}, sets)
	if err != nil || len(got[0]) != 1 || len(got[0][0].GetAnnotations()) != 0 {
		t.Fatalf("anyone changed the objects: %v", err)
	}
	got, err = Restrict("app-soap", "soap", "networks", []string{"203.0.113.0/24"}, sets)
	if err != nil {
		t.Fatal(err)
	}
	if got[0][0].GetKind() != "Middleware" {
		t.Fatalf("the Middleware is not first: %v", got[0][0].GetKind())
	}
	n := 0
	for _, set := range got {
		for _, o := range set {
			if o.GetKind() == "Ingress" {
				n++
				if o.GetAnnotations()[MiddlewaresAnnotation] != "app-soap-hatchyard-allow@kubernetescrd" {
					t.Errorf("%s not restricted", o.GetName())
				}
			}
		}
	}
	if n != 3 {
		t.Fatalf("%d ingresses", n)
	}
	if err := CheckNames(got...); err != nil {
		t.Fatal(err)
	}
}
