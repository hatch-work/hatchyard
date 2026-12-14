package argocd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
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

// projectMux serves the fake's applications and these projects.
func projectMux(f *fakeArgo, projects map[string]string) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/api/v1/applications", f.handler())
	mux.Handle("/api/v1/applications/", f.handler())
	mux.HandleFunc("/api/v1/projects/", func(w http.ResponseWriter, r *http.Request) {
		p, ok := projects[strings.TrimPrefix(r.URL.Path, "/api/v1/projects/")]
		if !ok {
			w.WriteHeader(404)
			return
		}
		w.Write([]byte(p))
	})
	return mux
}

const guestsProject = `{"spec":{"destinations":[{"server":"https://kubernetes.default.svc","namespace":"app-guests"}]}}`

func TestAppCreateWithAProject(t *testing.T) {
	// ArgoCD hides whether an application exists unless the request names
	// its project.
	f := &fakeArgo{apps: map[string]map[string]any{}, hideMissing: true}
	srv := httptest.NewServer(projectMux(f, map[string]string{
		"app-guests": guestsProject,
		"default":    `{"spec":{}}`,
		"wide":       `{"spec":{"destinations":[{"server":"*","namespace":"*"}]}}`,
	}))
	defer srv.Close()

	args := `{"name":"yard-guests","repo_url":"https://gitea.example.com/yard/guests.git","path":"deploy","namespace":"app-guests","project":"app-guests","source_repo":"yard/guests","revision":"0123456789abcdef0123456789abcdef01234567","images":["registry.example.test/yard/guests@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"],"change":7}`
	m, err := createCall(t, srv.URL, args)
	if err != nil || m["created"] != true || m["project"] != "app-guests" {
		t.Fatalf("create: %v %v", m, err)
	}
	app := f.apps["yard-guests"]
	if app["spec"].(map[string]any)["project"] != "app-guests" {
		t.Fatalf("spec %v", app["spec"])
	}
	notes, _ := app["metadata"].(map[string]any)["annotations"].(map[string]any)
	if notes[AnnotationSourceRepo] != "yard/guests" || notes[AnnotationChange] != "7" || notes[AnnotationDeployedSHA] != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("annotations %v", notes)
	}
	// Pinned: the commit, and the image by digest; never a branch.
	src, _ := json.Marshal(app["spec"].(map[string]any)["source"])
	if !strings.Contains(string(src), `"targetRevision":"0123456789abcdef0123456789abcdef01234567"`) ||
		!strings.Contains(string(src), `"registry.example.test/yard/guests=registry.example.test/yard/guests@sha256:aaaa`) {
		t.Fatalf("source %s", src)
	}
	// The project may not hold Namespaces, so ArgoCD is not asked to make one.
	if opts, _ := json.Marshal(app["spec"].(map[string]any)["syncPolicy"]); strings.Contains(string(opts), "CreateNamespace") {
		t.Fatalf("sync options %s", opts)
	}
	// Again: a retry, nothing new.
	m, err = createCall(t, srv.URL, args)
	if err != nil || m["created"] != false {
		t.Fatalf("again: %v %v", m, err)
	}
	// The same name for another repository is refused.
	if _, err := createCall(t, srv.URL, strings.Replace(args, `"source_repo":"yard/guests"`, `"source_repo":"yard/other"`, 1)); err == nil || !strings.Contains(err.Error(), "deploys something else") {
		t.Fatalf("other source: %v", err)
	}
	for what, a := range map[string]string{
		"no project called app-nope":             strings.Replace(args, `"project":"app-guests"`, `"project":"app-nope"`, 1),
		"does not allow namespace app-other":     strings.Replace(args, `"namespace":"app-guests"`, `"namespace":"app-other"`, 1),
		"does not allow namespace app-guests":    strings.Replace(args, `"project":"app-guests"`, `"project":"wide"`, 1),
		"the default project allows nothing":     strings.Replace(args, `"project":"app-guests"`, `"project":"default"`, 1),
		"the default project allows nothing ":    strings.Replace(args, `,"project":"app-guests"`, ``, 1),
		"project must be an ArgoCD project name": strings.Replace(args, `"project":"app-guests"`, `"project":"../x"`, 1),
		"source_repo must be":                    strings.Replace(args, `"source_repo":"yard/guests"`, `"source_repo":"yard"`, 1),
		"never a branch":                         strings.Replace(args, `"revision":"0123456789abcdef0123456789abcdef01234567"`, `"revision":"main"`, 1),
		"never a branch ":                        strings.Replace(args, `,"revision":"0123456789abcdef0123456789abcdef01234567"`, ``, 1),
		"by its 64-character digest":             strings.Replace(args, `@sha256:`, `:latest@sha256:x`, 1),
	} {
		if _, err := createCall(t, srv.URL, a); err == nil || !strings.Contains(err.Error(), strings.TrimSpace(what)) {
			t.Errorf("%s: %v", what, err)
		}
	}
}

func TestDeployAndWaitNeverCreates(t *testing.T) {
	f := &fakeArgo{apps: map[string]map[string]any{}, healthyAt: 1}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	_, err := deploy(t, srv, `{"name":"site","repo_url":"https://gitea.example.com/yard/site.git","path":"deploy","namespace":"site"}`, time.Second)
	if err == nil || !strings.Contains(err.Error(), "create it first with argocd.app_create") || len(f.apps) != 0 {
		t.Fatalf("err %v apps %v", err, f.apps)
	}
}
