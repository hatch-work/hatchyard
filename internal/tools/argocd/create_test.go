package argocd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func createCall(t *testing.T, url, args string) (map[string]any, error) {
	t.Helper()
	e := &Executor{}
	out, err := e.Invoke(context.Background(), json.RawMessage(`{"kind":"argocd","op":"app_create","url":"`+url+`","auth":{"secret":"api-token"}}`), "tok-secret", json.RawMessage(args))
	if err != nil {
		return nil, err
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	return m, nil
}

func TestAppCreateWithAProject(t *testing.T) {
	f := &fakeArgo{apps: map[string]map[string]any{}}
	mux := http.NewServeMux()
	mux.Handle("/api/v1/applications", f.handler())
	mux.Handle("/api/v1/applications/", f.handler())
	mux.HandleFunc("/api/v1/projects/", func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimPrefix(r.URL.Path, "/api/v1/projects/") != "app-guests" && strings.TrimPrefix(r.URL.Path, "/api/v1/projects/") != "default" {
			w.WriteHeader(404)
			return
		}
		w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	args := `{"name":"guests","repo_url":"https://gitea.example.com/yard/guests.git","path":"deploy","namespace":"app-guests","project":"app-guests"}`
	m, err := createCall(t, srv.URL, args)
	if err != nil || m["created"] != true || m["project"] != "app-guests" {
		t.Fatalf("create: %v %v", m, err)
	}
	spec := f.apps["guests"]["spec"].(map[string]any)
	if spec["project"] != "app-guests" {
		t.Fatalf("spec %v", spec)
	}
	// In a project, ArgoCD does not make the namespace.
	opts, _ := json.Marshal(spec["syncPolicy"])
	if strings.Contains(string(opts), "CreateNamespace") {
		t.Fatalf("sync options %s", opts)
	}
	// Again: a retry, nothing new.
	m, err = createCall(t, srv.URL, args)
	if err != nil || m["created"] != false {
		t.Fatalf("again: %v %v", m, err)
	}
	// The same name deploying something else is refused.
	if _, err := createCall(t, srv.URL, strings.Replace(args, `"project":"app-guests"`, `"project":"default"`, 1)); err == nil || !strings.Contains(err.Error(), "deploys something else") {
		t.Fatalf("other project: %v", err)
	}
	// A project that is not there, and one that is not a name.
	if _, err := createCall(t, srv.URL, strings.Replace(args, "app-guests\"}", "app-nope\"}", 1)); err == nil || !strings.Contains(err.Error(), "no project called app-nope") {
		t.Fatalf("missing project: %v", err)
	}
	if _, err := createCall(t, srv.URL, strings.Replace(args, "\"project\":\"app-guests\"", "\"project\":\"../default\"", 1)); err == nil {
		t.Fatal("a bad project name was taken")
	}
	// No project is the default one.
	m, err = createCall(t, srv.URL, `{"name":"blog","repo_url":"https://gitea.example.com/yard/blog.git","path":"deploy","namespace":"blog"}`)
	if err != nil || m["project"] != "default" || f.apps["blog"]["spec"].(map[string]any)["project"] != "default" {
		t.Fatalf("default: %v %v", m, err)
	}
	// deploy_and_wait stays in the default project.
	e := &Executor{}
	if _, err := e.Invoke(context.Background(), json.RawMessage(`{"kind":"argocd","op":"deploy_and_wait","url":"`+srv.URL+`"}`), "tok-secret", json.RawMessage(args)); err == nil {
		t.Fatal("deploy_and_wait took a project")
	}
}
