package cluster

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// The write is one Secret <component>-vars with exactly the variables and
// the version and mac as annotations; a second write replaces the set.
func TestWriteEnvVars(t *testing.T) {
	k, typed := appKube(ownedNS("status", idA, nil))
	ctx := context.Background()
	if err := k.WriteEnvVars(ctx, "app-status", idA, "web", map[string]string{"A": "1", "B": "2"}, 3, "mac3"); err != nil {
		t.Fatal(err)
	}
	if err := k.WriteEnvVars(ctx, "app-status", idA, "web", map[string]string{"A": "9"}, 4, "mac4"); err != nil {
		t.Fatal(err)
	}
	s, err := typed.CoreV1().Secrets("app-status").Get(ctx, "web-vars", metav1.GetOptions{})
	if err != nil || len(s.Data) != 1 || string(s.Data["A"]) != "9" || s.Annotations[model.EnvVersionAnnotation] != "4" ||
		s.Annotations[model.EnvMACAnnotation] != "mac4" || s.Labels[model.EnvOwnerLabel] != "env" || s.Labels[AppIDLabel] != idA {
		t.Fatalf("secret %+v %v", s, err)
	}
	got, found, err := k.ReadEnvVars(ctx, "app-status", "web")
	if err != nil || !found || len(got) != 1 || got["A"] != "9" {
		t.Fatalf("read %v %v %v", got, found, err)
	}
	if _, found, err := k.ReadEnvVars(ctx, "app-status", "api"); found || err != nil {
		t.Fatalf("missing read %v %v", found, err)
	}
	// Another app's namespace, or a Secret of that name not made for
	// this app, is refused and left alone.
	if err := k.WriteEnvVars(ctx, "app-status", idB, "web", nil, 1, "m"); err == nil {
		t.Fatal("wrote in another app's namespace")
	}
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "api-vars", Namespace: "app-status"}, Data: map[string][]byte{"X": []byte("theirs")}}
	if _, err := typed.CoreV1().Secrets("app-status").Create(ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	err = k.WriteEnvVars(ctx, "app-status", idA, "api", map[string]string{"X": "sk-never-in-an-error"}, 1, "m")
	if err == nil || strings.Contains(err.Error(), "sk-never") {
		t.Fatalf("foreign secret: %v", err)
	}
	if s, _ := typed.CoreV1().Secrets("app-status").Get(ctx, "api-vars", metav1.GetOptions{}); string(s.Data["X"]) != "theirs" {
		t.Fatal("a foreign secret was changed")
	}
}

// A template run's prune never deletes the team's variables, whatever
// the render kept; removing the app does.
func TestPruneKeepsEnvVars(t *testing.T) {
	k, typed := appKube(ownedNS("status", idA, nil), &corev1.Secret{ObjectMeta: owned("web-env", idA)})
	ctx := context.Background()
	if err := k.WriteEnvVars(ctx, "app-status", idA, "web", map[string]string{"A": "1"}, 1, "m"); err != nil {
		t.Fatal(err)
	}
	gone, err := k.PruneApp(ctx, "app-status", idA, nil)
	if err != nil || strings.Join(gone, ",") != "Secret/web-env" {
		t.Fatalf("pruned %v %v", gone, err)
	}
	if _, err := typed.CoreV1().Secrets("app-status").Get(ctx, "web-vars", metav1.GetOptions{}); err != nil {
		t.Fatalf("the variables were pruned: %v", err)
	}
	if _, err := k.RemoveApp(ctx, "app-status", idA, false); err != nil {
		t.Fatal(err)
	}
	if _, err := typed.CoreV1().Secrets("app-status").Get(ctx, "web-vars", metav1.GetOptions{}); err == nil {
		t.Fatal("the variables outlived the app's remove")
	}
}

func envFromDeployment(name, container string, optional *bool) *appsv1.Deployment {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "app-status"}}
	d.Spec.Template.Spec.Containers = []corev1.Container{{Name: container, EnvFrom: []corev1.EnvFromSource{
		{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "web-env"}, Optional: ptr(true)}},
		{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "web-vars"}, Optional: optional}},
	}}}
	return d
}

// The component's own container reads the Secret when its envFrom names
// it, optional or not; another container's line does not count; a
// Rollout counts as a Deployment does.
func TestEnvVarsRead(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name      string
		container string
		optional  *bool
		want      bool
	}{{"optional", "web", ptr(true), true}, {"required", "web", ptr(false), true}, {"unset", "web", nil, true}, {"another container", "side", nil, false}} {
		k, _ := appKube(envFromDeployment("site", c.container, c.optional))
		if got, err := k.EnvVarsRead(ctx, "app-status", "web"); err != nil || got != c.want {
			t.Fatalf("%s: %v %v", c.name, got, err)
		}
	}
	k, _ := appKube()
	if got, err := k.EnvVarsRead(ctx, "app-status", "web"); err != nil || got {
		t.Fatalf("nothing deployed: %v %v", got, err)
	}

	ro := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout",
		"metadata": map[string]any{"name": "site", "namespace": "app-status"},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{
			map[string]any{"name": "web", "envFrom": []any{map[string]any{"secretRef": map[string]any{"name": "web-vars", "optional": true}}}},
		}}}}}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{rolloutGVR: "RolloutList", middlewareGVR: "MiddlewareList"}, ro)
	kr := newKube(fake.NewClientset(), dyn, testMapper())
	if got, err := kr.EnvVarsRead(ctx, "app-status", "web"); err != nil || !got {
		t.Fatalf("rollout: %v %v", got, err)
	}
}
