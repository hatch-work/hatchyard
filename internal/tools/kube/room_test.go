package kube

import "testing"

func TestParseRoom(t *testing.T) {
	nodes := []byte(`{"items":[
		{"metadata":{"name":"n1"},"status":{"allocatable":{"cpu":"4","memory":"8Gi","pods":"110"}}},
		{"metadata":{"name":"n2"},"spec":{"unschedulable":true},"status":{"allocatable":{"cpu":"2","memory":"4Gi"}}}]}`)
	pods := []byte(`{"items":[
		{"metadata":{"namespace":"app-chat"},"spec":{"nodeName":"n1",
			"containers":[{"resources":{"requests":{"cpu":"100m","memory":"128Mi"}}},{"resources":{"requests":{"cpu":"50m"}}}],
			"initContainers":[{"resources":{"requests":{"cpu":"500m","memory":"64Mi"}}}]},"status":{"phase":"Running"}},
		{"metadata":{"namespace":"hatchyard-data","labels":{"app.kubernetes.io/instance":"postgres"}},"spec":{"nodeName":"n1",
			"containers":[{"resources":{"requests":{"cpu":"100m","memory":"512Mi"}}}],"overhead":{"cpu":"10m"}},"status":{"phase":"Running"}},
		{"metadata":{"namespace":"app-done"},"spec":{"nodeName":"n1","containers":[{"resources":{"requests":{"cpu":"1","memory":"1Gi"}}}]},"status":{"phase":"Succeeded"}},
		{"metadata":{"namespace":"app-wait"},"spec":{"containers":[{"resources":{"requests":{"cpu":"1","memory":"1Gi"}}}]},"status":{"phase":"Pending"}},
		{"metadata":{"namespace":"app-cordoned"},"spec":{"nodeName":"n2","containers":[{"resources":{"requests":{"cpu":"1","memory":"1Gi"}}}]},"status":{"phase":"Running"}}]}`)
	room, err := parseRoom(nodes, pods)
	if err != nil {
		t.Fatal(err)
	}
	if room.AllocCPUm != 4000 || room.AllocMemB != 8<<30 {
		t.Fatalf("allocatable: %d m, %d bytes", room.AllocCPUm, room.AllocMemB)
	}
	// app-chat: CPU is its init container's 500m (more than 150m), memory
	// its containers' 128Mi; postgres 110m with its overhead, 512Mi.
	if room.UsedCPUm != 610 || room.UsedMemB != 640<<20 {
		t.Fatalf("used: %d m, %d bytes", room.UsedCPUm, room.UsedMemB)
	}
	if !room.Placed["app-chat"] || room.Placed["app-done"] || room.Placed["app-wait"] || !room.Shared["postgres"] {
		t.Fatalf("placed %v, shared %v", room.Placed, room.Shared)
	}
	if _, err := parseRoom([]byte("nope"), pods); err == nil {
		t.Fatal("a bad answer was read")
	}
}
