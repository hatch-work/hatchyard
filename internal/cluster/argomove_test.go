package cluster

import (
	"context"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// A move from old.example.com to new.example.com: applications and projects
// that read Gitea under the old name read it under the new one; others are
// left alone, and a second run changes nothing.
func TestMoveArgoRepos(t *testing.T) {
	ctx := context.Background()
	const from, to = "https://gitea.old.example.com/", "https://gitea.new.example.com/"
	multi := argoApp("multi", "app-multi", "", "app-multi")
	_ = unstructured.SetNestedSlice(multi.Object, []any{
		map[string]any{"repoURL": from + "yard/a.git", "path": "deploy"},
		map[string]any{"repoURL": "https://charts.example.test/", "chart": "x"},
	}, "spec", "sources")
	unstructured.RemoveNestedField(multi.Object, "spec", "source")
	project := func(name string, repos ...any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject",
			"metadata": map[string]any{"name": name, "namespace": ArgoNamespace},
			"spec":     map[string]any{"sourceRepos": repos}}}
	}
	k := argoKube(nil,
		argoApp("shop", "app-shop", from+"team/shop.git", "app-shop"),
		argoApp("other", "app-other", "https://git.example.test/x.git", "app-other"),
		multi,
		project("app-shop", from+"team/shop.git"),
		project("app-other", "https://git.example.test/x.git"),
		project("default"))
	changed, err := k.MoveArgoRepos(ctx, from, to)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(changed)
	if want := []string{"application multi", "application shop", "project app-shop"}; !slices.Equal(changed, want) {
		t.Fatalf("changed %v, want %v", changed, want)
	}
	if r, _, _ := unstructured.NestedString(getObj(t, k, applicationGVR, "shop").Object, "spec", "source", "repoURL"); r != to+"team/shop.git" {
		t.Errorf("shop reads %q", r)
	}
	if r, _, _ := unstructured.NestedString(getObj(t, k, applicationGVR, "other").Object, "spec", "source", "repoURL"); r != "https://git.example.test/x.git" {
		t.Errorf("other reads %q", r)
	}
	srcs, _, _ := unstructured.NestedSlice(getObj(t, k, applicationGVR, "multi").Object, "spec", "sources")
	if len(srcs) != 2 || srcs[0].(map[string]any)["repoURL"] != to+"yard/a.git" || srcs[1].(map[string]any)["repoURL"] != "https://charts.example.test/" {
		t.Errorf("multi sources %v", srcs)
	}
	if repos, _, _ := unstructured.NestedStringSlice(getObj(t, k, appProjectGVR, "app-shop").Object, "spec", "sourceRepos"); !slices.Equal(repos, []string{to + "team/shop.git"}) {
		t.Errorf("app-shop repos %v", repos)
	}
	again, err := k.MoveArgoRepos(ctx, from, to)
	if err != nil || len(again) != 0 {
		t.Fatalf("second run changed %v (%v)", again, err)
	}
	if _, err := k.MoveArgoRepos(ctx, "https://gitea.old.example.com", to); err == nil {
		t.Fatal("a prefix without a trailing slash was taken")
	}
}

func TestGatewayImage(t *testing.T) {
	ctx := context.Background()
	dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: gatewayName, Namespace: gatewayNamespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "gateway", Image: "ghcr.io/hatch-work/hatchyard:v1.2.3"}}}}}}
	withDep := argoKube([]runtime.Object{dep})
	if img, err := withDep.GatewayImage(ctx); err != nil || img != "ghcr.io/hatch-work/hatchyard:v1.2.3" {
		t.Fatalf("image %q, %v", img, err)
	}
	if img, err := argoKube(nil).GatewayImage(ctx); err != nil || img != "" {
		t.Fatalf("no gateway: image %q, %v", img, err)
	}
}
