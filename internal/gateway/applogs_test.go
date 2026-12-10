package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeLogSource is an app's pods and their logs. A followed log is a pipe
// the test writes lines into.
type fakeLogSource struct {
	mu    sync.Mutex
	pods  []AppPod
	logs  map[string]string // by pod, "/prev" for the previous instance
	pipes map[string]*io.PipeWriter
	names []string
	opts  []PodLogOptions
}

func newFakeLogSource(pods ...AppPod) *fakeLogSource {
	return &fakeLogSource{pods: pods, logs: map[string]string{}, pipes: map[string]*io.PipeWriter{}}
}

func (f *fakeLogSource) AppPods(_ context.Context, ns, _, name string) ([]AppPod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.names = append(f.names, ns+"/"+name)
	return append([]AppPod(nil), f.pods...), nil
}

func (f *fakeLogSource) PodLog(_ context.Context, _, _, pod string, o PodLogOptions) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opts = append(f.opts, o)
	if o.Follow {
		r, w := io.Pipe()
		f.pipes[pod] = w
		return r, nil
	}
	key := pod
	if o.Previous {
		key += "/prev"
	}
	text, ok := f.logs[key]
	if !ok {
		return nil, errors.New("no such container")
	}
	lines := strings.SplitAfter(strings.TrimSuffix(text, "\n"), "\n")
	if o.Tail > 0 && len(lines) > o.Tail {
		lines = lines[len(lines)-o.Tail:]
	}
	return io.NopCloser(strings.NewReader(strings.Join(lines, ""))), nil
}

// emit writes a line into pod's followed log, once it is open.
func (f *fakeLogSource) emit(t *testing.T, pod, line string) {
	t.Helper()
	w := f.waitPipe(t, pod)
	if _, err := io.WriteString(w, line+"\n"); err != nil {
		t.Fatalf("emit: %v", err)
	}
}

func (f *fakeLogSource) waitPipe(t *testing.T, pod string) *io.PipeWriter {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		f.mu.Lock()
		w := f.pipes[pod]
		f.mu.Unlock()
		if w != nil {
			return w
		}
	}
	t.Fatalf("pod %s's log was never followed", pod)
	return nil
}

// closeLog ends pod's followed log, as a container that stops does.
func (f *fakeLogSource) closeLog(pod string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if w := f.pipes[pod]; w != nil {
		w.Close()
		delete(f.pipes, pod)
	}
}

func (f *fakeLogSource) setPods(pods ...AppPod) {
	f.mu.Lock()
	f.pods = pods
	f.mu.Unlock()
}

// logsHarness is the apps harness with an app "chat" placed on the box,
// a stored value, and a fake log source.
type logsHarness struct {
	appsHarness
	src      *fakeLogSource
	id       string
	observer string
}

const sealedValue = "sealed-Value-7731"

func newLogsHarness(t *testing.T) *logsHarness {
	t.Helper()
	h := &logsHarness{appsHarness: newAppsHarness(t), src: newFakeLogSource(AppPod{Name: "chat-7f9c-abcde", Running: true})}
	h.id = h.createApp(t, "chat", "open-webui")
	if code, _, raw := h.do(t, h.agent, "POST", "/api/apps/"+h.id+"/status", map[string]any{"state": "running", "placed": true}); code != http.StatusOK {
		t.Fatalf("report: %d %s", code, raw)
	}
	ctx := context.Background()
	if err := h.g.PutAppGenerated(ctx, "agent", h.id, "chat.secret_key", []byte(sealedValue)); err != nil {
		t.Fatal(err)
	}
	if err := h.g.PutAppGenerated(ctx, "agent", h.id, "chat.pin", []byte("ab12")); err != nil {
		t.Fatal(err)
	}
	h.observer, _, _ = h.g.CreateKey(ctx, "overview", []string{ObserverGrant})
	h.g.SetAppLogs(h.src)
	return h
}

func (h *logsHarness) logs(t *testing.T, query string) (int, AppLogs, string) {
	t.Helper()
	code, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/logs"+query, nil)
	var out AppLogs
	json.Unmarshal([]byte(raw), &out)
	return code, out, raw
}

func TestAppLogsTailScrubbedAndMerged(t *testing.T) {
	h := newLogsHarness(t)
	h.src.setPods(AppPod{Name: "chat-a", Running: true}, AppPod{Name: "chat-b", Running: true})
	h.src.logs["chat-a"] = "2026-12-09T10:00:01Z starting with key " + sealedValue + "\n" +
		"2026-12-09T10:00:03Z {\"level\":\"error\",\"msg\":\"boom\",\"password\":\"hunter22\"}\n" +
		"2026-12-09T10:00:05Z WARN pin ab12 is too short to hide\n"
	h.src.logs["chat-b"] = "2026-12-09T10:00:02.5Z db postgres://chat:pw-in-url@db.example.test:5432/chat\n" +
		"2026-12-09T10:00:04Z sent to someone@example.com, Authorization: Bearer abcDEF123456\n"
	code, out, raw := h.logs(t, "")
	if code != http.StatusOK {
		t.Fatalf("logs: %d %s", code, raw)
	}
	for _, secret := range []string{sealedValue, "hunter22", "pw-in-url", "someone@example.com", "abcDEF123456"} {
		if strings.Contains(raw, secret) {
			t.Errorf("the answer shows %q: %s", secret, raw)
		}
	}
	var got []string
	for _, l := range out.Lines {
		got = append(got, l.Pod+"|"+l.Level+"|"+l.Text)
	}
	want := []string{
		"chat-a||starting with key [hidden]",
		"chat-b||db postgres://[hidden]@db.example.test:5432/chat",
		`chat-a|error|{"level":"error","msg":"boom","password":"[hidden]"}`,
		"chat-b||sent to [hidden], Authorization: Bearer [hidden]",
		"chat-a|warn|WARN pin ab12 is too short to hide",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if out.Truncated || !out.Lines[1].T.Equal(time.Date(2026, 12, 9, 10, 0, 2, 5e8, time.UTC)) {
		t.Fatalf("truncated %v, time %v", out.Truncated, out.Lines[1].T)
	}
	// Only the app's own pods were asked for: its namespace and name.
	if h.src.names[0] != "app-chat/chat" {
		t.Fatalf("pods asked for %v", h.src.names)
	}
}

func TestAppLogsLimits(t *testing.T) {
	h := newLogsHarness(t)
	var b strings.Builder
	for i := 0; i < 1200; i++ {
		fmt.Fprintf(&b, "2026-12-09T10:%02d:%02dZ line %d\n", i/60%60, i%60, i)
	}
	b.WriteString("2026-12-09T11:00:00Z " + strings.Repeat("é", 3000) + "\n")
	h.src.logs["chat-7f9c-abcde"] = b.String()

	for _, q := range []string{"?tail=0", "?tail=1001", "?tail=x", "?since=25h", "?since=0s", "?since=soon", "?previous=maybe", "?q=" + strings.Repeat("x", 201)} {
		if code, _, raw := h.logs(t, q); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", q, code, raw)
		}
	}
	code, out, raw := h.logs(t, "?tail=3&since=24h")
	if code != http.StatusOK || len(out.Lines) != 3 || !out.Truncated {
		t.Fatalf("tail=3: %d %s", code, raw)
	}
	if out.Lines[0].Text != "line 1198" || out.Lines[1].Text != "line 1199" {
		t.Fatalf("tail=3: %+v", out.Lines)
	}
	long := out.Lines[2].Text
	if len(long) > MaxLogLine || !strings.HasSuffix(long, "…") || !strings.HasPrefix(long, "éé") {
		t.Fatalf("a long line is %d bytes: %q...", len(long), long[:20])
	}
	// The defaults ask the cluster for 200 lines over the last hour.
	h.src.opts = nil
	if code, out, _ := h.logs(t, ""); code != http.StatusOK || len(out.Lines) != 200 || h.src.opts[0].Tail != 200 || h.src.opts[0].Since != time.Hour {
		t.Fatalf("defaults: %d lines, asked %+v", len(out.Lines), h.src.opts)
	}
	// q looks through the last 1000 lines, after scrubbing.
	h.src.opts = nil
	code, out, raw = h.logs(t, "?tail=5&q=LINE+30")
	if code != http.StatusOK || h.src.opts[0].Tail != MaxLogTail {
		t.Fatalf("q: %d %s %+v", code, raw, h.src.opts)
	}
	var got []string
	for _, l := range out.Lines {
		got = append(got, l.Text)
	}
	if strings.Join(got, ",") != "line 305,line 306,line 307,line 308,line 309" || !out.Truncated {
		t.Fatalf("q lines %v (truncated %v)", got, out.Truncated)
	}
	if _, out, _ := h.logs(t, "?q="+sealedValue); len(out.Lines) != 0 {
		t.Fatalf("q found a hidden value: %+v", out.Lines)
	}
}

func TestAppLogsPrevious(t *testing.T) {
	h := newLogsHarness(t)
	h.src.setPods(AppPod{Name: "chat-a", Running: true, Restarts: 2}, AppPod{Name: "chat-b", Running: true})
	h.src.logs["chat-a/prev"] = "2026-12-09T09:00:00Z panic: out of memory\n"
	h.src.logs["chat-b"] = "2026-12-09T09:00:01Z fine\n"
	code, out, raw := h.logs(t, "?previous=true")
	if code != http.StatusOK || len(out.Lines) != 1 || !out.Lines[0].BeforeRestart || out.Lines[0].Pod != "chat-a" {
		t.Fatalf("previous: %d %s", code, raw)
	}
	if !strings.Contains(raw, `"before_restart":true`) {
		t.Fatalf("no flag: %s", raw)
	}
}

func TestAppLogsWithoutCluster(t *testing.T) {
	h := newLogsHarness(t)
	h.g.SetAppLogs(nil)
	if code, _, raw := h.logs(t, ""); code != http.StatusServiceUnavailable {
		t.Fatalf("no source: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/logs/stream", nil); code != http.StatusServiceUnavailable {
		t.Fatalf("no source, stream: %d %s", code, raw)
	}
}

// Logs are for operator keys only; traffic for observer keys too.
func TestAppLogsAndTrafficRights(t *testing.T) {
	h := newLogsHarness(t)
	for _, path := range []string{"/logs", "/logs?download=1", "/logs?download=1&tail=10000", "/logs/stream", "/traffic"} {
		for name, key := range map[string]string{"tool key": h.reader, "agent key": h.agent, "no key": ""} {
			code, _, raw := h.do(t, key, "GET", "/api/apps/"+h.id+path, nil)
			if code != http.StatusForbidden && code != http.StatusUnauthorized {
				t.Errorf("%s on %s: %d %s", name, path, code, raw)
			}
		}
	}
	for _, path := range []string{"/logs", "/logs/stream", "/logs?tail=1", "/logs?download=1", "/logs?download=1&tail=10000"} {
		if code, _, raw := h.do(t, h.observer, "GET", "/api/apps/"+h.id+path, nil); code != http.StatusForbidden {
			t.Errorf("observer on %s: %d %s", path, code, raw)
		}
	}
	if code, _, raw := h.do(t, h.observer, "GET", "/api/apps/"+h.id+"/traffic", nil); code != http.StatusOK {
		t.Errorf("observer on traffic: %d %s", code, raw)
	}
	for _, path := range []string{"/api/apps/" + h.id + "/traffic/x", "/api/apps/x/traffic", "/api/apps/" + h.id + "/logs/traffic"} {
		if code, _, _ := h.do(t, h.observer, "GET", path, nil); code != http.StatusForbidden {
			t.Errorf("observer on %s: %d", path, code)
		}
	}
	if code, _, _ := h.do(t, h.operator, "GET", "/api/apps/0123456789abcdef0123456789abcdef/logs", nil); code != http.StatusNotFound {
		t.Errorf("logs of no app: %d", code)
	}
}

// download=1: up to 10000 lines as text, one scrubbed line each with its
// time and pod, audited; the JSON tail stays capped at 1000.
func TestAppLogsDownload(t *testing.T) {
	h := newLogsHarness(t)
	h.src.setPods(AppPod{Name: "chat-a", Running: true}, AppPod{Name: "chat-b", Running: true})
	base := time.Date(2026, 12, 9, 6, 0, 0, 0, time.UTC)
	var a, b strings.Builder
	for i := 0; i < 12000; i++ {
		fmt.Fprintf(&a, "%s line a%d\n", base.Add(time.Duration(2*i)*time.Second).Format(time.RFC3339), i)
	}
	a.WriteString(base.Add(24001*time.Second).Format(time.RFC3339) + " key " + sealedValue + " for someone@example.com\n")
	b.WriteString(base.Add(24002*time.Second).Format(time.RFC3339) + " last from b\n")
	h.src.logs["chat-a"] = a.String()
	h.src.logs["chat-b"] = b.String()

	get := func(query string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", h.srv.URL+"/api/apps/"+h.id+"/logs"+query, nil)
		req.Header.Set("Authorization", "Bearer "+h.operator)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp, string(body)
	}
	resp, body := get("?download=1&tail=10000&since=24h")
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("download: %d %q %.200s", resp.StatusCode, resp.Header.Get("Content-Type"), body)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment;") || resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("X-Log-Truncated") != "true" {
		t.Fatalf("headers %v", resp.Header)
	}
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	if len(lines) != 10000 {
		t.Fatalf("%d lines, want 10000", len(lines))
	}
	if lines[0] != base.Add(2*2002*time.Second).Format(time.RFC3339)+" chat-a line a2002" {
		t.Fatalf("first line %q", lines[0])
	}
	if lines[9998] != base.Add(24001*time.Second).Format(time.RFC3339)+" chat-a key [hidden] for [hidden]" || lines[9999] != base.Add(24002*time.Second).Format(time.RFC3339)+" chat-b last from b" {
		t.Fatalf("last lines %q", lines[9998:])
	}
	if strings.Contains(body, sealedValue) || strings.Contains(body, "someone@example.com") {
		t.Fatal("the download shows a hidden value")
	}
	// q looks through the last 10000 lines of each pod; the default is
	// 200 lines; a download that holds everything is not truncated.
	if _, body := get("?download=1&tail=1&q=last"); body != base.Add(24002*time.Second).Format(time.RFC3339)+" chat-b last from b\n" {
		t.Fatalf("q download: %q", body)
	}
	if _, body := get("?download=1"); strings.Count(body, "\n") != DefaultLogTail {
		t.Fatalf("default download: %d lines", strings.Count(body, "\n"))
	}
	h.src.setPods(AppPod{Name: "chat-b", Running: true})
	if resp, body := get("?download=1&tail=10000"); resp.Header.Get("X-Log-Truncated") != "false" || strings.Count(body, "\n") != 1 {
		t.Fatalf("one line: %v %q", resp.Header.Get("X-Log-Truncated"), body)
	}
	h.src.setPods(AppPod{Name: "chat-a", Running: true}, AppPod{Name: "chat-b", Running: true})
	// The caps: 10000 for a download, 1000 for JSON.
	for _, q := range []string{"?download=1&tail=10001", "?download=yes", "?tail=1001", "?tail=10000"} {
		if resp, body := get(q); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, `"error"`) {
			t.Errorf("%s: %d %s", q, resp.StatusCode, body)
		}
	}
	if resp, _ := get("?tail=1000&since=24h"); resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Fatalf("JSON: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	// Each download is in the audit log, under the operator key.
	calls, _ := h.g.Calls(context.Background(), CallFilter{Tool: "apps.logs.download"})
	if len(calls) != 4 || calls[0].KeyName != "ops" || !strings.Contains(calls[0].ArgsSummary, h.id) {
		t.Fatalf("audit %+v", calls)
	}
}

// sseReader reads a stream's events: "name data" for events, ": ping" for
// comments.
type sseReader struct {
	t    *testing.T
	resp *http.Response
	ch   chan string
}

func (h *logsHarness) openStream(t *testing.T, query string) *sseReader {
	t.Helper()
	req, _ := http.NewRequest("GET", h.srv.URL+"/api/apps/"+h.id+"/logs/stream"+query, nil)
	req.Header.Set("Authorization", "Bearer "+h.operator)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/event-stream" {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("stream: %d %s", resp.StatusCode, raw)
	}
	r := &sseReader{t: t, resp: resp, ch: make(chan string, 100)}
	go func() {
		defer close(r.ch)
		sc := bufio.NewScanner(resp.Body)
		var ev, data string
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if ev != "" {
					r.ch <- ev + " " + data
				}
				ev, data = "", ""
			case strings.HasPrefix(line, ": "):
				r.ch <- line
			case strings.HasPrefix(line, "event: "):
				ev = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				data = strings.TrimPrefix(line, "data: ")
			default:
				r.ch <- "bad line " + line
			}
		}
	}()
	return r
}

// next is the next event, skipping pings unless pings is set.
func (r *sseReader) next(pings bool) string {
	r.t.Helper()
	for {
		select {
		case ev, ok := <-r.ch:
			if !ok {
				return "closed"
			}
			if ev == ": ping" && !pings {
				continue
			}
			return ev
		case <-time.After(5 * time.Second):
			r.t.Fatal("no event within 5s")
		}
	}
}

func (h *logsHarness) fastStreams() {
	h.g.logs.mu.Lock()
	h.g.logs.poll, h.g.logs.ping = 10*time.Millisecond, time.Hour
	h.g.logs.mu.Unlock()
}

func TestAppLogStreamEvents(t *testing.T) {
	h := newLogsHarness(t)
	h.fastStreams()
	s := h.openStream(t, "?since=1m")
	pod := "chat-7f9c-abcde"
	h.src.emit(t, pod, "2026-12-09T10:00:01Z hello with "+sealedValue)
	ev := s.next(false)
	if !strings.HasPrefix(ev, "line ") || !strings.Contains(ev, `"text":"hello with [hidden]"`) || !strings.Contains(ev, `"pod":"`+pod+`"`) || !strings.Contains(ev, `"t":"2026-12-09T10:00:01Z"`) {
		t.Fatalf("line event: %s", ev)
	}
	if h.src.opts[0].Since != time.Minute || !h.src.opts[0].Follow {
		t.Fatalf("followed with %+v", h.src.opts[0])
	}
	// The container restarts: its log closes, its restarts go up. A gap,
	// then the new instance's lines; a line read again is not sent twice.
	h.src.setPods(AppPod{Name: pod, Running: true, Restarts: 1})
	h.src.closeLog(pod)
	if ev := s.next(false); !strings.HasPrefix(ev, "gap ") || !strings.Contains(ev, `"pod":"`+pod+`"`) {
		t.Fatalf("gap event: %s", ev)
	}
	h.src.emit(t, pod, "2026-12-09T10:00:01Z hello with "+sealedValue)
	h.src.emit(t, pod, "2026-12-09T10:00:09Z WARN back again")
	if ev := s.next(false); !strings.Contains(ev, `"text":"WARN back again"`) || !strings.Contains(ev, `"level":"warn"`) {
		t.Fatalf("after the restart: %s", ev)
	}
	h.src.mu.Lock()
	last := h.src.opts[len(h.src.opts)-1]
	h.src.mu.Unlock()
	if !last.SinceTime.Equal(time.Date(2026, 12, 9, 10, 0, 1, 0, time.UTC)) {
		t.Fatalf("followed again from %v", last.SinceTime)
	}
	// The pod is replaced by another.
	h.src.setPods(AppPod{Name: "chat-new", Running: true})
	if ev := s.next(false); !strings.HasPrefix(ev, "gap ") || !strings.Contains(ev, `"pod":"chat-new"`) {
		t.Fatalf("replaced: %s", ev)
	}
	// The app stops: an end event with nothing in it, then the stream
	// closes.
	h.src.setPods()
	if ev := s.next(false); ev != "end {}" {
		t.Fatalf("end event: %q", ev)
	}
	if ev := s.next(false); ev != "closed" {
		t.Fatalf("after end: %q", ev)
	}
}

func TestAppLogStreamPingIdleAndLife(t *testing.T) {
	h := newLogsHarness(t)
	h.g.logs.mu.Lock()
	h.g.logs.poll, h.g.logs.ping, h.g.logs.idle = time.Hour, 10*time.Millisecond, 200*time.Millisecond
	h.g.logs.mu.Unlock()
	s := h.openStream(t, "")
	if ev := s.next(true); ev != ": ping" {
		t.Fatalf("ping: %q", ev)
	}
	// No line for the idle time: the stream closes, without an end.
	for {
		ev := s.next(true)
		if ev == "closed" {
			break
		}
		if ev != ": ping" {
			t.Fatalf("idle: %q", ev)
		}
	}
	h.g.logs.mu.Lock()
	h.g.logs.ping, h.g.logs.idle, h.g.logs.life = time.Hour, time.Hour, 100*time.Millisecond
	h.g.logs.mu.Unlock()
	s = h.openStream(t, "")
	if ev := s.next(false); ev != "closed" {
		t.Fatalf("life: %q", ev)
	}
}

func TestAppLogStreamEndsAtOnceWhenNothingRuns(t *testing.T) {
	h := newLogsHarness(t)
	h.src.setPods(AppPod{Name: "chat-a", Running: false, Restarts: 4})
	s := h.openStream(t, "")
	if ev := s.next(false); ev != "end {}" {
		t.Fatalf("asleep: %q", ev)
	}
}

func TestAppLogStreamCaps(t *testing.T) {
	h := newLogsHarness(t)
	h.fastStreams()
	for i := 0; i < MaxStreamsPerApp; i++ {
		h.openStream(t, "")
	}
	code, m, raw := h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/logs/stream", nil)
	if code != http.StatusTooManyRequests || !strings.Contains(m["error"].(string), "This app already has 3 live logs open") {
		t.Fatalf("a fourth stream: %d %s", code, raw)
	}
	h.g.logs.mu.Lock()
	open := h.g.logs.open[h.id]
	h.g.logs.total = MaxStreams
	h.g.logs.open[h.id] = 0
	h.g.logs.mu.Unlock()
	if open != MaxStreamsPerApp {
		t.Fatalf("%d streams counted", open)
	}
	code, m, raw = h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/logs/stream", nil)
	if code != http.StatusTooManyRequests || !strings.Contains(m["error"].(string), "The gateway already has 20 live logs open") {
		t.Fatalf("over the gateway's limit: %d %s", code, raw)
	}
	// A closed stream gives its slot back.
	h.g.logs.mu.Lock()
	h.g.logs.total, h.g.logs.open[h.id] = MaxStreamsPerApp, MaxStreamsPerApp
	h.g.logs.mu.Unlock()
	h.src.setPods()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		h.g.logs.mu.Lock()
		n := h.g.logs.total
		h.g.logs.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d streams still counted", n)
		}
	}
}

func TestLineLevel(t *testing.T) {
	for in, want := range map[string]string{
		`{"level":"warning","msg":"x"}`: "warn",
		`{"lvl":"INFO"}`:                "info",
		`{"severity":"CRITICAL"}`:       "error",
		`{"level":50,"msg":"pino"}`:     "error",
		`{"level":30}`:                  "info",
		`{"msg":"no level"}`:            "",
		"ERROR could not connect":       "error",
		"[WARN] slow":                   "warn",
		"WARNING: disk":                 "warn",
		"DEBUG: x":                      "debug",
		"INFO: started":                 "info",
		`time=1 level=error msg="x"`:    "error",
		"error is a word here":          "",
		"Information about the error":   "",
		"":                              "",
	} {
		if got := lineLevel(in); got != want {
			t.Errorf("lineLevel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReadLinesCutsHugeLines(t *testing.T) {
	in := strings.Repeat("a", maxRawLogLine+5000) + "\nshort\nlast"
	var got []int
	if err := readLines(strings.NewReader(in), func(s string) bool { got = append(got, len(s)); return true }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0] != maxRawLogLine || got[1] != 5 || got[2] != 4 {
		t.Fatalf("line lengths %v", got)
	}
}
