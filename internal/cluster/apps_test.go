package cluster

import (
	"context"
	"strings"
	"testing"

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
		map[schema.GroupVersionResource]string{rolloutGVR: "RolloutList", middlewareGVR: "MiddlewareList"})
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

func TestIngressHostsAndNodeIPs(t *testing.T) {
	k, _ := appKube(
		&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "gitea", Namespace: "gitea"}, Spec: networkingv1.IngressSpec{
			Rules: []networkingv1.IngressRule{{Host: "Gitea.Example.com."}},
			TLS:   []networkingv1.IngressTLS{{Hosts: []string{"gitea.example.com", "git.example.com"}}},
		}},
		// The waker of sleeping apps does not hold its hosts.
		&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: gatewayWaker, Namespace: gatewayNamespace}, Spec: networkingv1.IngressSpec{
			Rules: []networkingv1.IngressRule{{Host: "chat.example.com"}},
		}},
		// Nor do the waker's and the door's tunnel Ingresses.
		&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "hatchyard-waker-tunnel", Namespace: gatewayNamespace}, Spec: networkingv1.IngressSpec{
			Rules: []networkingv1.IngressRule{{Host: "wiki.example.com"}},
		}},
		&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: "hatchyard-door-tunnel", Namespace: gatewayNamespace}, Spec: networkingv1.IngressSpec{
			Rules: []networkingv1.IngressRule{{Host: "wiki.example.com"}},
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
