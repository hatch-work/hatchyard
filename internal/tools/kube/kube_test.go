package kube

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

type seen struct {
	method, path, query, auth, body, contentType string
}

func fakeAPI(t *testing.T, log *[]seen) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	record := func(r *http.Request) {
		var b strings.Builder
		if r.Body != nil {
			buf := make([]byte, 4096)
			n, _ := r.Body.Read(buf)
			b.Write(buf[:n])
		}
		*log = append(*log, seen{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), b.String(), r.Header.Get("Content-Type")})
	}
	mux.HandleFunc("/api/v1/namespaces", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Write([]byte(`{"items":[{"metadata":{"name":"default","creationTimestamp":"2026-01-01T00:00:00Z"}},{"metadata":{"name":"gitea","creationTimestamp":"2026-01-02T00:00:00Z"}}]}`))
	})
	mux.HandleFunc("/apis/apps/v1/namespaces/gitea/deployments", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Write([]byte(`{"items":[{"metadata":{"name":"gitea","creationTimestamp":"2026-01-02T00:00:00Z"},"spec":{"replicas":1},"status":{"readyReplicas":1}}]}`))
	})
	mux.HandleFunc("/apis/apps/v1/namespaces/gitea/statefulsets", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Write([]byte(`{"items":[{"metadata":{"name":"gitea-postgres","creationTimestamp":"2026-01-02T00:00:00Z"},"spec":{"replicas":1},"status":{"readyReplicas":0}}]}`))
	})
	mux.HandleFunc("/api/v1/namespaces/gitea/pods", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Write([]byte(`{"items":[{"metadata":{"name":"gitea-0","creationTimestamp":"2026-01-02T00:00:00Z"},"status":{"phase":"Running","containerStatuses":[{"name":"gitea","ready":true,"restartCount":2}]}}]}`))
	})
	mux.HandleFunc("/api/v1/namespaces/acme-site/pods/web-0/log", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Write([]byte("line one\nline two\n"))
	})
	mux.HandleFunc("/api/v1/namespaces/locked/pods/x/log", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.WriteHeader(403)
		w.Write([]byte(`{"kind":"Status","message":"pods \"x\" is forbidden: User \"system:serviceaccount:hatchyard:hatchyard-gateway\" cannot get resource \"pods/log\" in API group \"\" in the namespace \"locked\""}`))
	})
	mux.HandleFunc("/apis/networking.k8s.io/v1/namespaces/acme-site/ingresses", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Write([]byte(`{"items":[{"spec":{"tls":[{"hosts":["site.example.com"]}],"rules":[{"host":"site.example.com"},{"host":"*.wild.example.com"}]}},{"spec":{"rules":[{"host":"api.example.com"},{"host":"site.example.com"},{}]}}]}`))
	})
	mux.HandleFunc("/apis/apps/v1/namespaces/gitea/deployments/gitea", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Write([]byte(`{"metadata":{"name":"gitea"}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func newExec(t *testing.T, url string) (*Executor, *[]seen) {
	t.Helper()
	var log []seen
	srv := fakeAPI(t, &log)
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte("sa-token-secret\n"), 0o600)
	e, err := New(srv.URL, tokenFile, "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return e, &log
}

func call(t *testing.T, e *Executor, op string, args string) (map[string]any, []any, error) {
	t.Helper()
	out, err := e.Invoke(context.Background(), json.RawMessage(`{"kind":"kube","op":"`+op+`"}`), "", json.RawMessage(args))
	if err != nil {
		return nil, nil, err
	}
	var m map[string]any
	if json.Unmarshal(out, &m) == nil {
		return m, nil, nil
	}
	var list []any
	if err := json.Unmarshal(out, &list); err != nil {
		t.Fatalf("not JSON: %s", out)
	}
	return nil, list, nil
}

func TestBundleShape(t *testing.T) {
	b := Bundle()
	if b.Name != "kube" || len(b.Tools) != 5 {
		t.Fatalf("bundle = %+v", b)
	}
	for _, tl := range b.Tools {
		if !strings.HasPrefix(tl.Name, "kube.") || len(tl.Upstream) == 0 || !strings.Contains(string(tl.Upstream), `"kind":"kube"`) {
			t.Fatalf("tool = %+v", tl)
		}
	}
	if len(b.Scopes["read"]) != 4 || len(b.Scopes["restart"]) != 1 || b.Scopes["restart"][0] != "kube.deployment_restart" {
		t.Fatalf("scopes = %v", b.Scopes)
	}
}

func TestListsAreCompactSummaries(t *testing.T) {
	e, log := newExec(t, "")
	_, ns, err := call(t, e, "namespaces_list", `{}`)
	if err != nil || len(ns) != 2 || ns[1].(map[string]any)["name"] != "gitea" {
		t.Fatalf("namespaces = %v %v", ns, err)
	}
	if (*log)[0].auth != "Bearer sa-token-secret" {
		t.Fatalf("auth header = %q", (*log)[0].auth)
	}
	_, wl, err := call(t, e, "workloads_list", `{"namespace":"gitea"}`)
	if err != nil || len(wl) != 3 {
		t.Fatalf("workloads = %v %v", wl, err)
	}
	var kinds []string
	for _, w := range wl {
		m := w.(map[string]any)
		kinds = append(kinds, m["kind"].(string)+":"+m["name"].(string)+":"+m["ready"].(string))
	}
	joined := strings.Join(kinds, " ")
	for _, want := range []string{"Deployment:gitea:1/1", "StatefulSet:gitea-postgres:0/1", "Pod:gitea-0:Running"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("workloads %q lack %q", joined, want)
		}
	}
	if _, _, err := call(t, e, "workloads_list", `{}`); err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Fatalf("missing namespace error = %v", err)
	}
	if _, _, err := call(t, e, "workloads_list", `{"namespace":"Bad Name"}`); err == nil {
		t.Fatal("bad namespace accepted")
	}
}

func TestPodLogsTailAndForbidden(t *testing.T) {
	e, log := newExec(t, "")
	m, _, err := call(t, e, "pod_logs", `{"namespace":"acme-site","pod":"web-0","tail":5000}`)
	if err != nil || m["log"] != "line one\nline two\n" {
		t.Fatalf("logs = %v %v", m, err)
	}
	last := (*log)[len(*log)-1]
	if !strings.Contains(last.query, "tailLines=2000") {
		t.Fatalf("tail not clipped: %q", last.query)
	}
	_, _, err = call(t, e, "pod_logs", `{"namespace":"locked","pod":"x"}`)
	var ue *gateway.UpstreamError
	if !errors.As(err, &ue) || ue.Status != 403 || !strings.Contains(ue.Body, "may not read pods/log in namespace locked") || strings.Contains(ue.Body, "sa-token") {
		t.Fatalf("forbidden error = %v", err)
	}
}

func TestDeploymentRestartPatchesTheAnnotation(t *testing.T) {
	e, log := newExec(t, "")
	m, _, err := call(t, e, "deployment_restart", `{"namespace":"gitea","name":"gitea"}`)
	if err != nil || m["restarted"] != "gitea" {
		t.Fatalf("restart = %v %v", m, err)
	}
	last := (*log)[len(*log)-1]
	if last.method != "PATCH" || last.contentType != "application/strategic-merge-patch+json" || !strings.Contains(last.body, "hatchyard.dev/restartedAt") {
		t.Fatalf("patch = %+v", last)
	}
	// The restart is filed under the gateway's own field manager.
	if last.query != "fieldManager=hatchyard-gateway" {
		t.Fatalf("restart query = %q, want fieldManager=hatchyard-gateway", last.query)
	}
	if _, _, err := call(t, e, "frobnicate", `{}`); err == nil || !strings.Contains(err.Error(), "frobnicate") {
		t.Fatalf("unknown op error = %v", err)
	}
}

// Restarting a deployment in a system or Hatchyard namespace is refused: the
// ClusterRole cannot exclude namespaces, so the tool must.
func TestDeploymentRestartRefusesReservedNamespaces(t *testing.T) {
	e, log := newExec(t, "")
	for _, ns := range []string{"kube-system", "kube-public", "kube-node-lease", "hatchyard", "default", "kube-anything"} {
		_, _, err := call(t, e, "deployment_restart", `{"namespace":"`+ns+`","name":"x"}`)
		if err == nil || !strings.Contains(err.Error(), "not a namespace the gateway may change") {
			t.Fatalf("%s: error = %v", ns, err)
		}
	}
	if len(*log) != 0 {
		t.Fatalf("the API was called for a reserved namespace: %+v", *log)
	}
}

// The stack's own namespaces are refused before the API is called.
func TestPodLogsRefusesStackNamespaces(t *testing.T) {
	e, log := newExec(t, "")
	for _, ns := range []string{"hatchyard", "hatchyard-backups", "kube-system", "default", "gitea", "jenkins", "argocd"} {
		_, _, err := call(t, e, "pod_logs", `{"namespace":"`+ns+`","pod":"p"}`)
		if err == nil || !strings.Contains(err.Error(), "stack's own namespaces") {
			t.Errorf("%s: error = %v", ns, err)
		}
	}
	if len(*log) != 0 {
		t.Fatalf("the API was called for a stack namespace: %+v", *log)
	}
}

func TestIngressHostsListsHttpsUrls(t *testing.T) {
	e, log := newExec(t, "")
	m, _, err := call(t, e, "ingress_hosts", `{"namespace":"acme-site"}`)
	if err != nil {
		t.Fatal(err)
	}
	urls, _ := m["urls"].([]any)
	if len(urls) != 2 || urls[0] != "http://api.example.com" || urls[1] != "https://site.example.com" {
		t.Fatalf("urls = %v", m)
	}
	if got := (*log)[len(*log)-1]; got.method != "GET" || got.path != "/apis/networking.k8s.io/v1/namespaces/acme-site/ingresses" {
		t.Fatalf("request = %+v", got)
	}
	for _, ns := range []string{"kube-system", "hatchyard", "gitea", "argocd", "jenkins"} {
		if _, _, err := call(t, e, "ingress_hosts", `{"namespace":"`+ns+`"}`); err == nil || !strings.Contains(err.Error(), "stack's own") {
			t.Errorf("%s: err = %v", ns, err)
		}
	}
	if _, _, err := call(t, e, "ingress_hosts", `{}`); err == nil {
		t.Fatal("missing namespace accepted")
	}
}
