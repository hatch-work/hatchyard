package console

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// monitorApps is appPageApps with crm's log and traffic: five lines (one
// from before a restart, a warning, an error with a hidden value and one
// that holds HTML), and an hour of requests that peaked at 34 a minute and
// is at 18 now, with 3 error responses.
func monitorApps(f *appTeam) {
	appPageApps(f)
	now := f.e.clock.Now()
	crm := hex32("1")
	f.g.mu.Lock()
	defer f.g.mu.Unlock()
	f.g.appLogs = map[string]gateway.AppLogs{crm: {Lines: []gateway.AppLogLine{
		{T: now.Add(-50 * time.Minute), Pod: "crm-7f9c4-qwxyz", Text: "shutting down", Level: "info", BeforeRestart: true},
		{T: now.Add(-5 * time.Minute), Pod: "crm-7f9c4-abcde", Text: "server started on port 3000", Level: "info"},
		{T: now.Add(-4 * time.Minute), Pod: "crm-7f9c4-abcde", Text: "slow query took 2s", Level: "warn"},
		{T: now.Add(-3 * time.Minute), Pod: "crm-7f9c4-abcde", Text: "could not send mail to [hidden]", Level: "error"},
		{T: now.Add(-2 * time.Minute), Pod: "crm-7f9c4-abcde", Text: `<script>alert(1)</script> & done`},
	}}}
	var series []gateway.AppTrafficPoint
	for i := range 60 {
		p := gateway.AppTrafficPoint{T: now.Add(time.Duration(i-60) * time.Minute), RPM: 10, P50ms: 120}
		if i == 30 {
			p.RPM, p.P50ms = 34, 340
		}
		if i == 59 {
			p.RPM, p.P50ms = 18, 95
		}
		series = append(series, p)
	}
	f.g.traffic = map[string]gateway.AppTraffic{
		crm + " 1h":  {Since: now.Add(-2 * time.Hour), RPM: 10.4, P50ms: 120, Errors: 3, Series: series},
		crm + " 24h": {Since: now.Add(-2 * time.Hour), RPM: 10.4, P50ms: 120, Errors: 5, Series: series[:8]},
	}
}

func crmPath(in string) string { return "/installs/" + in + "/apps/" + hex32("1") }

// Logs are for members who may manage the app: admins and developers see
// the section and reach logs.txt and the stream; a contributor sees
// neither, and the endpoints answer as for a missing app. Requests are
// for everyone.
func TestAppLogsOnlyForManagers(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	f.g.v038 = true // one read per download
	f.g.streamEvents = []string{"event: end\ndata: {}\n\n"}
	for _, c := range []struct {
		name string
		b    *browser
		in   string
		logs bool
	}{{"admin", f.admin, f.adminIn, true}, {"developer", f.dev, f.devIn, true}, {"contributor", f.con, f.conIn, false}} {
		body := c.b.do("GET", crmPath(c.in), nil).Body.String()
		if has := strings.Contains(body, `id="h-logs"`); has != c.logs {
			t.Errorf("%s: Logs section shown %v, want %v", c.name, has, c.logs)
		}
		if !strings.Contains(body, "Requests per minute") {
			t.Errorf("%s: no Requests", c.name)
		}
		want := http.StatusOK
		if !c.logs {
			want = http.StatusNotFound
		}
		if rec := c.b.do("GET", crmPath(c.in)+"/logs.txt", nil); rec.Code != want {
			t.Errorf("%s: logs.txt %d, want %d", c.name, rec.Code, want)
		} else if !c.logs && strings.Contains(rec.Body.String(), "slow query") {
			t.Errorf("%s: logs.txt shows lines", c.name)
		}
		if rec := c.b.do("GET", crmPath(c.in)+"/logs/stream", nil); rec.Code != want {
			t.Errorf("%s: the stream %d, want %d", c.name, rec.Code, want)
		}
	}
	// A contributor's page made no log read.
	f.g.mu.Lock()
	n := len(f.g.appLogQs)
	f.g.mu.Unlock()
	if n != 4 { // two pages and two downloads
		t.Errorf("%d log reads, want 4", n)
	}
}

func TestAppLogsRenderLines(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	rec := f.dev.do("GET", crmPath(f.devIn)+"?since=15m&q=mail", nil)
	body := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("app page: %d", rec.Code)
	}
	assertOrder(t, body, "Works with", `id="h-logs"`, `id="h-req"`, "MCP tools", "Remove")
	logs := between(body, `id="logs"`, `</section>`)
	f.g.mu.Lock()
	q := f.g.appLogQs[len(f.g.appLogQs)-1]
	f.g.mu.Unlock()
	if q.Get("q") != "mail" || q.Get("since") != "15m0s" {
		t.Errorf("the log read asked %v", q)
	}
	for _, want := range []string{
		`<li class="lv-warn">`, `<span class="lw">Warning</span>`,
		`<li class="lv-error">`, `<span class="lw">Error</span>`,
		"could not send mail to [hidden]", "before restart", "08:55:00",
		`&lt;script&gt;alert(1)&lt;/script&gt; &amp; done`,
		`value="mail"`, `placeholder="Search logs"`, "Download", "Follow", "Pause",
		`aria-current="page">15 min</a>`, ">1 h</a>", ">24 h</a>",
		`data-logs="/installs/` + f.devIn + `/apps/` + hex32("1") + `/logs/stream"`,
		`href="/installs/` + f.devIn + `/apps/` + hex32("1") + `/logs.txt?q=mail&amp;since=15m"`,
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("Logs lacks %s", want)
		}
	}
	for _, gone := range []string{"<script>alert", "crm-7f9c4", "style=", "onclick", "pod"} {
		if strings.Contains(logs, gone) {
			t.Errorf("Logs has %q", gone)
		}
	}
	// The info line has its word, but no tint.
	if !strings.Contains(logs, `<li><time datetime="2026-12-04T08:55:00Z">08:55:00</time><span class="lw">Info</span>`) {
		t.Errorf("the info line: %s", logs)
	}
	// A range the console does not offer is the default.
	f.dev.do("GET", crmPath(f.devIn)+"?since=7d", nil)
	f.g.mu.Lock()
	q = f.g.appLogQs[len(f.g.appLogQs)-1]
	f.g.mu.Unlock()
	if q.Get("since") != "1h0m0s" {
		t.Errorf("since=7d asked %v", q)
	}
	noHiddenWords(t, "the app page with logs", body)
}

// An older gateway (404) has no Logs or no Requests: the section is not
// drawn, with no words about it. Any other failure is a calm line, never
// the gateway's own words.
func TestAppLogsOldGateway(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	f.g.mu.Lock()
	f.g.noAppLogs, f.g.noTraffic = true, true
	f.g.mu.Unlock()
	body := f.dev.do("GET", crmPath(f.devIn), nil).Body.String()
	for _, gone := range []string{`id="h-logs"`, `id="h-req"`, "Requests per minute", "Error responses", "Not known right now", "cannot be read"} {
		if strings.Contains(body, gone) {
			t.Errorf("the page on an older gateway has %q", gone)
		}
	}
	// The status code as a word of its own, not inside a random id.
	if regexp.MustCompile(`\b404\b`).MatchString(body) {
		t.Errorf("the page on an older gateway shows the status 404")
	}
	if !strings.Contains(body, "MCP tools") {
		t.Fatal("the page is not drawn")
	}
	f.g.mu.Lock()
	f.g.noAppLogs, f.g.appLogsStatus = false, http.StatusBadGateway
	f.g.mu.Unlock()
	body = f.dev.do("GET", crmPath(f.devIn), nil).Body.String()
	logs := between(body, `id="logs"`, `</section>`)
	if !strings.Contains(logs, "Not known right now.") || strings.Contains(body, "192.0.2.9") || strings.Contains(body, "cannot be read") {
		t.Errorf("a failed log read: %s", logs)
	}
}

// A removed app has no Logs, Requests or Error responses; one that sets
// up shows its logs and says requests come once it has its address.
func TestAppMonitorByState(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	f.g.changeApp(hex32("1"), func(a *gateway.App) { a.State, a.DataKept = "removed", true })
	body := f.dev.do("GET", crmPath(f.devIn), nil).Body.String()
	for _, gone := range []string{`id="h-logs"`, `id="h-req"`, "Error responses"} {
		if strings.Contains(body, gone) {
			t.Errorf("a removed app's page has %q", gone)
		}
	}
	body = f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("2"), nil).Body.String()
	if !strings.Contains(body, `id="h-logs"`) {
		t.Error("an app that waits on its setup has no Logs")
	}
	if !strings.Contains(flat(visibleText(body)), "No requests yet. They show here once blog has its address.") {
		t.Errorf("Requests while setting up: %s", between(body, `id="requests"`, `</section>`))
	}
	if strings.Contains(body, "Error responses") {
		t.Error("an app with no address counts error responses")
	}
}

func TestAppRequestsCharts(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	body := f.con.do("GET", crmPath(f.conIn), nil).Body.String()
	req := between(body, `id="requests"`, `</section>`)
	text := flat(visibleText(req))
	for _, want := range []string{"Requests", "Requests per minute", "Median response time",
		"Now 18 per minute · peak 34", "Now 95 ms · peak 340 ms"} {
		if !strings.Contains(text, want) {
			t.Errorf("Requests lacks %q: %s", want, text)
		}
	}
	for _, want := range []string{`<table class="sr-only">`, `class="chart-line"`, `class="chart-tick"`,
		`href="/installs/` + f.conIn + `/apps/` + hex32("1") + `?window=1h#requests" aria-current="page">1 h</a>`,
		`href="/installs/` + f.conIn + `/apps/` + hex32("1") + `?window=24h#requests">24 h</a>`} {
		if !strings.Contains(req, want) {
			t.Errorf("Requests lacks %s", want)
		}
	}
	if strings.Contains(req, "style=") {
		t.Error("Requests has a style attribute")
	}
	if strings.Count(req, "<svg") != 2 || strings.Count(req, `<table class="sr-only">`) != 2 {
		t.Errorf("want two charts, each with a table: %s", req)
	}
	// 24 h reads the 24 hour window.
	f.con.do("GET", crmPath(f.conIn)+"?window=24h", nil)
	f.g.mu.Lock()
	wins := strings.Join(f.g.trafficWindows, ",")
	f.g.mu.Unlock()
	if !strings.Contains(wins, "24h") {
		t.Errorf("windows asked: %s", wins)
	}
	// No traffic yet: one sentence, no chart.
	f.g.mu.Lock()
	f.g.traffic = nil
	f.g.mu.Unlock()
	f.e.clock.Advance(readTTL) // past the kept traffic read
	req = between(f.con.do("GET", crmPath(f.conIn), nil).Body.String(), `id="requests"`, `</section>`)
	if !strings.Contains(flat(visibleText(req)), "No requests in this range yet.") || strings.Contains(req, "<svg") {
		t.Errorf("Requests with no traffic: %s", req)
	}
	noHiddenWords(t, "the app page's Requests", body)
}

func TestAppErrorResponses(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	body := f.dev.do("GET", crmPath(f.devIn), nil).Body.String()
	text := flat(visibleText(body))
	if !strings.Contains(text, "Error responses (5xx) · last hour: 3") {
		t.Errorf("no error count: %s", between(body, `id="ap-err"`, `</div>`))
	}
	link := `href="/installs/` + f.devIn + `/apps/` + hex32("1") + `?level=error&amp;since=1h#logs">Show them in the logs</a>`
	if !strings.Contains(body, link) {
		t.Fatalf("no link to the error lines: %s", between(body, `id="ap-err"`, `</div>`))
	}
	// The link: only the error lines of the last hour, with a chip to clear it.
	body = f.dev.do("GET", crmPath(f.devIn)+"?level=error&since=1h", nil).Body.String()
	logs := between(body, `id="logs"`, `</section>`)
	if !strings.Contains(logs, "could not send mail") || strings.Contains(logs, "slow query") || strings.Contains(logs, "server started") {
		t.Errorf("only errors: %s", logs)
	}
	if !strings.Contains(flat(visibleText(logs)), "Only errors Clear") || !strings.Contains(logs, `href="/installs/`+f.devIn+`/apps/`+hex32("1")+`?since=1h#logs">Clear</a>`) {
		t.Errorf("the chip: %s", logs)
	}
	if !strings.Contains(logs, `data-level="error"`) {
		t.Error("the live tail is not told to keep only errors")
	}
	f.g.mu.Lock()
	q := f.g.appLogQs[len(f.g.appLogQs)-1]
	f.g.mu.Unlock()
	if q.Get("tail") != "1000" || q.Get("since") != "1h0m0s" {
		t.Errorf("only errors asked %v", q)
	}
	// A contributor sees the count, not the link.
	if b := f.con.do("GET", crmPath(f.conIn), nil).Body.String(); !strings.Contains(flat(visibleText(b)), "last hour: 3") || strings.Contains(b, "Show them in the logs") {
		t.Error("a contributor's Error responses")
	}
	// None: the count, no link.
	f.g.mu.Lock()
	tr := f.g.traffic[hex32("1")+" 1h"]
	tr.Errors = 0
	f.g.traffic[hex32("1")+" 1h"] = tr
	f.g.mu.Unlock()
	f.e.clock.Advance(readTTL) // past the kept traffic read
	body = f.dev.do("GET", crmPath(f.devIn), nil).Body.String()
	if !strings.Contains(flat(visibleText(body)), "Error responses (5xx) · last hour: 0") || strings.Contains(body, "Show them in the logs") {
		t.Errorf("no errors: %s", between(body, `id="ap-err"`, `</div>`))
	}
}

func TestAppLogsDownload(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	rec := f.dev.do("GET", crmPath(f.devIn)+"/logs.txt?since=24h&q=mail", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("logs.txt: %d %s", rec.Code, rec.Body)
	}
	h := rec.Header()
	if h.Get("Content-Disposition") != `attachment; filename="crm-logs.txt"` || h.Get("Content-Type") != "text/plain; charset=utf-8" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("headers: %v", h)
	}
	want := "2026-12-04T08:10:00Z INFO shutting down (before restart)\n" +
		"2026-12-04T08:55:00Z INFO server started on port 3000\n" +
		"2026-12-04T08:56:00Z WARN slow query took 2s\n" +
		"2026-12-04T08:57:00Z ERROR could not send mail to [hidden]\n" +
		"2026-12-04T08:58:00Z - <script>alert(1)</script> & done\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("logs.txt:\n%s\nwant:\n%s", got, want)
	}
	f.g.mu.Lock()
	q := f.g.appLogQs[len(f.g.appLogQs)-1]
	f.g.mu.Unlock()
	if q.Get("since") != "24h0m0s" || q.Get("q") != "mail" || q.Get("tail") != "1000" {
		t.Errorf("logs.txt asked %v", q)
	}
	// Only errors.
	if b := f.dev.do("GET", crmPath(f.devIn)+"/logs.txt?level=error", nil).Body.String(); b != "2026-12-04T08:57:00Z ERROR could not send mail to [hidden]\n" {
		t.Errorf("only errors: %q", b)
	}
	if rec := f.con.do("GET", crmPath(f.conIn)+"/logs.txt", nil); rec.Code != http.StatusNotFound {
		t.Errorf("a contributor's logs.txt: %d", rec.Code)
	}
	if rec := f.dev.do("GET", "/installs/"+f.devIn+"/apps/"+hex32("9")+"/logs.txt", nil); rec.Code != http.StatusNotFound {
		t.Errorf("a missing app's logs.txt: %d", rec.Code)
	}
}

// sseRecorder is a ResponseWriter a test reads while the handler still
// writes to it.
type sseRecorder struct {
	mu     sync.Mutex
	header http.Header
	code   int
	buf    bytes.Buffer
}

func (r *sseRecorder) Header() http.Header { return r.header }
func (r *sseRecorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.code == 0 {
		r.code = code
	}
}
func (r *sseRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.buf.Write(p)
}
func (r *sseRecorder) Flush() {}
func (r *sseRecorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// openStream starts GET path for b, as a browser's EventSource does (no
// passive header), and returns its writer, a cancel that is the browser
// going away, and a channel closed when the handler returns.
func openStream(b *browser, path string) (*sseRecorder, context.CancelFunc, chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, "GET", testPublicURL+path, nil)
	req.RemoteAddr = b.ip + ":40000"
	req.Header.Set("Accept", "text/event-stream")
	for _, c := range b.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	w := &sseRecorder{header: http.Header{}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.e.h.ServeHTTP(w, req)
	}()
	return w, cancel, done
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestAppLogsStreamProxy(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	f.e.srv.logPing = 20 * time.Millisecond
	ended := make(chan struct{}, 4)
	f.g.mu.Lock()
	f.g.streamEnded = ended
	f.g.streamEvents = []string{
		"event: line\ndata: {\"t\":\"2026-12-04T09:00:01Z\",\"pod\":\"crm-7f9c4-abcde\",\"text\":\"GET /people 200 <b>\",\"level\":\"info\"}\n\n",
		": ping\n\n",
		"event: line\ndata: {\"t\":\"2026-12-04T09:00:02Z\",\"pod\":\"crm-7f9c4-abcde\",\"text\":\"mail failed for [hidden]\",\"level\":\"error\",\"before_restart\":true}\n\n",
		"event: gap\ndata: {\"t\":\"2026-12-04T09:00:03Z\",\"pod\":\"crm-7f9c4-abcde\"}\n\n",
		"event: end\ndata: {}\n\n",
	}
	f.g.mu.Unlock()
	path := crmPath(f.devIn) + "/logs/stream?since=4s"
	w, cancel, done := openStream(f.dev, path)
	defer cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end after the gateway's end")
	}
	out := w.String()
	if ct := w.Header().Get("Content-Type"); ct != "text/event-stream" || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("headers: %v", w.Header())
	}
	for _, want := range []string{
		"event: line\ndata: {\"time\":\"09:00:01\",\"level\":\"info\",\"word\":\"Info\",\"text\":\"GET /people 200 \\u003cb\\u003e\"}\n\n",
		"event: line\ndata: {\"time\":\"09:00:02\",\"level\":\"error\",\"word\":\"Error\",\"text\":\"mail failed for [hidden]\",\"restart\":true}\n\n",
		"event: gap\ndata: {\"time\":\"09:00:03\"}\n\n",
		"event: end\ndata: {}\n\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the stream lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "crm-7f9c4") || strings.Contains(out, "pod") {
		t.Errorf("the stream names a pod: %s", out)
	}
	f.g.mu.Lock()
	var asked string
	for i := len(f.g.paths) - 1; i >= 0; i-- {
		if strings.HasSuffix(f.g.paths[i], "/logs/stream") {
			asked = f.g.paths[i]
			break
		}
	}
	f.g.mu.Unlock()
	if asked != "/api/apps/"+hex32("1")+"/logs/stream" {
		t.Errorf("the gateway was asked %q", asked)
	}

	// A stream that stays open: a heartbeat every logPing, and when the
	// browser goes away the gateway's stream is stopped.
	<-ended
	f.g.mu.Lock()
	f.g.streamEvents, f.g.streamHold = f.g.streamEvents[:1], true
	f.g.mu.Unlock()
	w, cancel, done = openStream(f.dev, path)
	waitFor(t, "a line and a heartbeat", func() bool {
		s := w.String()
		return strings.Contains(s, "event: line") && strings.Contains(s, ": ping\n\n")
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the console kept streaming after the browser went away")
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway's stream was not stopped after the browser went away")
	}

	// Too many live views: one busy event, no error words.
	f.g.mu.Lock()
	f.g.streamStatus = http.StatusTooManyRequests
	f.g.mu.Unlock()
	w, cancel, done = openStream(f.dev, path)
	defer cancel()
	<-done
	if out := w.String(); out != "event: busy\ndata: {}\n\n" || w.code != http.StatusOK {
		t.Errorf("a refused stream: %d %q", w.code, out)
	}
}

// The live tail is not a person's activity: a page left open streaming
// does not keep the session alive, and does not note the last workspace.
func TestAppLogsStreamIsPassive(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	f.g.mu.Lock()
	f.g.streamEvents = []string{"event: end\ndata: {}\n\n"}
	f.g.mu.Unlock()
	path := crmPath(f.devIn) + "/logs/stream"
	for range 13 { // an hour apart, past the 12-hour idle limit
		f.e.clock.Advance(time.Hour)
		f.dev.do("GET", path, nil)
		f.con.do("GET", "/installs/"+f.conIn, nil)
	}
	if f.dev.signedIn() {
		t.Error("streaming logs kept the session alive")
	}
	if !f.con.signedIn() {
		t.Error("page views did not keep the session alive")
	}
	if !passive(httptest.NewRequest("GET", path, nil)) || passive(httptest.NewRequest("POST", path, nil)) || passive(httptest.NewRequest("GET", crmPath(f.devIn)+"/logs.txt", nil)) {
		t.Error("passive: only a GET of the stream is passive without the header")
	}
}

// The 5 second refresh fetches the page again, but never its logs: the
// log list is not a live region, and the live tail keeps it.
func TestAppLogsNotReadByRefresh(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	f.dev.do("GET", crmPath(f.devIn), nil)
	f.g.mu.Lock()
	before := len(f.g.appLogQs)
	f.g.mu.Unlock()
	body := pollPassive(f.dev, crmPath(f.devIn)).Body.String()
	f.g.mu.Lock()
	after := len(f.g.appLogQs)
	f.g.mu.Unlock()
	if after != before {
		t.Errorf("the refresh read the logs: %d reads, was %d", after, before)
	}
	if !strings.Contains(body, `id="ap-req"`) || !strings.Contains(body, `data-live id="ap-req"`) || !strings.Contains(body, `data-live id="ap-err"`) {
		t.Error("Requests and Error responses are not live regions")
	}
	if strings.Contains(between(body, `id="logs"`, `</section>`), "data-live") {
		t.Error("the log list is a live region")
	}
}

// A removed or removing app has no logs to download or stream: both answer
// as for a missing app, and the gateway is never asked for its logs.
func TestAppLogsGoneApp(t *testing.T) {
	for _, state := range []string{"removed", "removing"} {
		f := newAppTeam(t)
		monitorApps(f)
		f.g.mu.Lock()
		f.g.streamEvents = []string{"event: line\ndata: {\"t\":\"2026-12-04T09:00:01Z\",\"text\":\"x\",\"level\":\"info\"}\n\n", "event: end\ndata: {}\n\n"}
		f.g.mu.Unlock()
		f.g.changeApp(hex32("1"), func(a *gateway.App) { a.State = state })
		if rec := f.dev.do("GET", crmPath(f.devIn)+"/logs.txt", nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s app's logs.txt: %d, want 404", state, rec.Code)
		}
		if rec := f.dev.do("GET", crmPath(f.devIn)+"/logs/stream", nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s app's stream: %d, want 404", state, rec.Code)
		}
		f.g.mu.Lock()
		for _, p := range f.g.paths {
			if strings.HasSuffix(p, "/logs") || strings.HasSuffix(p, "/logs/stream") {
				t.Errorf("%s app: the gateway was asked %s", state, p)
			}
		}
		f.g.mu.Unlock()
	}
}

// A live tail ends, with an end event, once the person may no longer read
// it: signed out elsewhere, turned off, or no longer a developer.
func TestAppLogsStreamEndsWhenRightsEnd(t *testing.T) {
	cases := []struct {
		name   string
		revoke func(f *appTeam)
	}{
		{"signed out", func(f *appTeam) {
			if _, err := f.e.store.db.Exec(`DELETE FROM sessions WHERE account_id = ?`, f.devID); err != nil {
				t.Fatal(err)
			}
		}},
		{"turned off", func(f *appTeam) {
			if err := f.e.store.SetDisabled(f.devID, true, f.e.clock.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		{"made a contributor", func(f *appTeam) {
			m, err := f.e.store.MembershipOf(f.devID)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.e.store.SetRole(m.TeamID, f.devID, RoleContributor, f.e.clock.Now().Add(24*time.Hour), f.e.clock.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		{"idle too long", func(f *appTeam) { f.e.clock.Advance(sessionIdle + time.Minute) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAppTeam(t)
			monitorApps(f)
			f.e.srv.logPing = 20 * time.Millisecond
			f.g.mu.Lock()
			f.g.streamEvents = []string{"event: line\ndata: {\"t\":\"2026-12-04T09:00:01Z\",\"text\":\"hello\",\"level\":\"info\"}\n\n"}
			f.g.streamHold = true
			f.g.mu.Unlock()
			w, cancel, done := openStream(f.dev, crmPath(f.devIn)+"/logs/stream")
			defer cancel()
			waitFor(t, "a line and a heartbeat", func() bool {
				s := w.String()
				return strings.Contains(s, "event: line") && strings.Contains(s, ": ping\n\n")
			})
			c.revoke(f)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("the stream kept going after the rights ended")
			}
			if !strings.HasSuffix(w.String(), "event: end\ndata: {}\n\n") {
				t.Errorf("the stream did not send end: %q", w.String())
			}
		})
	}
}

// Requests shows the window's data in and out and the month to date, in
// plain units, to every member who sees the app; a gateway that sends no
// bytes shows neither line.
func TestAppDataInOut(t *testing.T) {
	f := newAppTeam(t)
	monitorApps(f)
	crm := hex32("1")
	f.g.mu.Lock()
	tr := f.g.traffic[crm+" 1h"]
	tr.BytesIn, tr.BytesOut, tr.BytesKnown = 1234567, 56_000_000_000, true
	tr.Month = &gateway.AppTrafficMonth{Since: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), In: 2_500_000_000, Out: 999}
	f.g.traffic[crm+" 1h"] = tr
	f.g.mu.Unlock()
	for _, c := range []struct {
		name string
		b    *browser
		in   string
	}{{"admin", f.admin, f.adminIn}, {"developer", f.dev, f.devIn}, {"contributor", f.con, f.conIn}} {
		body := c.b.do("GET", crmPath(c.in), nil).Body.String()
		req := flat(visibleText(between(body, `id="requests"`, `</section>`)))
		for _, want := range []string{"Data in 1.2 MB · Data out 56 GB · the last hour", "This month: 2.5 GB in, 999 B out (since Dec 1)"} {
			if !strings.Contains(req, want) {
				t.Errorf("%s: Requests lacks %q: %s", c.name, want, req)
			}
		}
		noHiddenWords(t, "the app page's data lines", body)
	}
	// None yet: 0 B, and a month of nothing.
	f.g.mu.Lock()
	tr.BytesIn, tr.BytesOut, tr.Month, tr.MonthKnown = 0, 0, nil, true
	f.g.traffic[crm+" 1h"] = tr
	f.g.mu.Unlock()
	f.e.clock.Advance(readTTL)
	req := flat(visibleText(between(f.con.do("GET", crmPath(f.conIn), nil).Body.String(), `id="requests"`, `</section>`)))
	if !strings.Contains(req, "Data in 0 B · Data out 0 B") || !strings.Contains(req, "This month: 0 B in, 0 B out") || strings.Contains(req, "since") {
		t.Errorf("no bytes yet: %s", req)
	}
	// The month could not be read: no month line, never a false 0.
	f.g.mu.Lock()
	tr.MonthKnown = false
	f.g.traffic[crm+" 1h"] = tr
	f.g.mu.Unlock()
	f.e.clock.Advance(readTTL)
	req = flat(visibleText(between(f.con.do("GET", crmPath(f.conIn), nil).Body.String(), `id="requests"`, `</section>`)))
	if !strings.Contains(req, "Data in 0 B") || strings.Contains(req, "This month") {
		t.Errorf("a month not read: %s", req)
	}
	// An older gateway: no bytes fields, no lines.
	f.g.mu.Lock()
	tr.BytesKnown = false
	f.g.traffic[crm+" 1h"] = tr
	f.g.mu.Unlock()
	f.e.clock.Advance(readTTL)
	req = flat(visibleText(between(f.con.do("GET", crmPath(f.conIn), nil).Body.String(), `id="requests"`, `</section>`)))
	if strings.Contains(req, "Data in") || strings.Contains(req, "This month") {
		t.Errorf("an older gateway: %s", req)
	}
}

func TestPlainBytes(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0 B", 999: "999 B", 1000: "1.0 KB", 1234: "1.2 KB", 9_949: "9.9 KB", 9_960: "10 KB",
		999_499: "999 KB", 999_600: "1.0 MB", 56_000_000_000: "56 GB", 3_200_000_000_000: "3.2 TB",
		4_000_000_000_000_000: "4000 TB", -5: "0 B",
	} {
		if got := plainBytes(n); got != want {
			t.Errorf("plainBytes(%d) = %q, want %q", n, got, want)
		}
	}
}
