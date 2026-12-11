package cluster

import (
	"context"
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func int32p(n int32) *int32 { return &n }

func TestNotRunningListsWorkloadsShortOfReadyReplicas(t *testing.T) {
	k, typed := appKube(
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "gateway", Namespace: "hatchyard"}, Spec: appsv1.DeploymentSpec{Replicas: int32p(1)}, Status: appsv1.DeploymentStatus{ReadyReplicas: 1}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app-1"}, Spec: appsv1.DeploymentSpec{Replicas: int32p(1)}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "asleep", Namespace: "app-2"}, Spec: appsv1.DeploymentSpec{Replicas: int32p(0)}},
		&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "postgres", Namespace: "hatchyard-data"}, Spec: appsv1.StatefulSetSpec{Replicas: int32p(1)}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "svclb", Namespace: "kube-system"}, Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 1, NumberReady: 1}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "server-1"}, Spec: corev1.NodeSpec{Unschedulable: true}},
	)
	got, err := k.NotRunning(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"app-1/web", "hatchyard-data/postgres"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	names, err := k.NodeNames(context.Background())
	if err != nil || !reflect.DeepEqual(names, []string{"server-1"}) {
		t.Fatalf("nodes %v %v", names, err)
	}
	if err := k.Uncordon(context.Background(), "server-1"); err != nil {
		t.Fatal(err)
	}
	n, _ := typed.CoreV1().Nodes().Get(context.Background(), "server-1", metav1.GetOptions{})
	if n.Spec.Unschedulable {
		t.Fatal("the node is still cordoned")
	}
}
