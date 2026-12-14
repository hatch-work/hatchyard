package argocd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// fakeArgo is enough of ArgoCD's API for deploy_and_wait: get, create, sync,
// and a health that flips after a number of polls.
type fakeArgo struct {
	mu        sync.Mutex
	apps      map[string]map[string]any
	syncs     int
	polls     int
	healthyAt int // after this many gets the app reports Healthy/Synced
	// hideMissing answers a GET for a missing application the way ArgoCD
	// does when no project is named: 403 permission denied, not 404.
	hideMissing bool
	auth        []string
	fail        int // status to answer with for every request, 0 = ok

	manifest  string           // the Rollout as JSON
	nodes     []map[string]any // the resource tree
	history   []map[string]any
	actions   []string
	rollbacks []map[string]any
	patches   []map[string]any

	actionReqs []recorded
	deletes    []recorded
}

// recorded is one request as ArgoCD received it.
type recorded struct {
	Method, Path, Query, ContentType, Body string
}

func (f *fakeArgo) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/applications", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		if f.fail != 0 {
			w.WriteHeader(f.fail)
			w.Write([]byte(`{"error":"token tok-secret is not valid"}`))
			return
		}
		var app map[string]any
		json.NewDecoder(r.Body).Decode(&app)
		name := app["metadata"].(map[string]any)["name"].(string)
		f.apps[name] = app
		json.NewEncoder(w).Encode(app)
	})
	mux.HandleFunc("/api/v1/applications/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		if f.fail != 0 {
			w.WriteHeader(f.fail)
			w.Write([]byte(`{"error":"token tok-secret is not valid"}`))
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/api/v1/applications/")
		name, action, _ := strings.Cut(rest, "/")
		app, ok := f.apps[name]
		switch {
		case action == "resource" && r.Method == "GET":
			if f.manifest == "" {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"manifest": f.manifest})
		case action == "resource-tree" && r.Method == "GET":
			json.NewEncoder(w).Encode(map[string]any{"nodes": f.nodes})
		case action == "resource/actions" && r.Method == "POST":
			// ArgoCD 3.1's deprecated endpoint loses the action name.
			w.WriteHeader(500)
			w.Write([]byte(`{"error":"error getting Lua resource action: built-in script does not exist","code":2}`))
		case action == "resource/actions/v2" && r.Method == "POST":
			raw, _ := io.ReadAll(r.Body)
			f.actionReqs = append(f.actionReqs, recorded{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, ContentType: r.Header.Get("Content-Type"), Body: string(raw)})
			var b map[string]string
			json.Unmarshal(raw, &b)
			f.actions = append(f.actions, b["action"]+"@"+b["namespace"]+"/"+b["resourceName"]+"/"+b["kind"]+"/"+b["group"]+"/"+b["version"])
			w.Write([]byte(`{}`))
		case action == "" && r.Method == "DELETE":
			f.deletes = append(f.deletes, recorded{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, ContentType: r.Header.Get("Content-Type")})
			if !ok {
				w.WriteHeader(404)
				w.Write([]byte(`{"error":"applications.argoproj.io \"` + name + `\" not found"}`))
				return
			}
			q := r.URL.Query()
			if q.Get("cascade") == "false" && q.Get("propagationPolicy") != "" {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":"cannot set propagation policy when cascading is disabled","code":3}`))
				return
			}
			w.Write([]byte(`{}`))
		case action == "rollback" && r.Method == "POST":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.rollbacks = append(f.rollbacks, body)
			w.Write([]byte(`{}`))
		case action == "" && r.Method == "PATCH":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			f.patches = append(f.patches, body)
			w.Write([]byte(`{}`))
		case action == "sync" && r.Method == "POST":
			if !ok {
				w.WriteHeader(404)
				return
			}
			f.syncs++
			json.NewEncoder(w).Encode(app)
		case r.Method == "GET":
			if !ok && f.hideMissing && r.URL.Query().Get("project") == "" {
				w.WriteHeader(403)
				w.Write([]byte(`{"error":"permission denied","code":7,"message":"permission denied"}`))
				return
			}
			if !ok {
				w.WriteHeader(404)
				w.Write([]byte(`{"error":"applications.argoproj.io \"` + name + `\" not found"}`))
				return
			}
			f.polls++
			health, sync := "Progressing", "OutOfSync"
			if f.polls >= f.healthyAt {
				health, sync = "Healthy", "Synced"
			}
			status := map[string]any{"health": map[string]any{"status": health}, "sync": map[string]any{"status": sync, "revision": "abc123"}}
			if f.history != nil {
				status["history"] = f.history
			}
			out := map[string]any{"metadata": app["metadata"], "spec": app["spec"], "status": status}
			json.NewEncoder(w).Encode(out)
		default:
			w.WriteHeader(405)
		}
	})
	return mux
}

func newFake(t *testing.T, healthyAt int) (*fakeArgo, *httptest.Server) {
	// "site" exists, as app_create made it: deploy_and_wait never creates.
	site := map[string]any{"metadata": map[string]any{"name": "site"}, "spec": map[string]any{"project": "site",
		"source": map[string]any{"repoURL": "https://gitea.example/acme/site-deploy.git", "path": "deploy"}, "destination": map[string]any{"namespace": "acme-site"}}}
	f := &fakeArgo{apps: map[string]map[string]any{"site": site}, healthyAt: healthyAt}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return f, srv
}

func deploy(t *testing.T, srv *httptest.Server, args string, timeout time.Duration) (map[string]any, error) {
	t.Helper()
	e := &Executor{Poll: 5 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := e.Invoke(ctx, json.RawMessage(`{"kind":"argocd","op":"deploy_and_wait","url":"`+srv.URL+`","auth":{"secret":"api-token"}}`), "tok-secret", json.RawMessage(args))
	if err != nil {
		return nil, err
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	return m, nil
}

const deployJSON = `{"name":"site","repo_url":"https://gitea.example/acme/site-deploy.git","path":"deploy","namespace":"acme-site","revision":"main"}`

func TestDeployAndWaitSyncsAndWaits(t *testing.T) {
	f, srv := newFake(t, 3)
	out, err := deploy(t, srv, `{"name":"site"}`, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if out["health"] != "Healthy" || out["sync"] != "Synced" || out["created"] != false || out["name"] != "site" || out["namespace"] != "acme-site" {
		t.Fatalf("result = %v", out)
	}
	if f.syncs != 1 || len(f.apps) != 1 {
		t.Fatalf("syncs=%d apps=%d", f.syncs, len(f.apps))
	}
	for _, a := range f.auth {
		if a != "Bearer tok-secret" {
			t.Fatalf("auth = %q", a)
		}
	}
}

func TestDeployAndWaitSkipsCreateForAnExistingApp(t *testing.T) {
	f, srv := newFake(t, 1)
	f.apps["site"] = map[string]any{"metadata": map[string]any{"name": "site"}, "spec": map[string]any{"source": map[string]any{}, "destination": map[string]any{}}}
	out, err := deploy(t, srv, deployJSON, 5*time.Second)
	if err != nil || out["created"] != false || f.syncs != 1 {
		t.Fatalf("out=%v err=%v syncs=%d", out, err, f.syncs)
	}
}

func TestDeployAndWaitTimesOutAsInProgressAndAskingAgainDoesNotRepeatWork(t *testing.T) {
	f, srv := newFake(t, 1000)
	args := `{"name":"site","repo_url":"https://gitea.example/a/b.git","path":".","namespace":"n","timeout_seconds":1}`
	out, err := deploy(t, srv, args, 5*time.Second)
	if err != nil || out["state"] != "in progress" || out["health"] != "Progressing" || !strings.Contains(out["hint"].(string), "again") {
		t.Fatalf("first call = %v %v", out, err)
	}
	if len(f.apps) != 1 || f.syncs != 1 {
		t.Fatalf("apps=%d syncs=%d", len(f.apps), f.syncs)
	}
	out, err = deploy(t, srv, args, 5*time.Second)
	if err != nil || out["state"] != "in progress" || out["created"] != false || len(f.apps) != 1 {
		t.Fatalf("second call = %v %v apps=%d", out, err, len(f.apps))
	}
}

func TestDeployAndWaitDoesNotSyncAgainWhileASyncIsRunning(t *testing.T) {
	syncs := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST":
			syncs++
			w.Write([]byte(`{}`))
		default:
			w.Write([]byte(`{"status":{"operationState":{"phase":"Running"},"health":{"status":"Progressing"},"sync":{"status":"OutOfSync"}}}`))
		}
	}))
	defer srv.Close()
	out, err := deploy(t, srv, `{"name":"site","repo_url":"https://gitea.example/a/b.git","path":".","namespace":"n","timeout_seconds":1}`, 5*time.Second)
	if err != nil || out["state"] != "in progress" || syncs != 0 {
		t.Fatalf("out=%v err=%v syncs=%d", out, err, syncs)
	}
}

// ArgoCD's automatic sync may start between deploy_and_wait's read and its
// sync request; the refusal it then answers means "wait", not "failed".
func TestDeployAndWaitWaitsForASyncThatStartedFirst(t *testing.T) {
	var mu sync.Mutex
	gets, syncs := 0, 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == "POST" {
			syncs++
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"another operation is already in progress","code":9,"message":"another operation is already in progress"}`))
			return
		}
		gets++
		if gets == 1 { // the read before the sync: nothing running yet
			w.Write([]byte(`{"status":{"health":{"status":"Missing"},"sync":{"status":"OutOfSync"}}}`))
			return
		}
		if gets < 4 {
			w.Write([]byte(`{"status":{"operationState":{"phase":"Running"},"health":{"status":"Progressing"},"sync":{"status":"OutOfSync"}}}`))
			return
		}
		w.Write([]byte(`{"status":{"operationState":{"phase":"Succeeded"},"health":{"status":"Healthy"},"sync":{"status":"Synced","revision":"abc"}}}`))
	}))
	defer srv.Close()
	out, err := deploy(t, srv, `{"name":"site","timeout_seconds":5}`, 5*time.Second)
	if err != nil || out["state"] != "healthy" || syncs != 1 {
		t.Fatalf("out=%v err=%v syncs=%d", out, err, syncs)
	}

	// Any other refusal of the sync is still the caller's error.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"application spec is invalid","code":3}`))
			return
		}
		w.Write([]byte(`{"status":{"health":{"status":"Missing"},"sync":{"status":"OutOfSync"}}}`))
	}))
	defer srv2.Close()
	if _, err := deploy(t, srv2, `{"name":"site","timeout_seconds":1}`, 5*time.Second); err == nil {
		t.Fatal("a sync refused for another reason was taken as running")
	}
}

func TestDeployAndWaitValidatesArguments(t *testing.T) {
	_, srv := newFake(t, 1)
	for _, args := range []string{`{}`, `{"name":"Bad Name"}`, `{"name":"../site"}`, `{"name":"nope"}`} {
		if _, err := deploy(t, srv, args, time.Second); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
}

func TestErrorsHideTheTokenAndMapStatuses(t *testing.T) {
	f, srv := newFake(t, 1)
	f.fail = 401
	_, err := deploy(t, srv, deployJSON, 5*time.Second)
	var ue *gateway.UpstreamError
	if !errors.As(err, &ue) || ue.Status != 401 || strings.Contains(ue.Body, "tok-secret") || !strings.Contains(ue.Body, "[redacted]") {
		t.Fatalf("401 error = %v", err)
	}
	e := &Executor{}
	if _, err := e.Invoke(context.Background(), json.RawMessage(`{"kind":"argocd","op":"frob","url":"`+srv.URL+`"}`), "", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "frob") {
		t.Fatalf("unknown op = %v", err)
	}
}

// ArgoCD 3.1's Delete refuses a propagation policy when cascade is false
// ("cannot set propagation policy when cascading is disabled") and reads a
// missing cascade as true, so app_delete sends cascade=false alone, or
// cascade=true with the foreground policy, always as JSON (415 otherwise).
func TestAppDeleteSendsTheQueryArgoCD31Accepts(t *testing.T) {
	for _, c := range []struct {
		args, query string
		cascade     bool
	}{
		{`{"name":"site"}`, "cascade=false", false},
		{`{"name":"site","cascade":false}`, "cascade=false", false},
		{`{"name":"site","cascade":true}`, "cascade=true&propagationPolicy=foreground", true},
	} {
		f, srv := newFake(t, 1)
		out, err := invoke(t, srv, "app_delete", c.args)
		if err != nil || out["deleted"] != true || out["cascade"] != c.cascade || out["name"] != "site" {
			t.Fatalf("%s: out=%v err=%v", c.args, out, err)
		}
		want := recorded{Method: "DELETE", Path: "/api/v1/applications/site", Query: c.query, ContentType: "application/json"}
		if len(f.deletes) != 1 || f.deletes[0] != want {
			t.Fatalf("%s: deletes = %+v, want %+v", c.args, f.deletes, want)
		}
		if f.auth[len(f.auth)-1] != "Bearer tok-secret" {
			t.Fatalf("%s: auth = %v", c.args, f.auth)
		}
	}
}

func TestAppDeleteValidatesAndExplains(t *testing.T) {
	f, srv := newFake(t, 1)
	for _, args := range []string{`{}`, `{"name":"A b"}`, `{"name":"site","cascade":"yes"}`} {
		if _, err := invoke(t, srv, "app_delete", args); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
	if len(f.deletes) != 0 {
		t.Fatalf("deleted on bad arguments: %+v", f.deletes)
	}
	if _, err := invoke(t, srv, "app_delete", `{"name":"gone"}`); !errors.As(err, new(*gateway.UpstreamError)) || !strings.Contains(err.Error(), "no application") || !strings.Contains(err.Error(), "404") {
		t.Fatalf("missing app: %v", err)
	}
	f.fail = 403
	_, err := invoke(t, srv, "app_delete", `{"name":"site"}`)
	var ue *gateway.UpstreamError
	if !errors.As(err, &ue) || ue.Status != 403 || strings.Contains(ue.Body, "tok-secret") {
		t.Fatalf("403 = %v", err)
	}
}
