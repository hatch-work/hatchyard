package jenkins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// fakeJenkins queues a build on POST, turns the queue item into build 7 after
// queuePolls reads, and finishes build 7 after buildPolls reads.
type fakeJenkins struct {
	mu                      sync.Mutex
	queuePolls, buildPolls  int
	qReads, bReads          int
	result                  string
	auth, queries           []string
	queueGone, queueCancels bool
	log                     string // the console text; default 80 short lines
}

func (f *fakeJenkins) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		switch {
		case r.Method == "POST" && r.URL.Path == "/job/build/buildWithParameters":
			f.queries = append(f.queries, r.URL.RawQuery)
			w.Header().Set("Location", "http://jenkins.internal:8080/queue/item/42/")
			w.WriteHeader(201)
		case r.URL.Path == "/queue/item/42/api/json":
			if f.queueGone {
				w.WriteHeader(404)
				return
			}
			f.qReads++
			if f.queueCancels {
				w.Write([]byte(`{"cancelled":true}`))
				return
			}
			if f.qReads >= f.queuePolls {
				w.Write([]byte(`{"why":null,"executable":{"number":7}}`))
				return
			}
			w.Write([]byte(`{"why":"Waiting for next available executor"}`))
		case r.URL.Path == "/job/build/7/api/json":
			f.bReads++
			if f.bReads >= f.buildPolls {
				fmt.Fprintf(w, `{"number":7,"building":false,"result":%q,"duration":1234}`, f.result)
				return
			}
			w.Write([]byte(`{"number":7,"building":true,"result":null}`))
		case r.URL.Path == "/job/build/7/logText/progressiveText":
			text := f.log
			if text == "" {
				var b strings.Builder
				for i := 1; i <= 80; i++ {
					fmt.Fprintf(&b, "line %d\n", i)
				}
				text = b.String()
			}
			start, _ := strconv.ParseInt(r.URL.Query().Get("start"), 10, 64)
			w.Header().Set("X-Text-Size", strconv.Itoa(len(text)))
			if start > int64(len(text)) {
				start = int64(len(text))
			}
			w.Write([]byte(text[start:]))
		default:
			w.WriteHeader(404)
		}
	})
}

func run(t *testing.T, e *Executor, srv *httptest.Server, op, args string) (map[string]any, error) {
	t.Helper()
	out, err := e.Invoke(context.Background(), json.RawMessage(`{"kind":"jenkins","op":"`+op+`","url":"`+srv.URL+`","auth":{"secret":"admin-basic"}}`), "dXNlcjp0b2s=", json.RawMessage(args))
	if err != nil {
		return nil, err
	}
	var m map[string]any
	json.Unmarshal(out, &m)
	return m, nil
}

const startArgs = `{"REPO_FULL_NAME":"acme/site","SHA":"0123456789abcdef0123456789abcdef01234567","REF":"refs/heads/main"}`

func TestBuildStartReturnsTheQueueItem(t *testing.T) {
	f := &fakeJenkins{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := run(t, &Executor{}, srv, "build_start", startArgs)
	if err != nil {
		t.Fatal(err)
	}
	if m["queue_id"] != float64(42) || m["queue_url"] != srv.URL+"/queue/item/42/" || m["started"] != true {
		t.Fatalf("result = %v", m)
	}
	if f.auth[0] != "Basic dXNlcjp0b2s=" {
		t.Fatalf("auth = %q", f.auth[0])
	}
	if !strings.Contains(f.queries[0], "REPO_FULL_NAME=acme%2Fsite") || !strings.Contains(f.queries[0], "REF=refs%2Fheads%2Fmain") {
		t.Fatalf("query = %q", f.queries[0])
	}
}

func TestBuildStartValidatesArguments(t *testing.T) {
	f := &fakeJenkins{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	for _, a := range []string{`{}`, `{"REPO_FULL_NAME":"acme","SHA":"0123456789abcdef0123456789abcdef01234567","REF":"refs/heads/main"}`, `{"REPO_FULL_NAME":"a/b","SHA":"abc","REF":"refs/heads/main"}`, `{"REPO_FULL_NAME":"a/b","SHA":"0123456789abcdef0123456789abcdef01234567","REF":"main"}`} {
		if _, err := run(t, &Executor{}, srv, "build_start", a); err == nil {
			t.Fatalf("accepted %s", a)
		}
	}
	if len(f.queries) != 0 {
		t.Fatal("a refused call still reached Jenkins")
	}
}

func TestBuildStartPassesDockerfileAndContext(t *testing.T) {
	f := &fakeJenkins{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	args := strings.TrimSuffix(startArgs, "}") + `,"dockerfile":"web/Dockerfile.prod","context":"web"}`
	if _, err := run(t, &Executor{}, srv, "build_start", args); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.queries[0], "DOCKERFILE=web%2FDockerfile.prod") || !strings.Contains(f.queries[0], "CONTEXT=web") {
		t.Fatalf("query = %q", f.queries[0])
	}
	// Not given: not sent, so the job's defaults and pipeline.yaml apply.
	if _, err := run(t, &Executor{}, srv, "build_start", startArgs); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.queries[1], "DOCKERFILE") || strings.Contains(f.queries[1], "CONTEXT") {
		t.Fatalf("query = %q", f.queries[1])
	}
}

func TestBuildStartRefusesUnsafePaths(t *testing.T) {
	f := &fakeJenkins{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	for _, extra := range []string{`"dockerfile":"/etc/passwd"`, `"dockerfile":"../Dockerfile"`, `"context":"a/../../b"`, `"context":"/"`, `"dockerfile":"a b"`, `"context":"x;rm"`} {
		args := strings.TrimSuffix(startArgs, "}") + "," + extra + "}"
		if _, err := run(t, &Executor{}, srv, "build_start", args); err == nil {
			t.Fatalf("accepted %s", extra)
		}
	}
	if len(f.queries) != 0 {
		t.Fatal("a refused call still reached Jenkins")
	}
}

func TestBuildWaitFollowsQueueThenBuildAndTailsTheLog(t *testing.T) {
	f := &fakeJenkins{queuePolls: 3, buildPolls: 3, result: "SUCCESS"}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := run(t, &Executor{Poll: time.Millisecond}, srv, "build_wait", `{"queue_id":42}`)
	if err != nil {
		t.Fatal(err)
	}
	if m["result"] != "SUCCESS" || m["number"] != float64(7) || f.qReads != 3 || f.bReads != 3 {
		t.Fatalf("result = %v qReads=%d bReads=%d", m, f.qReads, f.bReads)
	}
	lines := strings.Split(m["log_tail"].(string), "\n")
	if len(lines) != 50 || lines[0] != "line 31" || lines[49] != "line 80" {
		t.Fatalf("log tail has %d lines, first %q", len(lines), lines[0])
	}
}

func TestBuildWaitReportsAFailedBuild(t *testing.T) {
	f := &fakeJenkins{queuePolls: 1, buildPolls: 1, result: "FAILURE"}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := run(t, &Executor{Poll: time.Millisecond}, srv, "build_wait", `{"queue_id":42}`)
	if err != nil || m["result"] != "FAILURE" {
		t.Fatalf("m=%v err=%v", m, err)
	}
}

func TestBuildWaitByRunNumberSkipsTheQueue(t *testing.T) {
	f := &fakeJenkins{buildPolls: 2, result: "SUCCESS"}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := run(t, &Executor{Poll: time.Millisecond}, srv, "build_wait", `{"number":7}`)
	if err != nil || m["result"] != "SUCCESS" || f.qReads != 0 {
		t.Fatalf("m=%v err=%v qReads=%d", m, err, f.qReads)
	}
}

func TestBuildWaitStillRunningAsksTheCallerToCallAgain(t *testing.T) {
	f := &fakeJenkins{queuePolls: 1, buildPolls: 100000, result: "SUCCESS"}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := run(t, &Executor{Poll: time.Millisecond, Wait: 30 * time.Millisecond}, srv, "build_wait", `{"queue_id":42}`)
	if err != nil || m["state"] != "running" || m["queue_id"] != float64(42) || m["number"] != float64(7) || !strings.Contains(m["hint"].(string), "call build_wait again") {
		t.Fatalf("m=%v err=%v", m, err)
	}
	// Still queued: the same answer, with the queue id.
	g := &fakeJenkins{queuePolls: 100000}
	srv2 := httptest.NewServer(g.handler())
	defer srv2.Close()
	m, err = run(t, &Executor{Poll: time.Millisecond, Wait: 30 * time.Millisecond}, srv2, "build_wait", `{"queue_id":42}`)
	if err != nil || m["state"] != "running" || m["queue_id"] != float64(42) {
		t.Fatalf("queued: m=%v err=%v", m, err)
	}
}

func TestBuildWaitTailComesFromTheEndOfAHugeLog(t *testing.T) {
	var b strings.Builder
	for b.Len() < 2<<20 {
		b.WriteString("a long line of build output that goes on and on, line after line\n")
	}
	b.WriteString("ERROR: the push was refused\n")
	f := &fakeJenkins{queuePolls: 1, buildPolls: 1, result: "FAILURE", log: b.String()}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := run(t, &Executor{Poll: time.Millisecond}, srv, "build_wait", `{"queue_id":42}`)
	if err != nil {
		t.Fatal(err)
	}
	tail := m["log_tail"].(string)
	lines := strings.Split(tail, "\n")
	if len(lines) != 50 || lines[49] != "ERROR: the push was refused" {
		t.Fatalf("tail has %d lines, last %q", len(lines), lines[len(lines)-1])
	}
}

func TestBuildWaitQueueProblems(t *testing.T) {
	srv := httptest.NewServer((&fakeJenkins{queueGone: true}).handler())
	defer srv.Close()
	if _, err := run(t, &Executor{Poll: time.Millisecond}, srv, "build_wait", `{"queue_id":42}`); err == nil || !strings.Contains(err.Error(), "no queue item") {
		t.Fatalf("gone = %v", err)
	}
	srv2 := httptest.NewServer((&fakeJenkins{queueCancels: true}).handler())
	defer srv2.Close()
	if _, err := run(t, &Executor{Poll: time.Millisecond}, srv2, "build_wait", `{"queue_id":42}`); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("cancelled = %v", err)
	}
	if _, err := run(t, &Executor{}, srv2, "build_wait", `{}`); err == nil {
		t.Fatal("accepted no queue_id and no number")
	}
}

func TestErrorsHideTheSecretAndUnknownOpsAreRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		w.Write([]byte("bad credentials dXNlcjp0b2s="))
	}))
	defer srv.Close()
	_, err := run(t, &Executor{}, srv, "build_start", startArgs)
	var ue *gateway.UpstreamError
	if !errors.As(err, &ue) || ue.Status != 403 || strings.Contains(ue.Body, "dXNlcjp0b2s=") {
		t.Fatalf("err = %v", err)
	}
	if _, err := run(t, &Executor{}, srv, "frob", `{}`); err == nil || !strings.Contains(err.Error(), "frob") {
		t.Fatalf("unknown op = %v", err)
	}
}

// Jenkins console annotations (ESC[8m ha:////<base64> ESC[0m) are noise to an
// AI: build_wait's log tail has none of them, and the text around them stays.
func TestBuildWaitStripsConsoleAnnotations(t *testing.T) {
	note := "\x1b[8mha:////4AAAAKh+LCAAAAAAAAP9b85aBtbiIQTGjNKU4P08vOT+vOD8nVc+jsiC1MDNHtSjPxxW/0hzZ3ZnF+Ux2oQzBPQBGs4sZQ==\x1b[0m"
	f := &fakeJenkins{queuePolls: 1, buildPolls: 1, result: "SUCCESS",
		log: "Started by user admin\n" + note + "[Pipeline] Start of Pipeline\n" + note + "[Pipeline] sh\nha:////QUJD+/=\x1b[0mbuild: done\n"}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	m, err := run(t, &Executor{Poll: time.Millisecond}, srv, "build_wait", `{"queue_id":42}`)
	if err != nil {
		t.Fatal(err)
	}
	want := "Started by user admin\n[Pipeline] Start of Pipeline\n[Pipeline] sh\nbuild: done"
	if got := m["log_tail"]; got != want {
		t.Fatalf("log tail = %q, want %q", got, want)
	}
}
