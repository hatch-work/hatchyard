package cluster

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"
)

// RestartWorkloads sets the restarted-at pod-template annotation on every
// Deployment and StatefulSet in the namespace, and nothing elsewhere.
func TestRestartWorkloads(t *testing.T) {
	meta := func(ns, name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: ns, Name: name} }
	h := newHarness(t,
		&appsv1.Deployment{ObjectMeta: meta("jenkins", "web")},
		&appsv1.StatefulSet{ObjectMeta: meta("jenkins", "jenkins")},
		&appsv1.Deployment{ObjectMeta: meta("gitea", "other")},
	)
	var patches []k8stesting.PatchActionImpl
	h.typed.PrependReactor("patch", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		patches = append(patches, a.(k8stesting.PatchActionImpl))
		return false, nil, nil
	})
	ctx := context.Background()
	before := time.Now().UTC().Add(-time.Second)
	if err := h.kube.RestartWorkloads(ctx, "jenkins"); err != nil {
		t.Fatal(err)
	}
	if len(patches) != 2 {
		t.Fatalf("%d patches, want 2", len(patches))
	}
	for _, p := range patches {
		if p.GetPatchType() != types.StrategicMergePatchType || p.PatchOptions.FieldManager != "hatchyard" || p.GetNamespace() != "jenkins" {
			t.Errorf("patch %s/%s: type %s manager %q", p.GetNamespace(), p.GetName(), p.GetPatchType(), p.PatchOptions.FieldManager)
		}
	}
	check := func(kind string, ann map[string]string) {
		at, err := time.Parse(time.RFC3339, ann["hatchyard.dev/restarted-at"])
		if err != nil || at.Before(before.Truncate(time.Second)) {
			t.Errorf("%s restarted-at = %q (%v)", kind, ann["hatchyard.dev/restarted-at"], err)
		}
	}
	d, err := h.typed.AppsV1().Deployments("jenkins").Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check("deployment", d.Spec.Template.Annotations)
	s, err := h.typed.AppsV1().StatefulSets("jenkins").Get(ctx, "jenkins", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	check("stateful set", s.Spec.Template.Annotations)
	o, err := h.typed.AppsV1().Deployments("gitea").Get(ctx, "other", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Spec.Template.Annotations) != 0 {
		t.Errorf("a deployment in another namespace was restarted: %v", o.Spec.Template.Annotations)
	}
}
