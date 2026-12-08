package iopod

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestRoomCoversThePod(t *testing.T) {
	res := Resources()
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
		if _, ok := res.Requests[name]; !ok {
			t.Errorf("the I/O pod has no request for %s, so the LimitRange default would apply", name)
		}
		if _, ok := res.Limits[name]; !ok {
			t.Errorf("the I/O pod has no limit for %s, so the LimitRange default would apply", name)
		}
	}
	room := Room(res)
	want := map[corev1.ResourceName]string{
		"requests.cpu": "50m", "requests.memory": "64Mi", "requests.ephemeral-storage": "64Mi",
		"limits.cpu": "500m", "limits.memory": "256Mi", "limits.ephemeral-storage": "512Mi", "pods": "1",
	}
	if len(room) != len(want) {
		t.Errorf("room = %v, want %v", room, want)
	}
	for k, v := range want {
		q, ok := room[k]
		if !ok || q.Cmp(resource.MustParse(v)) != 0 {
			t.Errorf("room[%s] = %v, want %s", k, room[k], v)
		}
	}
}

func TestAddRoomOnlyWhatIsCapped(t *testing.T) {
	hard := corev1.ResourceList{"requests.cpu": resource.MustParse("1"), "pods": resource.MustParse("2")}
	AddRoom(hard, Room(Resources()))
	if q := hard["requests.cpu"]; q.Cmp(resource.MustParse("1050m")) != 0 {
		t.Errorf("requests.cpu = %v, want 1050m", q.String())
	}
	if q := hard["pods"]; q.Value() != 3 {
		t.Errorf("pods = %v, want 3", q.String())
	}
	if _, ok := hard["limits.memory"]; ok {
		t.Error("AddRoom capped limits.memory, which the quota did not cap")
	}
}
