package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// bytesAt is one service's counters with its bytes in and out, from a
// Traefik that names no process.
func bytesAt(svc string, requests, in, out float64) TraefikRead {
	return TraefikRead{Services: TraefikMetrics{svc: {Visits: requests, Requests: requests, BytesIn: in, BytesOut: out, Bytes: true}}}
}

// procAt is bytesAt from the Traefik process that started at started.
func procAt(started time.Time, svc string, requests, in float64) TraefikRead {
	r := bytesAt(svc, requests, in, 0)
	r.Process, r.Started = processKey(float64(started.Unix())), started
	return r
}

// countWith makes the harness's sleeper read Traefik through read, the
// way serve wires it.
func (h *sleepHarness) countWith(read MetricsReader) {
	h.g.sleep.mu.Lock()
	h.g.sleep.opts.Requests = h.g.CountingRequests(read)
	h.g.sleep.mu.Unlock()
}

// tick moves the clock a minute and runs the sleeper's tick.
func (h *sleepHarness) tick() {
	h.clock.add(time.Minute)
	h.g.SleepTick(context.Background())
}

// month is what the store holds for the app from day from on.
func (h *sleepHarness) month(t *testing.T, app, from string) store.AppTrafficSum {
	t.Helper()
	m, err := h.g.store.AppTrafficMonth(context.Background(), app, from)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Traefik v3's byte counters are summed per service over every series,
// as the request counters are; without them the bytes stay 0. The
// process's start time names the process.
func TestParseTraefikBytes(t *testing.T) {
	body := `# HELP process_start_time_seconds Start time of the process since unix epoch in seconds.
# TYPE process_start_time_seconds gauge
process_start_time_seconds 1.7651e+09
traefik_service_requests_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 40
traefik_service_requests_bytes_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 4000
traefik_service_requests_bytes_total{code="502",method="POST",protocol="http",service="app-chat-chat-8080@kubernetes"} 500
traefik_service_responses_bytes_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 90000
traefik_service_responses_bytes_total{code="502",method="POST",protocol="http",service="app-chat-chat-8080@kubernetes"} 1000
traefik_service_responses_bytes_total{code="200",method="GET",protocol="http",service="other-80@kubernetes"} 7
`
	m, err := ParseTraefikMetrics(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	s := m.Services["app-chat-chat-8080"]
	if s == nil || s.Requests != 40 || s.BytesIn != 4500 || s.BytesOut != 91000 || !s.Bytes {
		t.Fatalf("parsed %+v", s)
	}
	if o := m.Services["other-80"]; o == nil || o.BytesOut != 7 || o.Requests != 0 {
		t.Fatalf("other %+v", o)
	}
	if m.Process != "1765100000" || !m.Started.Equal(time.Unix(1765100000, 0)) || m.Capped {
		t.Fatalf("process %q %v capped %v", m.Process, m.Started, m.Capped)
	}
	// An older Traefik: no byte counters and no process, nothing else changes.
	m, err = ParseTraefikMetrics(strings.NewReader(`traefik_service_requests_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 40
`))
	if s := m.Services["app-chat-chat-8080"]; err != nil || s.Requests != 40 || s.BytesIn != 0 || s.BytesOut != 0 || s.Bytes || m.Process != "" {
		t.Fatalf("without bytes: %+v %v", s, err)
	}
}

// A read holds at most model.TrafficMaxServices services. Families come
// sorted by name, as Prometheus writes them: past the cap, the services
// already held still get every family, the request counters included, so
// the read stands for sleep; it is marked capped.
func TestParseTraefikServiceCap(t *testing.T) {
	n := model.TrafficMaxServices + 5
	var b strings.Builder
	labels := func(i int) string {
		return fmt.Sprintf(`code="200",method="GET",protocol="http",service="s%d@kubernetes"`, i)
	}
	for i := range n {
		for _, le := range []string{"0.1", "0.3", "1.2", "5", "+Inf"} {
			fmt.Fprintf(&b, "traefik_service_request_duration_seconds_bucket{%s,le=%q} 3\n", labels(i), le)
		}
	}
	for i := range n {
		fmt.Fprintf(&b, "traefik_service_requests_bytes_total{%s} 100\n", labels(i))
	}
	for i := range n {
		fmt.Fprintf(&b, "traefik_service_requests_total{%s} 3\n", labels(i))
	}
	for i := range n {
		fmt.Fprintf(&b, "traefik_service_responses_bytes_total{%s} 900\n", labels(i))
	}
	m, err := ParseTraefikMetrics(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Services) != model.TrafficMaxServices || !m.Capped {
		t.Fatalf("%d services read, capped %v", len(m.Services), m.Capped)
	}
	last := m.Services[fmt.Sprintf("s%d", model.TrafficMaxServices-1)]
	if last == nil || last.Requests != 3 || last.BytesIn != 100 || last.BytesOut != 900 || len(last.Buckets) != 5 {
		t.Fatalf("the last service held: %+v", last)
	}
	if m.Services[fmt.Sprintf("s%d", model.TrafficMaxServices)] != nil {
		t.Fatal("a service past the cap was read")
	}
}

// Bytes are deltas like requests: a reset counts the new value, a minute
// with bytes but no finished request still counts its bytes, and the
// window and each step carry their sums.
func TestTrafficBytesDeltas(t *testing.T) {
	g := &Gateway{}
	t0 := time.Date(2026, 12, 9, 10, 0, 30, 0, time.UTC)
	g.recordTraffic(t0, bytesAt("svc", 10, 1000, 5000))
	g.recordTraffic(t0.Add(time.Minute), bytesAt("svc", 20, 3000, 9000))
	// Traefik restarts: everything is new.
	g.recordTraffic(t0.Add(2*time.Minute), bytesAt("svc", 1, 100, 400))
	// A long download: bytes moved, no request finished.
	g.recordTraffic(t0.Add(3*time.Minute), bytesAt("svc", 1, 150, 10400))
	if n := len(g.traffic.points["svc"]); n != 3 {
		t.Fatalf("%d points kept", n)
	}
	now := t0.Add(3*time.Minute + 10*time.Second)
	out := g.trafficFor([]string{"svc"}, time.Hour, time.Minute, now)
	if !out.BytesKnown || out.BytesIn != 2000+100+50 || out.BytesOut != 4000+400+10000 {
		t.Fatalf("totals: %+v", out)
	}
	if len(out.Series) != 4 {
		t.Fatalf("series %+v", out.Series)
	}
	for i, want := range [][2]int64{{0, 0}, {2000, 4000}, {100, 400}, {50, 10000}} {
		if p := out.Series[i]; p.BytesIn != want[0] || p.BytesOut != want[1] {
			t.Errorf("step %d: %+v, want %v", i, p, want)
		}
	}
	if p := out.Series[3]; p.RPM != 0 {
		t.Errorf("a step with no finished request: %+v", p)
	}
	// The 7d window reads the hourly sums.
	week := g.trafficFor([]string{"svc"}, 7*24*time.Hour, time.Hour, now)
	if week.BytesIn != 2150 || week.BytesOut != 14400 {
		t.Fatalf("7d: %+v", week)
	}
	// Byte counters seen in the last read only.
	g.recordTraffic(t0.Add(4*time.Minute), metricsAt("svc", 2, 0, nil))
	if out := g.trafficFor([]string{"svc"}, time.Hour, time.Minute, now); out.BytesKnown {
		t.Fatal("bytes known after a read without them")
	}
}

// A capped read counts nothing and leaves the baseline: the next whole
// read counts all the growth since.
func TestTrafficCappedRead(t *testing.T) {
	g := &Gateway{}
	t0 := time.Date(2026, 12, 9, 10, 0, 30, 0, time.UTC)
	g.recordTraffic(t0, bytesAt("svc", 100, 1000, 0))
	capped := bytesAt("svc", 150, 1500, 0)
	capped.Capped = true
	if moved := g.recordTraffic(t0.Add(time.Minute), capped); len(moved) != 0 || len(g.traffic.points["svc"]) != 0 {
		t.Fatalf("a capped read counted %+v", moved)
	}
	moved := g.recordTraffic(t0.Add(2*time.Minute), bytesAt("svc", 170, 1700, 0))
	if p := moved["svc"]; p.requests != 70 || p.bytesIn != 700 {
		t.Fatalf("after the capped read: %+v", p)
	}
}

// Reads that land on different Traefik processes keep a baseline each:
// each one's growth is counted once, never a swap as a reset.
func TestTrafficPerProcess(t *testing.T) {
	g := &Gateway{}
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	a, b := t0.Add(-48*time.Hour), t0.Add(-24*time.Hour)
	var in, reqs float64
	rec := func(i int, r TraefikRead) {
		for _, p := range g.recordTraffic(t0.Add(time.Duration(i)*time.Minute), r) {
			in += p.bytesIn
			reqs += p.requests
		}
	}
	rec(0, procAt(a, "svc", 1000, 2e12)) // A: a baseline
	rec(1, procAt(b, "svc", 50, 5e11))   // B, seen first: a baseline
	rec(2, procAt(a, "svc", 1100, 2e12+100))
	rec(3, procAt(b, "svc", 80, 5e11+30))
	rec(4, procAt(a, "svc", 1110, 2e12+110))
	rec(5, procAt(b, "svc", 80, 5e11+30))
	if reqs != 100+30+10 || in != 100+30+10 {
		t.Fatalf("counted %v requests, %v bytes", reqs, in)
	}
	if out := g.trafficFor([]string{"svc"}, time.Hour, time.Minute, t0.Add(5*time.Minute)); out.BytesIn != 140 || out.Errors != 0 {
		t.Fatalf("window %+v", out)
	}
}

// A process that started after the gateway began counting is all new; one
// not seen for an hour of reads is forgotten, and when it comes back it
// is a baseline only.
func TestTrafficNewAndForgottenProcesses(t *testing.T) {
	g := &Gateway{}
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	old, fresh := t0.Add(-time.Hour), t0.Add(30*time.Second)
	g.recordTraffic(t0, procAt(old, "svc", 1000, 1000))
	if p := g.recordTraffic(t0.Add(time.Minute), procAt(fresh, "svc", 7, 70))["svc"]; p.bytesIn != 70 || p.requests != 7 {
		t.Fatalf("a process started since: %+v", p)
	}
	// An hour of reads from the new process only.
	for i := range trafficBaseReads + 1 {
		g.recordTraffic(t0.Add(time.Duration(i+2)*time.Minute), procAt(fresh, "svc", 7, 70))
	}
	if _, ok := g.traffic.bases[processKey(float64(old.Unix()))]; ok {
		t.Fatal("the old process is still held")
	}
	if moved := g.recordTraffic(t0.Add(2*time.Hour), procAt(old, "svc", 2000, 2000)); len(moved) != 0 {
		t.Fatalf("a forgotten process counted %+v", moved)
	}
}

// Each minute's bytes are kept per app and UTC day in the store, so the
// month survives a restart; a service of no app is not kept.
func TestTrafficMonthSurvivesRestart(t *testing.T) {
	h := newSleepHarness(t)
	ctx := context.Background()
	in, out, reqs := 0.0, 0.0, 0.0
	h.countWith(func(context.Context) (TraefikRead, error) {
		return TraefikRead{Services: TraefikMetrics{
			chatSvc:       {Requests: reqs, Visits: reqs, BytesIn: in, BytesOut: out, Bytes: true},
			"nobody-80":   {Requests: reqs, Visits: reqs, BytesIn: 9 * in, BytesOut: 9 * out, Bytes: true},
			"app-chatx-9": {Requests: reqs, BytesIn: in, Bytes: true},
		}}, nil
	})
	h.g.SleepTick(ctx) // a baseline
	for range 3 {
		reqs, in, out = reqs+10, in+1000, out+50000
		h.tick()
	}
	tr, err := h.g.AppTrafficFor(ctx, h.id, "1h")
	if err != nil {
		t.Fatal(err)
	}
	if tr.BytesIn != 3000 || tr.BytesOut != 150000 || tr.Month == nil || tr.Month.In != 3000 || tr.Month.Out != 150000 {
		t.Fatalf("traffic %+v month %+v", tr, tr.Month)
	}
	if want := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC); !tr.Month.Since.Equal(want) {
		t.Fatalf("since %v", tr.Month.Since)
	}
	// A new gateway on the same store: the minutes are gone, the month is not.
	g2, err := New(h.g.store, Options{Now: h.clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	tr, err = g2.AppTrafficFor(ctx, h.id, "1h")
	if err != nil {
		t.Fatal(err)
	}
	if tr.BytesIn != 0 || tr.Month == nil || tr.Month.In != 3000 || tr.Month.Out != 150000 {
		t.Fatalf("after a restart %+v month %+v", tr, tr.Month)
	}
	// Through the API.
	code, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/traffic", nil)
	for _, field := range []string{`"bytes_in":3000`, `"bytes_out":150000`, `"bytes_known":true`, `"month":{"since":"2026-12-09T00:00:00Z","bytes_in":3000,"bytes_out":150000}`} {
		if code != http.StatusOK || !strings.Contains(raw, field) {
			t.Errorf("no %s in %d %s", field, code, raw)
		}
	}
	var got AppTraffic
	if err := json.Unmarshal([]byte(raw), &got); err != nil || got.Series[len(got.Series)-1].BytesOut != 50000 {
		t.Fatalf("series: %s", raw)
	}
	// Only the app's own service was kept: one row in all.
	if n, err := h.g.store.PruneAppTrafficDays(ctx, "9999-12-31"); err != nil || n != 1 {
		t.Fatalf("%d rows kept, %v", n, err)
	}
}

// Last month's bytes are not this month's.
func TestTrafficMonthStartsOnTheFirst(t *testing.T) {
	h := newSleepHarness(t)
	ctx := context.Background()
	if err := h.g.store.AddAppTrafficDays(ctx, []store.AppTrafficDay{
		{AppID: h.id, Day: "2026-11-30", BytesIn: 1, BytesOut: 2},
	}); err != nil {
		t.Fatal(err)
	}
	if tr, err := h.g.AppTrafficFor(ctx, h.id, "1h"); err != nil || tr.Month != nil {
		t.Fatalf("nothing this month: %+v %v", tr.Month, err)
	}
	h.g.store.AddAppTrafficDays(ctx, []store.AppTrafficDay{{AppID: h.id, Day: "2026-12-01", BytesIn: 10, BytesOut: 20}})
	tr, _ := h.g.AppTrafficFor(ctx, h.id, "1h")
	if tr.Month == nil || tr.Month.In != 10 || !tr.Month.Since.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("month %+v", tr.Month)
	}
}

// The UTC day turns between the reads at 23:59 and 00:00: two rows.
func TestTrafficDayRollover(t *testing.T) {
	h := newSleepHarness(t)
	ctx := context.Background()
	h.clock.now = time.Date(2026, 12, 31, 23, 58, 0, 0, time.UTC)
	n := 0.0
	h.countWith(func(context.Context) (TraefikRead, error) {
		return bytesAt(chatSvc, n, 100*n, 1000*n), nil
	})
	h.g.SleepTick(ctx)
	n = 1
	h.tick() // 23:59
	n = 3
	h.tick() // 00:00
	both, second := h.month(t, h.id, "2026-12-31"), h.month(t, h.id, "2027-01-01")
	if second.BytesIn != 200 || second.BytesOut != 2000 || second.Requests != 2 || both.BytesIn-second.BytesIn != 100 || both.Requests-second.Requests != 1 || both.First != "2026-12-31" {
		t.Fatalf("both days %+v, the second %+v", both, second)
	}
	if trafficDay(time.Date(2027, 1, 1, 0, 30, 0, 0, time.FixedZone("x", 2*3600))) != "2026-12-31" {
		t.Fatal("the day is not UTC")
	}
	if !trafficMonthStart(time.Date(2027, 1, 31, 23, 0, 0, 0, time.UTC)).Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("month start")
	}
}

// The prune sweep drops days older than model.TrafficKeepDays and keeps
// the newer ones, a removed app's too.
func TestTrafficDaysPrune(t *testing.T) {
	h := newSleepHarness(t)
	ctx := context.Background()
	now := h.clock.Now()
	old := trafficDay(now.AddDate(0, 0, -model.TrafficKeepDays-1))
	kept := trafficDay(now.AddDate(0, 0, -model.TrafficKeepDays+1))
	h.g.store.AddAppTrafficDays(ctx, []store.AppTrafficDay{
		{AppID: "gone", Day: old, BytesIn: 1},
		{AppID: "gone", Day: kept, BytesIn: 2},
	})
	if _, err := h.g.Prune(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if m := h.month(t, "gone", "0000-01-01"); m.First != kept || m.BytesIn != 2 {
		t.Fatalf("kept %+v", m)
	}
}

// A failed read keeps the baselines: the next good read counts the whole
// gap in the days, though the chart leaves it out of any one minute.
func TestTrafficFailedReadCountsTheGap(t *testing.T) {
	h := newSleepHarness(t)
	n, fail := 100.0, false
	h.countWith(func(context.Context) (TraefikRead, error) {
		if fail {
			return TraefikRead{}, errors.New("unreachable")
		}
		return bytesAt(chatSvc, n, 10*n, 0), nil
	})
	h.g.SleepTick(context.Background())
	fail = true
	for range 10 {
		h.tick()
	}
	fail, n = false, 400
	h.tick()
	if m := h.month(t, h.id, "2026-12-01"); m.BytesIn != 3000 || m.Requests != 300 {
		t.Fatalf("the gap: %+v", m)
	}
	tr, _ := h.g.AppTrafficFor(context.Background(), h.id, "1h")
	if tr.BytesIn != 0 || tr.RPM != 0 {
		t.Fatalf("the gap is in the chart: %+v", tr)
	}
}

// When an app's services cannot be read, its minute waits for the next
// tick, with one warning however long it lasts.
func TestTrafficMappingFailureKeepsTheMinute(t *testing.T) {
	h := newSleepHarness(t)
	var logs bytes.Buffer
	h.g.sleep.opts.Log = slog.New(slog.NewTextHandler(&logs, nil))
	n := 0.0
	h.countWith(func(context.Context) (TraefikRead, error) { return bytesAt(chatSvc, n, 10*n, 0), nil })
	h.g.SleepTick(context.Background())
	h.cluster.mu.Lock()
	h.cluster.servicesErr = errors.New("the cluster did not answer")
	h.cluster.mu.Unlock()
	n = 5
	h.tick()
	n = 8
	h.tick()
	if m := h.month(t, h.id, "2026-12-01"); m.BytesIn != 0 {
		t.Fatalf("kept without its app: %+v", m)
	}
	if c := strings.Count(logs.String(), "could not be matched to their apps"); c != 1 {
		t.Fatalf("%d warnings: %s", c, logs.String())
	}
	h.cluster.mu.Lock()
	h.cluster.servicesErr = nil
	h.cluster.mu.Unlock()
	n = 9
	h.tick()
	if m := h.month(t, h.id, "2026-12-01"); m.BytesIn != 90 || m.Requests != 9 {
		t.Fatalf("after the cluster answered: %+v", m)
	}
}

// When the sleeper stops, the sums still waiting are written.
func TestTrafficDaysFlushAtStop(t *testing.T) {
	h := newSleepHarness(t)
	now := h.clock.Now()
	h.g.trafficDays.add(h.id, now, trafficPoint{requests: 2, bytesIn: 20, bytesOut: 200})
	h.g.trafficDays.lastTry = now // a write just happened: the tick does not write
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h.g.RunSleeper(ctx)
	if m := h.month(t, h.id, "2026-12-01"); m.BytesIn != 20 || m.BytesOut != 200 {
		t.Fatalf("at stop: %+v", m)
	}
}

// A failed write keeps the sums for the next one; more than
// model.TrafficMaxPendingDays waiting are dropped. A tick that comes a
// little early still writes.
func TestTrafficDaysFlush(t *testing.T) {
	var d trafficDays
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	fail := true
	var wrote []store.AppTrafficDay
	write := func(_ context.Context, rows []store.AppTrafficDay) error {
		if fail {
			return errors.New("disk full")
		}
		wrote = append(wrote, rows...)
		return nil
	}
	ctx := context.Background()
	d.add("a1", t0, trafficPoint{requests: 1, bytesIn: 10, bytesOut: 100})
	d.flush(ctx, t0, write, nil)
	d.add("a1", t0.Add(30*time.Second), trafficPoint{requests: 1, bytesIn: 5, bytesOut: 50})
	fail = false
	d.flush(ctx, t0.Add(30*time.Second), write, nil) // under a minute since the last try
	if len(wrote) != 0 {
		t.Fatalf("wrote %+v", wrote)
	}
	d.flush(ctx, t0.Add(time.Minute-10*time.Millisecond), write, nil) // the ticker's jitter
	if len(wrote) != 1 || wrote[0] != (store.AppTrafficDay{AppID: "a1", Day: "2026-12-09", BytesIn: 15, BytesOut: 150, Requests: 2}) {
		t.Fatalf("wrote %+v", wrote)
	}
	if got, _ := d.pendingFor("a1", "2026-12-01"); got.bytesIn != 0 {
		t.Fatalf("still pending %+v", got)
	}
	// Bounded.
	fail = true
	for i := range model.TrafficMaxPendingDays + 1 {
		d.add(fmt.Sprintf("app-%d", i), t0, trafficPoint{bytesIn: 1})
	}
	d.flush(ctx, t0.Add(2*time.Minute), write, nil)
	if n := len(d.pending); n != 0 {
		t.Fatalf("%d pending after the cap", n)
	}
}

// The write does not hold the sums' lock: the month and new minutes go on
// meanwhile, and a failed write puts its sums back with them.
func TestTrafficDaysFlushDoesNotHoldTheLock(t *testing.T) {
	var d trafficDays
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	d.add("a1", t0, trafficPoint{bytesIn: 10})
	writing, release := make(chan struct{}), make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.flush(context.Background(), t0, func(context.Context, []store.AppTrafficDay) error {
			close(writing)
			<-release
			return errors.New("disk full")
		}, slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	}()
	<-writing
	got := make(chan trafficPoint)
	go func() {
		d.add("a1", t0, trafficPoint{bytesIn: 5})
		p, _ := d.pendingFor("a1", "2026-12-01")
		got <- p
	}()
	select {
	case p := <-got:
		if p.bytesIn != 15 {
			t.Errorf("during the write: %+v", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the month waited for the write")
	}
	close(release)
	<-done
	if p, _ := d.pendingFor("a1", "2026-12-01"); p.bytesIn != 15 {
		t.Fatalf("after the failed write: %+v", p)
	}
}

// A body over the limit is cut and marked capped (R1): it counts nothing,
// and the warning comes once.
func TestTraefikScrapeBodyLimit(t *testing.T) {
	line := `traefik_service_requests_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 40` + "\n"
	body := strings.Repeat(line, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
	t.Cleanup(srv.Close)
	r, err := traefikScrape(srv.URL, nil, int64(len(body)))(context.Background())
	if err != nil || r.Capped || r.Services[chatSvc].Requests != 800 {
		t.Fatalf("at the limit: %+v %v", r, err)
	}
	r, err = traefikScrape(srv.URL, nil, int64(len(body))-1)(context.Background())
	if err != nil || !r.Capped || !r.TooBig {
		t.Fatalf("over the limit: %+v %v", r, err)
	}
	if model.TrafficMaxMetricsBytes < 16<<20 {
		t.Fatalf("limit %d", model.TrafficMaxMetricsBytes)
	}
	var logs bytes.Buffer
	g := &Gateway{}
	g.sleep.opts.Log = slog.New(slog.NewTextHandler(&logs, nil))
	n := 0.0
	read := g.CountingRequests(func(context.Context) (TraefikRead, error) {
		r := bytesAt("svc", n, n, 0)
		r.Capped, r.TooBig = true, true
		return r, nil
	})
	for range 3 {
		n += 10
		if v, err := read(context.Background()); err != nil || v["svc"] != n {
			t.Fatalf("sleep's counts %v %v", v, err)
		}
	}
	if c := strings.Count(logs.String(), "larger than"); c != 1 || len(g.traffic.points) != 0 {
		t.Fatalf("%d warnings, points %v: %s", c, g.traffic.points, logs.String())
	}
}

// A retired process that started after the gateway began counting is
// never purged, so it never counts twice (R2); the list is bounded.
func TestTrafficRetiredKeptAndBounded(t *testing.T) {
	g := &Gateway{}
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	fresh := t0.Add(30 * time.Second)
	g.recordTraffic(t0, procAt(t0.Add(-time.Hour), "svc", 1, 1))
	g.recordTraffic(t0.Add(time.Minute), procAt(fresh, "svc", 5, 50))
	// Another process only, for 8 days of reads.
	other := t0.Add(-2 * time.Hour)
	for i := range trafficBaseReads + 2 {
		g.recordTraffic(t0.Add(time.Duration(i+2)*time.Minute), procAt(other, "svc", 1, 1))
	}
	g.recordTraffic(t0.Add(8*24*time.Hour), procAt(other, "svc", 1, 1))
	if moved := g.recordTraffic(t0.Add(8*24*time.Hour+time.Minute), procAt(fresh, "svc", 9, 90)); len(moved) != 0 {
		t.Fatalf("a process back after 8 days counted %+v", moved)
	}
	// Bounded: the oldest go first.
	s := &g.traffic
	s.mu.Lock()
	for i := range model.TrafficMaxRetired + 5 {
		s.retire(fmt.Sprintf("p%d", i), t0.Add(-time.Hour), t0.Add(time.Duration(i)*time.Second))
	}
	_, oldest := s.retired["p0"]
	_, newest := s.retired[fmt.Sprintf("p%d", model.TrafficMaxRetired+4)]
	n := len(s.retired)
	s.mu.Unlock()
	if n != model.TrafficMaxRetired || oldest || !newest {
		t.Fatalf("%d retired, oldest kept %v, newest kept %v", n, oldest, newest)
	}
}

// A month that could not be read is not shown as 0 (R4): month_known is
// false; a month read with nothing in it is known.
func TestTrafficMonthKnown(t *testing.T) {
	h := newSleepHarness(t)
	tr, err := h.g.AppTrafficFor(context.Background(), h.id, "1h")
	if err != nil || tr.Month != nil || !tr.MonthKnown {
		t.Fatalf("nothing this month: %+v %v", tr, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tr, err = h.g.AppTrafficFor(ctx, h.id, "1h")
	if err != nil || tr.Month != nil || tr.MonthKnown {
		t.Fatalf("a failed month read: %+v %v", tr, err)
	}
}

// New services past the waiting limit are dropped with a warning, at
// most every trafficWarnEvery (R6).
func TestTrafficWaitingFullWarns(t *testing.T) {
	var logs bytes.Buffer
	g := &Gateway{}
	g.sleep.opts.Log = slog.New(slog.NewTextHandler(&logs, nil))
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	g.traffic.mu.Lock()
	for i := range model.TrafficMaxServices {
		g.traffic.addUnmapped(fmt.Sprintf("w%d", i), trafficPoint{t: t0, bytesIn: 1})
	}
	g.traffic.mu.Unlock()
	g.recordTraffic(t0, bytesAt("new", 0, 0, 0))
	for i := 1; i <= 3; i++ {
		g.recordTraffic(t0.Add(time.Duration(i)*time.Minute), bytesAt("new", float64(i), float64(i), 0))
	}
	if c := strings.Count(logs.String(), "too many services"); c != 1 {
		t.Fatalf("%d warnings: %s", c, logs.String())
	}
}

// What waits is kept per day (R3): minutes before midnight UTC stay on
// their day though they are mapped after it.
func TestTrafficWaitingKeepsItsDay(t *testing.T) {
	h := newSleepHarness(t)
	h.clock.now = time.Date(2026, 12, 31, 23, 57, 0, 0, time.UTC)
	n := 0.0
	h.countWith(func(context.Context) (TraefikRead, error) { return bytesAt(chatSvc, n, 10*n, 0), nil })
	h.g.SleepTick(context.Background())
	h.cluster.mu.Lock()
	h.cluster.servicesErr = errors.New("the cluster did not answer")
	h.cluster.mu.Unlock()
	n = 1
	h.tick() // 23:58
	n = 3
	h.tick() // 23:59
	h.cluster.mu.Lock()
	h.cluster.servicesErr = nil
	h.cluster.mu.Unlock()
	n = 6
	h.tick() // 00:00
	both, second := h.month(t, h.id, "2026-12-31"), h.month(t, h.id, "2027-01-01")
	if both.BytesIn != 60 || second.BytesIn != 30 {
		t.Fatalf("both days %+v, the second %+v", both, second)
	}
}
