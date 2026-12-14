package cluster

import (
	"context"
	"slices"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apiserver/pkg/admission"
	plugincel "k8s.io/apiserver/pkg/admission/plugin/cel"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
)

const gatewaySAUser = "system:serviceaccount:hatchyard:hatchyard-gateway"

// The policy goes in before the grants it limits, and the waker Role may
// touch only the waker Ingress (and create, which cannot name it).
func TestGatewaySleepObjectsOrderAndRole(t *testing.T) {
	_, order := gatewayDocs(t, testGatewayOpts())
	at := func(k string) int {
		i := slices.Index(order, k)
		if i < 0 {
			t.Fatalf("no %s in %v", k, order)
		}
		return i
	}
	if at("ValidatingAdmissionPolicy/hatchyard-gateway-sleep") > at("ClusterRole/hatchyard-gateway") ||
		at("ValidatingAdmissionPolicyBinding/hatchyard-gateway-sleep") > at("ClusterRole/hatchyard-gateway") ||
		at("ValidatingAdmissionPolicyBinding/hatchyard-gateway-sleep") > at("Role/hatchyard-waker") {
		t.Fatalf("the policy comes after the grants: %v", order)
	}
	docs, _ := gatewayDocs(t, testGatewayOpts())
	var role rbacv1.Role
	decodeDoc(t, docs, "Role/hatchyard-waker", &role)
	for _, r := range role.Rules {
		if !slices.Equal(r.APIGroups, []string{"networking.k8s.io"}) || !slices.Equal(r.Resources, []string{"ingresses"}) {
			t.Fatalf("waker role rule %+v", r)
		}
		if !slices.Equal(r.Verbs, []string{"create"}) && !slices.Equal(r.ResourceNames, []string{"hatchyard-waker", "hatchyard-door", "hatchyard-waker-tunnel", "hatchyard-door-tunnel"}) {
			t.Fatalf("waker role rule not held to the waker: %+v", r)
		}
	}
	var dep appsv1.Deployment
	decodeDoc(t, docs, "Deployment/hatchyard-gateway", &dep)
	env := map[string]string{}
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["HATCHYARD_TRAEFIK_METRICS"] != "http://traefik-metrics.kube-system.svc:9100/metrics" || env["HATCHYARD_INGRESS_CLASS"] != "traefik" {
		t.Fatalf("sleep settings: %v", env)
	}

	// IP mode: apps are not served, nothing sleeps, no grant for it.
	o := testGatewayOpts()
	o.Domain, o.IP = "", "192.0.2.10"
	ipDocs, _ := gatewayDocs(t, o)
	for k := range ipDocs {
		if k == "Role/hatchyard-waker" || k == "ValidatingAdmissionPolicy/hatchyard-gateway-sleep" {
			t.Errorf("IP mode has %s", k)
		}
	}
	var cr rbacv1.ClusterRole
	decodeDoc(t, ipDocs, "ClusterRole/hatchyard-gateway", &cr)
	for _, r := range cr.Rules {
		if slices.Contains(r.Resources, "deployments/scale") {
			t.Error("IP mode may scale workloads")
		}
	}
}

type sleepSample struct {
	name      string
	user      string
	resource  string // deployments, statefulsets or ingresses
	namespace string
	nsLabels  map[string]string
	op        admission.Operation
	obj       runtime.Object
	allowed   bool
}

func wakerIng(name, namespace string, mod func(*networkingv1.Ingress)) *networkingv1.Ingress {
	path := func(svc string) networkingv1.HTTPIngressPath {
		return networkingv1.HTTPIngressPath{Path: "/", Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
			Name: svc, Port: networkingv1.ServiceBackendPort{Number: 80}}}}
	}
	// As tools/kube writes them: the tunnel ones on the tunnel entry
	// point behind the tunnel allow list, the others on websecure.
	ann := map[string]string{"traefik.ingress.kubernetes.io/router.entrypoints": "websecure"}
	if strings.HasSuffix(name, "-tunnel") {
		ann = map[string]string{"traefik.ingress.kubernetes.io/router.entrypoints": "tunnel",
			"traefik.ingress.kubernetes.io/router.middlewares": "hatchyard-tunnel-only-hatchyard@kubernetescrd"}
	}
	ing := &networkingv1.Ingress{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: ann},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{
			{Host: "a.example.com", IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{path("hatchyard")}}}},
		}},
	}
	if mod != nil {
		mod(ing)
	}
	return ing
}

func scaleObj(namespace, name string) *autoscalingv1.Scale {
	return &autoscalingv1.Scale{TypeMeta: metav1.TypeMeta{APIVersion: "autoscaling/v1", Kind: "Scale"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: autoscalingv1.ScaleSpec{Replicas: 0}}
}

func TestGatewaySleepPolicyCEL(t *testing.T) {
	docs, _ := gatewayDocs(t, testGatewayOpts())
	var vap admissionregistrationv1.ValidatingAdmissionPolicy
	decodeDoc(t, docs, "ValidatingAdmissionPolicy/hatchyard-gateway-sleep", &vap)
	compile(t, &vap, environment.MustBaseEnvSet(version.MajorMinor(1, 29)), environment.NewExpressions)
	match, valid := compile(t, &vap, environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()), environment.StoredExpressions)
	if t.Failed() {
		t.FailNow()
	}
	app := map[string]string{"app.kubernetes.io/managed-by": "hatchyard", "hatchyard.dev/app-id": "0123456789abcdef0123456789abcdef"}
	data := map[string]string{"app.kubernetes.io/managed-by": "hatchyard"}
	samples := []sleepSample{
		{name: "scale an app's deployment", resource: "deployments", namespace: "app-chat", nsLabels: app, op: admission.Update, obj: scaleObj("app-chat", "chat"), allowed: true},
		{name: "scale an app's database", resource: "statefulsets", namespace: "app-chat", nsLabels: app, op: admission.Update, obj: scaleObj("app-chat", "chat-d-db"), allowed: true},
		{name: "scale a shared database", resource: "statefulsets", namespace: "hatchyard-data", nsLabels: data, op: admission.Update, obj: scaleObj("hatchyard-data", "postgres")},
		{name: "scale coredns", resource: "deployments", namespace: "kube-system", op: admission.Update, obj: scaleObj("kube-system", "coredns")},
		{name: "scale a building block", resource: "deployments", namespace: "gitea", nsLabels: data, op: admission.Update, obj: scaleObj("gitea", "gitea")},
		{name: "scale in an app- namespace not made by Hatchyard", resource: "deployments", namespace: "app-hand", nsLabels: map[string]string{"hatchyard.dev/app-id": "x"}, op: admission.Update, obj: scaleObj("app-hand", "x")},
		{name: "scale the gateway", resource: "deployments", namespace: "hatchyard", nsLabels: data, op: admission.Update, obj: scaleObj("hatchyard", "hatchyard-gateway")},
		{name: "create the waker", resource: "ingresses", namespace: "hatchyard", op: admission.Create, obj: wakerIng("hatchyard-waker", "hatchyard", nil), allowed: true},
		{name: "update the waker", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-waker", "hatchyard", nil), allowed: true},
		{name: "create the door", resource: "ingresses", namespace: "hatchyard", op: admission.Create, obj: wakerIng("hatchyard-door", "hatchyard", nil), allowed: true},
		{name: "create the waker's tunnel ingress", resource: "ingresses", namespace: "hatchyard", op: admission.Create, obj: wakerIng("hatchyard-waker-tunnel", "hatchyard", nil), allowed: true},
		{name: "update the door's tunnel ingress", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-door-tunnel", "hatchyard", nil), allowed: true},
		{name: "a tunnel ingress routed elsewhere", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-waker-tunnel", "hatchyard", func(i *networkingv1.Ingress) {
			i.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Name = "something-else"
		})},
		{name: "a tunnel ingress in an app namespace", resource: "ingresses", namespace: "app-chat", op: admission.Create, obj: wakerIng("hatchyard-waker-tunnel", "app-chat", nil)},
		{name: "a name like a tunnel ingress", resource: "ingresses", namespace: "hatchyard", op: admission.Create, obj: wakerIng("hatchyard-waker-tunnel-2", "hatchyard", nil)},
		{name: "another tunnel name", resource: "ingresses", namespace: "hatchyard", op: admission.Create, obj: wakerIng("hatchyard-tunnel", "hatchyard", nil)},
		{name: "a tunnel ingress on websecure", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-waker-tunnel", "hatchyard", func(i *networkingv1.Ingress) {
			i.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] = "websecure"
		})},
		{name: "a tunnel ingress on both entry points", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-door-tunnel", "hatchyard", func(i *networkingv1.Ingress) {
			i.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] = "tunnel,websecure"
		})},
		{name: "a tunnel ingress without the allow list", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-waker-tunnel", "hatchyard", func(i *networkingv1.Ingress) {
			delete(i.Annotations, "traefik.ingress.kubernetes.io/router.middlewares")
		})},
		{name: "a tunnel ingress with another middleware first", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-waker-tunnel", "hatchyard", func(i *networkingv1.Ingress) {
			i.Annotations["traefik.ingress.kubernetes.io/router.middlewares"] = "hatchyard-other@kubernetescrd,hatchyard-tunnel-only-hatchyard@kubernetescrd"
		})},
		{name: "a tunnel ingress naming another namespace's allow list", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-waker-tunnel", "hatchyard", func(i *networkingv1.Ingress) {
			i.Annotations["traefik.ingress.kubernetes.io/router.middlewares"] = "app-x-tunnel-only-hatchyard@kubernetescrd"
		})},
		{name: "a tunnel ingress with no annotations", resource: "ingresses", namespace: "hatchyard", op: admission.Create, obj: wakerIng("hatchyard-door-tunnel", "hatchyard", func(i *networkingv1.Ingress) {
			i.Annotations = nil
		})},
		{name: "the public waker on the tunnel", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-waker", "hatchyard", func(i *networkingv1.Ingress) {
			i.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] = "tunnel"
		})},
		{name: "the public door on both entry points", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-door", "hatchyard", func(i *networkingv1.Ingress) {
			i.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] = "websecure,tunnel"
		})},
		{name: "the public waker with no entry point", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-waker", "hatchyard", func(i *networkingv1.Ingress) {
			i.Annotations = nil
		})},
		{name: "another ingress in hatchyard", resource: "ingresses", namespace: "hatchyard", op: admission.Create, obj: wakerIng("other", "hatchyard", nil)},
		{name: "the gateway's own ingress", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard", "hatchyard", nil)},
		{name: "a waker routed elsewhere", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-waker", "hatchyard", func(i *networkingv1.Ingress) {
			i.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Name = "something-else"
		})},
		{name: "a waker with a default backend", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-waker", "hatchyard", func(i *networkingv1.Ingress) {
			i.Spec.DefaultBackend = &networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{Name: "hatchyard", Port: networkingv1.ServiceBackendPort{Number: 80}}}
		})},
		{name: "a waker with a resource backend", resource: "ingresses", namespace: "hatchyard", op: admission.Update, obj: wakerIng("hatchyard-waker", "hatchyard", func(i *networkingv1.Ingress) {
			i.Spec.Rules[0].HTTP.Paths[0].Backend = networkingv1.IngressBackend{Resource: &corev1.TypedLocalObjectReference{Kind: "x", Name: "y"}}
		})},
	}
	for _, s := range samples {
		s.user = gatewaySAUser
		if m := evalSleep(t, match, s); len(m) != 1 || !m[0] {
			t.Errorf("%s: the policy does not apply to the gateway", s.name)
			continue
		}
		res := evalSleep(t, valid, s)
		if ok := !slices.Contains(res, false); ok != s.allowed {
			t.Errorf("%s: allowed = %v, want %v (%v)", s.name, ok, s.allowed, res)
		}
	}
	other := samples[0]
	other.user = "system:serviceaccount:argocd:argocd-application-controller"
	if m := evalSleep(t, match, other); len(m) != 1 || m[0] {
		t.Error("the policy applies to another account")
	}
}

func evalSleep(t *testing.T, cond plugincel.ConditionEvaluator, s sleepSample) []bool {
	t.Helper()
	var gvr schema.GroupVersionResource
	var gvk schema.GroupVersionKind
	sub := ""
	if s.resource == "ingresses" {
		gvr = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "ingresses"}
		gvk = schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "Ingress"}
	} else {
		gvr = schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: s.resource}
		gvk = schema.GroupVersionKind{Group: "autoscaling", Version: "v1", Kind: "Scale"}
		sub = "scale"
	}
	name := s.obj.(metav1.Object).GetName()
	attr := admission.NewAttributesRecord(s.obj, nil, gvk, s.namespace, name, gvr, sub, s.op, nil, false, &user.DefaultInfo{Name: s.user})
	va := &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvk, VersionedObject: admission.NewLazyObject(s.obj), VersionedOldObject: admission.NewLazyObject(nil)}
	req := plugincel.CreateAdmissionRequest(attr, metav1.GroupVersionResource(gvr), metav1.GroupVersionKind(gvk))
	results, _, err := cond.ForInput(context.Background(), va, req, plugincel.OptionalVariableBindings{}, ns(s.namespace, s.nsLabels), celconfig.RuntimeCELCostBudget)
	if err != nil {
		t.Fatalf("%s: %v", s.name, err)
	}
	out := make([]bool, len(results))
	for i, r := range results {
		if r.Error != nil {
			t.Fatalf("%s: %q failed: %v", s.name, r.ExpressionAccessor.GetExpression(), r.Error)
		}
		out[i], _ = r.EvalResult.Value().(bool)
	}
	return out
}

// rolloutObj is an Argo Rollout as the API server sees it, changed by mod.
func rolloutObj(namespace string, mod func(spec map[string]any)) *unstructured.Unstructured {
	return rolloutObjMeta(namespace, mod, nil)
}

// rolloutObjMeta is rolloutObj with its metadata changed by meta too.
func rolloutObjMeta(namespace string, mod func(spec map[string]any), meta func(m map[string]any)) *unstructured.Unstructured {
	spec := map[string]any{
		"replicas": int64(1),
		"selector": map[string]any{"matchLabels": map[string]any{"app": "chat"}},
		"template": map[string]any{
			"metadata": map[string]any{"labels": map[string]any{"app": "chat"}},
			"spec":     map[string]any{"containers": []any{map[string]any{"name": "app", "image": "example.com/chat:1"}}},
		},
		"strategy": map[string]any{"blueGreen": map[string]any{"activeService": "chat", "autoPromotionEnabled": true}},
	}
	if mod != nil {
		mod(spec)
	}
	m := map[string]any{"name": "chat", "namespace": namespace, "labels": map[string]any{"app": "chat"}, "resourceVersion": "7", "generation": int64(3)}
	if meta != nil {
		meta(m)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout",
		"metadata": m,
		"spec":     spec,
		"status":   map[string]any{"phase": "Healthy"},
	}}
}

// The policy holds the gateway's Rollout rights to app namespaces, and a
// write of a Rollout itself to its restart (spec.restartAt).
func TestGatewaySleepPolicyRollouts(t *testing.T) {
	docs, _ := gatewayDocs(t, testGatewayOpts())
	var vap admissionregistrationv1.ValidatingAdmissionPolicy
	decodeDoc(t, docs, "ValidatingAdmissionPolicy/hatchyard-gateway-sleep", &vap)
	match, valid := compile(t, &vap, environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()), environment.StoredExpressions)
	if t.Failed() {
		t.FailNow()
	}
	app := map[string]string{"app.kubernetes.io/managed-by": "hatchyard", "hatchyard.dev/app-id": "0123456789abcdef0123456789abcdef"}
	restart := func(spec map[string]any) { spec["restartAt"] = "2026-12-10T10:00:00Z" }
	gvr := schema.GroupVersionResource{Group: "argoproj.io", Version: "v1alpha1", Resource: "rollouts"}
	gvk := schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Rollout"}
	for _, tc := range []struct {
		name      string
		namespace string
		labels    map[string]string
		sub       string
		old, obj  runtime.Object
		allowed   bool
	}{
		{name: "restart an app's rollout", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObj("app-chat", restart), allowed: true},
		{name: "scale an app's rollout", namespace: "app-chat", labels: app, sub: "scale", obj: scaleObj("app-chat", "chat"), allowed: true},
		{name: "restart a rollout outside an app", namespace: "gitea", old: rolloutObj("gitea", nil), obj: rolloutObj("gitea", restart)},
		{name: "scale a rollout outside an app", namespace: "kube-system", sub: "scale", obj: scaleObj("kube-system", "chat")},
		{name: "change a rollout's image", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObj("app-chat", func(s map[string]any) {
			s["template"].(map[string]any)["spec"] = map[string]any{"containers": []any{map[string]any{"name": "app", "image": "example.com/other:1"}}}
		})},
		{name: "change a rollout's strategy", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObj("app-chat", func(s map[string]any) {
			s["strategy"] = map[string]any{"canary": map[string]any{}}
		})},
		{name: "scale a rollout through its spec", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObj("app-chat", func(s map[string]any) { s["replicas"] = int64(5) })},
		{name: "point a rollout at another workload", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObj("app-chat", func(s map[string]any) {
			s["workloadRef"] = map[string]any{"kind": "Deployment", "name": "other"}
		})},
		// The whole object is held, not a list of fields.
		{name: "pause a rollout", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObj("app-chat", func(s map[string]any) { s["paused"] = true })},
		{name: "change a rollout's selector", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObj("app-chat", func(s map[string]any) {
			s["selector"] = map[string]any{"matchLabels": map[string]any{"app": "other"}}
		})},
		{name: "change a rollout's min ready seconds", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObj("app-chat", func(s map[string]any) { s["minReadySeconds"] = int64(30) })},
		{name: "drop a rollout's strategy", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObj("app-chat", func(s map[string]any) { delete(s, "strategy") })},
		{name: "relabel a rollout", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObjMeta("app-chat", restart, func(m map[string]any) {
			m["labels"] = map[string]any{"app": "other"}
		})},
		{name: "annotate a rollout", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObjMeta("app-chat", restart, func(m map[string]any) {
			m["annotations"] = map[string]any{"x": "y"}
		})},
		{name: "give a rollout a finalizer", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObjMeta("app-chat", restart, func(m map[string]any) {
			m["finalizers"] = []any{"example.com/hold"}
		})},
		{name: "give a rollout an owner", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObjMeta("app-chat", restart, func(m map[string]any) {
			m["ownerReferences"] = []any{map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "name": "x", "uid": "1"}}
		})},
		{name: "restart a rollout the server bumps", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", nil), obj: rolloutObjMeta("app-chat", restart, func(m map[string]any) {
			m["generation"], m["resourceVersion"] = int64(4), "8"
			m["managedFields"] = []any{map[string]any{"manager": "hatchyard-gateway", "operation": "Update"}}
		}), allowed: true},
		{name: "restart a rollout again", namespace: "app-chat", labels: app, old: rolloutObj("app-chat", restart), obj: rolloutObj("app-chat", func(s map[string]any) { s["restartAt"] = "2026-12-10T11:00:00Z" }), allowed: true},
	} {
		kind := gvk
		if tc.sub == "scale" {
			kind = schema.GroupVersionKind{Group: "autoscaling", Version: "v1", Kind: "Scale"}
		}
		attr := admission.NewAttributesRecord(tc.obj, tc.old, kind, tc.namespace, "chat", gvr, tc.sub, admission.Update, nil, false, &user.DefaultInfo{Name: gatewaySAUser})
		va := &admission.VersionedAttributes{Attributes: attr, VersionedKind: kind, VersionedObject: admission.NewLazyObject(tc.obj), VersionedOldObject: admission.NewLazyObject(tc.old)}
		req := plugincel.CreateAdmissionRequest(attr, metav1.GroupVersionResource(gvr), metav1.GroupVersionKind(kind))
		eval := func(cond plugincel.ConditionEvaluator) []bool {
			results, _, err := cond.ForInput(context.Background(), va, req, plugincel.OptionalVariableBindings{}, ns(tc.namespace, tc.labels), celconfig.RuntimeCELCostBudget)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			out := make([]bool, len(results))
			for i, r := range results {
				if r.Error != nil {
					t.Fatalf("%s: %q failed: %v", tc.name, r.ExpressionAccessor.GetExpression(), r.Error)
				}
				out[i], _ = r.EvalResult.Value().(bool)
			}
			return out
		}
		if m := eval(match); len(m) != 1 || !m[0] {
			t.Errorf("%s: the policy does not apply to the gateway", tc.name)
			continue
		}
		if ok := !slices.Contains(eval(valid), false); ok != tc.allowed {
			t.Errorf("%s: allowed = %v, want %v", tc.name, ok, tc.allowed)
		}
	}
	// The policy is matched for Rollouts: rights without it would be
	// unbounded.
	found := false
	for _, r := range vap.Spec.MatchConstraints.ResourceRules {
		if slices.Equal(r.APIGroups, []string{"argoproj.io"}) && slices.Contains(r.Resources, "rollouts") && slices.Contains(r.Resources, "rollouts/scale") {
			found = true
		}
	}
	if !found {
		t.Error("the policy does not match Rollouts")
	}
}

// deploymentObj is a Deployment, changed by mod.
func deploymentObj(namespace string, mod func(*appsv1.Deployment)) *appsv1.Deployment {
	d := &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: namespace, Labels: map[string]string{"app": "web"}, ResourceVersion: "7", Generation: 3,
			Annotations: map[string]string{"deployment.kubernetes.io/revision": "2"}},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "example.com/web:1"}}},
			},
		},
	}
	if mod != nil {
		mod(d)
	}
	return d
}

// The gateway's cluster-wide right to patch a Deployment is held to a
// restart: the restart annotation of its pod template, in any namespace
// (kube.deployment_restart works everywhere), and nothing else.
func TestGatewayRestartPolicyDeployments(t *testing.T) {
	for _, o := range []GatewayOpts{testGatewayOpts(), func() GatewayOpts {
		o := testGatewayOpts()
		o.Domain, o.IP = "", "192.0.2.10"
		return o
	}()} {
		_, order := gatewayDocs(t, o)
		if slices.Index(order, "ValidatingAdmissionPolicyBinding/hatchyard-gateway-restart") > slices.Index(order, "ClusterRole/hatchyard-gateway") ||
			!slices.Contains(order, "ValidatingAdmissionPolicy/hatchyard-gateway-restart") {
			t.Fatalf("the restart policy is missing or after the grant (ip %q): %v", o.IP, order)
		}
	}
	docs, _ := gatewayDocs(t, testGatewayOpts())
	var vap admissionregistrationv1.ValidatingAdmissionPolicy
	decodeDoc(t, docs, "ValidatingAdmissionPolicy/hatchyard-gateway-restart", &vap)
	compile(t, &vap, environment.MustBaseEnvSet(version.MajorMinor(1, 29)), environment.NewExpressions)
	match, valid := compile(t, &vap, environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()), environment.StoredExpressions)
	if t.Failed() {
		t.FailNow()
	}
	restart := func(d *appsv1.Deployment) {
		d.Spec.Template.Annotations = map[string]string{"hatchyard.dev/restartedAt": "2026-12-10T10:00:00Z"}
	}
	both := func(fs ...func(*appsv1.Deployment)) func(*appsv1.Deployment) {
		return func(d *appsv1.Deployment) {
			for _, f := range fs {
				f(d)
			}
		}
	}
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	gvk := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	for _, tc := range []struct {
		name      string
		namespace string
		old, obj  runtime.Object
		allowed   bool
	}{
		{name: "restart an app's deployment", namespace: "app-chat", old: deploymentObj("app-chat", nil), obj: deploymentObj("app-chat", restart), allowed: true},
		{name: "restart a building block", namespace: "gitea", old: deploymentObj("gitea", nil), obj: deploymentObj("gitea", restart), allowed: true},
		{name: "restart again", namespace: "gitea", old: deploymentObj("gitea", restart), obj: deploymentObj("gitea", func(d *appsv1.Deployment) {
			d.Spec.Template.Annotations = map[string]string{"hatchyard.dev/restartedAt": "2026-12-10T11:00:00Z"}
		}), allowed: true},
		{name: "a restart the server bumps", namespace: "gitea", old: deploymentObj("gitea", nil), obj: deploymentObj("gitea", both(restart, func(d *appsv1.Deployment) {
			d.Generation, d.ResourceVersion = 4, "8"
			d.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "hatchyard-gateway", Operation: metav1.ManagedFieldsOperationUpdate}}
		})), allowed: true},
		{name: "change the image", namespace: "gitea", old: deploymentObj("gitea", nil), obj: deploymentObj("gitea", both(restart, func(d *appsv1.Deployment) {
			d.Spec.Template.Spec.Containers[0].Image = "example.com/other:1"
		}))},
		{name: "scale through the spec", namespace: "app-chat", old: deploymentObj("app-chat", nil), obj: deploymentObj("app-chat", func(d *appsv1.Deployment) { d.Spec.Replicas = ptr(int32(5)) })},
		{name: "pause it", namespace: "gitea", old: deploymentObj("gitea", nil), obj: deploymentObj("gitea", func(d *appsv1.Deployment) { d.Spec.Paused = true })},
		{name: "another template annotation", namespace: "gitea", old: deploymentObj("gitea", nil), obj: deploymentObj("gitea", func(d *appsv1.Deployment) {
			d.Spec.Template.Annotations = map[string]string{"hatchyard.dev/restartedAt": "x", "other": "y"}
		})},
		{name: "a template label", namespace: "gitea", old: deploymentObj("gitea", nil), obj: deploymentObj("gitea", both(restart, func(d *appsv1.Deployment) {
			d.Spec.Template.Labels["extra"] = "y"
		}))},
		{name: "drop the restart annotation's neighbour", namespace: "gitea", old: deploymentObj("gitea", func(d *appsv1.Deployment) {
			d.Spec.Template.Annotations = map[string]string{"keep": "me"}
		}), obj: deploymentObj("gitea", restart)},
		{name: "relabel the deployment", namespace: "gitea", old: deploymentObj("gitea", nil), obj: deploymentObj("gitea", both(restart, func(d *appsv1.Deployment) { d.Labels["app"] = "other" }))},
		{name: "annotate the deployment", namespace: "gitea", old: deploymentObj("gitea", nil), obj: deploymentObj("gitea", both(restart, func(d *appsv1.Deployment) {
			d.Annotations["x"] = "y"
		}))},
		{name: "give it a finalizer", namespace: "gitea", old: deploymentObj("gitea", nil), obj: deploymentObj("gitea", func(d *appsv1.Deployment) { d.Finalizers = []string{"example.com/hold"} })},
	} {
		attr := admission.NewAttributesRecord(tc.obj, tc.old, gvk, tc.namespace, "web", gvr, "", admission.Update, nil, false, &user.DefaultInfo{Name: gatewaySAUser})
		va := &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvk, VersionedObject: admission.NewLazyObject(tc.obj), VersionedOldObject: admission.NewLazyObject(tc.old)}
		req := plugincel.CreateAdmissionRequest(attr, metav1.GroupVersionResource(gvr), metav1.GroupVersionKind(gvk))
		eval := func(cond plugincel.ConditionEvaluator) []bool {
			results, _, err := cond.ForInput(context.Background(), va, req, plugincel.OptionalVariableBindings{}, ns(tc.namespace, nil), celconfig.RuntimeCELCostBudget)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			out := make([]bool, len(results))
			for i, r := range results {
				if r.Error != nil {
					t.Fatalf("%s: %q failed: %v", tc.name, r.ExpressionAccessor.GetExpression(), r.Error)
				}
				out[i], _ = r.EvalResult.Value().(bool)
			}
			return out
		}
		if m := eval(match); len(m) != 1 || !m[0] {
			t.Errorf("%s: the policy does not apply to the gateway", tc.name)
			continue
		}
		if ok := !slices.Contains(eval(valid), false); ok != tc.allowed {
			t.Errorf("%s: allowed = %v, want %v", tc.name, ok, tc.allowed)
		}
	}
	// Only the Deployment itself is matched: its scale subresource is the
	// sleep policy's.
	rules := vap.Spec.MatchConstraints.ResourceRules
	if len(rules) != 1 || !slices.Equal(rules[0].Resources, []string{"deployments"}) || !slices.Equal(rules[0].APIGroups, []string{"apps"}) {
		t.Fatalf("rules %+v", rules)
	}
}
