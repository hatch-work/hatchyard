package cluster

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/hatch-work/hatchyard/internal/backup/iopod"
)

func appQuota(ns string, managed bool, annotated bool) *corev1.ResourceQuota {
	q := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: "hatchyard", Namespace: ns},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			corev1.ResourceRequestsCPU: resource.MustParse("250m"), corev1.ResourceLimitsCPU: resource.MustParse("250m"),
			corev1.ResourceRequestsMemory: resource.MustParse("256Mi"), corev1.ResourceLimitsMemory: resource.MustParse("256Mi"),
			corev1.ResourcePods: resource.MustParse("1"),
		}},
	}
	if managed {
		q.Labels = map[string]string{ManagedByLabel: "hatchyard"}
	}
	if annotated {
		q.Annotations = map[string]string{iopod.RoomAnnotation: iopod.RoomValue}
	}
	return q
}

func backupPod(ns string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "hatchyard-backup-x", Namespace: ns,
		Labels: map[string]string{backupRoleLabel: backupRoleValue}}}
}

func quotaRefusal(name string) error {
	return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, name,
		errors.New("exceeded quota: hatchyard, requested: limits.cpu=500m,pods=1, used: limits.cpu=250m,pods=1, limited: limits.cpu=250m,pods=1"))
}

// quotaKube refuses pod creation while refuse says so, the way a
// ResourceQuota does. refuse is told whether a quota was updated since
// (the fake client holds its lock while a reactor runs, so a reactor may
// not read the quota back itself).
func quotaKube(t *testing.T, refuse func(quotaUpdated bool) bool, objs ...runtime.Object) (*Kube, *fake.Clientset, *int) {
	t.Helper()
	tc := fake.NewClientset(objs...)
	tries := 0
	updated := false
	tc.PrependReactor("update", "resourcequotas", func(k8stesting.Action) (bool, runtime.Object, error) {
		updated = true
		return false, nil, nil
	})
	tc.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		tries++
		if refuse(updated) {
			return true, nil, quotaRefusal(a.(k8stesting.CreateAction).GetObject().(*corev1.Pod).Name)
		}
		return false, nil, nil
	})
	return &Kube{typed: tc, poll: time.Millisecond}, tc, &tries
}

// An app installed before quotas kept room for an I/O pod: the first
// refusal adds the room once, marks the quota, and the pod then starts.
func TestBackupPodMakesRoomInAnOldQuota(t *testing.T) {
	ctx := context.Background()
	k, tc, tries := quotaKube(t, func(updated bool) bool { return !updated }, appQuota("app-kuma", true, false))
	if _, err := k.createBackupPod(ctx, backupPod("app-kuma")); err != nil {
		t.Fatalf("the I/O pod did not start: %v", err)
	}
	if *tries != 2 {
		t.Errorf("tried %d times, want 2", *tries)
	}
	q, _ := tc.CoreV1().ResourceQuotas("app-kuma").Get(ctx, "hatchyard", metav1.GetOptions{})
	room := iopod.Room(iopod.Resources())
	for name, base := range appQuota("app-kuma", true, false).Spec.Hard {
		want := base.DeepCopy()
		want.Add(room[name])
		if got := q.Spec.Hard[name]; got.Cmp(want) != 0 {
			t.Errorf("%s = %s, want %s", name, got.String(), want.String())
		}
	}
	if _, ok := q.Spec.Hard[corev1.ResourceLimitsEphemeralStorage]; ok {
		t.Error("the room capped ephemeral storage, which the quota did not cap")
	}
}

// A quota that keeps the room already is not grown again: the pod is
// tried again while the quota still counts a pod deleted a moment ago.
func TestBackupPodWaitsForTheQuotaToCatchUp(t *testing.T) {
	refusals := 3
	k, tc, tries := quotaKube(t, func(bool) bool {
		refusals--
		return refusals >= 0
	}, appQuota("app-kuma", true, true))
	if _, err := k.createBackupPod(context.Background(), backupPod("app-kuma")); err != nil {
		t.Fatalf("the I/O pod did not start: %v", err)
	}
	if *tries != 4 {
		t.Errorf("tried %d times, want 4", *tries)
	}
	q, _ := tc.CoreV1().ResourceQuotas("app-kuma").Get(context.Background(), "hatchyard", metav1.GetOptions{})
	if got := q.Spec.Hard[corev1.ResourcePods]; got.Value() != 1 {
		t.Errorf("a quota that kept the room already was grown: pods = %s", got.String())
	}
}

// A quota Hatchyard did not write is never changed, and a pod that is not
// an I/O pod (restic, in the backup namespace) is not tried again.
func TestBackupPodLeavesOtherQuotasAlone(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	k, tc, _ := quotaKube(t, func(bool) bool { return true }, appQuota("app-kuma", false, false))
	if _, err := k.createBackupPod(ctx, backupPod("app-kuma")); err == nil {
		t.Fatal("the pod started past a quota that refuses it")
	}
	q, _ := tc.CoreV1().ResourceQuotas("app-kuma").Get(context.Background(), "hatchyard", metav1.GetOptions{})
	if got := q.Spec.Hard[corev1.ResourcePods]; got.Value() != 1 || q.Annotations != nil {
		t.Errorf("a quota Hatchyard did not write was changed: %v %v", q.Spec.Hard, q.Annotations)
	}

	k, _, tries := quotaKube(t, func(bool) bool { return true })
	_, err := k.createBackupPod(context.Background(), backupPod(backupNamespace))
	if !isQuotaExceeded(err) || *tries != 1 {
		t.Errorf("a restic pod refused by a quota: err %v after %d tries, want the refusal after 1", err, *tries)
	}
}
