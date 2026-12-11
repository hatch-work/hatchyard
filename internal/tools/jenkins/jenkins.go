// Package jenkins holds the two Jenkins operations a plain http tool cannot
// express: build_start (Jenkins answers a started build with a Location
// header naming the queue item) and build_wait (poll the queue item until it
// becomes a build, then the build until it is done). The bundle's tools.yaml
// declares them with upstream kind "jenkins"; the read tools stay http.
package jenkins

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/obs"
)

const (
	defaultWait = 50 * time.Second
	maxWait     = 300 * time.Second
	logWindow   = 256 << 10
	logLines    = 50
	maxBody     = 1 << 20
)

var (
	repoPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	refPattern    = regexp.MustCompile(`^refs/[A-Za-z0-9_./-]+$`)
	jobPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
	pathPattern   = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	queuePath     = regexp.MustCompile(`/queue/item/(\d+)/?$`)
	// consoleNote is one Jenkins console annotation, ESC[8m ha:////<base64>
	// ESC[0m: a serialized object the web page hides and that is only noise
	// in text. A log window cut mid-way may have lost the leading escape.
	consoleNote = regexp.MustCompile("(?:\x1b\\[8m)?ha:////[A-Za-z0-9+/=]*\x1b\\[0m")
)

// StripNotes removes Jenkins console annotations from log text.
func StripNotes(s string) string { return consoleNote.ReplaceAllString(s, "") }

// Executor runs kind "jenkins" upstreams: {kind: jenkins, op: build_start |
// build_wait, url: <jenkins base url>, auth: {secret: admin-basic}}. The
// secret is the base64 of user:token, sent as a Basic header.
type Executor struct {
	// HTTP is the client; nil means a client that never follows redirects.
	HTTP *http.Client
	// Poll is how often Jenkins is asked while waiting; 0 means 5 s.
	Poll time.Duration
	// Wait, when set, replaces the wait asked for by the caller (for tests).
	Wait time.Duration
}

// Kind is "jenkins".
func (*Executor) Kind() string { return "jenkins" }

type args struct {
	RepoFullName string `json:"REPO_FULL_NAME"`
	SHA          string `json:"SHA"`
	Ref          string `json:"REF"`
	Dockerfile   string `json:"dockerfile"`
	Context      string `json:"context"`
	QueueID      int    `json:"queue_id"`
	Job          string `json:"job"`
	Number       int    `json:"number"`
	// TimeoutSeconds is how long build_wait waits in one call.
	TimeoutSeconds int `json:"timeout_seconds"`
}

var noRedirects = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 60 * time.Second}

// Invoke runs the op.
func (e *Executor) Invoke(ctx context.Context, upstream json.RawMessage, secret string, raw json.RawMessage) (json.RawMessage, error) {
	var up struct {
		Op  string `json:"op"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(upstream, &up); err != nil {
		return nil, fmt.Errorf("the jenkins upstream is not valid: %v", err)
	}
	var a args
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("arguments must be a JSON object: %v", err)
		}
	}
	base := strings.TrimRight(up.URL, "/")
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	c := &client{exec: e, base: base, secret: secret}
	switch up.Op {
	case "build_start":
		return c.start(ctx, a)
	case "build_wait":
		return c.wait(ctx, a)
	}
	return nil, fmt.Errorf("the jenkins executor has no operation %q", up.Op)
}

type client struct {
	exec   *Executor
	base   string
	secret string
}

// do sends one request and returns the status, headers and body. A 404 is
// returned as a status, not an error; other non-2xx become UpstreamError.
func (c *client) do(ctx context.Context, method, path string, query url.Values) (int, http.Header, []byte, error) {
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	obs.SetRequestHeader(req)
	req.Header.Set("Accept", "application/json")
	if c.secret != "" {
		req.Header.Set("Authorization", "Basic "+c.secret)
	}
	h := c.exec.HTTP
	if h == nil {
		h = noRedirects
	}
	resp, err := h.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, nil, context.DeadlineExceeded
		}
		return 0, nil, nil, fmt.Errorf("Jenkins could not be reached")
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if c.secret != "" {
		data = bytes.ReplaceAll(data, []byte(c.secret), []byte("[redacted]"))
	}
	if resp.StatusCode == 404 {
		return 404, resp.Header, data, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := string(data)
		if r := []rune(msg); len(r) > 500 {
			msg = string(r[:500])
		}
		return resp.StatusCode, nil, nil, &gateway.UpstreamError{Status: resp.StatusCode, Body: msg}
	}
	return resp.StatusCode, resp.Header, data, nil
}

func (c *client) start(ctx context.Context, a args) (json.RawMessage, error) {
	if !repoPattern.MatchString(a.RepoFullName) {
		return nil, fmt.Errorf("REPO_FULL_NAME must look like org/repo")
	}
	if !commitPattern.MatchString(a.SHA) {
		return nil, fmt.Errorf("SHA must be the full 40-character commit id")
	}
	if !refPattern.MatchString(a.Ref) {
		return nil, fmt.Errorf("REF must look like refs/heads/<branch>")
	}
	q := url.Values{"REPO_FULL_NAME": {a.RepoFullName}, "SHA": {a.SHA}, "REF": {a.Ref}}
	// Left out when not given, so the job's defaults (and the repository's
	// .hatchyard/pipeline.yaml) apply.
	for _, p := range []struct{ key, label, val string }{{"DOCKERFILE", "dockerfile", a.Dockerfile}, {"CONTEXT", "context", a.Context}} {
		if p.val == "" {
			continue
		}
		if err := checkRelPath(p.label, p.val); err != nil {
			return nil, err
		}
		q.Set(p.key, p.val)
	}
	_, hdr, _, err := c.do(ctx, "POST", "/job/build/buildWithParameters", q)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"started": true, "job": "build"}
	if m := queuePath.FindStringSubmatch(locationPath(hdr.Get("Location"))); m != nil {
		id, _ := strconv.Atoi(m[1])
		out["queue_id"] = id
		out["queue_url"] = c.base + "/queue/item/" + m[1] + "/"
		out["note"] = "Pass queue_id to jenkins.build_wait to wait for the result."
	} else {
		out["note"] = "Jenkins accepted the build but gave no queue item; read jenkins.builds_list for the new run."
	}
	return json.Marshal(out)
}

// checkRelPath: a path inside the repository, relative, without "..". The
// build job checks again, and that it exists, against the checkout.
func checkRelPath(label, p string) error {
	if len(p) > 200 || !pathPattern.MatchString(p) {
		return fmt.Errorf("%s must be a relative path of letters, digits, . _ - /", label)
	}
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("%s must be relative to the repository, not absolute", label)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return fmt.Errorf("%s must not contain ..", label)
		}
	}
	return nil
}

// locationPath keeps only the path of a Location header, so a queue item is
// found whatever host Jenkins believes it has.
func locationPath(loc string) string {
	if u, err := url.Parse(loc); err == nil {
		return u.Path
	}
	return loc
}

func (c *client) wait(ctx context.Context, a args) (json.RawMessage, error) {
	job := a.Job
	if job == "" {
		job = "build"
	}
	if !jobPattern.MatchString(job) {
		return nil, fmt.Errorf("job must be a Jenkins job name such as build")
	}
	if a.QueueID <= 0 && a.Number <= 0 {
		return nil, fmt.Errorf("give queue_id from jenkins.build_start, or the run number of a job")
	}
	poll := c.exec.Poll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	limit := defaultWait
	if a.TimeoutSeconds > 0 {
		limit = min(time.Duration(a.TimeoutSeconds)*time.Second, maxWait)
	}
	if c.exec.Wait > 0 {
		limit = c.exec.Wait
	}
	deadline := time.Now().Add(limit)
	sleep := func() error {
		select {
		case <-ctx.Done():
			return context.DeadlineExceeded
		case <-time.After(poll):
			return nil
		}
	}
	// Still going when the time is up: say so, so the caller asks again with
	// the same id instead of giving up.
	running := func(extra map[string]any) (json.RawMessage, error) {
		out := map[string]any{"state": "running", "hint": "call build_wait again with the same id"}
		if a.QueueID > 0 {
			out["queue_id"] = a.QueueID
		}
		for k, v := range extra {
			out[k] = v
		}
		return json.Marshal(out)
	}

	number := a.Number
	for number <= 0 {
		status, _, data, err := c.do(ctx, "GET", "/queue/item/"+strconv.Itoa(a.QueueID)+"/api/json", nil)
		if err != nil {
			return nil, err
		}
		var item struct {
			Cancelled  bool `json:"cancelled"`
			Executable *struct {
				Number int `json:"number"`
			} `json:"executable"`
		}
		// Jenkins forgets a queue item a few minutes after it became a build
		// and then answers 404.
		if status == 404 {
			return nil, fmt.Errorf("Jenkins has no queue item %d any more; read jenkins.builds_list for the run", a.QueueID)
		}
		json.Unmarshal(data, &item)
		if item.Cancelled {
			return nil, fmt.Errorf("the queued build was cancelled in Jenkins")
		}
		if item.Executable != nil && item.Executable.Number > 0 {
			number = item.Executable.Number
			break
		}
		if time.Now().After(deadline) {
			return running(map[string]any{"waiting_for": "an executor"})
		}
		if err := sleep(); err != nil {
			return nil, err
		}
	}

	buildPath := "/job/" + url.PathEscape(job) + "/" + strconv.Itoa(number)
	for {
		status, _, data, err := c.do(ctx, "GET", buildPath+"/api/json", url.Values{"tree": {"number,result,building,duration,displayName,url"}})
		if err != nil {
			return nil, err
		}
		if status == 404 {
			return nil, fmt.Errorf("job %s has no run %d", job, number)
		}
		var b struct {
			Result   *string `json:"result"`
			Building bool    `json:"building"`
			Duration int64   `json:"duration"`
		}
		json.Unmarshal(data, &b)
		if !b.Building && b.Result != nil {
			tail, _ := c.logTail(ctx, buildPath)
			return json.Marshal(map[string]any{
				"state": "finished", "job": job, "number": number, "result": *b.Result, "duration_ms": b.Duration,
				"url": c.base + buildPath + "/", "log_tail": tail,
			})
		}
		if time.Now().After(deadline) {
			return running(map[string]any{"job": job, "number": number, "waiting_for": "the build to finish"})
		}
		if err := sleep(); err != nil {
			return nil, err
		}
	}
}

// logTail is the last lines of a run's console output. The log may be far
// larger than the gateway reads, so only its final window is fetched: a first
// request past the end learns the size from X-Text-Size, a second reads from
// size minus the window.
func (c *client) logTail(ctx context.Context, buildPath string) (string, error) {
	path := buildPath + "/logText/progressiveText"
	_, hdr, _, err := c.do(ctx, "GET", path, url.Values{"start": {strconv.FormatInt(1<<60, 10)}})
	if err != nil {
		return "", err
	}
	start := int64(0)
	if size, err := strconv.ParseInt(hdr.Get("X-Text-Size"), 10, 64); err == nil && size > logWindow {
		start = size - logWindow
	}
	_, _, data, err := c.do(ctx, "GET", path, url.Values{"start": {strconv.FormatInt(start, 10)}})
	if err != nil {
		return "", err
	}
	text := StripNotes(string(data))
	if start > 0 {
		// The window starts mid-line; drop the partial first line.
		if i := strings.IndexByte(text, '\n'); i >= 0 {
			text = text[i+1:]
		}
	}
	lines := strings.Split(strings.TrimRight(text, "\r\n"), "\n")
	if len(lines) > logLines {
		lines = lines[len(lines)-logLines:]
	}
	return strings.Join(lines, "\n"), nil
}
