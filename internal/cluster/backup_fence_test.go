package cluster

import (
	"context"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

// The backup namespace holds the restic key and the bucket's keys, so it
// is fenced: restricted pods only, no Role or RoleBinding of anyone's, no
// foreign pod, every pod's traffic denied; and a service account outside
// the trusted namespaces that could read its Secrets or start pods there
// is named.
func TestBackupNamespaceFence(t *testing.T) {
	ns := "hatchyard-backups"
	k, typed := appKube(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{"pod-security.kubernetes.io/enforce": "privileged"}}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "read-secrets", Namespace: ns},
			Rules: []rbacv1.PolicyRule{{Verbs: []string{"get"}, Resources: []string{"secrets"}, APIGroups: []string{""}}}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "jenkins-reads", Namespace: ns},
			RoleRef:  rbacv1.RoleRef{Kind: "Role", Name: "read-secrets"},
			Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "jenkins", Namespace: "jenkins"}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "stranger", Namespace: ns}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ours", Namespace: ns, Labels: map[string]string{"hatchyard.dev/role": "backup"}}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "jenkins", Namespace: "jenkins"}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "app-blog"}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "argocd-application-controller", Namespace: "argocd"}},
	)
	ctx := context.Background()
	if err := k.FenceNamespace(ctx, ns); err != nil {
		t.Fatal(err)
	}
	got, _ := typed.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
	if got.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Errorf("labels %v", got.Labels)
	}
	rbs, _ := typed.RbacV1().RoleBindings(ns).List(ctx, metav1.ListOptions{})
	roles, _ := typed.RbacV1().Roles(ns).List(ctx, metav1.ListOptions{})
	if len(rbs.Items) != 0 || len(roles.Items) != 0 {
		t.Errorf("the fence left %d RoleBindings and %d Roles; it allows none", len(rbs.Items), len(roles.Items))
	}
	pods, _ := typed.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
	if len(pods.Items) != 1 || pods.Items[0].Name != "ours" {
		t.Errorf("pods left %v", pods.Items)
	}
	np, err := typed.NetworkingV1().NetworkPolicies(ns).Get(ctx, "hatchyard-backup-fence", metav1.GetOptions{})
	if err != nil || len(np.Spec.PodSelector.MatchLabels) != 0 || len(np.Spec.Egress) != 0 || len(np.Spec.Ingress) != 0 || len(np.Spec.PolicyTypes) != 2 {
		t.Errorf("fence policy %+v %v", np, err)
	}
	// A new namespace is made fenced.
	if err := k.FenceNamespace(ctx, "fresh"); err != nil {
		t.Fatal(err)
	}
	if fresh, _ := typed.CoreV1().Namespaces().Get(ctx, "fresh", metav1.GetOptions{}); fresh.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Errorf("new namespace labels %v", fresh.Labels)
	}

	// The API server's answers: Jenkins's service account (say, through a
	// ClusterRoleBinding) may create pods in the backup namespace.
	var asked []string
	typed.PrependReactor("create", "subjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sar := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		asked = append(asked, sar.Spec.User)
		if ra := sar.Spec.ResourceAttributes; ra.Namespace != ns && ra.Namespace != "" {
			t.Errorf("asked about namespace %s", sar.Spec.ResourceAttributes.Namespace)
		}
		sar.Status.Allowed = sar.Spec.User == "system:serviceaccount:jenkins:jenkins" && sar.Spec.ResourceAttributes.Resource == "pods"
		return true, sar, nil
	})
	who, err := k.WhoCanReach(ctx, ns, []string{"kube-system", "argocd", ns})
	if err != nil || len(who) != 1 || !strings.HasPrefix(who[0], "jenkins/jenkins (create pods") {
		t.Fatalf("who %v %v", who, err)
	}
	if len(asked) < len(reachChecks)+1 {
		t.Errorf("the app's service account was not checked for everything: %d questions", len(asked))
	}
	for _, u := range asked {
		if strings.Contains(u, ":argocd:") {
			t.Error("a trusted namespace's service account was checked")
		}
	}
}

// Changing a running pod, adding an ephemeral container, minting a
// token, opening the network, acting as someone else, granting oneself
// rights, or the kubelet's exec: each one is a way in, and each is asked.
// The cluster-wide ones are asked with no namespace.
func TestBackupFenceAsksEveryWayIn(t *testing.T) {
	ns := "hatchyard-backups"
	want := map[string]bool{
		"patch pods": false, "update pods": false, "patch pods/ephemeralcontainers": false,
		"create serviceaccounts/token": false, "create networkpolicies": false, "patch networkpolicies": false,
		"impersonate users": true, "impersonate groups": true, "impersonate serviceaccounts": false,
		"bind roles": false, "escalate roles": false, "bind clusterroles": true, "escalate clusterroles": true,
		"create clusterrolebindings": true, "get nodes/proxy": true, "create nodes/proxy": true,
	}
	for what, cluster := range want {
		k, typed := appKube(&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "operators"}})
		typed.PrependReactor("create", "subjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
			sar := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
			ra := sar.Spec.ResourceAttributes
			got := ra.Verb + " " + ra.Resource
			if ra.Subresource != "" {
				got += "/" + ra.Subresource
			}
			if got == what {
				if cluster != (ra.Namespace == "") {
					t.Errorf("%s asked in namespace %q", what, ra.Namespace)
				}
				sar.Status.Allowed = true
			}
			return true, sar, nil
		})
		who, err := k.WhoCanReach(context.Background(), ns, nil)
		if err != nil || len(who) != 1 || !strings.Contains(who[0], what) {
			t.Errorf("%s: %v %v", what, who, err)
		}
	}
}
