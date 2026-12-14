package generate

import (
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func doorIngress(name, mws string) Object {
	o := Object{Object: map[string]any{"apiVersion": "networking.k8s.io/v1", "kind": "Ingress", "metadata": map[string]any{"name": name, "namespace": "app-wiki"}}}
	if mws != "" {
		o.SetAnnotations(map[string]string{MiddlewaresAnnotation: mws})
	}
	return o
}

func TestDoorRoutingAnyoneNeedsNothing(t *testing.T) {
	for _, a := range []string{"", model.AccessAnyone} {
		objs, refs, err := DoorRouting("app-wiki", "wiki", a)
		if err != nil || objs != nil || refs != nil {
			t.Fatalf("%q: %v %v %v", a, objs, refs, err)
		}
	}
}

func TestDoorRoutingForwardAuth(t *testing.T) {
	objs, refs, err := DoorRouting("app-wiki", "wiki", model.AccessMembers)
	if err != nil || len(objs) != 2 {
		t.Fatalf("%v %v", objs, err)
	}
	if refs[0] != "app-wiki-hatchyard-door@kubernetescrd" || refs[1] != "app-wiki-hatchyard-door-strip@kubernetescrd" {
		t.Fatalf("refs %v", refs)
	}
	fa, _, _ := unstructuredMap(objs[0].Object, "spec", "forwardAuth")
	if fa["address"] != "http://hatchyard.hatchyard.svc.cluster.local/api/door/check" || fa["trustForwardHeader"] != false {
		t.Fatalf("forwardAuth %v", fa)
	}
	if got := strings.Trim(strings.Join(toStrings(fa["authRequestHeaders"]), ","), ","); got != "Accept,Cookie" {
		t.Fatalf("request headers %q: Authorization and the rest stay with the app", got)
	}
	if got := strings.Join(toStrings(fa["authResponseHeaders"]), ","); got != "X-Hatchyard-User,X-Hatchyard-Role" {
		t.Fatalf("response headers %q", got)
	}
	pl, _, _ := unstructuredMap(objs[1].Object, "spec", "plugin", "doorstrip")
	if pl["cookiePrefix"] != "__Host-hatchyard-door" {
		t.Fatalf("strip %v", pl)
	}
	for _, o := range objs {
		if o.GetNamespace() != "app-wiki" || o.GetLabels()["app.kubernetes.io/managed-by"] != "hatchyard" {
			t.Fatalf("%s: %v", o.GetName(), o.Object["metadata"])
		}
	}
}

// The order is explicit: ipAllowList, forwardAuth, strip, then any other.
func TestReachOrdersTheMiddlewares(t *testing.T) {
	sets := [][]Object{{doorIngress("web", "app-wiki-other@kubernetescrd")}, {doorIngress("api", "")}}
	sets, err := Reach("app-wiki", "wiki", model.AllowNetworks, []string{"203.0.113.0/24"}, model.AccessMembers, Tunnel{}, sets)
	if err != nil {
		t.Fatal(err)
	}
	if k := []string{sets[0][0].GetName(), sets[0][1].GetName(), sets[0][2].GetName()}; k[0] != AllowListName || k[1] != DoorAuthName || k[2] != DoorStripName {
		t.Fatalf("Middlewares first: %v", k)
	}
	want := "app-wiki-hatchyard-allow@kubernetescrd,app-wiki-hatchyard-door@kubernetescrd,app-wiki-hatchyard-door-strip@kubernetescrd"
	if got := sets[0][3].GetAnnotations()[MiddlewaresAnnotation]; got != want+",app-wiki-other@kubernetescrd" {
		t.Fatalf("web: %s", got)
	}
	if got := sets[1][0].GetAnnotations()[MiddlewaresAnnotation]; got != want {
		t.Fatalf("api: %s", got)
	}
	// Applied twice, nothing doubles.
	setMiddlewares(sets[1], []string{"app-wiki-hatchyard-allow@kubernetescrd", "app-wiki-hatchyard-door@kubernetescrd", "app-wiki-hatchyard-door-strip@kubernetescrd"})
	if got := sets[1][0].GetAnnotations()[MiddlewaresAnnotation]; got != want {
		t.Fatalf("again: %s", got)
	}
	// The door alone.
	only, err := Reach("app-wiki", "wiki", model.AllowAnyone, nil, model.AccessMembers, Tunnel{}, [][]Object{{doorIngress("web", "")}})
	if err != nil || only[0][2].GetAnnotations()[MiddlewaresAnnotation] != "app-wiki-hatchyard-door@kubernetescrd,app-wiki-hatchyard-door-strip@kubernetescrd" {
		t.Fatalf("door only: %v", err)
	}
	// Neither: nothing changes.
	none, err := Reach("app-wiki", "wiki", model.AllowAnyone, nil, model.AccessAnyone, Tunnel{}, [][]Object{{doorIngress("web", "")}})
	if err != nil || len(none[0]) != 1 || none[0][0].GetAnnotations()[MiddlewaresAnnotation] != "" {
		t.Fatalf("anyone: %v", none)
	}
}

func unstructuredMap(o map[string]any, path ...string) (map[string]any, bool, error) {
	cur := o
	for _, p := range path {
		next, ok := cur[p].(map[string]any)
		if !ok {
			return nil, false, nil
		}
		cur = next
	}
	return cur, true, nil
}

func toStrings(v any) []string {
	var out []string
	if l, ok := v.([]any); ok {
		for _, x := range l {
			out = append(out, x.(string))
		}
	}
	return out
}
