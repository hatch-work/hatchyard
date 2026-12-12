package cluster

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

func restoreKube(typed []runtime.Object, objs ...runtime.Object) (*Kube, *fake.Clientset) {
	tc := fake.NewClientset(typed...)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{rolloutGVR: "RolloutList", applicationGVR: "ApplicationList", middlewareGVR: "MiddlewareList"}, objs...)
	k := newKube(tc, dyn, testMapper())
	k.poll = time.Millisecond
	return k, tc
}

func rollout(ns, name string, replicas int64, workloadRef string) *unstructured.Unstructured {
	spec := map[string]any{"replicas": replicas}
	if workloadRef != "" {
		spec["workloadRef"] = map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "name": workloadRef}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout",
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": map[string]any{"hatchyard.dev/app": "blog"}},
		"spec":     spec,
	}}
}

// A restore stops a Rollout through the Rollout, not the Deployment it
// runs, and refuses an app an autoscaler scales.
func TestScaleDownRolloutsAndAutoscalers(t *testing.T) {
	one := int32(1)
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "blog-web", Namespace: "app-blog", Labels: map[string]string{"hatchyard.dev/app": "blog"}}, Spec: appsv1.DeploymentSpec{Replicas: &one}}
	k, typed := restoreKube([]runtime.Object{dep}, rollout("app-blog", "blog", 3, "blog-web"))
	ctx := context.Background()
	prev, err := k.ScaleDown(ctx, "app-blog", "hatchyard.dev/app=blog")
	if err != nil || len(prev) != 1 || prev["Rollout/blog"] != 3 {
		t.Fatalf("scale down %v %v", prev, err)
	}
	u, _ := k.dyn.Resource(rolloutGVR).Namespace("app-blog").Get(ctx, "blog", metav1.GetOptions{})
	if n, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas"); n != 0 {
		t.Errorf("rollout replicas %d", n)
	}
	if err := k.ScaleTo(ctx, "app-blog", prev); err != nil {
		t.Fatal(err)
	}
	u, _ = k.dyn.Resource(rolloutGVR).Namespace("app-blog").Get(ctx, "blog", metav1.GetOptions{})
	if n, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas"); n != 3 {
		t.Errorf("rollout replicas after %d", n)
	}

	hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app-blog"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Rollout", Name: "blog"}}}
	if _, err := typed.AutoscalingV2().HorizontalPodAutoscalers("app-blog").Create(ctx, hpa, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	prev, err = k.ScaleDown(ctx, "app-blog", "hatchyard.dev/app=blog")
	if err == nil || prev != nil || !strings.Contains(err.Error(), "autoscaler web") {
		t.Fatalf("autoscaled app: %v %v", prev, err)
	}
	u, _ = k.dyn.Resource(rolloutGVR).Namespace("app-blog").Get(ctx, "blog", metav1.GetOptions{})
	if n, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas"); n != 3 {
		t.Errorf("an autoscaled app was scaled anyway: %d", n)
	}
}

func TestBackupNamespaceReserved(t *testing.T) {
	if !reservedNamespace("hatchyard-backups") {
		t.Error("an app or bundle could install into the backup namespace")
	}
}

// ArgoCD's automatic sync of the app being restored is turned off and
// put back as it was; other apps' are left alone.
func TestPauseSync(t *testing.T) {
	app := func(name, ns string, auto map[string]any) *unstructured.Unstructured {
		spec := map[string]any{"destination": map[string]any{"namespace": ns}}
		if auto != nil {
			spec["syncPolicy"] = map[string]any{"automated": auto}
		}
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
			"metadata": map[string]any{"name": name, "namespace": ArgoNamespace}, "spec": spec}}
	}
	k, _ := restoreKube(nil,
		app("blog", "app-blog", map[string]any{"selfHeal": true, "prune": true}),
		app("shop", "app-shop", map[string]any{"selfHeal": true}),
	)
	ctx := context.Background()
	get := func(name string) (map[string]any, bool) {
		u, _ := k.dyn.Resource(applicationGVR).Namespace(ArgoNamespace).Get(ctx, name, metav1.GetOptions{})
		m, ok, _ := unstructured.NestedMap(u.Object, "spec", "syncPolicy", "automated")
		return m, ok
	}
	resume, err := k.PauseSync(ctx, "app-blog")
	if err != nil || resume == nil {
		t.Fatalf("pause %v", err)
	}
	if m, ok := get("blog"); ok && m != nil {
		t.Errorf("blog still syncs by itself: %v", m)
	}
	if _, ok := get("shop"); !ok {
		t.Error("another app's sync was paused")
	}
	if err := resume(ctx); err != nil {
		t.Fatal(err)
	}
	if m, ok := get("blog"); !ok || m["selfHeal"] != true || m["prune"] != true {
		t.Errorf("blog's sync not put back: %v", m)
	}
	if resume, err := k.PauseSync(ctx, "app-none"); err != nil || resume != nil {
		t.Errorf("nothing to pause: %v", err)
	}
}
