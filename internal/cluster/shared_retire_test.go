package cluster

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRetireSharedKeepsAdminAndOthers(t *testing.T) {
	ctx := context.Background()
	own := map[string]string{ManagedByLabel: "hatchyard", AppLabel: "postgres"}
	om := func(name string, l map[string]string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: DataNamespace, Labels: l}
	}
	access := map[string]string{ManagedByLabel: "hatchyard", AppLabel: "postgres", AppIDLabel: "0123456789abcdef0123456789abcdef"}
	k, typed := appKube(
		&appsv1.Deployment{ObjectMeta: om("postgres", own)},
		&appsv1.Deployment{ObjectMeta: om("mysql", map[string]string{ManagedByLabel: "hatchyard", AppLabel: "mysql"})},
		&corev1.Service{ObjectMeta: om("postgres", own)},
		&corev1.Secret{ObjectMeta: om("postgres", own)},
		&corev1.Secret{ObjectMeta: om("postgres-admin", map[string]string{ManagedByLabel: "hatchyard"})},
		&corev1.PersistentVolumeClaim{ObjectMeta: om("postgres-data", own)},
		&networkingv1.NetworkPolicy{ObjectMeta: om("postgres", own)},
		&networkingv1.NetworkPolicy{ObjectMeta: om("postgres-app-x", access)},
	)
	// The mark.
	if s, err := k.SharedUnusedSince(ctx, "postgres"); err != nil || !s.IsZero() {
		t.Fatalf("no mark: %v %v", s, err)
	}
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := k.MarkSharedUnused(ctx, "postgres", at); err != nil {
		t.Fatal(err)
	}
	if s, err := k.SharedUnusedSince(ctx, "postgres"); err != nil || !s.Equal(at) {
		t.Fatalf("mark: %v %v", s, err)
	}
	if err := k.MarkSharedUnused(ctx, "postgres", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if s, _ := k.SharedUnusedSince(ctx, "postgres"); !s.IsZero() {
		t.Fatalf("the mark stayed: %v", s)
	}
	if _, err := k.SharedUnusedSince(ctx, "oracle"); err == nil {
		t.Fatal("an unknown instance")
	}
	if n, err := k.SharedAccessCount(ctx, "postgres"); err != nil || n != 1 {
		t.Fatalf("access: %d %v", n, err)
	}

	gone, err := k.RetireShared(ctx, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Deployment/postgres", "Service/postgres", "Secret/postgres", "NetworkPolicy/postgres", "PersistentVolumeClaim/postgres-data"} {
		if !slices.Contains(gone, want) {
			t.Errorf("%s not deleted: %v", want, gone)
		}
	}
	if _, err := typed.CoreV1().Secrets(DataNamespace).Get(ctx, "postgres-admin", metav1.GetOptions{}); err != nil {
		t.Errorf("the administrator values went: %v", err)
	}
	if _, err := typed.AppsV1().Deployments(DataNamespace).Get(ctx, "mysql", metav1.GetOptions{}); err != nil {
		t.Errorf("the other instance went: %v", err)
	}
	if _, err := typed.NetworkingV1().NetworkPolicies(DataNamespace).Get(ctx, "postgres-app-x", metav1.GetOptions{}); err != nil {
		t.Errorf("an app's way was deleted: %v", err)
	}
	if _, err := k.SharedUnusedSince(ctx, "postgres"); !errors.Is(err, ErrNoSharedInstance) {
		t.Errorf("after retiring: %v", err)
	}
}
