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

const (
	idA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	idB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// ownedNS is an app namespace Hatchyard made for app name with id.
func ownedNS(name, id string, extra map[string]string) *corev1.Namespace {
	l := appLabels(name)
	l[AppIDLabel] = id
	for k, v := range extra {
		l[k] = v
	}
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-" + name, Labels: l}}
}

// owned is object metadata the engine applied for app id in app-status.
func owned(name, id string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: "app-status", Labels: map[string]string{ManagedByLabel: "hatchyard", AppLabel: "status", AppIDLabel: id}}
}

func TestEnsureAppNamespaceCreatesWithLabels(t *testing.T) {
	k, typed := appKube()
	ctx := context.Background()
	if err := k.EnsureAppNamespace(ctx, "app-status", idA, appLabels("status")); err != nil {
		t.Fatal(err)
	}
	ns, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{})
	if err != nil || ns.Labels["pod-security.kubernetes.io/enforce"] != "baseline" || ns.Labels["pod-security.kubernetes.io/warn"] != "restricted" ||
		ns.Labels[AppLabel] != "status" || ns.Labels[AppIDLabel] != idA {
		t.Fatalf("namespace %+v %v", ns.Labels, err)
	}
	if err := k.EnsureAppNamespace(ctx, "app-status", idA, appLabels("status")); err != nil {
		t.Fatalf("again: %v", err)
	}
}

func TestEnsureAppNamespaceIsAClosedException(t *testing.T) {
	k, _ := appKube(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-taken", Labels: map[string]string{"owner": "someone"}}})
	ctx := context.Background()
	privileged := appLabels("x")
	privileged["pod-security.kubernetes.io/enforce"] = "privileged"
	extra := appLabels("x")
	extra["something"] = "else"
	sneakyID := appLabels("x")
	sneakyID[AppIDLabel] = idB
	for _, tc := range []struct {
		ns, id string
		labels map[string]string
		want   string
	}{
		{"gitea", idA, appLabels("gitea"), "not an app namespace"},
		{"hatchyard", idA, appLabels("x"), "not an app namespace"},
		{"kube-system", idA, appLabels("x"), "not an app namespace"},
		{"app-x", "not-an-id", appLabels("x"), "not an app id"},
		{"app-x", idA, privileged, "may not be"},
		{"app-x", idA, extra, "may not carry"},
		{"app-x", idA, sneakyID, "from the app id only"},
		{"app-taken", idA, appLabels("taken"), "not app taken's"},
	} {
		err := k.EnsureAppNamespace(ctx, tc.ns, tc.id, tc.labels)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %v: err %v, want %q", tc.ns, tc.labels, err, tc.want)
		}
	}
}

func TestEnsureAppNamespaceNeverLowersAndClearsRetention(t *testing.T) {
	k, typed := appKube(ownedNS("status", idA, map[string]string{"pod-security.kubernetes.io/enforce": "restricted", DeleteAfterLabel: "2026-12-01"}))
	ctx := context.Background()
	if err := k.EnsureAppNamespace(ctx, "app-status", idA, appLabels("status")); err != nil {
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

func TestANewAppNeverAdoptsAnOldOnesData(t *testing.T) {
	k, typed := appKube(
		ownedNS("status", idA, map[string]string{DeleteAfterLabel: "2026-12-11"}),
		&corev1.PersistentVolumeClaim{ObjectMeta: func() metav1.ObjectMeta {
			m := owned("status-v-data", idA)
			m.Labels[DeleteAfterLabel] = "2026-12-11"
			return m
		}()},
	)
	ctx := context.Background()
	err := k.EnsureAppNamespace(ctx, "app-status", idB, appLabels("status"))
	if err == nil || !strings.Contains(err.Error(), "kept data of an earlier app") {
		t.Fatalf("err %v", err)
	}
	// KeepAppData for another id leaves the old volume marked.
	if err := k.KeepAppData(ctx, "app-status", idB); err != nil {
		t.Fatal(err)
	}
	pvc, _ := typed.CoreV1().PersistentVolumeClaims("app-status").Get(ctx, "status-v-data", metav1.GetOptions{})
	if pvc.Labels[DeleteAfterLabel] != "2026-12-11" {
		t.Fatal("another app id took the mark off the old volume")
	}
	// Only the old id can remove or purge it.
	if _, err := k.RemoveApp(ctx, "app-status", idB, true, time.Now()); err == nil || !strings.Contains(err.Error(), "not this app's") {
		t.Fatalf("purge by another id: %v", err)
	}
	if _, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{}); err != nil {
		t.Fatal("another id deleted the namespace")
	}
	// Its own id takes the mark off.
	if err := k.KeepAppData(ctx, "app-status", idA); err != nil {
		t.Fatal(err)
	}
	pvc, _ = typed.CoreV1().PersistentVolumeClaims("app-status").Get(ctx, "status-v-data", metav1.GetOptions{})
	if _, ok := pvc.Labels[DeleteAfterLabel]; ok {
		t.Fatal("the app's own id could not keep its volume")
	}
}

func TestRemoveAppLeavesANamespaceItDoesNotOwn(t *testing.T) {
	foreign := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-foo", Labels: map[string]string{"team": "other"}}}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "app-foo", Labels: map[string]string{ManagedByLabel: "hatchyard"}}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "app-foo"}}
	k, typed := appKube(foreign, dep, pvc)
	ctx := context.Background()
	for _, purge := range []bool{false, true} {
		_, err := k.RemoveApp(ctx, "app-foo", idA, purge, time.Now())
		if err == nil || !strings.Contains(err.Error(), "leaves it alone") {
			t.Fatalf("purge=%v: %v", purge, err)
		}
	}
	if _, err := typed.CoreV1().Namespaces().Get(ctx, "app-foo", metav1.GetOptions{}); err != nil {
		t.Fatal("the foreign namespace was deleted")
	}
	if _, err := typed.AppsV1().Deployments("app-foo").Get(ctx, "foo", metav1.GetOptions{}); err != nil {
		t.Fatal("an object in the foreign namespace was deleted")
	}
	p, _ := typed.CoreV1().PersistentVolumeClaims("app-foo").Get(ctx, "data", metav1.GetOptions{})
	if len(p.Labels) != 0 {
		t.Fatalf("the foreign volume was labelled: %v", p.Labels)
	}
	ns, _ := typed.CoreV1().Namespaces().Get(ctx, "app-foo", metav1.GetOptions{})
	if _, ok := ns.Labels[DeleteAfterLabel]; ok {
		t.Fatal("the foreign namespace was labelled")
	}
}

func TestRemoveAppWithNoNamespaceIsAlreadyRemoved(t *testing.T) {
	k, _ := appKube()
	for _, purge := range []bool{false, true} {
		kept, err := k.RemoveApp(context.Background(), "app-never", idA, purge, time.Now())
		if err != nil || kept {
			t.Fatalf("purge=%v: kept %v err %v", purge, kept, err)
		}
	}
}

func TestRemoveAppKeepsVolumesSevenDays(t *testing.T) {
	k, typed := appKube(
		ownedNS("status", idA, nil),
		&appsv1.Deployment{ObjectMeta: owned("status", idA)},
		&corev1.Service{ObjectMeta: owned("status", idA)},
		&corev1.Secret{ObjectMeta: owned("status", idA)},
		&corev1.ConfigMap{ObjectMeta: owned("status-env", idA)},
		&networkingv1.Ingress{ObjectMeta: owned("status-h-http", idA)},
		&corev1.PersistentVolumeClaim{ObjectMeta: owned("status-v-data", idA)},
	)
	ctx := context.Background()
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	kept, err := k.RemoveApp(ctx, "app-status", idA, false, now)
	if err != nil || !kept {
		t.Fatalf("kept %v err %v", kept, err)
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
	if gone, err := k.SweepRetained(ctx, now.AddDate(0, 0, 7)); err != nil || len(gone) != 0 {
		t.Fatalf("sweep on the day: %v %v", gone, err)
	}
	if gone, err := k.SweepRetained(ctx, now.AddDate(0, 0, 8)); err != nil || len(gone) != 1 || gone[0] != "app-status" {
		t.Fatalf("sweep after the day: %v %v", gone, err)
	}
}

func TestRemoveAppPurgeDeletesItsOwnNamespace(t *testing.T) {
	k, typed := appKube(ownedNS("status", idA, nil))
	ctx := context.Background()
	if _, err := k.RemoveApp(ctx, "app-status", idA, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{}); err == nil {
		t.Fatal("the namespace stayed")
	}
	if _, err := k.RemoveApp(ctx, "gitea", idA, true, time.Now()); err == nil {
		t.Fatal("removed a namespace that is not an app's")
	}
}

func TestPruneAppDeletesOnlyWhatTheRenderDropped(t *testing.T) {
	k, typed := appKube(
		ownedNS("status", idA, nil),
		&corev1.ConfigMap{ObjectMeta: owned("status-env", idA)},
		&corev1.ConfigMap{ObjectMeta: owned("status-old", idA)},
		&corev1.ConfigMap{ObjectMeta: owned("someone-elses", idB)},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "hand-made", Namespace: "app-status"}},
		&corev1.PersistentVolumeClaim{ObjectMeta: owned("status-v-old", idA)},
	)
	ctx := context.Background()
	gone, err := k.PruneApp(ctx, "app-status", idA, map[string]bool{"ConfigMap/status-env": true})
	if err != nil || strings.Join(gone, ",") != "ConfigMap/status-old" {
		t.Fatalf("pruned %v %v", gone, err)
	}
	list, _ := typed.CoreV1().ConfigMaps("app-status").List(ctx, metav1.ListOptions{})
	if len(list.Items) != 3 {
		t.Fatalf("%d config maps left", len(list.Items))
	}
	if _, err := typed.CoreV1().PersistentVolumeClaims("app-status").Get(ctx, "status-v-old", metav1.GetOptions{}); err != nil {
		t.Fatal("a volume was pruned")
	}
	if _, err := k.PruneApp(ctx, "app-status", idB, nil); err == nil {
		t.Fatal("pruned in a namespace of another app id")
	}
}
