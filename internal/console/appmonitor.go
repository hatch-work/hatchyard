package console

// Logs, Requests and Error responses on the app page (spec 4a): what a
// member sees of a running app, in professional terms.
//
// Logs are the app's own output, scrubbed by the gateway ("[hidden]"),
// for members who may manage the app (admins and developers, canDeploy)
// only: a log can hold customer data. Everyone else gets neither the
// section nor its endpoints, which answer as for a missing app. The page
// draws the last lines without a script; console.js then follows new
// lines through /logs/stream, which proxies the gateway's stream. Pod
// names are never shown.
//
// Requests and Error responses come from the gateway's traffic read, for
// every member who can see the app. An older gateway answers 404 for
// either read; then that section is not drawn at all.

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// appLogPing is how often the live log tail sends the browser a heartbeat:
// the gateway's own pings stop at the console's client.
const appLogPing = 15 * time.Second

// appLogsShown is how many lines the page draws.
const appLogsShown = 200

// logRanges are Logs' ranges: the since parameter, its label and how far
// back it reads. The first that is not asked for is the default, 1 h.
var logRanges = []struct {
	Key, Label string
	Back       time.Duration
}{{"15m", "15 min", 15 * time.Minute}, {"1h", "1 h", time.Hour}, {"24h", "24 h", 24 * time.Hour}}

// trafficWindows are Requests' ranges: the gateway's windows, and how a
// point's time is labelled on the x-axis (7d, a point an hour, by day).
// A gateway older than v0.3.8 refuses 7d; the range then reads as not
// known.
var trafficWindows = []struct{ Key, Label, Words, Tick string }{
	{"1h", "1 h", "the last hour", "15:04"},
	{"24h", "24 h", "the last 24 hours", "15:04"},
	{"7d", "7 d", "the last 7 days", "Jan 2"},
}

// monitorQuery is what the app page's address asks of Logs and Requests,
// each field valid or "" when not asked: since (a logRanges key), q (the
// log search), level ("error": only error lines) and window (a
// trafficWindows key). Links carry exactly what was asked.
type monitorQuery struct {
	Since, Q, Level, Window string
}

func monitorQueryOf(r *http.Request) monitorQuery {
	v := r.URL.Query()
	var m monitorQuery
	for _, x := range logRanges {
		if v.Get("since") == x.Key {
			m.Since = x.Key
		}
	}
	m.Q = strings.TrimSpace(v.Get("q"))
	for len(m.Q) > gateway.MaxLogQuery {
		_, n := utf8.DecodeLastRuneInString(m.Q)
		m.Q = m.Q[:len(m.Q)-n]
	}
	if v.Get("level") == "error" {
		m.Level = "error"
	}
	for _, x := range trafficWindows {
		if v.Get("window") == x.Key {
			m.Window = x.Key
		}
	}
	return m
}

// back is how far back Logs reads, and sinceKey its range.
func (m monitorQuery) back() time.Duration {
	for _, x := range logRanges {
		if x.Key == m.sinceKey() {
			return x.Back
		}
	}
	return time.Hour
}

func (m monitorQuery) sinceKey() string { return cmp.Or(m.Since, "1h") }
func (m monitorQuery) window() string   { return cmp.Or(m.Window, "1h") }

// href is base with m's parameters and the fragment frag.
func (m monitorQuery) href(base, frag string) string {
	v := url.Values{}
	for k, x := range map[string]string{"since": m.Since, "q": m.Q, "level": m.Level, "window": m.Window} {
		if x != "" {
			v.Set(k, x)
		}
	}
	if enc := v.Encode(); enc != "" {
		base += "?" + enc
	}
	return base + frag
}

// rangeLink is one range of a toggle: a GET link, the current one marked.
type rangeLink struct {
	Label, Href string
	Current     bool
}

// logsBox is Logs.
type logsBox struct {
	// Read says the lines were read; Skipped that they were not asked
	// for (the 5 second refresh, which never swaps the list).
	Read, Skipped bool
	Lines         []appLogRow
	Empty         string
	// Q and Level are the search and the level kept; Since the range;
	// Window is Requests' range as asked, which the search form keeps.
	Q, Level, Since, Window string
	// Action is the page (the search form's address); Ranges the range
	// links; ClearHref drops "Only errors".
	Action    string
	Ranges    []rangeLink
	ClearHref string
	// DownloadHref is logs.txt for the same range and search; StreamURL
	// the live tail.
	DownloadHref, StreamURL string
}

// appLogRow is one log line as drawn: its time (ISO and shown), the level's
// class and word, the text, and whether it is from before a restart.
type appLogRow struct {
	ISO, Time, Class, Word, Text string
	Restart                      bool
}

// levelWord is a log level in words, and the class that tints error and
// warning lines; the word is always shown with the tint.
func levelWord(level string) (word, class string) {
	switch level {
	case "error":
		return "Error", "lv-error"
	case "warn":
		return "Warning", "lv-warn"
	case "info":
		return "Info", ""
	case "debug":
		return "Debug", ""
	}
	return "", ""
}

func appLogRowOf(l gateway.AppLogLine, now time.Time) appLogRow {
	word, class := levelWord(l.Level)
	return appLogRow{ISO: l.T.UTC().Format(time.RFC3339), Time: callTime(l.T, now), Class: class, Word: word, Text: l.Text, Restart: l.BeforeRestart}
}

// onlyLevel keeps the lines of level ("" keeps all), at most the last n.
func onlyLevel(lines []gateway.AppLogLine, level string, n int) []gateway.AppLogLine {
	if level != "" {
		var kept []gateway.AppLogLine
		for _, l := range lines {
			if l.Level == level {
				kept = append(kept, l)
			}
		}
		lines = kept
	}
	return lines[max(0, len(lines)-n):]
}

// logQuery is the gateway read for m: with only errors, the most lines,
// so the last 200 error lines are among them.
func (m monitorQuery) logQuery() gateway.AppLogQuery {
	q := gateway.AppLogQuery{Since: m.back(), Q: m.Q}
	if m.Level != "" {
		q.Tail = gateway.MaxLogTail
	}
	return q
}

// logsBoxOf is Logs for app a from the page's log read: nil when the
// gateway has no log route (404).
func (s *Server) logsBoxOf(base string, a gateway.App, m monitorQuery, logs gateway.AppLogs, err error, skipped bool) *logsBox {
	if err != nil && client.StatusCode(err) == http.StatusNotFound {
		return nil
	}
	page := base + "/apps/" + a.ID
	b := &logsBox{Skipped: skipped, Q: m.Q, Level: m.Level, Since: m.sinceKey(), Window: m.Window, Action: page,
		StreamURL: page + "/logs/stream"}
	for _, x := range logRanges {
		mm := m
		mm.Since = x.Key
		b.Ranges = append(b.Ranges, rangeLink{Label: x.Label, Href: mm.href(page, "#logs"), Current: x.Key == m.sinceKey()})
	}
	if m.Level != "" {
		mm := m
		mm.Level = ""
		b.ClearHref = mm.href(page, "#logs")
	}
	dl := m
	dl.Window = ""
	b.DownloadHref = dl.href(page+"/logs.txt", "")
	if skipped || err != nil {
		return b
	}
	b.Read = true
	now := s.now()
	for _, l := range onlyLevel(logs.Lines, m.Level, appLogsShown) {
		b.Lines = append(b.Lines, appLogRowOf(l, now))
	}
	switch {
	case len(b.Lines) > 0:
	case m.Q != "" || m.Level != "":
		b.Empty = "No lines match in this range."
	default:
		b.Empty = "No lines in this range yet."
	}
	return b
}

// requestsBox is Requests and Error responses.
type requestsBox struct {
	Windows []rangeLink
	// Read says the traffic was read; Empty is the sentence drawn
	// instead of the charts.
	Read  bool
	Empty string
	// The two charts and their figure lines.
	RPMLine, P50Line   string
	RPMChart, P50Chart template.HTML
	// Errors is Error responses, nil when the last hour was not read or
	// the app is not running.
	Errors *errorsLine
	// Data is the window's data in and out, nil when the gateway sends no
	// bytes (an older gateway); Month the month to date, "" when the
	// gateway sends neither bytes nor a month.
	Data  *dataLine
	Month string
}

// dataLine is "Data in <bytes> · Data out <bytes> · <the window>".
type dataLine struct {
	Figures []dataFigure
	Words   string
}

// dataFigure is one of dataLine's figures: its label and the bytes.
type dataFigure struct{ Label, Value string }

// The words of Requests' data lines.
const (
	dataInLabel  = "Data in"
	dataOutLabel = "Data out"
	monthLabel   = "This month"
)

// monthLine is "This month: 2.5 GB in, 999 B out (since Dec 1)"; with
// no month held though it was read (nothing this month), "This month:
// 0 B in, 0 B out".
func monthLine(m *gateway.AppTrafficMonth) string {
	if m == nil {
		return monthLabel + ": " + plainBytes(0) + " in, " + plainBytes(0) + " out"
	}
	return monthLabel + ": " + plainBytes(m.In) + " in, " + plainBytes(m.Out) + " out (since " + m.Since.UTC().Format("Jan 2") + ")"
}

// errorsLine is "Error responses (5xx) · last hour: <N>", with Href to the
// error lines in Logs for members who may read them.
type errorsLine struct {
	N    int64
	Href string
}

// rateWord is a number of requests or milliseconds as shown: whole from
// 10 up, else with one decimal when it has one.
func rateWord(v float64) string {
	if v >= 10 || v == math.Trunc(v) {
		return fmt.Sprintf("%.0f", math.Round(v))
	}
	return num(math.Round(v*10) / 10)
}

// requestsBoxOf is Requests for app a from the traffic read of m's window
// (tr, err) and of the last hour (hour, errH: the same read when the
// window is 1 h). nil when the gateway has no traffic route (404).
func (s *Server) requestsBoxOf(base string, a gateway.App, t appTile, m monitorQuery, tr gateway.AppTraffic, err error,
	hour gateway.AppTraffic, errH error, canLogs bool) *requestsBox {
	if (err != nil && client.StatusCode(err) == http.StatusNotFound) || (errH != nil && client.StatusCode(errH) == http.StatusNotFound) {
		return nil
	}
	page := base + "/apps/" + a.ID
	b := &requestsBox{}
	words, tick := trafficWindows[0].Words, trafficWindows[0].Tick
	for _, x := range trafficWindows {
		mm := m
		mm.Window = x.Key
		b.Windows = append(b.Windows, rangeLink{Label: x.Label, Href: mm.href(page, "#requests"), Current: x.Key == m.window()})
		if x.Key == m.window() {
			words, tick = x.Words, x.Tick
		}
	}
	// An app that is not running has no address, so no responses: no
	// count to show.
	if errH == nil && t.State == shownRunning {
		b.Errors = &errorsLine{N: hour.Errors}
		if canLogs && hour.Errors > 0 {
			mm := m
			mm.Since, mm.Level = "1h", "error"
			b.Errors.Href = mm.href(page, "#logs")
		}
	}
	if err != nil {
		return b
	}
	b.Read = true
	if tr.BytesKnown {
		b.Data = &dataLine{Figures: []dataFigure{{dataInLabel, plainBytes(tr.BytesIn)}, {dataOutLabel, plainBytes(tr.BytesOut)}}, Words: words}
	}
	// A month that could not be read shows nothing, never a false 0.
	if tr.Month != nil || (tr.BytesKnown && tr.MonthKnown) {
		b.Month = monthLine(tr.Month)
	}
	peak, peakP50 := 0.0, 0.0
	for _, p := range tr.Series {
		peak, peakP50 = max(peak, p.RPM), max(peakP50, p.P50ms)
	}
	if tr.Since.IsZero() || len(tr.Series) == 0 || peak == 0 {
		b.Empty = "No requests in this range yet."
		switch {
		case t.State == shownStopped:
			b.Empty = "No requests while " + t.Name + " is stopped."
		case t.State != shownRunning || len(appHosts(a)) == 0:
			b.Empty = "No requests yet. They show here once " + t.Name + " has its address."
		}
		return b
	}
	last := tr.Series[len(tr.Series)-1]
	b.RPMLine = "Now " + rateWord(last.RPM) + " per minute · peak " + rateWord(peak)
	b.P50Line = "Now " + rateWord(last.P50ms) + " ms · peak " + rateWord(peakP50) + " ms"
	rpm := make([]seriesPoint, len(tr.Series))
	p50 := make([]seriesPoint, len(tr.Series))
	for i, p := range tr.Series {
		at := p.T.UTC().Format(tick)
		rpm[i] = seriesPoint{Label: at, V: p.RPM}
		p50[i] = seriesPoint{Label: at, V: p.P50ms}
	}
	b.RPMChart = drawSeries(seriesSpec{Axis: "Per minute", Caption: "Requests per minute, " + words + " (UTC)", Col: "Requests per minute",
		Says: "Requests per minute over " + words, Unit: " per minute"}, rpm, lineNarrow)
	b.P50Chart = drawSeries(seriesSpec{Axis: "ms", Caption: "Median response time in ms, " + words + " (UTC)", Col: "Median response time (ms)",
		Says: "Median response time over " + words, Unit: " ms"}, p50, lineNarrow)
	return b
}

// --- the endpoints ---

// logsAllowed checks that the member may read logs, else answers as for a
// missing app: a contributor learns nothing about the app's logs.
func (s *Server) logsAllowed(w http.ResponseWriter, r *http.Request) bool {
	if !s.canDeploy(r) || !isInstallID(r.PathValue("app")) {
		s.appNotFound(w)
		return false
	}
	return true
}

// safeFileName keeps the letters, digits and dashes of an app's name for
// a download's file name.
func safeFileName(name string) string {
	out := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return -1
	}, name)
	return cmp.Or(out, "app")
}

// appLogsText is Download: the lines of the range and search as plain
// text. A gateway from v0.3.8 sends up to 10000 lines as text, which go
// through to the browser as they come, without the pod names; one that is
// older refuses that (400) and the lines come from its JSON tail of at most
// 1000. A 404 means the app is gone. Only errors needs each line's level,
// which only the JSON tail has.
func (s *Server) appLogsText(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.logsAllowed(w, r) {
		return
	}
	c, a, ok := s.loadApp(w, r, in)
	if !ok {
		return
	}
	if appGone(a.State) {
		s.appNotFound(w)
		return
	}
	m := monitorQueryOf(r)
	if m.Level == "" {
		// Up to 10000 lines take longer than one gateway read: the
		// download has its own deadline, which covers reading the body.
		dctx, dcancel := context.WithTimeout(r.Context(), logsDownloadTimeout)
		defer dcancel()
		q := m.logQuery()
		q.Tail = gateway.MaxLogDownloadTail
		body, truncated, err := c.AppLogsDownload(dctx, a.ID, q)
		switch client.StatusCode(err) {
		case http.StatusBadRequest:
			// An older gateway: the JSON tail below.
		case http.StatusNotFound:
			s.appNotFound(w)
			return
		default:
			if err != nil {
				s.reachNoteOf(r, in, err) // logs the problem; the page stays calm
				s.message(w, http.StatusBadGateway, "The logs cannot be downloaded right now", "Try again in a moment.")
				return
			}
			defer body.Close()
			logsTextHeaders(w, a)
			if truncated {
				w.Header().Set("X-Log-Truncated", "1")
			}
			w.WriteHeader(http.StatusOK)
			copyWithoutPods(w, body)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	defer cancel()
	q := m.logQuery()
	q.Tail = gateway.MaxLogTail
	logs, err := c.AppLogs(ctx, a.ID, q)
	if client.StatusCode(err) == http.StatusNotFound {
		s.message(w, http.StatusNotFound, "Logs are not available here yet", "This workspace does not offer app logs yet. They come with its next update.")
		return
	}
	if err != nil {
		s.reachNoteOf(r, in, err) // logs the problem; the page stays calm
		s.message(w, http.StatusBadGateway, "The logs cannot be downloaded right now", "Try again in a moment.")
		return
	}
	var buf strings.Builder
	for _, l := range onlyLevel(logs.Lines, m.Level, len(logs.Lines)) {
		level := strings.ToUpper(l.Level)
		if level == "" {
			level = "-"
		}
		buf.WriteString(l.T.UTC().Format(time.RFC3339) + " " + level + " " + l.Text)
		if l.BeforeRestart {
			buf.WriteString(" (before restart)")
		}
		buf.WriteByte('\n')
	}
	logsTextHeaders(w, a)
	w.Write([]byte(buf.String()))
}

// logsTextHeaders are logs.txt's headers: a plain text download, never
// sniffed or kept.
func logsTextHeaders(w http.ResponseWriter, a gateway.App) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Content-Disposition", `attachment; filename="`+safeFileName(a.Name)+`-logs.txt"`)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
}

// copyWithoutPods copies the gateway's download, one line each as "<time>
// <pod> <text>", to w as "<time> <text>": pod names are never shown. It
// streams: a line longer than its buffer goes through in parts, and only a
// line's first part has a pod name to drop. A read that fails part way
// ends the download with one plain line that says so (cutShortLine); the
// status is already sent.
func copyWithoutPods(w io.Writer, body io.Reader) {
	br := bufio.NewReaderSize(body, 64<<10)
	start := true
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			out := chunk
			if start {
				out = dropPod(chunk)
			}
			if _, werr := w.Write(out); werr != nil {
				return
			}
			start = chunk[len(chunk)-1] == '\n'
		}
		switch {
		case err == nil, err == bufio.ErrBufferFull:
		case err == io.EOF:
			return
		default:
			if !start {
				io.WriteString(w, "\n")
			}
			io.WriteString(w, cutShortLine)
			return
		}
	}
}

// cutShortLine ends a download whose read failed part way.
const cutShortLine = "(The download was cut short. Try again.)\n"

// logsDownloadTimeout is how long logs.txt may take on a v0.3.8 gateway,
// reading the lines included.
const logsDownloadTimeout = 60 * time.Second

// dropPod takes the second field, the pod, out of "<time> <pod> <text>".
// A line without both spaces is kept as it is.
func dropPod(line []byte) []byte {
	i := bytes.IndexByte(line, ' ')
	if i < 0 {
		return line
	}
	j := bytes.IndexByte(line[i+1:], ' ')
	if j < 0 {
		return line
	}
	return append(line[:i:i], line[i+1+j:]...)
}

// streamStillAllowed checks again, on each heartbeat of a live tail, what
// the request was let in on, without touching the session: the session is
// still there and within its idle and total limits, the account is on, and
// it is still a member of the install's team, not past its end date, who
// may deploy.
func (s *Server) streamStillAllowed(r *http.Request, in *Install) bool {
	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false
	}
	se, err := s.store.SessionByHash(hashToken(c.Value))
	if err != nil {
		return false
	}
	now := s.now()
	if now.Sub(se.LastSeenAt) > sessionIdle || now.Sub(se.CreatedAt) > sessionMax {
		return false
	}
	acct, err := s.store.AccountByID(se.AccountID)
	if err != nil || acct.Disabled {
		return false
	}
	m, err := s.store.MembershipOf(acct.ID)
	if err != nil || m.TeamID != in.TeamID || m.Expired(now) {
		return false
	}
	return m.Role == RoleAdmin || m.Role == RoleDeveloper
}

// logEvent is a line or a gap as the live tail sends it to the browser:
// the time as shown, the level and its word, the text. Never the pod.
type logEvent struct {
	Time    string `json:"time"`
	Level   string `json:"level"`
	Word    string `json:"word"`
	Text    string `json:"text"`
	Restart bool   `json:"restart,omitempty"`
}

type gapEvent struct {
	Time string `json:"time"`
}

// maxStreamSince is how far back a live tail may start: the page drew
// the lines before it.
const maxStreamSince = 5 * time.Minute

// appLogStream is the live tail: Server-Sent Events of "line", "gap" and
// "end", from the gateway's stream, and a ": ping" every logPing. It is
// passive (passive): it never moves the session's idle timeout. When the
// browser goes away the gateway's stream is stopped. A gateway at its
// limit of live views gets one "busy" event.
func (s *Server) appLogStream(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.logsAllowed(w, r) {
		return
	}
	c, a, ok := s.loadApp(w, r, in)
	if !ok {
		return
	}
	if appGone(a.State) {
		s.appNotFound(w)
		return
	}
	var since time.Duration
	if d, err := time.ParseDuration(r.URL.Query().Get("since")); err == nil && d >= time.Second {
		since = min(d, maxStreamSince)
	}
	ctx := r.Context()
	events, stop, err := c.StreamAppLogs(ctx, a.ID, cmp.Or(since, time.Second))
	h := w.Header()
	rc := http.NewResponseController(w)
	start := func() {
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-store")
		h.Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
	}
	send := func(event string, v any) bool {
		data, _ := json.Marshal(v)
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	switch code := client.StatusCode(err); {
	case err == nil:
	case code == http.StatusNotFound:
		s.appNotFound(w)
		return
	case code == http.StatusTooManyRequests:
		start()
		send("busy", struct{}{})
		return
	default:
		s.reachNoteOf(r, in, err)
		start()
		send("end", struct{}{})
		return
	}
	defer stop()
	// The stream outlives the server's write timeout.
	_ = rc.SetWriteDeadline(time.Time{})
	start()
	if rc.Flush() != nil {
		return
	}
	ping := time.NewTicker(s.logPing)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
			if !s.streamStillAllowed(r, in) {
				send("end", struct{}{})
				return
			}
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				return
			}
		case ev, open := <-events:
			if !open {
				send("end", struct{}{})
				return
			}
			now := s.now()
			switch ev.Kind {
			case client.LogEventLine:
				row := appLogRowOf(ev.Line, now)
				level := ev.Line.Level
				if row.Word == "" {
					level = "" // only the levels the page knows
				}
				if !send("line", logEvent{Time: row.Time, Level: level, Word: row.Word, Text: row.Text, Restart: row.Restart}) {
					return
				}
			case client.LogEventGap:
				if !send("gap", gapEvent{Time: callTime(ev.Gap.T, now)}) {
					return
				}
			case client.LogEventEnd:
				send("end", struct{}{})
				return
			}
		}
	}
}
