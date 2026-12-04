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
)

func TestBackupSecretsAndPolicy(t *testing.T) {
	k, typed := appKube()
	ctx := context.Background()
	if d, err := k.SecretData(ctx, "hatchyard-backups", "hatchyard-backup"); d != nil || err != nil {
		t.Fatalf("missing secret: %v %v", d, err)
	}
	if err := k.PutSecret(ctx, "hatchyard-backups", "s", map[string][]byte{"a": []byte("1")}); err != nil {
		t.Fatal(err)
	}
	if err := k.PutSecret(ctx, "hatchyard-backups", "s", map[string][]byte{"a": []byte("2")}); err != nil {
		t.Fatal(err)
	}
	if d, _ := k.SecretData(ctx, "hatchyard-backups", "s"); string(d["a"]) != "2" {
		t.Errorf("secret %v", d)
	}
	if err := k.DeleteSecret(ctx, "hatchyard-backups", "s"); err != nil {
		t.Fatal(err)
	}
	if err := k.DeleteSecret(ctx, "hatchyard-backups", "s"); err != nil {
		t.Errorf("deleting a missing secret: %v", err)
	}
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "n"}}
	if err := k.ApplyNetworkPolicy(ctx, np); err != nil {
		t.Fatal(err)
	}
	np2 := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "n"}, Spec: networkingv1.NetworkPolicySpec{PolicyTypes: []networkingv1.PolicyType{"Egress"}}}
	if err := k.ApplyNetworkPolicy(ctx, np2); err != nil {
		t.Fatal(err)
	}
	got, _ := typed.NetworkingV1().NetworkPolicies("n").Get(ctx, "p", metav1.GetOptions{})
	if len(got.Spec.PolicyTypes) != 1 {
		t.Errorf("the policy was not replaced: %+v", got.Spec)
	}
}

func TestBackupPodForAndScale(t *testing.T) {
	ready := corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	two := int32(2)
	k, typed := appKube(
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "app-x", Labels: map[string]string{"hatchyard.dev/app": "x"}}},
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "good", Namespace: "app-x", Labels: map[string]string{"hatchyard.dev/app": "x"}}, Status: ready},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: "app-y", Labels: map[string]string{"hatchyard.dev/app": "y"}}, Spec: appsv1.DeploymentSpec{Replicas: &two}},
	)
	k.poll = time.Millisecond
	ctx := context.Background()
	if p, err := k.PodFor(ctx, "app-x", "hatchyard.dev/app=x"); err != nil || p != "good" {
		t.Errorf("pod %q %v", p, err)
	}
	if _, err := k.PodFor(ctx, "app-x", "hatchyard.dev/app=none"); err == nil || !strings.Contains(err.Error(), "running and ready") {
		t.Errorf("no pod: %v", err)
	}
	prev, err := k.ScaleDown(ctx, "app-y", "hatchyard.dev/app=y")
	if err != nil || prev["Deployment/x"] != 2 {
		t.Fatalf("scale down %v %v", prev, err)
	}
	d, _ := typed.AppsV1().Deployments("app-y").Get(ctx, "x", metav1.GetOptions{})
	if *d.Spec.Replicas != 0 {
		t.Errorf("replicas %d after scale down", *d.Spec.Replicas)
	}
	if err := k.ScaleTo(ctx, "app-y", prev); err != nil {
		t.Fatal(err)
	}
	d, _ = typed.AppsV1().Deployments("app-y").Get(ctx, "x", metav1.GetOptions{})
	if *d.Spec.Replicas != 2 {
		t.Errorf("replicas %d after scale up", *d.Spec.Replicas)
	}
	if _, err := k.ScaleDown(ctx, "app-y", "hatchyard.dev/app=none"); err == nil {
		t.Error("scaling nothing down passed")
	}
}
