package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// bytesAt is one service's counters with its bytes in and out.
func bytesAt(svc string, requests, in, out float64) TraefikMetrics {
	return TraefikMetrics{svc: {Visits: requests, Requests: requests, BytesIn: in, BytesOut: out, Bytes: true}}
}

// Traefik v3's byte counters are summed per service over every series,
// as the request counters are; without them the bytes stay 0.
func TestParseTraefikBytes(t *testing.T) {
	body := `traefik_service_requests_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 40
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
	s := m["app-chat-chat-8080"]
	if s == nil || s.Requests != 40 || s.BytesIn != 4500 || s.BytesOut != 91000 || !s.Bytes {
		t.Fatalf("parsed %+v", s)
	}
	if o := m["other-80"]; o == nil || o.BytesOut != 7 || o.Requests != 0 {
		t.Fatalf("other %+v", o)
	}
	// An older Traefik: no byte counters, nothing else changes.
	m, err = ParseTraefikMetrics(strings.NewReader(`traefik_service_requests_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 40
`))
	if s := m["app-chat-chat-8080"]; err != nil || s.Requests != 40 || s.BytesIn != 0 || s.BytesOut != 0 || s.Bytes {
		t.Fatalf("without bytes: %+v %v", s, err)
	}
}

// A read stops at model.TrafficMaxSeries series lines.
func TestParseTraefikSeriesCap(t *testing.T) {
	var b strings.Builder
	for i := range model.TrafficMaxSeries + 10 {
		fmt.Fprintf(&b, "traefik_service_requests_total{code=\"200\",method=\"GET\",protocol=\"http\",service=\"s%d@kubernetes\"} 1\n", i)
	}
	m, err := ParseTraefikMetrics(strings.NewReader(b.String()))
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != model.TrafficMaxSeries {
		t.Fatalf("%d services read", len(m))
	}
	if m[fmt.Sprintf("s%d", model.TrafficMaxSeries)] != nil {
		t.Fatal("a series past the cap was read")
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

// Each minute's bytes are kept per app and UTC day in the store, so the
// month survives a restart; a service of no app is not kept.
func TestTrafficMonthSurvivesRestart(t *testing.T) {
	h := newSleepHarness(t)
	ctx := context.Background()
	in, out, reqs := 0.0, 0.0, 0.0
	read := h.g.CountingRequests(func(context.Context) (TraefikMetrics, error) {
		return TraefikMetrics{
			chatSvc:       {Requests: reqs, Visits: reqs, BytesIn: in, BytesOut: out, Bytes: true},
			"nobody-80":   {Requests: reqs, Visits: reqs, BytesIn: 9 * in, BytesOut: 9 * out, Bytes: true},
			"app-chatx-9": {Requests: reqs, BytesIn: in, Bytes: true},
		}, nil
	})
	read(ctx) // a baseline
	for range 3 {
		h.clock.add(time.Minute)
		reqs, in, out = reqs+10, in+1000, out+50000
		read(ctx)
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
	// Only the app's own service was kept.
	var rows int
	if err := h.g.store.EachAppTrafficDay(ctx, func(store.AppTrafficDay) { rows++ }); err != nil || rows != 1 {
		t.Fatalf("%d rows kept, %v", rows, err)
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
	read := h.g.CountingRequests(func(context.Context) (TraefikMetrics, error) {
		return bytesAt(chatSvc, n, 100*n, 1000*n), nil
	})
	read(ctx)
	h.clock.add(time.Minute) // 23:59
	n = 1
	read(ctx)
	h.clock.add(time.Minute) // 00:00
	n = 3
	read(ctx)
	got := map[string]store.AppTrafficDay{}
	h.g.store.EachAppTrafficDay(ctx, func(d store.AppTrafficDay) { got[d.Day] = d })
	if a, b := got["2026-12-31"], got["2027-01-01"]; len(got) != 2 || a.BytesIn != 100 || a.Requests != 1 || b.BytesIn != 200 || b.BytesOut != 2000 || b.Requests != 2 {
		t.Fatalf("days %+v", got)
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
	var days []string
	h.g.store.EachAppTrafficDay(ctx, func(d store.AppTrafficDay) { days = append(days, d.Day) })
	if len(days) != 1 || days[0] != kept {
		t.Fatalf("kept %v", days)
	}
}

// A failed write keeps the sums for the next one; more than
// model.TrafficMaxPendingDays waiting are dropped.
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
	d.flush(ctx, t0.Add(time.Minute), write, nil)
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
