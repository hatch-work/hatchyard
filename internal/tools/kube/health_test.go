package kube

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func newHealthAPI(t *testing.T, nodes string) Health {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/nodes", func(w http.ResponseWriter, r *http.Request) {
		if nodes == "" {
			http.Error(w, `{"kind":"Status","code":403}`, http.StatusForbidden)
			return
		}
		w.Write([]byte(nodes))
	})
	mux.HandleFunc("GET /apis/apps/v1/namespaces/hatchyard-data/statefulsets", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[
			{"metadata":{"name":"postgres","generation":1},"spec":{"replicas":1},"status":{"observedGeneration":1,"replicas":1,"readyReplicas":0,"updatedReplicas":1}},
			{"metadata":{"name":"mysql","generation":2},"spec":{"replicas":1},"status":{"observedGeneration":2,"replicas":1,"readyReplicas":1,"updatedReplicas":1}}]}`))
	})
	mux.HandleFunc("GET /apis/apps/v1/namespaces/hatchyard-data/deployments", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte("t"), 0o600)
	e, err := New(srv.URL, tokenFile, "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return Health{E: e}
}

func TestHealthNodes(t *testing.T) {
	h := newHealthAPI(t, `{"items":[
		{"metadata":{"name":"node-a"},"status":{"conditions":[{"type":"Ready","status":"True"},{"type":"MemoryPressure","status":"False"},{"type":"DiskPressure","status":"True"}]}},
		{"metadata":{"name":"node-b"},"status":{"conditions":[{"type":"Ready","status":"Unknown"},{"type":"MemoryPressure","status":"True"}]}}]}`)
	nodes, err := h.Nodes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 {
		t.Fatalf("nodes %+v", nodes)
	}
	a, b := nodes[0], nodes[1]
	if a.Name != "node-a" || !a.Ready || a.MemoryPressure || !a.DiskPressure {
		t.Fatalf("node-a %+v", a)
	}
	if b.Name != "node-b" || b.Ready || !b.MemoryPressure || b.DiskPressure {
		t.Fatalf("node-b %+v", b)
	}
}

func TestHealthNodesRefused(t *testing.T) {
	h := newHealthAPI(t, "")
	if _, err := h.Nodes(context.Background()); err == nil {
		t.Fatal("a refused read must be an error, not healthy nodes")
	}
}

func TestHealthDataInstances(t *testing.T) {
	h := newHealthAPI(t, `{"items":[]}`)
	ws, err := h.DataInstances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 2 || ws[0].Key() != "StatefulSet/postgres" || ws[0].Ready || ws[1].Key() != "StatefulSet/mysql" || !ws[1].Ready {
		t.Fatalf("instances %+v", ws)
	}
}
