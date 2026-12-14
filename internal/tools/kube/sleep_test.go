package kube

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const sleepID = "0123456789abcdef0123456789abcdef"

type sleepAPI struct {
	mu    sync.Mutex
	calls []string
	waker []byte // the waker Ingress, nil when absent
	// ings are the gateway's other Ingresses, by name.
	ings map[string][]byte
}

func newSleepAPI(t *testing.T) (Sleep, *sleepAPI) {
	t.Helper()
	api := &sleepAPI{ings: map[string][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/app-chat", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"metadata":{"name":"app-chat","labels":{"app.kubernetes.io/managed-by":"hatchyard","hatchyard.dev/app-id":"` + sleepID + `"}}}`))
	})
	mux.HandleFunc("/api/v1/namespaces/hatchyard-data", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"metadata":{"name":"hatchyard-data","labels":{"app.kubernetes.io/managed-by":"hatchyard"}}}`))
	})
	mux.HandleFunc("GET /apis/apps/v1/namespaces/app-chat/deployments", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[
			{"metadata":{"name":"chat","generation":3},"spec":{"replicas":1},"status":{"observedGeneration":3,"replicas":1,"readyReplicas":1,"updatedReplicas":1}},
			{"metadata":{"name":"worker","generation":2},"spec":{"replicas":2},"status":{"observedGeneration":2,"replicas":2,"readyReplicas":1,"updatedReplicas":2}},
			{"metadata":{"name":"off","generation":5},"spec":{"replicas":0},"status":{"observedGeneration":4}}]}`))
	})
	mux.HandleFunc("GET /apis/apps/v1/namespaces/app-chat/statefulsets", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[{"metadata":{"name":"chat-d-db","generation":1},"spec":{"replicas":1},"status":{"observedGeneration":1,"replicas":1,"readyReplicas":1,"updatedReplicas":1}}]}`))
	})
	mux.HandleFunc("PATCH /apis/apps/v1/namespaces/app-chat/{res}/{name}/scale", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		api.mu.Lock()
		api.calls = append(api.calls, r.PathValue("res")+"/"+r.PathValue("name")+" "+r.Header.Get("Content-Type")+" "+string(b))
		api.mu.Unlock()
		w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /apis/argoproj.io/v1alpha1/namespaces/app-chat/rollouts", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[
			{"metadata":{"name":"web","generation":4},"spec":{"replicas":1},"status":{"phase":"Healthy","replicas":1,"readyReplicas":1,"updatedReplicas":1}},
			{"metadata":{"name":"web-next","generation":2},"spec":{"replicas":1},"status":{"phase":"Progressing","replicas":2,"readyReplicas":1,"updatedReplicas":0}}]}`))
	})
	record := func(w http.ResponseWriter, r *http.Request, what string) {
		b, _ := io.ReadAll(r.Body)
		api.mu.Lock()
		api.calls = append(api.calls, what+" "+r.Header.Get("Content-Type")+" "+string(b))
		api.mu.Unlock()
		w.Write([]byte(`{}`))
	}
	mux.HandleFunc("PATCH /apis/argoproj.io/v1alpha1/namespaces/app-chat/rollouts/{name}/scale", func(w http.ResponseWriter, r *http.Request) {
		record(w, r, "rollouts/"+r.PathValue("name")+"/scale")
	})
	mux.HandleFunc("PATCH /apis/argoproj.io/v1alpha1/namespaces/app-chat/rollouts/{name}", func(w http.ResponseWriter, r *http.Request) {
		record(w, r, "rollouts/"+r.PathValue("name"))
	})
	mux.HandleFunc("PATCH /apis/apps/v1/namespaces/app-chat/deployments/{name}", func(w http.ResponseWriter, r *http.Request) {
		record(w, r, "deployments/"+r.PathValue("name"))
	})
	mux.HandleFunc("GET /apis/networking.k8s.io/v1/namespaces/app-chat/ingresses", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"items":[{"spec":{"rules":[
			{"host":"chat.example.com","http":{"paths":[{"backend":{"service":{"name":"chat","port":{"number":8080}}}},{"backend":{"service":{"name":"chat","port":{"number":8080}}}}]}},
			{"host":"api.example.com","http":{"paths":[{"backend":{"service":{"name":"chat-api","port":{"name":"http"}}}}]}}]}},
			{"spec":{"defaultBackend":{"service":{"name":"fallback","port":{"number":80}}}}}]}`))
	})
	waker := "/apis/networking.k8s.io/v1/namespaces/hatchyard/ingresses/hatchyard-waker"
	mux.HandleFunc(waker, func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		switch r.Method {
		case "GET":
			if api.waker == nil {
				http.Error(w, `{"kind":"Status","code":404}`, http.StatusNotFound)
				return
			}
			w.Write(api.waker)
		case "PATCH":
			if r.Header.Get("Content-Type") != "application/apply-patch+yaml" || r.URL.Query().Get("fieldManager") != "hatchyard-gateway" {
				http.Error(w, "bad patch", http.StatusBadRequest)
				return
			}
			api.waker, _ = io.ReadAll(r.Body)
			w.Write(api.waker)
		case "DELETE":
			if api.waker == nil {
				http.Error(w, `{"kind":"Status","code":404}`, http.StatusNotFound)
				return
			}
			api.waker = nil
			w.Write([]byte(`{}`))
		}
	})
	mux.HandleFunc("/apis/networking.k8s.io/v1/namespaces/hatchyard/ingresses/{name}", func(w http.ResponseWriter, r *http.Request) {
		api.mu.Lock()
		defer api.mu.Unlock()
		name := r.PathValue("name")
		switch r.Method {
		case "GET":
			if api.ings[name] == nil {
				http.Error(w, `{"kind":"Status","code":404}`, http.StatusNotFound)
				return
			}
			w.Write(api.ings[name])
		case "PATCH":
			api.ings[name], _ = io.ReadAll(r.Body)
			w.Write(api.ings[name])
		case "DELETE":
			if api.ings[name] == nil {
				http.Error(w, `{"kind":"Status","code":404}`, http.StatusNotFound)
				return
			}
			delete(api.ings, name)
			w.Write([]byte(`{}`))
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte("t"), 0o600)
	e, err := New(srv.URL, tokenFile, "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return Sleep{E: e}, api
}

func TestSleepWorkloadsAndScale(t *testing.T) {
	s, api := newSleepAPI(t)
	ctx := context.Background()
	ws, err := s.Workloads(ctx, "app-chat", sleepID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, w := range ws {
		got = append(got, w.Key()+" "+map[bool]string{true: "ready", false: "starting"}[w.Ready]+" "+string(rune('0'+w.Replicas)))
	}
	want := []string{"Deployment/chat ready 1", "Deployment/worker starting 2", "Deployment/off ready 0", "StatefulSet/chat-d-db ready 1",
		"Rollout/web ready 1", "Rollout/web-next starting 1"}
	if !slices.Equal(got, want) {
		t.Fatalf("workloads %v, want %v", got, want)
	}
	if err := s.Scale(ctx, "app-chat", sleepID, "StatefulSet", "chat-d-db", 0); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 1 || api.calls[0] != `statefulsets/chat-d-db application/merge-patch+json {"spec":{"replicas":0}}` {
		t.Fatalf("calls %v", api.calls)
	}
	// Only an app's own namespace, only workloads, only sane counts.
	for _, tc := range []struct{ ns, id, kind, name string }{
		{"hatchyard-data", sleepID, "StatefulSet", "postgres"},
		{"app-chat", "ffffffffffffffffffffffffffffffff", "Deployment", "chat"},
		{"kube-system", sleepID, "Deployment", "coredns"},
		{"app-chat", sleepID, "DaemonSet", "chat"},
		{"app-chat", sleepID, "Deployment", "../x"},
	} {
		if err := s.Scale(ctx, tc.ns, tc.id, tc.kind, tc.name, 0); err == nil {
			t.Errorf("scaled %+v", tc)
		}
	}
	if err := s.Scale(ctx, "app-chat", sleepID, "Deployment", "chat", -1); err == nil {
		t.Error("scaled to -1")
	}
	if _, err := s.Workloads(ctx, "hatchyard-data", sleepID); err == nil {
		t.Error("read the workloads of the shared databases' namespace")
	}
	if len(api.calls) != 1 {
		t.Fatalf("a refused scale reached the cluster: %v", api.calls)
	}
}

// A Rollout scales through its scale subresource; a restart patches only
// a Deployment's restart annotation or a Rollout's restartAt, and only in
// the app's own namespace.
func TestSleepRolloutScaleAndRestart(t *testing.T) {
	s, api := newSleepAPI(t)
	ctx := context.Background()
	if err := s.Scale(ctx, "app-chat", sleepID, "Rollout", "web", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(ctx, "app-chat", sleepID, "Deployment", "chat"); err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(ctx, "app-chat", sleepID, "Rollout", "web"); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) != 3 || api.calls[0] != `rollouts/web/scale application/merge-patch+json {"spec":{"replicas":0}}` ||
		!strings.HasPrefix(api.calls[1], `deployments/chat application/strategic-merge-patch+json {"spec":{"template":{"metadata":{"annotations":{"hatchyard.dev/restartedAt":"`) ||
		!strings.HasPrefix(api.calls[2], `rollouts/web application/merge-patch+json {"spec":{"restartAt":"`) {
		t.Fatalf("calls %v", api.calls)
	}
	for _, tc := range []struct{ ns, id, kind, name string }{
		{"hatchyard-data", sleepID, "Deployment", "postgres"},
		{"app-chat", "ffffffffffffffffffffffffffffffff", "Deployment", "chat"},
		{"app-chat", sleepID, "StatefulSet", "chat-d-db"},
		{"app-chat", sleepID, "Rollout", "../x"},
	} {
		if err := s.Restart(ctx, tc.ns, tc.id, tc.kind, tc.name); err == nil {
			t.Errorf("restarted %+v", tc)
		}
	}
	if len(api.calls) != 3 {
		t.Fatalf("a refused restart reached the cluster: %v", api.calls)
	}
}

func TestSleepIngressServices(t *testing.T) {
	s, _ := newSleepAPI(t)
	got, err := s.IngressServices(context.Background(), "app-chat", sleepID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"app-chat-chat-8080", "app-chat-chat-api-http", "app-chat-fallback-80"}
	if !slices.Equal(got, want) {
		t.Fatalf("services %v, want %v", got, want)
	}
}

func TestSleepWaker(t *testing.T) {
	s, api := newSleepAPI(t)
	ctx := context.Background()
	if hosts, err := s.WakerHosts(ctx); err != nil || len(hosts) != 0 {
		t.Fatalf("no waker: %v %v", hosts, err)
	}
	if err := s.SetWakerHosts(ctx, []string{"b.example.com", "a.example.com"}); err != nil {
		t.Fatal(err)
	}
	var ing struct {
		Metadata struct {
			Name, Namespace string
			Annotations     map[string]string
		}
		Spec struct {
			IngressClassName string `json:"ingressClassName"`
			DefaultBackend   any    `json:"defaultBackend"`
			TLS              []struct{ Hosts []string }
			Rules            []struct {
				Host string
				HTTP struct {
					Paths []struct {
						Path    string
						Backend struct {
							Service struct {
								Name string
								Port struct{ Number int }
							}
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(api.waker, &ing); err != nil {
		t.Fatal(err)
	}
	if ing.Metadata.Name != "hatchyard-waker" || ing.Metadata.Namespace != "hatchyard" || ing.Spec.IngressClassName != "traefik" ||
		ing.Metadata.Annotations["traefik.ingress.kubernetes.io/router.priority"] == "" || ing.Spec.DefaultBackend != nil ||
		len(ing.Spec.Rules) != 2 || ing.Spec.Rules[0].Host != "a.example.com" || len(ing.Spec.TLS) != 2 {
		t.Fatalf("waker: %s", api.waker)
	}
	for _, r := range ing.Spec.Rules {
		if len(r.HTTP.Paths) != 1 || r.HTTP.Paths[0].Path != "/" || r.HTTP.Paths[0].Backend.Service.Name != "hatchyard" || r.HTTP.Paths[0].Backend.Service.Port.Number != 80 {
			t.Fatalf("waker rule: %+v", r)
		}
	}
	if hosts, err := s.WakerHosts(ctx); err != nil || !slices.Equal(hosts, []string{"a.example.com", "b.example.com"}) {
		t.Fatalf("hosts: %v %v", hosts, err)
	}
	for _, bad := range []string{"*.example.com", "a b.example.com", "localhost", ""} {
		if err := s.SetWakerHosts(ctx, []string{bad}); err == nil {
			t.Errorf("host %q accepted", bad)
		}
	}
	if err := s.SetWakerHosts(ctx, nil); err != nil || api.waker != nil {
		t.Fatalf("remove: %v %s", err, api.waker)
	}
	if err := s.SetWakerHosts(ctx, nil); err != nil {
		t.Fatalf("remove twice: %v", err)
	}
	if !strings.Contains(string(mustManifest(t, "example.com")), `"ingressClassName":"traefik"`) {
		t.Fatal("default class")
	}
}

func mustManifest(t *testing.T, h string) []byte {
	t.Helper()
	b, err := WakerManifest([]string{h}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The waker uses the wildcard certificate only when it covers every host
// it routes; otherwise each host keeps its own, as before.
func TestWakerManifestWildcard(t *testing.T) {
	annotations := func(hosts []string, wildcard string) map[string]string {
		b, err := WakerManifest(hosts, "", wildcard)
		if err != nil {
			t.Fatal(err)
		}
		var ing struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(b, &ing); err != nil {
			t.Fatal(err)
		}
		return ing.Metadata.Annotations
	}
	const res = "traefik.ingress.kubernetes.io/router.tls.certresolver"
	const prio = "traefik.ingress.kubernetes.io/router.priority"
	off := annotations([]string{"a.example.com"}, "")
	if off[res] != "letsencrypt" || len(off) != 3 || off[prio] == "" {
		t.Fatalf("off: %v", off)
	}
	on := annotations([]string{"a.example.com", "b.example.com"}, "example.com")
	if on[res] != "letsencrypt-dns" || on["traefik.ingress.kubernetes.io/router.tls.domains.0.sans"] != "*.example.com" || on[prio] == "" {
		t.Fatalf("on: %v", on)
	}
	mixed := annotations([]string{"a.example.com", "shop.example.test"}, "example.com")
	if mixed[res] != "letsencrypt" || len(mixed) != 3 {
		t.Fatalf("mixed: %v", mixed)
	}
}
