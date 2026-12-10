package kube

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

func newLogsAPI(t *testing.T) (AppLogs, *[]url.Values, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	var queries []url.Values
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/namespaces/app-chat", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"metadata":{"name":"app-chat","labels":{"app.kubernetes.io/managed-by":"hatchyard","hatchyard.dev/app-id":"` + sleepID + `"}}}`))
	})
	mux.HandleFunc("/api/v1/namespaces/hatchyard-data", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"metadata":{"name":"hatchyard-data","labels":{"app.kubernetes.io/managed-by":"hatchyard"}}}`))
	})
	mux.HandleFunc("GET /api/v1/namespaces/app-chat/pods", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("labelSelector") != "hatchyard.dev/app=chat" {
			http.Error(w, "wrong selector", http.StatusBadRequest)
			return
		}
		w.Write([]byte(`{"items":[
			{"metadata":{"name":"chat-1"},"spec":{"initContainers":[{"name":"migrate"}],"containers":[{"name":"app"},{"name":"sidecar"}]},
			 "status":{"phase":"Running","containerStatuses":[{"name":"sidecar","restartCount":9,"state":{"running":{}}},{"name":"app","restartCount":2,"state":{"running":{"startedAt":"x"}}}]}},
			{"metadata":{"name":"chat-2"},"spec":{"containers":[{"name":"app"}]},
			 "status":{"phase":"Running","containerStatuses":[{"name":"app","restartCount":5,"state":{"waiting":{"reason":"CrashLoopBackOff"}}}]}},
			{"metadata":{"name":"chat-3","deletionTimestamp":"2026-12-09T10:00:00Z"},"spec":{"containers":[{"name":"app"}]},
			 "status":{"phase":"Running","containerStatuses":[{"name":"app","state":{"running":{}}}]}},
			{"metadata":{"name":"job-x"},"spec":{"containers":[{"name":"work"}]},"status":{"phase":"Running"}}]}`))
	})
	mux.HandleFunc("GET /api/v1/namespaces/app-chat/pods/{pod}/log", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		queries = append(queries, r.URL.Query())
		mu.Unlock()
		w.Write([]byte("2026-12-09T10:00:00Z hello\n"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tokenFile, []byte("t"), 0o600)
	e, err := New(srv.URL, tokenFile, "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return AppLogs{E: e}, &queries, &mu
}

func TestAppLogsPods(t *testing.T) {
	l, _, _ := newLogsAPI(t)
	ctx := context.Background()
	pods, err := l.AppPods(ctx, "app-chat", sleepID, "chat")
	if err != nil {
		t.Fatal(err)
	}
	want := []gateway.AppPod{{Name: "chat-1", Running: true, Restarts: 2}, {Name: "chat-2", Restarts: 5}, {Name: "chat-3"}}
	if len(pods) != len(want) {
		t.Fatalf("pods %+v", pods)
	}
	for i := range want {
		if pods[i] != want[i] {
			t.Errorf("pod %d: %+v, want %+v", i, pods[i], want[i])
		}
	}
	// Never a namespace that is not the app's own.
	if _, err := l.AppPods(ctx, "hatchyard-data", sleepID, "chat"); err == nil {
		t.Fatal("read pods in hatchyard-data")
	}
	if _, err := l.PodLog(ctx, "hatchyard-data", sleepID, "postgres-0", gateway.PodLogOptions{}); err == nil {
		t.Fatal("read a log in hatchyard-data")
	}
	if _, err := l.AppPods(ctx, "app-chat", sleepID, "chat,x=y"); err == nil {
		t.Fatal("a name that is not a name was used in a selector")
	}
}

func TestAppLogsPodLogQuery(t *testing.T) {
	l, queries, mu := newLogsAPI(t)
	ctx := context.Background()
	rc, err := l.PodLog(ctx, "app-chat", sleepID, "chat-1", gateway.PodLogOptions{Tail: 200, Since: 90 * time.Minute, Previous: true})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "2026-12-09T10:00:00Z hello\n" {
		t.Fatalf("log %q", b)
	}
	rc, err = l.PodLog(ctx, "app-chat", sleepID, "chat-1", gateway.PodLogOptions{Follow: true, SinceTime: time.Date(2026, 12, 9, 10, 0, 1, 5e8, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(rc)
	rc.Close()
	mu.Lock()
	defer mu.Unlock()
	q := (*queries)[0]
	if q.Get("container") != "app" || q.Get("timestamps") != "true" || q.Get("tailLines") != "200" || q.Get("sinceSeconds") != "5400" || q.Get("previous") != "true" || q.Get("follow") != "" || q.Get("limitBytes") == "" {
		t.Fatalf("query %v", q)
	}
	q = (*queries)[1]
	if q.Get("container") != "app" || q.Get("follow") != "true" || q.Get("sinceTime") != "2026-12-09T10:00:01Z" || q.Get("sinceSeconds") != "" || q.Get("tailLines") != "" {
		t.Fatalf("follow query %v", q)
	}
}
