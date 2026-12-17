package builds

import (
	"context"
	"errors"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sschema "k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// Jobs, CronJobs, DaemonSets, ReplicaSets (old ones too: what a rollout
// undo starts again) and ReplicationControllers name images as well; a
// kind the gateway may not read (an older server's rights) fails the
// whole answer, so nothing is deleted.
func TestImagesInUseEveryWorkload(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	c := h.kc.c
	tmpl := func(image string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: image}}}}
	}
	meta := metav1.ObjectMeta{Name: "w", Namespace: "app-a"}
	create := metav1.CreateOptions{}
	if _, err := c.BatchV1().CronJobs("app-a").Create(ctx, &batchv1.CronJob{ObjectMeta: meta, Spec: batchv1.CronJobSpec{JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: tmpl("img/cron")}}}}, create); err != nil {
		t.Fatal(err)
	}
	if _, err := c.BatchV1().Jobs("app-a").Create(ctx, &batchv1.Job{ObjectMeta: meta, Spec: batchv1.JobSpec{Template: tmpl("img/job")}}, create); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AppsV1().DaemonSets("app-a").Create(ctx, &appsv1.DaemonSet{ObjectMeta: meta, Spec: appsv1.DaemonSetSpec{Template: tmpl("img/ds")}}, create); err != nil {
		t.Fatal(err)
	}
	zero := int32(0)
	if _, err := c.AppsV1().ReplicaSets("app-a").Create(ctx, &appsv1.ReplicaSet{ObjectMeta: meta, Spec: appsv1.ReplicaSetSpec{Replicas: &zero, Template: tmpl("img/old-rs")}}, create); err != nil {
		t.Fatal(err)
	}
	rc := tmpl("img/rc")
	if _, err := c.CoreV1().ReplicationControllers("app-a").Create(ctx, &corev1.ReplicationController{ObjectMeta: meta, Spec: corev1.ReplicationControllerSpec{Template: &rc}}, create); err != nil {
		t.Fatal(err)
	}
	got, err := h.svc.ImagesInUse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"img/cron", "img/job", "img/ds", "img/old-rs", "img/rc"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %s", want)
		}
	}
	c.PrependReactor("list", "cronjobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(k8sschema.GroupResource{Group: "batch", Resource: "cronjobs"}, "", errors.New("no rights"))
	})
	if _, err := h.svc.ImagesInUse(ctx); !errors.Is(err, gateway.ErrClusterRights) {
		t.Fatalf("a kind the gateway may not read: %v", err)
	}
}

// The image cleanup sees every image a workload names: running pods (with
// what they run by digest), and Deployments and StatefulSets scaled to
// zero; and whether the registry is there.
func TestImagesInUse(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	zero := int32(0)
	spec := func(image string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: image}}}}
	}
	c := h.kc.c
	if _, err := c.AppsV1().Deployments("app-site").Create(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "app-site"},
		Spec: appsv1.DeploymentSpec{Replicas: &zero, Template: spec("img/sleeping")}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AppsV1().StatefulSets("app-db").Create(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "app-db"},
		Spec: appsv1.StatefulSetSpec{Template: spec("img/db")}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CoreV1().Pods("app-x").Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "app-x"},
		Spec:   corev1.PodSpec{InitContainers: []corev1.Container{{Name: "i", Image: "img/init"}}, Containers: []corev1.Container{{Name: "c", Image: "img/run:tag"}}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "c", Image: "img/run:tag", ImageID: "img/run@sha256:abc"}}}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := h.svc.ImagesInUse(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"img/sleeping", "img/db", "img/init", "img/run:tag", "img/run@sha256:abc"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %s in %v", want, got)
		}
	}
	if ok, err := h.svc.RegistryInstalled(ctx); !ok || err != nil {
		t.Fatalf("registry installed: %t %v", ok, err)
	}
	if err := c.AppsV1().StatefulSets("registry").Delete(ctx, "registry", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.svc.RegistryInstalled(ctx); ok || err != nil {
		t.Fatalf("no registry: %t %v", ok, err)
	}
}
