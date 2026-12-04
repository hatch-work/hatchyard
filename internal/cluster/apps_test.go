package cluster

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func appKube(objs ...runtime.Object) (*Kube, *fake.Clientset) {
	typed := fake.NewClientset(objs...)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{rolloutGVR: "RolloutList"})
	return newKube(typed, dyn, testMapper()), typed
}

func appLabels(app string) map[string]string {
	return map[string]string{
		"pod-security.kubernetes.io/enforce": "baseline",
		"pod-security.kubernetes.io/warn":    "restricted",
		"pod-security.kubernetes.io/audit":   "restricted",
		ManagedByLabel:                       "hatchyard",
		AppLabel:                             app,
	}
}

func TestEnsureAppNamespaceCreatesWithLabels(t *testing.T) {
	k, typed := appKube()
	ctx := context.Background()
	if err := k.EnsureAppNamespace(ctx, "app-status", appLabels("status")); err != nil {
		t.Fatal(err)
	}
	ns, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{})
	if err != nil || ns.Labels["pod-security.kubernetes.io/enforce"] != "baseline" || ns.Labels["pod-security.kubernetes.io/warn"] != "restricted" || ns.Labels[AppLabel] != "status" {
		t.Fatalf("namespace %+v %v", ns.Labels, err)
	}
	// Again is fine.
	if err := k.EnsureAppNamespace(ctx, "app-status", appLabels("status")); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureAppNamespaceIsAClosedException(t *testing.T) {
	k, _ := appKube(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-taken", Labels: map[string]string{"owner": "someone"}}})
	ctx := context.Background()
	privileged := appLabels("x")
	privileged["pod-security.kubernetes.io/enforce"] = "privileged"
	extra := appLabels("x")
	extra["something"] = "else"
	for _, tc := range []struct {
		ns     string
		labels map[string]string
		want   string
	}{
		{"gitea", appLabels("gitea"), "not an app namespace"},
		{"hatchyard", appLabels("x"), "not an app namespace"},
		{"kube-system", appLabels("x"), "not an app namespace"},
		{"app-x", privileged, "may not be"},
		{"app-x", extra, "may not carry"},
		{"app-taken", appLabels("taken"), "not app taken's"},
	} {
		err := k.EnsureAppNamespace(ctx, tc.ns, tc.labels)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %v: err %v, want %q", tc.ns, tc.labels, err, tc.want)
		}
	}
}

func TestEnsureAppNamespaceNeverLowersAndClearsRetention(t *testing.T) {
	l := appLabels("status")
	l["pod-security.kubernetes.io/enforce"] = "restricted"
	l[DeleteAfterLabel] = "2026-12-01"
	k, typed := appKube(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-status", Labels: l}})
	ctx := context.Background()
	if err := k.EnsureAppNamespace(ctx, "app-status", appLabels("status")); err != nil {
		t.Fatal(err)
	}
	ns, _ := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{})
	if ns.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Fatalf("lowered to %q", ns.Labels["pod-security.kubernetes.io/enforce"])
	}
	if _, ok := ns.Labels[DeleteAfterLabel]; ok {
		t.Fatal("the delete-after mark stayed on a reinstalled app")
	}
}

func TestIngressHostsAndNodeIPs(t *testing.T) {
	k, _ := appKube(
		&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "gitea", Namespace: "gitea"}, Spec: networkingv1.IngressSpec{
			Rules: []networkingv1.IngressRule{{Host: "Gitea.Example.com."}},
			TLS:   []networkingv1.IngressTLS{{Hosts: []string{"gitea.example.com", "git.example.com"}}},
		}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: "10.0.0.5"}, {Type: corev1.NodeExternalIP, Address: "203.0.113.7"}, {Type: corev1.NodeHostName, Address: "n1"},
		}}},
	)
	ctx := context.Background()
	hosts, err := k.IngressHosts(ctx)
	if err != nil || len(hosts) != 2 || hosts[0].Host != "gitea.example.com" || hosts[1].Host != "git.example.com" || hosts[0].Namespace != "gitea" {
		t.Fatalf("hosts %+v %v", hosts, err)
	}
	ips, err := k.NodeIPs(ctx)
	if err != nil || strings.Join(ips, ",") != "10.0.0.5,203.0.113.7" {
		t.Fatalf("ips %v %v", ips, err)
	}
}

func TestRemoveAppKeepsVolumesSevenDays(t *testing.T) {
	managed := func(m metav1.ObjectMeta) metav1.ObjectMeta {
		m.Namespace = "app-status"
		m.Labels = map[string]string{ManagedByLabel: "hatchyard", AppLabel: "status"}
		return m
	}
	k, typed := appKube(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-status", Labels: appLabels("status")}},
		&appsv1.Deployment{ObjectMeta: managed(metav1.ObjectMeta{Name: "status"})},
		&corev1.Service{ObjectMeta: managed(metav1.ObjectMeta{Name: "status"})},
		&corev1.Secret{ObjectMeta: managed(metav1.ObjectMeta{Name: "status"})},
		&corev1.ConfigMap{ObjectMeta: managed(metav1.ObjectMeta{Name: "status-env"})},
		&networkingv1.Ingress{ObjectMeta: managed(metav1.ObjectMeta{Name: "status-h-http"})},
		&corev1.PersistentVolumeClaim{ObjectMeta: managed(metav1.ObjectMeta{Name: "status-v-data"})},
	)
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	if err := k.RemoveApp(ctx, "app-status", false, now); err != nil {
		t.Fatal(err)
	}
	if d, _ := typed.AppsV1().Deployments("app-status").List(ctx, metav1.ListOptions{}); len(d.Items) != 0 {
		t.Fatal("the deployment stayed")
	}
	if s, _ := typed.CoreV1().Secrets("app-status").List(ctx, metav1.ListOptions{}); len(s.Items) != 0 {
		t.Fatal("the secret stayed")
	}
	if i, _ := typed.NetworkingV1().Ingresses("app-status").List(ctx, metav1.ListOptions{}); len(i.Items) != 0 {
		t.Fatal("the ingress stayed")
	}
	pvc, err := typed.CoreV1().PersistentVolumeClaims("app-status").Get(ctx, "status-v-data", metav1.GetOptions{})
	if err != nil || pvc.Labels[DeleteAfterLabel] != "2026-12-11" {
		t.Fatalf("volume %+v %v", pvc.Labels, err)
	}
	ns, _ := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{})
	if ns.Labels[DeleteAfterLabel] != "2026-12-11" {
		t.Fatalf("namespace labels %v", ns.Labels)
	}

	// The sweep leaves it until the day has passed, then deletes it.
	if gone, err := k.SweepRetained(ctx, now.AddDate(0, 0, 7)); err != nil || len(gone) != 0 {
		t.Fatalf("sweep on the day: %v %v", gone, err)
	}
	if gone, err := k.SweepRetained(ctx, now.AddDate(0, 0, 8)); err != nil || len(gone) != 1 || gone[0] != "app-status" {
		t.Fatalf("sweep after the day: %v %v", gone, err)
	}
	if _, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{}); err == nil {
		t.Fatal("the namespace stayed after the sweep")
	}
}

func TestKeepAppDataClearsTheMark(t *testing.T) {
	k, typed := appKube(&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "status-v-data", Namespace: "app-status",
		Labels: map[string]string{DeleteAfterLabel: "2026-12-11", AppLabel: "status"}}})
	ctx := context.Background()
	if err := k.KeepAppData(ctx, "app-status"); err != nil {
		t.Fatal(err)
	}
	pvc, _ := typed.CoreV1().PersistentVolumeClaims("app-status").Get(ctx, "status-v-data", metav1.GetOptions{})
	if _, ok := pvc.Labels[DeleteAfterLabel]; ok {
		t.Fatalf("labels %v", pvc.Labels)
	}
}

func TestRemoveAppPurgeDeletesTheNamespace(t *testing.T) {
	k, typed := appKube(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-status"}})
	ctx := context.Background()
	if err := k.RemoveApp(ctx, "app-status", true, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{}); err == nil {
		t.Fatal("the namespace stayed")
	}
	if err := k.RemoveApp(ctx, "gitea", true, time.Now()); err == nil {
		t.Fatal("removed a namespace that is not an app's")
	}
}

func TestAppReadyDeployment(t *testing.T) {
	one := int32(1)
	k, _ := appKube(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "status", Namespace: "app-status", Generation: 2},
		Spec:   appsv1.DeploymentSpec{Replicas: &one},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 2, UpdatedReplicas: 1, AvailableReplicas: 1, ReadyReplicas: 1}})
	ok, msg, err := k.AppReady(context.Background(), "app-status", "status", "Deployment")
	if err != nil || !ok || msg != "1 of 1 ready" {
		t.Fatalf("%v %q %v", ok, msg, err)
	}
}

func TestEnsureAgentKey(t *testing.T) {
	k, typed := appKube(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: gatewayBootSecret, Namespace: gatewayNamespace}, Data: map[string][]byte{gatewayBootKey: []byte(strings.Repeat("a", 64))}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: gatewayName, Namespace: gatewayNamespace}},
	)
	ctx := context.Background()
	key, err := EnsureAgentKey(ctx, k, false, false)
	if err != nil || !strings.HasPrefix(key, "hy_") {
		t.Fatalf("key %q %v", key, err)
	}
	s, _ := typed.CoreV1().Secrets(gatewayNamespace).Get(ctx, gatewayBootSecret, metav1.GetOptions{})
	hash := string(s.Data[gatewayAgentKey])
	if hash == "" {
		hash = s.StringData[gatewayAgentKey]
	}
	if !sha256HexPattern.MatchString(hash) || strings.Contains(hash, key) {
		t.Fatalf("stored %q", hash)
	}
	d, _ := typed.AppsV1().Deployments(gatewayNamespace).Get(ctx, gatewayName, metav1.GetOptions{})
	if d.Spec.Template.Annotations[restartedAtAnnotation] == "" {
		t.Fatal("the gateway was not restarted")
	}
}
