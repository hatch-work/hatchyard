package gateway

// An app's own log, for the console's app page (operator keys only: a log
// can hold customer data, so the console shows it to team admins and
// developers only):
//
//	GET /api/apps/{id}/logs?tail=200&since=1h&previous=false&q=
//	GET /api/apps/{id}/logs?download=1&tail=10000   (text/plain, up to 10000 lines)
//	GET /api/apps/{id}/logs/stream?since=5m   (Server-Sent Events)
//
// Only the "app" container of the app's own pods is read: the pods in its
// namespace labelled with its name. Its init containers, the instances of
// its own it installed (a database: their pods carry another name) and the
// shared instances in hatchyard-data are never read.
//
// Every line is scrubbed here, before it leaves the gateway: the app's own
// stored values (credentials, generated secrets, bootstrap outputs, the
// values it takes from other apps) are replaced wherever they appear, then
// obs.ScrubAppLog hides credentials by shape and personal details.
//
// The stream sends "line" events, "gap" when a pod restarts or is
// replaced, and "end" when the app has no running pod (it is stopped or
// asleep), then closes. It also closes after 30 minutes, or after 5
// minutes without a line, and sends a ": ping" comment every 15 seconds.
// At most 3 streams are open per app and 20 per gateway.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// Limits of the app log routes.
const (
	DefaultLogTail = 200
	MaxLogTail     = 1000
	// MaxLogDownloadTail is the most lines a download (download=1) holds.
	MaxLogDownloadTail = 10000
	DefaultLogSince    = time.Hour
	DefaultStreamSince = 5 * time.Minute
	MaxLogSince        = 24 * time.Hour
	// MaxLogLine is where a line is cut, in bytes.
	MaxLogLine = 4 << 10
	// MaxLogQuery bounds q.
	MaxLogQuery = 200
	// MaxStreamsPerApp and MaxStreams bound the open streams.
	MaxStreamsPerApp = 3
	MaxStreams       = 20
	// AppLogContainer is the container of an app's pods that is read.
	AppLogContainer = "app"
	// minHiddenValue is the shortest stored value hidden in a line: a
	// shorter one would hide ordinary words and numbers.
	minHiddenValue = 6
	// maxRawLogLine is how much of one line is read before the rest is
	// dropped; the line is cut to MaxLogLine after it is scrubbed, so a
	// value is never cut in two before it can be hidden.
	maxRawLogLine = 64 << 10
	// maxLogPods bounds the pods one answer reads.
	maxLogPods = 20
)

// Stream timings; tests make them short.
const (
	defaultStreamLife = 30 * time.Minute
	defaultStreamIdle = 5 * time.Minute
	defaultStreamPing = 15 * time.Second
	defaultStreamPoll = 5 * time.Second
)

// AppPod is one pod of an app that runs its "app" container.
type AppPod struct {
	Name string
	// Running says the container runs now; Restarts is how often it
	// restarted in this pod.
	Running  bool
	Restarts int32
}

// PodLogOptions says which part of a pod's log to read. Lines start with
// their time, RFC 3339 (the API's timestamps=true).
type PodLogOptions struct {
	// Tail is the last lines to read (0: every line in the window).
	Tail int
	// Since is how far back; SinceTime, when set, wins over it.
	Since     time.Duration
	SinceTime time.Time
	// Previous reads the container's previous instance.
	Previous bool
	// Follow keeps the log open for new lines.
	Follow bool
}

// AppLogSource reads an app's own logs from the cluster. tools/kube
// implements it (kube.AppLogs). Both calls check first that ns is the
// app's own namespace.
type AppLogSource interface {
	// AppPods lists the pods in ns labelled with the app's name that run
	// an "app" container.
	AppPods(ctx context.Context, ns, appID, name string) ([]AppPod, error)
	// PodLog opens the "app" container's log of one of them.
	PodLog(ctx context.Context, ns, appID, pod string, o PodLogOptions) (io.ReadCloser, error)
}

// appLogState holds the log source and the open streams.
type appLogState struct {
	mu    sync.Mutex
	src   AppLogSource
	open  map[string]int // by app id
	total int
	// Stream timings (0: the defaults).
	life, idle, ping, poll time.Duration
}

// SetAppLogs gives the gateway the cluster's app logs. Without it the log
// routes answer 503.
func (g *Gateway) SetAppLogs(src AppLogSource) {
	g.logs.mu.Lock()
	g.logs.src = src
	g.logs.mu.Unlock()
}

func (g *Gateway) appLogSource() AppLogSource {
	g.logs.mu.Lock()
	defer g.logs.mu.Unlock()
	return g.logs.src
}

// errNoAppLogs is the answer of a gateway outside the cluster.
var errNoAppLogs = refuse(http.StatusServiceUnavailable, "app logs cannot be read here: this gateway does not run inside the server's cluster")

// acquireStream takes one of the app's stream slots, or refuses with 429.
func (g *Gateway) acquireStream(appID string) error {
	s := &g.logs
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total >= MaxStreams {
		return refuse(http.StatusTooManyRequests, "The gateway already has %d live logs open, which is its limit. Close one, or try again in a few minutes.", MaxStreams)
	}
	if s.open[appID] >= MaxStreamsPerApp {
		return refuse(http.StatusTooManyRequests, "This app already has %d live logs open, which is its limit. Close one of them, then try again.", MaxStreamsPerApp)
	}
	if s.open == nil {
		s.open = map[string]int{}
	}
	s.open[appID]++
	s.total++
	return nil
}

func (g *Gateway) releaseStream(appID string) {
	s := &g.logs
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open[appID]--
	if s.open[appID] <= 0 {
		delete(s.open, appID)
	}
	s.total--
}

func (g *Gateway) streamTimings() (life, idle, ping, poll time.Duration) {
	s := &g.logs
	s.mu.Lock()
	defer s.mu.Unlock()
	pick := func(v, d time.Duration) time.Duration {
		if v > 0 {
			return v
		}
		return d
	}
	return pick(s.life, defaultStreamLife), pick(s.idle, defaultStreamIdle), pick(s.ping, defaultStreamPing), pick(s.poll, defaultStreamPoll)
}

// --- scrubbing ---

// logScrubber hides an app's stored values, then credentials and personal
// details by shape, in its log lines.
type logScrubber struct {
	values []string // longest first
}

// appLogScrubber opens every value kept for the app, and the bootstrap
// outputs it takes from other apps. A value that cannot be opened fails
// the read: a log is never sent without its values hidden.
func (g *Gateway) appLogScrubber(ctx context.Context, a App) (logScrubber, error) {
	if g.secrets == nil {
		return logScrubber{}, nil
	}
	fail := errors.New("the app's stored values could not be opened, so its log is not shown; try again in a moment")
	seen := map[string]bool{}
	var vals []string
	add := func(v []byte) {
		s := string(v)
		for _, x := range []string{s, url.QueryEscape(s), url.PathEscape(s)} {
			if len(x) >= minHiddenValue && !seen[x] {
				seen[x] = true
				vals = append(vals, x)
			}
		}
	}
	names, err := g.store.SecretNames(store.AppSecretScope(a.ID))
	if err != nil {
		return logScrubber{}, fail
	}
	for _, n := range names {
		v, err := g.secrets.Get(ctx, store.AppSecretScope(a.ID), n)
		if err != nil {
			return logScrubber{}, fail
		}
		add(v)
	}
	for _, w := range a.Wires {
		need, _, _ := strings.Cut(w.To, ".")
		if need == recipes.WireConfig || recipes.IsAddress(w.Value) {
			continue
		}
		src, _, err := g.store.GetApp(w.From)
		if err != nil {
			continue
		}
		if v, err := g.secrets.Get(ctx, store.AppSecretScope(src.ID), store.AppOutputPrefix+src.Name+"."+w.Value); err == nil {
			add(v)
		}
	}
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	return logScrubber{values: vals}, nil
}

// line scrubs one line and cuts it to MaxLogLine.
func (s logScrubber) line(text string) string {
	for _, v := range s.values {
		if strings.Contains(text, v) {
			text = strings.ReplaceAll(text, v, "[hidden]")
		}
	}
	return cutLine(obs.ScrubAppLog(text), MaxLogLine)
}

// cutLine cuts s to at most n bytes on a character boundary, ending in "…"
// when it was cut.
func cutLine(s string, n int) string {
	if len(s) <= n {
		return s
	}
	end := n - len("…")
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "…"
}

// --- reading ---

// rawLine is one line as the cluster gives it, split from its time.
type rawLine struct {
	t    time.Time
	text string
}

// parseRawLine splits "2026-12-09T10:00:00.123456789Z text".
func parseRawLine(s string) rawLine {
	s = strings.TrimRight(s, "\r\n")
	ts, rest, ok := strings.Cut(s, " ")
	if ok {
		if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			return rawLine{t: t.UTC(), text: rest}
		}
	}
	return rawLine{text: s}
}

// readLines calls fn with each line of r, at most maxRawLogLine bytes of
// it, until fn returns false or r ends.
func readLines(r io.Reader, fn func(string) bool) error {
	br := bufio.NewReaderSize(r, 16<<10)
	var buf []byte
	over := false
	for {
		chunk, err := br.ReadSlice('\n')
		if len(buf)+len(chunk) <= maxRawLogLine {
			buf = append(buf, chunk...)
		} else if !over {
			buf = append(buf, chunk[:maxRawLogLine-len(buf)]...)
			over = true
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err != nil && len(buf) == 0:
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if !fn(string(bytes.TrimRight(buf, "\r\n"))) {
			return nil
		}
		buf, over = buf[:0], false
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// --- levels ---

// lineLevel is the level a line plainly states, or "".
func lineLevel(text string) string {
	t := strings.TrimSpace(text)
	if strings.HasPrefix(t, "{") && len(t) <= MaxLogLine {
		var m map[string]any
		if json.Unmarshal([]byte(t), &m) == nil {
			for k, v := range m {
				switch strings.ToLower(k) {
				case "level", "lvl", "severity", "loglevel", "log.level":
					if l := levelWord(v); l != "" {
						return l
					}
				}
			}
		}
		return ""
	}
	fields := strings.Fields(t)
	if len(fields) == 0 {
		return ""
	}
	first := strings.Trim(fields[0], "[]:<>")
	switch first {
	case "ERROR", "FATAL", "CRITICAL", "PANIC":
		return "error"
	case "WARN", "WARNING":
		return "warn"
	case "INFO":
		return "info"
	case "DEBUG", "TRACE":
		return "debug"
	}
	for _, f := range fields {
		if k, v, ok := strings.Cut(f, "="); ok && (k == "level" || k == "lvl") {
			return levelWord(strings.Trim(v, `"'`))
		}
	}
	return ""
}

// levelWord maps a level's name or a pino number to error, warn, info or
// debug.
func levelWord(v any) string {
	switch x := v.(type) {
	case float64:
		switch {
		case x >= 50:
			return "error"
		case x >= 40:
			return "warn"
		case x >= 30:
			return "info"
		case x >= 10:
			return "debug"
		}
	case string:
		switch strings.ToLower(x) {
		case "error", "err", "fatal", "panic", "critical", "crit", "alert", "emerg", "emergency":
			return "error"
		case "warn", "warning":
			return "warn"
		case "info", "notice", "information":
			return "info"
		case "debug", "trace":
			return "debug"
		}
	}
	return ""
}

// --- the last lines ---

// AppLogsFor reads the last lines of the app's own log, at most MaxLogTail.
func (g *Gateway) AppLogsFor(ctx context.Context, keyName, id string, q AppLogQuery) (AppLogs, error) {
	return g.appLogTail(ctx, keyName, id, q, MaxLogTail, "apps.logs.read")
}

// AppLogsDownloadFor is AppLogsFor for a download: up to
// MaxLogDownloadTail lines, scrubbed and audited the same way.
func (g *Gateway) AppLogsDownloadFor(ctx context.Context, keyName, id string, q AppLogQuery) (AppLogs, error) {
	return g.appLogTail(ctx, keyName, id, q, MaxLogDownloadTail, "apps.logs.download")
}

// appLogTail reads the last lines of the app's own log, at most maxTail,
// and audits the read as tool.
func (g *Gateway) appLogTail(ctx context.Context, keyName, id string, q AppLogQuery, maxTail int, tool string) (AppLogs, error) {
	src := g.appLogSource()
	if src == nil {
		return AppLogs{}, errNoAppLogs
	}
	if q.Tail == 0 {
		q.Tail = DefaultLogTail
	}
	if q.Since == 0 {
		q.Since = DefaultLogSince
	}
	switch {
	case q.Tail < 1 || q.Tail > maxTail:
		return AppLogs{}, refuse(http.StatusBadRequest, "tail must be between 1 and %d lines", maxTail)
	case q.Since < time.Second || q.Since > MaxLogSince:
		return AppLogs{}, refuse(http.StatusBadRequest, "since must be between 1s and 24h, such as 15m or 2h")
	case len(q.Q) > MaxLogQuery:
		return AppLogs{}, refuse(http.StatusBadRequest, "q must be at most %d characters", MaxLogQuery)
	}
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return AppLogs{}, err
	}
	out := AppLogs{Lines: []AppLogLine{}}
	if !a.Placed || a.Namespace == "" {
		return out, nil
	}
	scrub, err := g.appLogScrubber(ctx, a)
	if err != nil {
		return AppLogs{}, err
	}
	pods, err := src.AppPods(ctx, a.Namespace, a.ID, a.Name)
	if err != nil {
		return AppLogs{}, refuse(http.StatusBadGateway, "the app's pods could not be read from the cluster; try again in a moment")
	}
	if len(pods) > maxLogPods {
		pods = pods[:maxLogPods]
	}
	fetch := q.Tail
	if q.Q != "" {
		fetch = maxTail
	}
	needle := strings.ToLower(q.Q)
	var lines []AppLogLine
	// keepLast sorts the lines by time and keeps the last q.Tail; after
	// each pod, so at most q.Tail lines and one pod's are held at once.
	keepLast := func() {
		sort.SliceStable(lines, func(i, j int) bool { return lines[i].T.Before(lines[j].T) })
		if len(lines) > q.Tail {
			lines = append([]AppLogLine(nil), lines[len(lines)-q.Tail:]...)
			out.Truncated = true
		}
	}
	for _, p := range pods {
		if q.Previous && p.Restarts == 0 {
			continue
		}
		rc, err := src.PodLog(ctx, a.Namespace, a.ID, p.Name, PodLogOptions{Tail: fetch, Since: q.Since, Previous: q.Previous})
		if err != nil {
			continue // a container that has not started has no log yet
		}
		n := 0
		_ = readLines(rc, func(s string) bool {
			raw := parseRawLine(s)
			n++
			text := scrub.line(raw.text)
			if needle == "" || strings.Contains(strings.ToLower(text), needle) {
				lines = append(lines, AppLogLine{T: raw.t, Pod: p.Name, Text: text, Level: lineLevel(text), BeforeRestart: q.Previous})
			}
			return n < fetch
		})
		rc.Close()
		if n >= fetch {
			out.Truncated = true // there may be more before these
		}
		keepLast()
	}
	if lines != nil {
		out.Lines = lines
	}
	g.audit(ctx, keyName, tool, fmt.Sprintf(`{"app":%q}`, id), StatusOK, "")
	return out, nil
}

// apiAppLogs answers JSON, or with download=1 text: one line each,
// "<time> <pod> <text>", the time RFC 3339 in UTC ("-" when the cluster
// gave none). The header X-Log-Truncated says whether there were more.
func (g *Gateway) apiAppLogs(w http.ResponseWriter, r *http.Request) {
	v := r.URL.Query()
	download := false
	switch v.Get("download") {
	case "", "0", "false":
	case "1", "true":
		download = true
	default:
		writeQueueError(w, refuse(http.StatusBadRequest, "download must be 1 or left out"))
		return
	}
	maxTail := MaxLogTail
	if download {
		maxTail = MaxLogDownloadTail
	}
	q, err := parseLogQuery(v, DefaultLogSince, maxTail)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	key, _ := keyFrom(r.Context())
	if !download {
		out, err := g.AppLogsFor(r.Context(), key.Name, r.PathValue("id"), q)
		if err != nil {
			writeQueueError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	out, err := g.AppLogsDownloadFor(r.Context(), key.Name, r.PathValue("id"), q)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Disposition", `attachment; filename="app-log.txt"`)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Log-Truncated", strconv.FormatBool(out.Truncated))
	w.WriteHeader(http.StatusOK)
	bw := bufio.NewWriterSize(w, 32<<10)
	for _, l := range out.Lines {
		t := "-"
		if !l.T.IsZero() {
			t = l.T.UTC().Format(time.RFC3339Nano)
		}
		bw.WriteString(t + " " + l.Pod + " " + l.Text + "\n")
	}
	_ = bw.Flush()
}

// parseLogQuery reads tail (at most maxTail), since, previous and q.
func parseLogQuery(v url.Values, defSince time.Duration, maxTail int) (AppLogQuery, error) {
	q := AppLogQuery{Tail: DefaultLogTail, Since: defSince, Q: v.Get("q")}
	if s := v.Get("tail"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > maxTail {
			return q, refuse(http.StatusBadRequest, "tail must be a number of lines from 1 to %d", maxTail)
		}
		q.Tail = n
	}
	if s := v.Get("since"); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil || d < time.Second || d > MaxLogSince {
			return q, refuse(http.StatusBadRequest, "since must be a time from 1s to 24h, such as 15m or 2h")
		}
		q.Since = d
	}
	switch v.Get("previous") {
	case "", "false", "0":
	case "true", "1":
		q.Previous = true
	default:
		return q, refuse(http.StatusBadRequest, "previous must be true or false")
	}
	if len(q.Q) > MaxLogQuery {
		return q, refuse(http.StatusBadRequest, "q must be at most %d characters", MaxLogQuery)
	}
	return q, nil
}

// --- the stream ---

// streamLine is a line a follower read, or its end (done).
type streamLine struct {
	pod  string
	raw  rawLine
	done bool
}

// follower is one pod's log being followed.
type follower struct {
	restarts int32
	last     time.Time // the newest line sent
	running  bool      // its reader is open
	cancel   context.CancelFunc
}

func (g *Gateway) apiAppLogStream(w http.ResponseWriter, r *http.Request) {
	q, err := parseLogQuery(r.URL.Query(), DefaultStreamSince, MaxLogTail)
	if err != nil {
		writeQueueError(w, err)
		return
	}
	src := g.appLogSource()
	if src == nil {
		writeQueueError(w, errNoAppLogs)
		return
	}
	ctx := r.Context()
	a, err := g.GetApp(ctx, r.PathValue("id"))
	if err != nil {
		writeQueueError(w, err)
		return
	}
	if err := g.acquireStream(a.ID); err != nil {
		writeQueueError(w, err)
		return
	}
	defer g.releaseStream(a.ID)
	scrub, err := g.appLogScrubber(ctx, a)
	if err != nil {
		writeQueueError(w, refuse(http.StatusServiceUnavailable, "%s", err.Error()))
		return
	}
	key, _ := keyFrom(ctx)
	g.audit(ctx, key.Name, "apps.logs.stream", fmt.Sprintf(`{"app":%q}`, a.ID), StatusOK, "")

	life, idle, ping, poll := g.streamTimings()
	ctx, cancel := context.WithTimeout(ctx, life)
	defer cancel()
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()

	send := func(event string, v any) bool {
		data, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	sendEnd := func() { send("end", struct{}{}) }
	if !a.Placed || a.Namespace == "" {
		sendEnd()
		return
	}

	lines := make(chan streamLine, 256)
	followers := map[string]*follower{}
	defer func() {
		for _, f := range followers {
			if f.cancel != nil {
				f.cancel()
			}
		}
	}()
	start := func(pod string, f *follower) {
		fctx, fcancel := context.WithCancel(ctx)
		f.cancel, f.running = fcancel, true
		o := PodLogOptions{Follow: true, Since: q.Since}
		if !f.last.IsZero() {
			o = PodLogOptions{Follow: true, SinceTime: f.last.Truncate(time.Second)}
		}
		go func() {
			defer func() {
				select {
				case lines <- streamLine{pod: pod, done: true}:
				case <-fctx.Done():
				}
			}()
			body, err := src.PodLog(fctx, a.Namespace, a.ID, pod, o)
			if err != nil {
				return
			}
			defer body.Close()
			go func() { <-fctx.Done(); body.Close() }()
			_ = readLines(body, func(s string) bool {
				select {
				case lines <- streamLine{pod: pod, raw: parseRawLine(s)}:
					return true
				case <-fctx.Done():
					return false
				}
			})
		}()
	}
	first := true
	// look lists the pods: new and restarted ones are followed (after a
	// gap), and no running pod ends the stream.
	look := func() bool {
		pods, err := src.AppPods(ctx, a.Namespace, a.ID, a.Name)
		if err != nil {
			return true // the cluster did not answer: look again later
		}
		running := 0
		for _, p := range pods {
			if !p.Running {
				continue
			}
			running++
			f, known := followers[p.Name]
			switch {
			case !known:
				if !first && !send("gap", AppLogGap{T: g.now().UTC(), Pod: p.Name}) {
					return false
				}
				f = &follower{restarts: p.Restarts}
				followers[p.Name] = f
				start(p.Name, f)
			case p.Restarts > f.restarts:
				if !send("gap", AppLogGap{T: g.now().UTC(), Pod: p.Name}) {
					return false
				}
				f.restarts = p.Restarts
				if !f.running {
					start(p.Name, f)
				}
			case !f.running:
				start(p.Name, f) // its log closed with the pod still up
			}
		}
		first = false
		if running == 0 {
			sendEnd()
			return false
		}
		return true
	}
	if !look() {
		return
	}
	pollT := time.NewTicker(poll)
	defer pollT.Stop()
	pingT := time.NewTicker(ping)
	defer pingT.Stop()
	idleT := time.NewTimer(idle)
	defer idleT.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-idleT.C:
			return
		case <-pingT.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		case <-pollT.C:
			if !look() {
				return
			}
		case l := <-lines:
			f := followers[l.pod]
			if f == nil {
				continue
			}
			if l.done {
				// The next look follows it again if it still runs, after a
				// gap if it restarted, or ends the stream when nothing runs.
				f.running = false
				if f.cancel != nil {
					f.cancel()
				}
				continue
			}
			if !l.raw.t.IsZero() && !f.last.IsZero() && !l.raw.t.After(f.last) {
				continue // read again after a reconnect
			}
			if !l.raw.t.IsZero() {
				f.last = l.raw.t
			}
			t := l.raw.t
			if t.IsZero() {
				t = g.now().UTC()
			}
			text := scrub.line(l.raw.text)
			if !send("line", AppLogLine{T: t, Pod: l.pod, Text: text, Level: lineLevel(text)}) {
				return
			}
			if !idleT.Stop() {
				select {
				case <-idleT.C:
				default:
				}
			}
			idleT.Reset(idle)
		}
	}
}
