package cluster

import (
	"context"
	"strconv"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/hatch-work/hatchyard/internal/podsecurity"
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
	if _, err := k.EnsureAppNamespace(ctx, "app-status", idA, appLabels("status")); err != nil {
		t.Fatal(err)
	}
	ns, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{})
	if err != nil || ns.Labels["pod-security.kubernetes.io/enforce"] != "baseline" || ns.Labels["pod-security.kubernetes.io/warn"] != "restricted" ||
		ns.Labels[AppLabel] != "status" || ns.Labels[AppIDLabel] != idA {
		t.Fatalf("namespace %+v %v", ns.Labels, err)
	}
	if _, err := k.EnsureAppNamespace(ctx, "app-status", idA, appLabels("status")); err != nil {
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
		_, err := k.EnsureAppNamespace(ctx, tc.ns, tc.id, tc.labels)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %v: err %v, want %q", tc.ns, tc.labels, err, tc.want)
		}
	}
}

func TestEnsureAppNamespaceNeverLowersAndClearsRetention(t *testing.T) {
	k, typed := appKube(ownedNS("status", idA, map[string]string{"pod-security.kubernetes.io/enforce": "restricted", DataKeptLabel: "true", DeleteAfterLabel: "2026-12-01"}))
	ctx := context.Background()
	if _, err := k.EnsureAppNamespace(ctx, "app-status", idA, appLabels("status")); err != nil {
		t.Fatal(err)
	}
	ns, _ := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{})
	if ns.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Fatalf("lowered to %q", ns.Labels["pod-security.kubernetes.io/enforce"])
	}
	if _, ok := ns.Labels[DeleteAfterLabel]; ok {
		t.Fatal("the legacy delete-after mark stayed on a reinstalled app")
	}
	if _, ok := ns.Labels[DataKeptLabel]; ok {
		t.Fatal("the data-kept mark stayed on a reinstalled app")
	}
}

// An existing namespace goes to enforce restricted only when every pod
// running there meets it; otherwise it keeps baseline, warn and audit go
// to restricted, and the answer says which pod holds it. Finished pods
// do not count.
func TestEnsureAppNamespaceRaisesToRestrictedOnlyWhenPodsMeetIt(t *testing.T) {
	restricted := appLabels("status")
	restricted["pod-security.kubernetes.io/enforce"] = "restricted"
	good := corev1.PodSpec{
		SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: ptrTo(true), SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers: []corev1.Container{{Name: "web", Image: "x", SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptrTo(false), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}}},
	}
	bad := corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "x"}}}
	pod := func(name string, spec corev1.PodSpec, phase corev1.PodPhase) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app-status"}, Spec: spec, Status: corev1.PodStatus{Phase: phase}}
	}
	tmpl := func(spec corev1.PodSpec) corev1.PodTemplateSpec { return corev1.PodTemplateSpec{Spec: spec} }
	meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: "app-status"} }
	oldRS := &appsv1.ReplicaSet{ObjectMeta: meta("web-2"), Spec: appsv1.ReplicaSetSpec{Replicas: ptrTo(int32(0)), Template: tmpl(bad)}}
	dep := &appsv1.Deployment{ObjectMeta: meta("web-2"), Spec: appsv1.DeploymentSpec{Template: tmpl(bad)}}
	sts := &appsv1.StatefulSet{ObjectMeta: meta("web-2"), Spec: appsv1.StatefulSetSpec{Template: tmpl(bad)}}
	cases := []struct {
		name     string
		pods     []runtime.Object
		rollouts []runtime.Object
		enforce  string
		holder   string
	}{
		{"no pods", nil, nil, "restricted", ""},
		{"restricted pods", []runtime.Object{pod("web-1", good, corev1.PodRunning)}, nil, "restricted", ""},
		{"a finished pod that is not", []runtime.Object{pod("web-1", good, corev1.PodRunning), pod("job-1", bad, corev1.PodSucceeded)}, nil, "restricted", ""},
		{"a running pod that is not", []runtime.Object{pod("web-1", good, corev1.PodRunning), pod("web-2", bad, corev1.PodRunning)}, nil, "baseline", "Pod web-2: "},
		{"an old replica set scaled to 0", []runtime.Object{pod("web-1", good, corev1.PodRunning), oldRS}, nil, "baseline", "ReplicaSet web-2: "},
		{"a deployment", []runtime.Object{dep}, nil, "baseline", "Deployment web-2: "},
		{"a stateful set", []runtime.Object{sts}, nil, "baseline", "StatefulSet web-2: "},
		{"a rollout", nil, []runtime.Object{rolloutOf("web-2", bad)}, "baseline", "Rollout web-2: "},
		{"a restricted rollout", nil, []runtime.Object{rolloutOf("web-1", good)}, "restricted", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k, typed := appKubeWith(append([]runtime.Object{ownedNS("status", idA, nil)}, c.pods...), c.rollouts)
			ctx := context.Background()
			held, err := k.EnsureAppNamespace(ctx, "app-status", idA, restricted)
			if err != nil {
				t.Fatal(err)
			}
			ns, _ := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{})
			l := ns.Labels
			if l["pod-security.kubernetes.io/enforce"] != c.enforce || l["pod-security.kubernetes.io/warn"] != "restricted" || l["pod-security.kubernetes.io/audit"] != "restricted" {
				t.Fatalf("labels %v", l)
			}
			switch {
			case c.enforce == "restricted" && held != "":
				t.Fatalf("held: %s", held)
			case c.enforce == "baseline" && (!strings.Contains(held, c.holder) || !strings.Contains(held, "container web must set securityContext.runAsNonRoot: true") || strings.Contains(held, "web-1")):
				t.Fatalf("held: %s", held)
			}
		})
	}
	// A new namespace is made restricted at once.
	k, typed := appKube()
	if held, err := k.EnsureAppNamespace(context.Background(), "app-status", idA, restricted); err != nil || held != "" {
		t.Fatalf("new: %q %v", held, err)
	}
	if ns, _ := typed.CoreV1().Namespaces().Get(context.Background(), "app-status", metav1.GetOptions{}); ns.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Fatalf("new labels %v", ns.Labels)
	}
}

func ptrTo[T any](v T) *T { return &v }

// rolloutOf is an Argo Rollout in app-status with spec as its pod template.
func rolloutOf(name string, spec corev1.PodSpec) runtime.Object {
	s, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&spec)
	if err != nil {
		panic(err)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout",
		"metadata": map[string]any{"name": name, "namespace": "app-status"},
		"spec":     map[string]any{"template": map[string]any{"spec": s}},
	}}
}

// appKubeWith is appKube with objects for the dynamic client too.
func appKubeWith(objs, dynObjs []runtime.Object) (*Kube, *fake.Clientset) {
	typed := fake.NewClientset(objs...)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{rolloutGVR: "RolloutList", middlewareGVR: "MiddlewareList"}, dynObjs...)
	return newKube(typed, dyn, testMapper()), typed
}

// The sysctls podsecurity.Restricted takes are those of the Kubernetes the
// installer pins, or older: an older pin would need its list.
func TestK3sPinMeetsTheSafeSysctls(t *testing.T) {
	v := strings.TrimPrefix(K3sVersion, "v1.")
	minor, err := strconv.Atoi(v[:strings.IndexByte(v, '.')])
	if err != nil || minor < podsecurity.SafeSysctlsSince {
		t.Fatalf("k3s %s is older than Kubernetes 1.%d, whose safe sysctls podsecurity follows", K3sVersion, podsecurity.SafeSysctlsSince)
	}
}

func TestANewAppNeverAdoptsAnOldOnesData(t *testing.T) {
	// The data-kept mark, and the legacy delete-after mark of a server
	// upgraded from an older version.
	for _, mark := range []map[string]string{{DataKeptLabel: "true"}, {DeleteAfterLabel: "2026-12-11"}} {
		pvcMeta := owned("status-v-data", idA)
		for key, v := range mark {
			pvcMeta.Labels[key] = v
		}
		k, typed := appKube(ownedNS("status", idA, mark), &corev1.PersistentVolumeClaim{ObjectMeta: pvcMeta})
		ctx := context.Background()
		_, err := k.EnsureAppNamespace(ctx, "app-status", idB, appLabels("status"))
		if err == nil || !strings.Contains(err.Error(), "its data is kept") || !strings.Contains(err.Error(), "purge") || strings.Contains(err.Error(), "2026") {
			t.Fatalf("%v: err %v", mark, err)
		}
		// KeepAppData for another id leaves the old volume marked.
		if err := k.KeepAppData(ctx, "app-status", idB); err != nil {
			t.Fatal(err)
		}
		pvc, _ := typed.CoreV1().PersistentVolumeClaims("app-status").Get(ctx, "status-v-data", metav1.GetOptions{})
		if !keptData(pvc.Labels) {
			t.Fatalf("%v: another app id took the mark off the old volume", mark)
		}
		// Only the old id can remove or purge it.
		if _, err := k.RemoveApp(ctx, "app-status", idB, true); err == nil || !strings.Contains(err.Error(), "not this app's") {
			t.Fatalf("purge by another id: %v", err)
		}
		if _, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{}); err != nil {
			t.Fatal("another id deleted the namespace")
		}
		// Its own id takes the marks off.
		if err := k.KeepAppData(ctx, "app-status", idA); err != nil {
			t.Fatal(err)
		}
		pvc, _ = typed.CoreV1().PersistentVolumeClaims("app-status").Get(ctx, "status-v-data", metav1.GetOptions{})
		if keptData(pvc.Labels) {
			t.Fatalf("%v: the app's own id could not keep its volume: %v", mark, pvc.Labels)
		}
	}
}

// A namespace of an earlier app of the same name whose data is gone (no
// kept mark) is refused too, with the same way out.
func TestANewAppIsRefusedAnEarlierAppsNamespace(t *testing.T) {
	k, _ := appKube(ownedNS("status", idA, nil))
	_, err := k.EnsureAppNamespace(context.Background(), "app-status", idB, appLabels("status"))
	if err == nil || !strings.Contains(err.Error(), "taken by an earlier app named status") || !strings.Contains(err.Error(), "purge") {
		t.Fatalf("err %v", err)
	}
}

func TestRemoveAppLeavesANamespaceItDoesNotOwn(t *testing.T) {
	foreign := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "app-foo", Labels: map[string]string{"team": "other"}}}
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "foo", Namespace: "app-foo", Labels: map[string]string{ManagedByLabel: "hatchyard"}}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "app-foo"}}
	k, typed := appKube(foreign, dep, pvc)
	ctx := context.Background()
	for _, purge := range []bool{false, true} {
		_, err := k.RemoveApp(ctx, "app-foo", idA, purge)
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
	if keptData(ns.Labels) {
		t.Fatal("the foreign namespace was labelled")
	}
}

func TestRemoveAppWithNoNamespaceIsAlreadyRemoved(t *testing.T) {
	k, _ := appKube()
	for _, purge := range []bool{false, true} {
		kept, err := k.RemoveApp(context.Background(), "app-never", idA, purge)
		if err != nil || kept {
			t.Fatalf("purge=%v: kept %v err %v", purge, kept, err)
		}
	}
}

// A remove without purge keeps the volumes with a plain data-kept mark and
// no day: nothing deletes them until a remove with purge.
func TestRemoveAppKeepsVolumesUntilPurged(t *testing.T) {
	k, typed := appKube(
		ownedNS("status", idA, nil),
		&appsv1.Deployment{ObjectMeta: owned("status", idA)},
		&corev1.Service{ObjectMeta: owned("status", idA)},
		&corev1.Secret{ObjectMeta: owned("status", idA)},
		&corev1.ConfigMap{ObjectMeta: owned("status-env", idA)},
		&networkingv1.Ingress{ObjectMeta: owned("status-h-http", idA)},
		&corev1.PersistentVolumeClaim{ObjectMeta: func() metav1.ObjectMeta {
			// A volume an older version once marked with a day.
			m := owned("status-v-data", idA)
			m.Labels[DeleteAfterLabel] = "2026-12-01"
			return m
		}()},
	)
	ctx := context.Background()
	kept, err := k.RemoveApp(ctx, "app-status", idA, false)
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
	if err != nil || pvc.Labels[DataKeptLabel] != "true" {
		t.Fatalf("volume %+v %v", pvc.Labels, err)
	}
	if _, ok := pvc.Labels[DeleteAfterLabel]; ok {
		t.Fatalf("the volume still has a day: %v", pvc.Labels)
	}
	ns, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{})
	if err != nil || ns.Labels[DataKeptLabel] != "true" {
		t.Fatalf("namespace labels %v %v", ns.Labels, err)
	}
	if _, ok := ns.Labels[DeleteAfterLabel]; ok {
		t.Fatalf("the namespace has a day: %v", ns.Labels)
	}
}

// Kept data is deleted only by a later remove with purge, by the same id.
func TestRemoveAppPurgesDataKeptEarlier(t *testing.T) {
	k, typed := appKube(ownedNS("status", idA, nil), &corev1.PersistentVolumeClaim{ObjectMeta: owned("status-v-data", idA)})
	ctx := context.Background()
	if kept, err := k.RemoveApp(ctx, "app-status", idA, false); err != nil || !kept {
		t.Fatalf("kept %v err %v", kept, err)
	}
	if _, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{}); err != nil {
		t.Fatal("a remove without purge deleted the namespace")
	}
	if kept, err := k.RemoveApp(ctx, "app-status", idA, true); err != nil || kept {
		t.Fatalf("purge: kept %v err %v", kept, err)
	}
	if _, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{}); err == nil {
		t.Fatal("the purge left the namespace")
	}
}

func TestRemoveAppPurgeDeletesItsOwnNamespace(t *testing.T) {
	k, typed := appKube(ownedNS("status", idA, nil))
	ctx := context.Background()
	if _, err := k.RemoveApp(ctx, "app-status", idA, true); err != nil {
		t.Fatal(err)
	}
	if _, err := typed.CoreV1().Namespaces().Get(ctx, "app-status", metav1.GetOptions{}); err == nil {
		t.Fatal("the namespace stayed")
	}
	if _, err := k.RemoveApp(ctx, "gitea", idA, true); err == nil {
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

// The allow list (a Traefik Middleware) goes when a render no longer has
// it: the app is open to anyone again. Another app id's is left alone.
func TestPruneAppDeletesTheAllowList(t *testing.T) {
	mw := func(name, id string) *unstructured.Unstructured {
		o := &unstructured.Unstructured{}
		o.SetAPIVersion("traefik.io/v1alpha1")
		o.SetKind("Middleware")
		o.SetName(name)
		o.SetNamespace("app-status")
		o.SetLabels(map[string]string{ManagedByLabel: "hatchyard", AppIDLabel: id})
		return o
	}
	typed := fake.NewClientset(ownedNS("status", idA, nil))
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{rolloutGVR: "RolloutList", middlewareGVR: "MiddlewareList"},
		mw("hatchyard-allow", idA), mw("other", idB))
	k := newKube(typed, dyn, testMapper())
	ctx := context.Background()
	gone, err := k.PruneApp(ctx, "app-status", idA, map[string]bool{"Middleware/hatchyard-allow": true})
	if err != nil || len(gone) != 0 {
		t.Fatalf("kept while rendered: %v %v", gone, err)
	}
	gone, err = k.PruneApp(ctx, "app-status", idA, nil)
	if err != nil || strings.Join(gone, ",") != "Middleware/hatchyard-allow" {
		t.Fatalf("pruned %v %v", gone, err)
	}
	if _, err := dyn.Resource(middlewareGVR).Namespace("app-status").Get(ctx, "other", metav1.GetOptions{}); err != nil {
		t.Fatal("another app id's middleware was pruned")
	}
}

// StopWorkloads stops what runs in an install's namespace, unlabelled
// workloads included, and keeps its volumes; a namespace it does not own
// is left alone.
func TestStopWorkloadsKeepsVolumes(t *testing.T) {
	k, typed := appKube(
		ownedNS("site", idA, nil),
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app-site"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app-site"}},
		&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "data", Namespace: "app-site"}},
	)
	ctx := context.Background()
	if err := k.StopWorkloads(ctx, "app-site", idA); err != nil {
		t.Fatal(err)
	}
	if _, err := typed.AppsV1().Deployments("app-site").Get(ctx, "web", metav1.GetOptions{}); err == nil {
		t.Fatal("the Deployment still runs")
	}
	if _, err := typed.CoreV1().Services("app-site").Get(ctx, "web", metav1.GetOptions{}); err == nil {
		t.Fatal("the Service is still there")
	}
	if _, err := typed.CoreV1().PersistentVolumeClaims("app-site").Get(ctx, "data", metav1.GetOptions{}); err != nil {
		t.Fatal("the volume was deleted")
	}
	if err := k.StopWorkloads(ctx, "app-site", "b"+idA[1:]); err == nil || !strings.Contains(err.Error(), "leaves it alone") {
		t.Fatalf("another app's namespace: %v", err)
	}
}
