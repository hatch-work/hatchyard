package cluster

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
)

const projectAppID = "0123456789abcdef0123456789abcdef"

func projectKube(objs ...runtime.Object) *Kube {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{appProjectGVR: "AppProjectList", rolloutGVR: "RolloutList", middlewareGVR: "MiddlewareList"}, objs...)
	return newKube(fake.NewClientset(), dyn, testMapper())
}

func project(name string, labels map[string]any) map[string]any {
	return map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject",
		"metadata": map[string]any{"name": name, "namespace": ArgoNamespace, "labels": labels},
		"spec":     map[string]any{"destinations": []any{map[string]any{"namespace": name}}}}
}

func TestAppProjectClosedPath(t *testing.T) {
	ctx := context.Background()
	k := projectKube()
	if err := k.ApplyAppProject(ctx, projectAppID, project("app-acme", nil)); err != nil {
		t.Fatal(err)
	}
	got, err := k.dyn.Resource(appProjectGVR).Namespace(ArgoNamespace).Get(ctx, "app-acme", metav1.GetOptions{})
	if err != nil || got.GetLabels()[AppIDLabel] != projectAppID || got.GetLabels()[ManagedByLabel] != "hatchyard" {
		t.Fatalf("project %v %v", got, err)
	}
	// Again is fine (retries).
	if err := k.ApplyAppProject(ctx, projectAppID, project("app-acme", nil)); err != nil {
		t.Fatal(err)
	}
	for name, obj := range map[string]map[string]any{
		"the default project":     project("default", nil),
		"a system name":           project("kube-system", nil),
		"another namespace":       {"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject", "metadata": map[string]any{"name": "app-x", "namespace": "app-x"}},
		"another kind":            {"apiVersion": "argoproj.io/v1alpha1", "kind": "Application", "metadata": map[string]any{"name": "app-x", "namespace": ArgoNamespace}},
		"a cluster role, renamed": {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole", "metadata": map[string]any{"name": "app-x", "namespace": ArgoNamespace}},
	} {
		if err := k.ApplyAppProject(ctx, projectAppID, obj); err == nil {
			t.Errorf("%s: applied", name)
		}
	}
	// Another app's project is left alone, and so is one Hatchyard did not make.
	other := &unstructured.Unstructured{Object: project("app-shop", map[string]any{ManagedByLabel: "hatchyard", AppIDLabel: strings.Repeat("e", 32)})}
	foreign := &unstructured.Unstructured{Object: project("app-blog", nil)}
	k = projectKube(other, foreign)
	for _, name := range []string{"app-shop", "app-blog"} {
		if err := k.ApplyAppProject(ctx, projectAppID, project(name, nil)); err == nil || !strings.Contains(err.Error(), "not this install's") {
			t.Errorf("took over %s: %v", name, err)
		}
		if err := k.DeleteAppProject(ctx, name, projectAppID); err == nil {
			t.Errorf("deleted %s", name)
		}
	}
	// Delete: only its own; a missing one is fine.
	k = projectKube()
	if err := k.ApplyAppProject(ctx, projectAppID, project("app-acme", nil)); err != nil {
		t.Fatal(err)
	}
	if err := k.DeleteAppProject(ctx, "app-acme", projectAppID); err != nil {
		t.Fatal(err)
	}
	if err := k.DeleteAppProject(ctx, "app-acme", projectAppID); err != nil {
		t.Fatalf("second delete: %v", err)
	}
}
