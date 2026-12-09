package cluster

import (
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BuildNamespace is where every image build and scan runs: the engine's
// builds (internal/engine/build) and the gateway's build queue
// (internal/builds). It holds no standing credential.
const BuildNamespace = "hatchyard-build"

// gatewayBuildRole names the gateway's Role in BuildNamespace.
const gatewayBuildRole = "hatchyard-gateway-builds"

// BuildNamespaceObject is the build namespace: pod security baseline
// enforced (kaniko runs as root in its own container, which restricted
// refuses).
func BuildNamespaceObject() *corev1.Namespace {
	return &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{
			Name: BuildNamespace,
			Labels: map[string]string{
				podSecurityEnforce:             "baseline",
				"app.kubernetes.io/managed-by": "hatchyard",
			},
		},
	}
}

// gatewayBuildObjects are what the gateway's build queue may do, and only
// in BuildNamespace: start a build or scan Job (create it suspended, start
// it, follow it, delete it), give it the credential Secret it owns, read
// its pod and log, and check that the namespace's NetworkPolicies and
// quota are in place before it builds. It cannot read or change a Secret,
// a NetworkPolicy or the quota, and it has nothing of this anywhere else.
// The installer, not the gateway, makes the namespace's policies
// (internal/engine/build.Prepare), because they hold the node's addresses.
func gatewayBuildObjects() []any {
	role := &rbacv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
		ObjectMeta: objMeta(gatewayBuildRole, BuildNamespace),
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"create", "get", "list", "patch", "delete"}},
			{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"create"}},
			{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list"}},
			{APIGroups: []string{""}, Resources: []string{"pods/log"}, Verbs: []string{"get"}},
			{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"}, Verbs: []string{"get"}},
			{APIGroups: []string{""}, Resources: []string{"resourcequotas"}, Verbs: []string{"get"}},
		},
	}
	binding := &rbacv1.RoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
		ObjectMeta: objMeta(gatewayBuildRole, BuildNamespace),
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: gatewayBuildRole},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: gatewayName, Namespace: gatewayNamespace}},
	}
	return []any{role, binding}
}
