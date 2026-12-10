package cluster

import (
	"context"
	"slices"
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
		if !slices.Equal(r.Verbs, []string{"create"}) && !slices.Equal(r.ResourceNames, []string{"hatchyard-waker"}) {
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
	ing := &networkingv1.Ingress{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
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
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout",
		"metadata": map[string]any{"name": "chat", "namespace": namespace},
		"spec":     spec,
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
