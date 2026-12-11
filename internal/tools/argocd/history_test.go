package argocd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// historyArgo is an ArgoCD with one application that has three past
// deployments, and ArgoCD's rule that a rollback is refused under auto-sync.
type historyArgo struct {
	mu        sync.Mutex
	automated bool
	calls     []string
	rolledTo  int
	// notes are the application's annotations; repoURL its source.
	notes   map[string]any
	repoURL string
	// failNotes refuses a patch of the annotations.
	failNotes bool
}

func (f *historyArgo) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		f.calls = append(f.calls, r.Method+" "+r.URL.Path+" "+string(body))
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/applications/site":
			spec := map[string]any{"syncPolicy": map[string]any{}, "source": map[string]any{"repoURL": f.repoURL}}
			if f.automated {
				spec["syncPolicy"] = map[string]any{"automated": map[string]any{"selfHeal": true}}
			}
			json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"annotations": f.notes}, "spec": spec, "status": map[string]any{"history": []map[string]any{
				{"id": 0, "revision": "000", "deployedAt": "2026-11-30T10:00:00Z"},
				{"id": 1, "revision": "aaa", "deployedAt": "2026-12-01T10:00:00Z"},
				{"id": 2, "revision": "bbb", "deployedAt": "2026-12-02T10:00:00Z"},
				{"id": 3, "revision": "ccc", "deployedAt": "2026-12-03T10:00:00Z"},
				{"id": 4, "revision": strings.Repeat("4", 40), "deployedAt": "2026-12-04T10:00:00Z", "source": map[string]any{"repoURL": f.repoURL}},
			}}})
		case r.Method == "PATCH" && r.URL.Path == "/api/v1/applications/site":
			var p struct{ Patch, PatchType string }
			json.Unmarshal(body, &p)
			var doc struct {
				Metadata struct {
					Annotations map[string]any `json:"annotations"`
				} `json:"metadata"`
			}
			json.Unmarshal([]byte(p.Patch), &doc)
			if doc.Metadata.Annotations != nil {
				if f.failNotes {
					w.WriteHeader(403)
					return
				}
				for k, v := range doc.Metadata.Annotations {
					if v == nil {
						delete(f.notes, k)
					} else {
						f.notes[k] = v
					}
				}
			} else {
				f.automated = strings.Contains(p.Patch, `"selfHeal":true`)
			}
			w.Write([]byte(`{}`))
		case r.Method == "POST" && r.URL.Path == "/api/v1/applications/site/rollback":
			if f.automated {
				w.WriteHeader(400)
				w.Write([]byte(`{"error":"rollback cannot be initiated when auto-sync is enabled"}`))
				return
			}
			var p struct{ ID int }
			json.Unmarshal(body, &p)
			f.rolledTo = p.ID
			w.Write([]byte(`{}`))
		default:
			w.WriteHeader(404)
		}
	})
}

func invoke(t *testing.T, srv *httptest.Server, op, args string) (map[string]any, error) {
	t.Helper()
	e := &Executor{}
	out, err := e.Invoke(context.Background(), json.RawMessage(`{"kind":"argocd","op":"`+op+`","url":"`+srv.URL+`","auth":{"secret":"api-token"}}`), "tok-secret", json.RawMessage(args))
	if err != nil {
		return nil, err
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	return m, nil
}

func TestAppHistoryListsNewestFirst(t *testing.T) {
	f := &historyArgo{automated: true}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := invoke(t, srv, "app_history", `{"name":"site"}`)
	if err != nil {
		t.Fatal(err)
	}
	h := m["history"].([]any)
	if len(h) != 5 || h[0].(map[string]any)["id"] != float64(4) || h[4].(map[string]any)["id"] != float64(0) || m["auto_sync"] != true {
		t.Fatalf("history = %v", m)
	}
	if _, err := invoke(t, srv, "app_history", `{"name":"nope"}`); err == nil || !strings.Contains(err.Error(), "no application") {
		t.Fatalf("unknown app = %v", err)
	}
}

func TestAppRollbackSwitchesAutoSyncOffFirstAndSaysSo(t *testing.T) {
	f := &historyArgo{automated: true}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := invoke(t, srv, "app_rollback", `{"name":"site","id":2}`)
	if err != nil {
		t.Fatal(err)
	}
	if f.rolledTo != 2 || f.automated || m["revision"] != "bbb" || m["auto_sync"] != false {
		t.Fatalf("rolledTo=%d automated=%v result=%v", f.rolledTo, f.automated, m)
	}
	note, _ := m["note"].(string)
	if !strings.Contains(note, "Auto-sync is now OFF") || !strings.Contains(note, "argocd.app_autosync") {
		t.Fatalf("note = %q", note)
	}
	var order []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, "PATCH") || strings.Contains(c, "/rollback") {
			order = append(order, strings.Fields(c)[0])
		}
	}
	if strings.Join(order, ",") != "PATCH,POST" {
		t.Fatalf("order = %v", f.calls)
	}
}

func TestAppRollbackWithoutAutoSyncDoesNotPatch(t *testing.T) {
	f := &historyArgo{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := invoke(t, srv, "app_rollback", `{"name":"site","id":1}`)
	if err != nil || f.rolledTo != 1 {
		t.Fatalf("err=%v rolledTo=%d", err, f.rolledTo)
	}
	for _, c := range f.calls {
		if strings.HasPrefix(c, "PATCH") {
			t.Fatalf("patched an app that had auto-sync off: %v", f.calls)
		}
	}
	if !strings.Contains(m["note"].(string), "already off") {
		t.Fatalf("note = %v", m["note"])
	}
}

func TestAppRollbackRefusesAnUnknownIDBeforeChangingAnything(t *testing.T) {
	f := &historyArgo{automated: true}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	for _, args := range []string{`{"name":"site","id":9}`, `{"name":"site"}`, `{"name":"site","id":-1}`, `{"name":"Bad Name","id":1}`} {
		if _, err := invoke(t, srv, "app_rollback", args); err == nil {
			t.Fatalf("accepted %s", args)
		}
	}
	for _, args := range []string{`{"name":"site"}`, `{"name":"site","id":-1}`} {
		if _, err := invoke(t, srv, "app_rollback", args); err == nil || !strings.Contains(err.Error(), "id must be a deployment id from argocd.app_history") {
			t.Fatalf("%s: %v", args, err)
		}
	}
	if !f.automated {
		t.Fatal("auto-sync was switched off by a refused rollback")
	}
}

func TestAppAutosyncTurnsItOnAndOff(t *testing.T) {
	f := &historyArgo{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := invoke(t, srv, "app_autosync", `{"name":"site","enabled":true}`)
	if err != nil || !f.automated || m["auto_sync"] != true {
		t.Fatalf("on: err=%v automated=%v m=%v", err, f.automated, m)
	}
	m, err = invoke(t, srv, "app_autosync", `{"name":"site","enabled":false}`)
	if err != nil || f.automated || m["auto_sync"] != false {
		t.Fatalf("off: err=%v automated=%v m=%v", err, f.automated, m)
	}
	if _, err := invoke(t, srv, "app_autosync", `{"name":"site"}`); err == nil {
		t.Fatal("accepted a call without enabled")
	}
}

func TestDeployAndWaitReportsURLsWhenKnown(t *testing.T) {
	_, srv := newFake(t, 1)
	e := &Executor{Poll: 5, URLs: func(_ context.Context, ns string) ([]string, error) {
		return []string{"https://" + ns + ".example.com"}, nil
	}}
	up := json.RawMessage(`{"kind":"argocd","op":"deploy_and_wait","url":"` + srv.URL + `"}`)
	out, err := e.Invoke(context.Background(), up, "tok", json.RawMessage(deployJSON))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	urls, _ := m["urls"].([]any)
	if len(urls) != 1 || urls[0] != "https://acme-site.example.com" {
		t.Fatalf("result = %v", m)
	}
	// A failing lookup never fails the deploy.
	e.URLs = func(context.Context, string) ([]string, error) { return nil, context.DeadlineExceeded }
	out, err = e.Invoke(context.Background(), up, "tok", json.RawMessage(deployJSON))
	if err != nil || strings.Contains(string(out), "urls") {
		t.Fatalf("out=%s err=%v", out, err)
	}
}

// A build wrote the commit it deployed on the application; after a rollback
// the annotation names the commit rolled back to when the application
// deploys from the built repository, and is removed when the revision is
// not that repository's commit. It is never left naming a commit that no
// longer runs.
func TestAppRollbackKeepsTheDeployedCommitTrue(t *testing.T) {
	newest := strings.Repeat("9", 40)
	for name, c := range map[string]struct {
		repoURL string
		id      int
		want    any // the annotation after; nil = removed
	}{
		"own repository":       {"https://gitea.example.com/yard/site.git", 4, strings.Repeat("4", 40)},
		"own repository, case": {"https://gitea.example.com/Yard/Site", 4, strings.Repeat("4", 40)},
		"another repository":   {"https://gitea.example.com/yard/deploy-config.git", 4, nil},
		"not a commit id":      {"https://gitea.example.com/yard/site.git", 2, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := &historyArgo{repoURL: c.repoURL, notes: map[string]any{"hatchyard.dev/deployed-sha": newest, "hatchyard.dev/source-repo": "yard/site"}}
			srv := httptest.NewServer(f.handler())
			defer srv.Close()
			m, err := invoke(t, srv, "app_rollback", fmt.Sprintf(`{"name":"site","id":%d}`, c.id))
			if err != nil || f.rolledTo != c.id {
				t.Fatalf("err=%v rolledTo=%d", err, f.rolledTo)
			}
			got, kept := f.notes["hatchyard.dev/deployed-sha"]
			if c.want == nil && kept || c.want != nil && got != c.want {
				t.Fatalf("annotation = %v (kept %v), want %v; result %v", got, kept, c.want, m)
			}
			if c.want != nil && m["deployed_sha"] != c.want {
				t.Fatalf("result = %v", m)
			}
		})
	}

	// An application no build deployed gets no annotation.
	f := &historyArgo{repoURL: "https://gitea.example.com/yard/site.git", notes: map[string]any{}}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	if _, err := invoke(t, srv, "app_rollback", `{"name":"site","id":4}`); err != nil || len(f.notes) != 0 {
		t.Fatalf("err=%v notes=%v", err, f.notes)
	}

	// The rollback stands when the annotation cannot be changed; the result says so.
	f = &historyArgo{failNotes: true, repoURL: "https://gitea.example.com/yard/site.git", notes: map[string]any{"hatchyard.dev/deployed-sha": newest, "hatchyard.dev/source-repo": "yard/site"}}
	srv2 := httptest.NewServer(f.handler())
	defer srv2.Close()
	m, err := invoke(t, srv2, "app_rollback", `{"name":"site","id":4}`)
	if err != nil || f.rolledTo != 4 || !strings.Contains(fmt.Sprint(m["warning"]), "no longer runs") {
		t.Fatalf("err=%v result=%v", err, m)
	}
}

// ArgoCD's first deployment has id 0, and a rollback to it is allowed.
func TestAppRollbackToTheFirstDeployment(t *testing.T) {
	f := &historyArgo{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := invoke(t, srv, "app_rollback", `{"name":"site","id":0}`)
	if err != nil {
		t.Fatal(err)
	}
	if m["rolled_back_to"] != float64(0) || m["revision"] != "000" {
		t.Fatalf("answer: %v", m)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rolledTo != 0 || !strings.Contains(strings.Join(f.calls, "\n"), `/rollback {"id":0`) {
		t.Fatalf("calls: %v", f.calls)
	}
}
