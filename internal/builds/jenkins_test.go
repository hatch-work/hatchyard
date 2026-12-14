package builds

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const jenkinsBasic = "YWRtaW46amVua2lucy10b2tlbg=="

// fakeJenkinsJob is Jenkins' build job with three runs: a push build of
// yard/site that passed, one of yard/other still running, and a build of
// yard/site started by hand that failed.
type fakeJenkinsJob struct {
	mu   sync.Mutex
	auth []string
}

func jenkinsRunFor(n int, repo, sha, result string, building, auto bool) map[string]any {
	params := []map[string]any{{"name": "REPO_FULL_NAME", "value": repo}, {"name": "SHA", "value": sha},
		{"name": "REF", "value": "refs/heads/main"}, {"name": "COMPONENT", "value": ""}, {"name": "AUTO", "value": fmt.Sprint(auto)}}
	var res any
	if result != "" {
		res = result
	}
	return map[string]any{"number": n, "result": res, "building": building, "timestamp": 1765440000000 + n, "duration": 61000,
		"url":     fmt.Sprintf("https://jenkins.example.com/job/build/%d/", n),
		"actions": []map[string]any{{"_class": "hudson.model.CauseAction"}, {"parameters": params}}}
}

func (f *fakeJenkinsJob) handler() http.Handler {
	runs := []map[string]any{
		jenkinsRunFor(12, "yard/site", testCommit, "FAILURE", false, false),
		jenkinsRunFor(11, "yard/other", newer, "", true, true),
		jenkinsRunFor(10, "yard/site", newer, "SUCCESS", false, true),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.mu.Unlock()
		switch r.URL.Path {
		case "/job/build/api/json":
			json.NewEncoder(w).Encode(map[string]any{"builds": runs})
		case "/job/build/10/api/json":
			json.NewEncoder(w).Encode(runs[2])
		case "/job/build/11/api/json":
			json.NewEncoder(w).Encode(runs[1])
		case "/job/build/10/consoleText":
			fmt.Fprint(w, "Started by upstream project \"audit\"\n\x1b[8mha:////4AAAAKh+LCAAAAA==\x1b[0m[Pipeline] sh\nbuild: pushed with "+jenkinsBasic+"\nbuild: deployed\n")
		default:
			w.WriteHeader(404)
		}
	})
}

func jenkinsHarness(t *testing.T) (*harness, *fakeJenkinsJob) {
	h := newHarness(t)
	h.gw.bundles["jenkins"] = true
	h.gw.secrets["jenkins/admin-basic"] = jenkinsBasic
	f := &fakeJenkinsJob{}
	srv := httptest.NewServer(f.handler()) // 127.0.0.1
	t.Cleanup(srv.Close)
	h.svc.cfg.JenkinsURL = srv.URL
	return h, f
}

// Where Jenkins builds pushes, builds.list shows its builds of the
// repository, and builds.get and builds.log read one by its number.
func TestBuildToolsShowJenkinsBuilds(t *testing.T) {
	h, f := jenkinsHarness(t)
	ctx := context.Background()
	out, err := h.svc.toolList(ctx, json.RawMessage(`{"repo":"yard/site"}`))
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Builds  []any          `json:"builds"`
		Jenkins []JenkinsBuild `json:"jenkins_builds"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Builds) != 0 || len(list.Jenkins) != 2 {
		t.Fatalf("list %s", out)
	}
	if b := list.Jenkins[1]; b.Number != 10 || b.ID != -10 || b.State != "succeeded" || b.Trigger != "push" || b.Commit != newer || b.Repo != "yard/site" || b.DurationMS != 61000 {
		t.Fatalf("push build %+v", b)
	}
	if b := list.Jenkins[0]; b.Number != 12 || b.State != "failed" || b.Trigger != "manual" || b.Result != "FAILURE" {
		t.Fatalf("manual build %+v", b)
	}
	out, _ = h.svc.toolList(ctx, json.RawMessage(`{}`))
	if !strings.Contains(string(out), `"state":"running"`) || !strings.Contains(string(out), `"yard/other"`) {
		t.Fatalf("list of all %s", out)
	}
	for _, a := range f.auth {
		if a != "Basic "+jenkinsBasic {
			t.Fatalf("Jenkins was called with %q", a)
		}
	}

	out, err = h.svc.toolGet(ctx, json.RawMessage(`{"jenkins_build":10}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"jenkins_build":10`) || !strings.Contains(string(out), `build: deployed`) {
		t.Fatalf("get %s", out)
	}
	out, err = h.svc.toolLog(ctx, json.RawMessage(`{"id":-10}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "ha:////") || strings.Contains(string(out), jenkinsBasic) || !strings.Contains(string(out), `[Pipeline] sh`) || !strings.Contains(string(out), `"state":"succeeded"`) {
		t.Fatalf("log %s", out)
	}
	if _, err := h.svc.toolGet(ctx, json.RawMessage(`{"id":-99}`)); err == nil || !strings.Contains(err.Error(), "no build 99") {
		t.Fatalf("missing build: %v", err)
	}
	if _, err := h.svc.toolGet(ctx, json.RawMessage(`{"id":1,"jenkins_build":10}`)); err == nil {
		t.Fatal("id and jenkins_build together accepted")
	}
}

// builds.wait takes a Jenkins build's id too: a finished one answers its
// result and the end of its log without tokens, a running one asks to be
// called again.
func TestBuildWaitJenkins(t *testing.T) {
	h, _ := jenkinsHarness(t)
	ctx := context.Background()
	out, err := h.svc.toolWait(ctx, json.RawMessage(`{"id":-10}`))
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, `"state":"finished"`) || !strings.Contains(s, `"result":"succeeded"`) || !strings.Contains(s, `"jenkins_build":10`) ||
		!strings.Contains(s, "build: deployed") || strings.Contains(s, jenkinsBasic) || !strings.Contains(s, `"commit":"`+newer+`"`) {
		t.Fatalf("finished: %s", s)
	}
	out, err = h.svc.toolWait(ctx, json.RawMessage(`{"id":-11,"timeout_seconds":1}`))
	if err != nil || !strings.Contains(string(out), `"state":"running"`) || !strings.Contains(string(out), "call builds.wait again") {
		t.Fatalf("running: %s %v", out, err)
	}
	if _, err := h.svc.toolWait(ctx, json.RawMessage(`{"id":-99}`)); err == nil || !strings.Contains(err.Error(), "no build 99") {
		t.Fatalf("missing: %v", err)
	}
}

// Jenkins down: the queue's own builds still list, and the answer says
// why the pushes are missing. Without Jenkins nothing changes.
func TestBuildListWithoutJenkins(t *testing.T) {
	h, _ := jenkinsHarness(t)
	h.svc.cfg.JenkinsURL = "http://127.0.0.1:1"
	out, err := h.svc.toolList(context.Background(), json.RawMessage(`{"repo":"yard/site"}`))
	if err != nil || !strings.Contains(string(out), `"jenkins_error":"Jenkins builds pushes on this server, but its builds could not be read`) || !strings.Contains(string(out), `"builds":[]`) {
		t.Fatalf("out=%s err=%v", out, err)
	}
	h.gw.bundles["jenkins"] = false
	out, _ = h.svc.toolList(context.Background(), json.RawMessage(`{"repo":"yard/site"}`))
	if strings.Contains(string(out), "jenkins") {
		t.Fatalf("without Jenkins %s", out)
	}
	if _, err := h.svc.toolGet(context.Background(), json.RawMessage(`{"id":-10}`)); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("jenkins_build without Jenkins: %v", err)
	}
}
