// Package iopod holds the size of the pod that reads or restores an app's
// files for a backup, and the room every app namespace's ResourceQuota
// keeps for it. The backup runner starts the pod; the engine's generator
// writes the quota; the cluster client makes the room in a quota written
// before it was kept. All three read it here, so they cannot drift apart.
package iopod

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// RoomAnnotation, set to RoomValue on an app namespace's ResourceQuota,
// says the quota already keeps room for one I/O pod on top of the app.
const (
	RoomAnnotation = "hatchyard.dev/backup-room"
	RoomValue      = "one-io-pod"
)

// Resources are the I/O pod's requests and limits. It only runs tar over
// a stream, so it needs little: a small request so it schedules next to
// the app, and limits that keep it from crowding the app out. Ephemeral
// storage is set so the namespace's LimitRange default (1Gi) does not
// apply; the pod writes only to its 256Mi /tmp.
func Resources() corev1.ResourceRequirements {
	return corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse("50m"),
			corev1.ResourceMemory:           resource.MustParse("64Mi"),
			corev1.ResourceEphemeralStorage: resource.MustParse("64Mi"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse("500m"),
			corev1.ResourceMemory:           resource.MustParse("256Mi"),
			corev1.ResourceEphemeralStorage: resource.MustParse("512Mi"),
		},
	}
}

// Room is what a ResourceQuota adds to keep room for one pod with res:
// its requests, its limits and one pod.
func Room(res corev1.ResourceRequirements) corev1.ResourceList {
	room := corev1.ResourceList{corev1.ResourcePods: resource.MustParse("1")}
	for name, q := range res.Requests {
		switch name {
		case corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage:
			room["requests."+name] = q.DeepCopy()
		}
	}
	for name, q := range res.Limits {
		switch name {
		case corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage:
			room["limits."+name] = q.DeepCopy()
		}
	}
	return room
}

// AddRoom adds room to hard, in place, for the names hard already caps;
// a quota that does not cap a resource is left not capping it.
func AddRoom(hard, room corev1.ResourceList) {
	for name, q := range room {
		cur, ok := hard[name]
		if !ok {
			continue
		}
		cur.Add(q)
		hard[name] = cur
	}
}
