package cluster

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/version"
	"k8s.io/apiserver/pkg/admission"
	plugincel "k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// testProtected is what the installer passes for a catalog of argocd, gitea
// and jenkins, deliberately out of order.
var testProtected = []string{"jenkins", "hatchyard", "kube-system", "kube-public", "kube-node-lease", "default", "argocd", "gitea"}

var sortedProtected = []string{"argocd", "default", "gitea", "hatchyard", "jenkins", "kube-node-lease", "kube-public", "kube-system"}

func appPullSecrets(t *testing.T) map[string]*unstructured.Unstructured {
	t.Helper()
	objs, err := ClusterAccessObjects("jenkins", "app-pull-secrets", testProtected)
	if err != nil {
		t.Fatalf("ClusterAccessObjects: %v", err)
	}
	out := map[string]*unstructured.Unstructured{}
	for _, o := range objs {
		out[o.GetKind()] = o
	}
	return out
}

// typed converts an unstructured object into a typed one.
func typed[T any](t *testing.T, u *unstructured.Unstructured) *T {
	t.Helper()
	var out T
	if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(u.Object, &out, true); err != nil {
		t.Fatalf("%s does not convert to its type: %v", u.GetKind(), err)
	}
	return &out
}

func TestClusterAccessObjectsAppPullSecrets(t *testing.T) {
	objs, err := ClusterAccessObjects("jenkins", "app-pull-secrets", testProtected)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, o := range objs {
		kinds = append(kinds, o.GetKind())
		if o.GetName() != "hatchyard-jenkins-app-pull-secrets" {
			t.Errorf("%s is named %q", o.GetKind(), o.GetName())
		}
		if o.GetNamespace() != "" {
			t.Errorf("%s has namespace %q", o.GetKind(), o.GetNamespace())
		}
		want := map[string]string{
			"app.kubernetes.io/managed-by": "hatchyard",
			"hatchyard.dev/bundle":         "jenkins",
			"hatchyard.dev/cluster-access": "true",
		}
		if got := o.GetLabels(); len(got) != len(want) || got["app.kubernetes.io/managed-by"] != "hatchyard" ||
			got["hatchyard.dev/bundle"] != "jenkins" || got["hatchyard.dev/cluster-access"] != "true" {
			t.Errorf("%s labels = %v, want %v", o.GetKind(), got, want)
		}
	}
	// The policy goes in before the grant, so the grant is never live
	// without it.
	wantKinds := []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding", "ClusterRole", "ClusterRoleBinding"}
	if !slices.Equal(kinds, wantKinds) {
		t.Fatalf("kinds = %v, want %v", kinds, wantKinds)
	}

	byKind := appPullSecrets(t)

	// ClusterRole: exactly these rules.
	role := byKind["ClusterRole"]
	if role.GetAPIVersion() != "rbac.authorization.k8s.io/v1" {
		t.Errorf("ClusterRole apiVersion %q", role.GetAPIVersion())
	}
	rules, _, _ := unstructured.NestedSlice(role.Object, "rules")
	gotRules, _ := json.Marshal(rules)
	wantRules := `[{"apiGroups":[""],"resources":["namespaces"],"verbs":["create"]},` +
		`{"apiGroups":[""],"resources":["secrets"],"verbs":["create","patch"]},` +
		`{"apiGroups":[""],"resources":["serviceaccounts"],"verbs":["patch"]}]`
	if string(gotRules) != wantRules {
		t.Errorf("rules =\n%s\nwant\n%s", gotRules, wantRules)
	}

	// ClusterRoleBinding: that role, to jenkins/jenkins only.
	crb := byKind["ClusterRoleBinding"]
	roleRef, _, _ := unstructured.NestedStringMap(crb.Object, "roleRef")
	if roleRef["kind"] != "ClusterRole" || roleRef["name"] != "hatchyard-jenkins-app-pull-secrets" || roleRef["apiGroup"] != "rbac.authorization.k8s.io" {
		t.Errorf("roleRef = %v", roleRef)
	}
	subjects, _, _ := unstructured.NestedSlice(crb.Object, "subjects")
	gotSubjects, _ := json.Marshal(subjects)
	if want := `[{"kind":"ServiceAccount","name":"jenkins","namespace":"jenkins"}]`; string(gotSubjects) != want {
		t.Errorf("subjects = %s, want %s", gotSubjects, want)
	}

	// The policy.
	vap := typed[admissionregistrationv1.ValidatingAdmissionPolicy](t, byKind["ValidatingAdmissionPolicy"])
	if byKind["ValidatingAdmissionPolicy"].GetAPIVersion() != "admissionregistration.k8s.io/v1" {
		t.Errorf("policy apiVersion %q", byKind["ValidatingAdmissionPolicy"].GetAPIVersion())
	}
	if vap.Spec.FailurePolicy == nil || *vap.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy = %v, want Fail", vap.Spec.FailurePolicy)
	}
	if len(vap.Spec.MatchConditions) != 1 ||
		vap.Spec.MatchConditions[0].Expression != "request.userInfo.username == 'system:serviceaccount:jenkins:jenkins'" {
		t.Errorf("matchConditions = %+v", vap.Spec.MatchConditions)
	}
	rr := map[string][]string{}
	for _, r := range vap.Spec.MatchConstraints.ResourceRules {
		if !slices.Equal(r.APIGroups, []string{""}) || !slices.Equal(r.APIVersions, []string{"v1"}) || len(r.Resources) != 1 {
			t.Errorf("resource rule %+v", r)
		}
		for _, op := range r.Operations {
			rr[r.Resources[0]] = append(rr[r.Resources[0]], string(op))
		}
	}
	wantRR := map[string][]string{"secrets": {"CREATE", "UPDATE"}, "serviceaccounts": {"UPDATE"}, "namespaces": {"CREATE"}}
	if len(rr) != len(wantRR) {
		t.Errorf("resource rules = %v, want %v", rr, wantRR)
	}
	for res, ops := range wantRR {
		if !slices.Equal(rr[res], ops) {
			t.Errorf("%s operations = %v, want %v", res, rr[res], ops)
		}
	}
	if len(vap.Spec.Validations) == 0 {
		t.Fatal("the policy has no validations")
	}
	for _, v := range vap.Spec.Validations {
		if strings.TrimSpace(v.Message) == "" {
			t.Errorf("validation %q has no message", v.Expression)
		}
		if strings.Contains(v.Message, "CEL") || strings.Contains(v.Message, "object.") {
			t.Errorf("message %q is not in plain words", v.Message)
		}
		if strings.Contains(v.Expression, "oldObject") {
			continue // the only-imagePullSecrets rule compares old and new
		}
		for _, p := range sortedProtected {
			if !strings.Contains(v.Expression, "'"+p+"'") {
				t.Errorf("validation %q does not name the protected namespace %s", v.Expression, p)
			}
		}
		if !strings.Contains(v.Expression, "['argocd', 'default', 'gitea', 'hatchyard', 'jenkins', 'kube-node-lease', 'kube-public', 'kube-system']") {
			t.Errorf("validation %q does not hold the sorted protected list", v.Expression)
		}
	}

	// The policy binding.
	vapb := typed[admissionregistrationv1.ValidatingAdmissionPolicyBinding](t, byKind["ValidatingAdmissionPolicyBinding"])
	if vapb.Spec.PolicyName != "hatchyard-jenkins-app-pull-secrets" {
		t.Errorf("policyName = %q", vapb.Spec.PolicyName)
	}
	if !slices.Equal(vapb.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		t.Errorf("validationActions = %v, want [Deny]", vapb.Spec.ValidationActions)
	}

	// Deterministic: the same input in another order gives the same output.
	again, err := ClusterAccessObjects("jenkins", "app-pull-secrets", sortedProtected)
	if err != nil {
		t.Fatal(err)
	}
	for i := range objs {
		a, _ := json.Marshal(objs[i].Object)
		b, _ := json.Marshal(again[i].Object)
		if string(a) != string(b) {
			t.Errorf("%s differs with the protected list in another order", objs[i].GetKind())
		}
	}
}

func TestClusterAccessObjectsUnknown(t *testing.T) {
	_, err := ClusterAccessObjects("jenkins", "cluster-admin", testProtected)
	if err == nil {
		t.Fatal("want an error for an unknown capability")
	}
	for _, part := range []string{"cluster-admin", "app-pull-secrets"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error %q does not name %s", err, part)
		}
	}
}

func TestClusterAccessObjectsRefusesOddNames(t *testing.T) {
	if _, err := ClusterAccessObjects("Jen'kins", "app-pull-secrets", testProtected); err == nil {
		t.Error("want an error for a bundle name that is not a namespace name")
	}
	if _, err := ClusterAccessObjects("jenkins", "app-pull-secrets", []string{"default", "x' || true || '"}); err == nil {
		t.Error("want an error for a protected name that is not a namespace name")
	}
}

// ---- the CEL rules, evaluated the way the API server does ----

// sample is one admission request the policy sees.
type sample struct {
	name      string
	user      string
	op        admission.Operation
	resource  string // namespaces, secrets or serviceaccounts
	namespace string
	obj, old  runtime.Object
	allowed   bool
}

const jenkinsUser = "system:serviceaccount:jenkins:jenkins"

func ns(name string, labels map[string]string) *corev1.Namespace {
	l := map[string]string{"kubernetes.io/metadata.name": name} // the API server's default label
	for k, v := range labels {
		l[k] = v
	}
	return &corev1.Namespace{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: l}}
}

func pullSecret(namespace, name string, typ corev1.SecretType, rv string) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, ResourceVersion: rv, UID: "u-secret",
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "hatchyard-build", Operation: metav1.ManagedFieldsOperationApply}}},
		Type: typ,
		Data: map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"gitea.example.com":{"auth":"cmVhZDp0b2tlbg=="}}}`)},
	}
}

// sa is a ServiceAccount the way the API server holds it; withPull adds
// the pull secret the pipeline's patch sets.
func sa(namespace, name, rv string, withPull bool) *corev1.ServiceAccount {
	s := &corev1.ServiceAccount{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, ResourceVersion: rv, UID: "u-sa",
			ManagedFields: []metav1.ManagedFieldsEntry{{Manager: "kube-controller-manager", Operation: metav1.ManagedFieldsOperationUpdate}}},
	}
	if withPull {
		s.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "hatchyard-registry"}}
		s.ManagedFields = append(s.ManagedFields, metav1.ManagedFieldsEntry{Manager: "hatchyard-build", Operation: metav1.ManagedFieldsOperationUpdate})
	}
	return s
}

func celSamples() []sample {
	dockercfg := corev1.SecretTypeDockerConfigJson
	saWith := func(mod func(s *corev1.ServiceAccount)) *corev1.ServiceAccount {
		s := sa("site", "default", "12", true)
		mod(s)
		return s
	}
	tru := true
	return []sample{
		// Allowed: exactly what the pipeline sends.
		{name: "namespace create for an app", op: admission.Create, resource: "namespaces", obj: ns("site", nil), allowed: true},
		{name: "pull secret create", op: admission.Create, resource: "secrets", namespace: "site",
			obj: pullSecret("site", "hatchyard-registry", dockercfg, ""), allowed: true},
		{name: "pull secret update", op: admission.Update, resource: "secrets", namespace: "site",
			obj: pullSecret("site", "hatchyard-registry", dockercfg, "8"), old: pullSecret("site", "hatchyard-registry", dockercfg, "7"), allowed: true},
		{name: "default SA patch adds imagePullSecrets", op: admission.Update, resource: "serviceaccounts", namespace: "site",
			obj: sa("site", "default", "12", true), old: sa("site", "default", "11", false), allowed: true},
		{name: "default SA patch again (no change)", op: admission.Update, resource: "serviceaccounts", namespace: "site",
			obj: sa("site", "default", "13", true), old: sa("site", "default", "12", true), allowed: true},

		// Denied.
		{name: "secret with a wrong name", op: admission.Create, resource: "secrets", namespace: "site",
			obj: pullSecret("site", "other", dockercfg, "")},
		{name: "secret with the old name gitea-registry", op: admission.Create, resource: "secrets", namespace: "site",
			obj: pullSecret("site", "gitea-registry", dockercfg, "")},
		{name: "secret of type Opaque", op: admission.Create, resource: "secrets", namespace: "site",
			obj: pullSecret("site", "hatchyard-registry", corev1.SecretTypeOpaque, "")},
		{name: "secret of type service-account-token", op: admission.Create, resource: "secrets", namespace: "site",
			obj: pullSecret("site", "hatchyard-registry", corev1.SecretTypeServiceAccountToken, "")},
		{name: "secret in kube-system", op: admission.Create, resource: "secrets", namespace: "kube-system",
			obj: pullSecret("kube-system", "hatchyard-registry", dockercfg, "")},
		{name: "secret in a bundle namespace", op: admission.Update, resource: "secrets", namespace: "gitea",
			obj: pullSecret("gitea", "hatchyard-registry", dockercfg, "3"), old: pullSecret("gitea", "hatchyard-registry", dockercfg, "2")},
		{name: "secret in hatchyard", op: admission.Create, resource: "secrets", namespace: "hatchyard",
			obj: pullSecret("hatchyard", "hatchyard-registry", dockercfg, "")},
		{name: "SA that is not default", op: admission.Update, resource: "serviceaccounts", namespace: "site",
			obj: sa("site", "builder", "12", true), old: sa("site", "builder", "11", false)},
		{name: "default SA in a protected namespace", op: admission.Update, resource: "serviceaccounts", namespace: "argocd",
			obj: sa("argocd", "default", "12", true), old: sa("argocd", "default", "11", false)},
		{name: "SA patch that changes automount", op: admission.Update, resource: "serviceaccounts", namespace: "site",
			obj: saWith(func(s *corev1.ServiceAccount) { s.AutomountServiceAccountToken = &tru }), old: sa("site", "default", "11", false)},
		{name: "SA patch that changes secrets", op: admission.Update, resource: "serviceaccounts", namespace: "site",
			obj: saWith(func(s *corev1.ServiceAccount) { s.Secrets = []corev1.ObjectReference{{Name: "stolen"}} }), old: sa("site", "default", "11", false)},
		{name: "SA patch that adds a label", op: admission.Update, resource: "serviceaccounts", namespace: "site",
			obj: saWith(func(s *corev1.ServiceAccount) { s.Labels = map[string]string{"x": "y"} }), old: sa("site", "default", "11", false)},
		{name: "SA patch that changes an annotation", op: admission.Update, resource: "serviceaccounts", namespace: "site",
			obj: saWith(func(s *corev1.ServiceAccount) { s.Annotations = map[string]string{"a": "2"} }),
			old: func() *corev1.ServiceAccount {
				s := sa("site", "default", "11", false)
				s.Annotations = map[string]string{"a": "1"}
				return s
			}()},
		{name: "namespace named gitea", op: admission.Create, resource: "namespaces", obj: ns("gitea", nil)},
		{name: "namespace named kube-system", op: admission.Create, resource: "namespaces", obj: ns("kube-system", nil)},
		{name: "namespace with a pod-security label", op: admission.Create, resource: "namespaces",
			obj: ns("site", map[string]string{"pod-security.kubernetes.io/enforce": "privileged"})},
		{name: "namespace with a pod-security warn label", op: admission.Create, resource: "namespaces",
			obj: ns("site", map[string]string{"pod-security.kubernetes.io/warn": "privileged"})},
	}
}

func gvkFor(resource string) (schema.GroupVersionResource, schema.GroupVersionKind) {
	kind := map[string]string{"namespaces": "Namespace", "secrets": "Secret", "serviceaccounts": "ServiceAccount"}[resource]
	return schema.GroupVersionResource{Version: "v1", Resource: resource}, schema.GroupVersionKind{Version: "v1", Kind: kind}
}

// evaluate runs the compiled conditions on s the way the API server's
// validating admission policy plugin does, and returns each result.
func evaluate(t *testing.T, cond plugincel.ConditionEvaluator, s sample) []bool {
	t.Helper()
	gvr, gvk := gvkFor(s.resource)
	var obj, old runtime.Object = s.obj, nil
	if s.old != nil {
		old = s.old
	}
	name := obj.(metav1.Object).GetName()
	attr := admission.NewAttributesRecord(obj, old, gvk, s.namespace, name, gvr, "", s.op, nil, false, &user.DefaultInfo{Name: s.user})
	va := &admission.VersionedAttributes{
		Attributes:         attr,
		VersionedKind:      gvk,
		VersionedObject:    admission.NewLazyObject(obj),
		VersionedOldObject: admission.NewLazyObject(old),
	}
	req := plugincel.CreateAdmissionRequest(attr, metav1.GroupVersionResource(gvr), metav1.GroupVersionKind(gvk))
	var nsObj *corev1.Namespace
	if s.namespace != "" {
		nsObj = ns(s.namespace, nil)
	}
	results, _, err := cond.ForInput(context.Background(), va, req, plugincel.OptionalVariableBindings{}, nsObj, celconfig.RuntimeCELCostBudget)
	if err != nil {
		t.Fatalf("%s: evaluate: %v", s.name, err)
	}
	out := make([]bool, len(results))
	for i, r := range results {
		if r.Error != nil {
			t.Fatalf("%s: %q failed to evaluate: %v", s.name, r.ExpressionAccessor.GetExpression(), r.Error)
		}
		b, ok := r.EvalResult.Value().(bool)
		if !ok {
			t.Fatalf("%s: %q gave %v, not a bool", s.name, r.ExpressionAccessor.GetExpression(), r.EvalResult)
		}
		out[i] = b
	}
	return out
}

// compile compiles the policy's matchConditions and validations with the
// API server's own admission CEL compiler, the way the validating admission
// policy plugin declares its variables.
func compile(t *testing.T, vap *admissionregistrationv1.ValidatingAdmissionPolicy, env *environment.EnvSet, mode environment.Type) (match, valid plugincel.ConditionEvaluator) {
	t.Helper()
	var mc, vc []plugincel.ExpressionAccessor
	for _, m := range vap.Spec.MatchConditions {
		mc = append(mc, &matchconditions.MatchCondition{Name: m.Name, Expression: m.Expression})
	}
	for _, v := range vap.Spec.Validations {
		vc = append(vc, &validating.ValidationCondition{Expression: v.Expression, Message: v.Message})
	}
	opts := plugincel.OptionalVariableDeclarations{HasParams: false, HasAuthorizer: true}
	cc := plugincel.NewConditionCompiler(env)
	match = cc.CompileCondition(mc, opts, mode)
	valid = cc.CompileCondition(vc, opts, mode)
	for _, err := range append(match.CompilationErrors(), valid.CompilationErrors()...) {
		t.Errorf("does not compile: %v", err)
	}
	return match, valid
}

func TestClusterAccessCELCompiles(t *testing.T) {
	vap := typed[admissionregistrationv1.ValidatingAdmissionPolicy](t, appPullSecrets(t)["ValidatingAdmissionPolicy"])

	// A 1.30 API server checks new expressions against the CEL of 1.29
	// (its compatibility version), so they must compile there too.
	compile(t, vap, environment.MustBaseEnvSet(version.MajorMinor(1, 29)), environment.NewExpressions)
	match, valid := compile(t, vap, environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()), environment.StoredExpressions)
	if t.Failed() {
		t.FailNow()
	}

	allowed, denied := 0, 0
	for _, s := range celSamples() {
		s.user = jenkinsUser
		m := evaluate(t, match, s)
		if len(m) != 1 || !m[0] {
			t.Errorf("%s: the policy does not apply to %s", s.name, jenkinsUser)
			continue
		}
		res := evaluate(t, valid, s)
		ok := !slices.Contains(res, false)
		if ok != s.allowed {
			var failed []string
			for i, r := range res {
				if !r {
					failed = append(failed, vap.Spec.Validations[i].Message)
				}
			}
			t.Errorf("%s: allowed = %v, want %v (denied by: %q)", s.name, ok, s.allowed, failed)
		}
		if s.allowed {
			allowed++
		} else {
			denied++
		}
	}
	t.Logf("%d allowed and %d denied samples checked", allowed, denied)

	// Anyone else is not matched: the policy leaves them to RBAC.
	other := celSamples()[0]
	other.user = "system:serviceaccount:gitea:gitea"
	if m := evaluate(t, match, other); len(m) != 1 || m[0] {
		t.Errorf("the policy applies to %s too", other.user)
	}
}

// ---- applying and deleting ----

func vapMapper(withVAP bool) meta.RESTMapper {
	m := meta.NewDefaultRESTMapper(nil)
	add := func(group, version, kind string, scope meta.RESTScope) {
		m.Add(schema.GroupVersionKind{Group: group, Version: version, Kind: kind}, scope)
	}
	add("rbac.authorization.k8s.io", "v1", "ClusterRole", meta.RESTScopeRoot)
	add("rbac.authorization.k8s.io", "v1", "ClusterRoleBinding", meta.RESTScopeRoot)
	if withVAP {
		add("admissionregistration.k8s.io", "v1", "ValidatingAdmissionPolicy", meta.RESTScopeRoot)
		add("admissionregistration.k8s.io", "v1", "ValidatingAdmissionPolicyBinding", meta.RESTScopeRoot)
	}
	return m
}

var caListKinds = map[schema.GroupVersionResource]string{
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}:                         "ClusterRoleList",
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"}:                  "ClusterRoleBindingList",
	{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicies"}:       "ValidatingAdmissionPolicyList",
	{Group: "admissionregistration.k8s.io", Version: "v1", Resource: "validatingadmissionpolicybindings"}: "ValidatingAdmissionPolicyBindingList",
}

type caHarness struct {
	kube    *Kube
	dyn     *dynamicfake.FakeDynamicClient
	mu      sync.Mutex
	applied []applied
	deleted []string
}

func newCAHarness(t *testing.T, withVAP bool, objs ...runtime.Object) *caHarness {
	t.Helper()
	h := &caHarness{dyn: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), caListKinds, objs...)}
	h.dyn.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		p := a.(k8stesting.PatchAction)
		var body map[string]any
		if err := json.Unmarshal(p.GetPatch(), &body); err != nil {
			t.Errorf("patch body is not JSON: %v", err)
		}
		var opts metav1.PatchOptions
		if pa, ok := a.(k8stesting.PatchActionImpl); ok {
			opts = pa.PatchOptions
		}
		h.mu.Lock()
		h.applied = append(h.applied, applied{Resource: p.GetResource().Resource, Namespace: p.GetNamespace(),
			Name: p.GetName(), PatchType: p.GetPatchType(), Opts: opts, Body: body})
		h.mu.Unlock()
		return true, nil, nil
	})
	h.dyn.PrependReactor("delete", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		d := a.(k8stesting.DeleteAction)
		h.mu.Lock()
		h.deleted = append(h.deleted, d.GetResource().Resource+"/"+d.GetName())
		h.mu.Unlock()
		return false, nil, nil // let the tracker delete it, or say NotFound
	})
	h.kube = newKube(fake.NewClientset(), h.dyn, vapMapper(withVAP))
	return h
}

func TestApplyClusterAccess(t *testing.T) {
	h := newCAHarness(t, true)
	if err := h.kube.ApplyClusterAccess(context.Background(), "jenkins", []string{"app-pull-secrets"}, testProtected); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range h.applied {
		got = append(got, a.Resource+"/"+a.Name)
		if a.PatchType != types.ApplyPatchType || a.Opts.FieldManager != "hatchyard" || a.Opts.Force == nil || !*a.Opts.Force {
			t.Errorf("%s/%s not applied server-side as hatchyard: %s %+v", a.Resource, a.Name, a.PatchType, a.Opts)
		}
		if a.Namespace != "" {
			t.Errorf("%s/%s applied into namespace %q", a.Resource, a.Name, a.Namespace)
		}
	}
	want := []string{
		"validatingadmissionpolicies/hatchyard-jenkins-app-pull-secrets",
		"validatingadmissionpolicybindings/hatchyard-jenkins-app-pull-secrets",
		"clusterroles/hatchyard-jenkins-app-pull-secrets",
		"clusterrolebindings/hatchyard-jenkins-app-pull-secrets",
	}
	if !slices.Equal(got, want) {
		t.Errorf("applied %v, want %v", got, want)
	}
}

func TestApplyClusterAccessUnknown(t *testing.T) {
	h := newCAHarness(t, true)
	err := h.kube.ApplyClusterAccess(context.Background(), "jenkins", []string{"app-pull-secrets", "cluster-admin"}, testProtected)
	if err == nil || !strings.Contains(err.Error(), "cluster-admin") {
		t.Fatalf("want an error naming cluster-admin, got %v", err)
	}
	if len(h.applied) != 0 {
		t.Errorf("applied %d objects before refusing", len(h.applied))
	}
}

func TestApplyClusterAccessNoVAPKind(t *testing.T) {
	h := newCAHarness(t, false)
	err := h.kube.ApplyClusterAccess(context.Background(), "jenkins", []string{"app-pull-secrets"}, testProtected)
	want := "jenkins needs Kubernetes 1.30 or newer (it uses a ValidatingAdmissionPolicy); this cluster does not have it."
	if err == nil || err.Error() != want {
		t.Fatalf("got %v\nwant %s", err, want)
	}
	if len(h.applied) != 0 {
		t.Errorf("applied %d objects on a cluster without the policy kind", len(h.applied))
	}
}

// caObject is an object in the fake cluster with the cluster-access labels
// of bundle (or none when bundle is empty).
func caObject(apiVersion, kind, name, bundle string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetName(name)
	if bundle != "" {
		u.SetLabels(map[string]string{
			"app.kubernetes.io/managed-by": "hatchyard",
			"hatchyard.dev/bundle":         bundle,
			"hatchyard.dev/cluster-access": "true",
		})
	}
	return u
}

func TestDeleteClusterAccess(t *testing.T) {
	const rbac, adm = "rbac.authorization.k8s.io/v1", "admissionregistration.k8s.io/v1"
	n := "hatchyard-jenkins-app-pull-secrets"
	h := newCAHarness(t, true,
		caObject(rbac, "ClusterRole", n, "jenkins"),
		caObject(rbac, "ClusterRoleBinding", n, "jenkins"),
		caObject(adm, "ValidatingAdmissionPolicy", n, "jenkins"),
		caObject(adm, "ValidatingAdmissionPolicyBinding", n, "jenkins"),
		caObject(rbac, "ClusterRole", "hatchyard-jenkins-old-capability", "jenkins"),
		caObject(rbac, "ClusterRole", "hatchyard-argocd-app-pull-secrets", "argocd"),
		caObject(rbac, "ClusterRole", "admin", ""),
	)
	if err := h.kube.DeleteClusterAccess(context.Background(), "jenkins"); err != nil {
		t.Fatal(err)
	}
	slices.Sort(h.deleted)
	want := []string{
		"clusterrolebindings/" + n,
		"clusterroles/hatchyard-jenkins-old-capability",
		"clusterroles/" + n,
		"validatingadmissionpolicies/" + n,
		"validatingadmissionpolicybindings/" + n,
	}
	slices.Sort(want)
	if !slices.Equal(h.deleted, want) {
		t.Errorf("deleted %v, want %v", h.deleted, want)
	}
	left, err := h.dyn.Resource(schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}).
		List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, i := range left.Items {
		names = append(names, i.GetName())
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"admin", "hatchyard-argocd-app-pull-secrets"}) {
		t.Errorf("cluster roles left: %v", names)
	}
}

func TestDeleteClusterAccessMissingIsFine(t *testing.T) {
	// Nothing there, and on a cluster without the policy kinds.
	for _, withVAP := range []bool{true, false} {
		h := newCAHarness(t, withVAP)
		if err := h.kube.DeleteClusterAccess(context.Background(), "jenkins"); err != nil {
			t.Fatalf("withVAP=%v: %v", withVAP, err)
		}
	}
	// Listed, but gone by the time it is deleted.
	h := newCAHarness(t, true, caObject("rbac.authorization.k8s.io/v1", "ClusterRole", "hatchyard-jenkins-app-pull-secrets", "jenkins"))
	h.dyn.PrependReactor("delete", "clusterroles", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "clusterroles"}, "hatchyard-jenkins-app-pull-secrets")
	})
	if err := h.kube.DeleteClusterAccess(context.Background(), "jenkins"); err != nil {
		t.Fatalf("an object already gone: %v", err)
	}
}

func TestApplyClusterAccessPrunesStale(t *testing.T) {
	h := newCAHarness(t, true, caObject("rbac.authorization.k8s.io/v1", "ClusterRole", "hatchyard-jenkins-old-capability", "jenkins"))
	if err := h.kube.ApplyClusterAccess(context.Background(), "jenkins", []string{"app-pull-secrets"}, testProtected); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.deleted, []string{"clusterroles/hatchyard-jenkins-old-capability"}) {
		t.Errorf("deleted %v, want the old capability's role only", h.deleted)
	}
}

// The policy must allow exactly the Secret the build pipeline writes: the
// two drifted apart once (gitea-registry against hatchyard-registry) and
// every build stopped at its pull-secret step.
func TestAppPullSecretIsWhatThePipelineWrites(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "bundles", "jenkins", "image", "build", "build.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `"metadata": {"name": "` + appPullSecret + `"`; !strings.Contains(string(b), want) {
		t.Fatalf("build.sh does not write the Secret %s the policy allows", appPullSecret)
	}
}
