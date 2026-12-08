package generate_test

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/hatch-work/hatchyard/internal/backup/iopod"
	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

func quotaOf(t *testing.T, objs []generate.Object) *corev1.ResourceQuota {
	t.Helper()
	var q corev1.ResourceQuota
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(find(t, objs, "ResourceQuota", ""), &q); err != nil {
		t.Fatal(err)
	}
	return &q
}

// An app with files gets room in its quota for exactly one backup I/O pod
// on top of what the app needs, so a backup or restore can start its pod
// next to the running app; the smoke run of every app with files failed
// with "exceeded quota" before.
func TestQuotaKeepsRoomForOneIOPod(t *testing.T) {
	res := resolve(t, shipped(t)["uptime-kuma"], recipes.Inputs{App: "status"}) // small: 250m, 256Mi, one volume
	objs, err := generate.Generate(res, generate.App{})
	if err != nil {
		t.Fatal(err)
	}
	q := quotaOf(t, objs)
	if q.Annotations[iopod.RoomAnnotation] != iopod.RoomValue {
		t.Errorf("the quota does not say it keeps room for an I/O pod: %v", q.Annotations)
	}
	io := iopod.Resources()
	want := map[corev1.ResourceName]resource.Quantity{}
	add := func(name corev1.ResourceName, app string, pod resource.Quantity) {
		x := resource.MustParse(app)
		x.Add(pod)
		want[name] = x
	}
	add(corev1.ResourceRequestsCPU, "250m", io.Requests[corev1.ResourceCPU])
	add(corev1.ResourceLimitsCPU, "250m", io.Limits[corev1.ResourceCPU])
	add(corev1.ResourceRequestsMemory, "256Mi", io.Requests[corev1.ResourceMemory])
	add(corev1.ResourceLimitsMemory, "256Mi", io.Limits[corev1.ResourceMemory])
	add(corev1.ResourceRequestsEphemeralStorage, res.Ephemeral, io.Requests[corev1.ResourceEphemeralStorage])
	add(corev1.ResourceLimitsEphemeralStorage, res.Ephemeral, io.Limits[corev1.ResourceEphemeralStorage])
	want[corev1.ResourcePods] = resource.MustParse("2")
	want[corev1.ResourcePersistentVolumeClaims] = resource.MustParse("1")
	for name, w := range want {
		got := q.Spec.Hard[name]
		if got.Cmp(w) != 0 {
			t.Errorf("quota %s = %s, want %s", name, got.String(), w.String())
		}
	}
}

// An app with no volume has no files for an I/O pod to read, so its
// quota stays exactly what the app needs.
func TestQuotaWithoutVolumesHasNoRoom(t *testing.T) {
	res := resolve(t, shipped(t)["umami"], recipes.Inputs{App: "stats", Deps: map[string]map[string]recipes.Export{
		"db": resolve(t, shipped(t)["postgres"], recipes.Inputs{App: recipes.DependencyApp("stats", "db"), Namespace: "stats"}).Exports}})
	objs, err := generate.Generate(res, generate.App{})
	if err != nil {
		t.Fatal(err)
	}
	q := quotaOf(t, objs)
	if _, ok := q.Annotations[iopod.RoomAnnotation]; ok {
		t.Error("a quota with no volumes keeps room for an I/O pod")
	}
	if got := q.Spec.Hard[corev1.ResourcePods]; got.Value() != 2 { // blue/green: two copies
		t.Errorf("pods = %s, want 2", got.String())
	}
}

// A template install's namespace keeps the same room when a recipe
// component in it has files.
func TestTemplateQuotaKeepsRoom(t *testing.T) {
	pg := resolve(t, shipped(t)["postgres"], recipes.Inputs{App: "db", Namespace: "team"})
	objs, err := generate.TemplateGuards("team", "team", generate.TemplateQuota{CPU: "1", Memory: "1Gi", Ephemeral: "1Gi", Pods: 1},
		[]*recipes.Resolved{pg}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	q := quotaOf(t, objs)
	if q.Annotations[iopod.RoomAnnotation] != iopod.RoomValue {
		t.Errorf("the template quota does not keep room for an I/O pod: %v", q.Annotations)
	}
	if got := q.Spec.Hard[corev1.ResourcePods]; got.Value() != 3 { // the built component, postgres, the I/O pod
		t.Errorf("pods = %s, want 3", got.String())
	}
}
