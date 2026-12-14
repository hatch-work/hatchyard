package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

// metricsAt is one service's counters: requests, 5xx errors, and the
// cumulative histogram.
func metricsAt(svc string, requests, errs float64, buckets map[float64]float64) TraefikRead {
	return TraefikRead{Services: TraefikMetrics{svc: {Visits: requests, Requests: requests, Errors: errs, Buckets: buckets}}}
}

func TestHistogramQuantile(t *testing.T) {
	inf := math.Inf(1)
	cases := []struct {
		buckets map[float64]float64
		want    float64
	}{
		// rank 20 falls between 0.01 (10) and 0.025 (30): halfway.
		{map[float64]float64{0.005: 0, 0.01: 10, 0.025: 30, 0.05: 40, inf: 40}, 0.0175},
		// In the first bucket: from 0.
		{map[float64]float64{0.005: 10, 0.01: 10, inf: 10}, 0.0025},
		// In the +Inf bucket: the highest finite bound.
		{map[float64]float64{0.1: 1, 10: 2, inf: 10}, 10},
		{map[float64]float64{}, 0},
		{map[float64]float64{0.1: 0, inf: 0}, 0},
	}
	for _, c := range cases {
		if got := histogramQuantile(0.5, c.buckets); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("median of %v = %v, want %v", c.buckets, got, c.want)
		}
	}
}

func TestTrafficCounterDeltas(t *testing.T) {
	g := &Gateway{}
	t0 := time.Date(2026, 12, 9, 10, 0, 30, 0, time.UTC)
	inf := math.Inf(1)
	// The first read is a baseline only.
	g.recordTraffic(t0, metricsAt("svc", 1000, 10, map[float64]float64{0.01: 500, 0.05: 900, inf: 1000}))
	// A minute later: 60 requests, 6 errors, 30 under 10ms, 50 under 50ms.
	g.recordTraffic(t0.Add(time.Minute), metricsAt("svc", 1060, 16, map[float64]float64{0.01: 530, 0.05: 950, inf: 1060}))
	// Traefik restarts: its counters start again from 0, so 12 are new.
	g.recordTraffic(t0.Add(2*time.Minute), metricsAt("svc", 12, 0, map[float64]float64{0.01: 12, 0.05: 12, inf: 12}))
	// A minute with nothing new keeps nothing.
	g.recordTraffic(t0.Add(3*time.Minute), metricsAt("svc", 12, 0, map[float64]float64{0.01: 12, 0.05: 12, inf: 12}))
	if n := len(g.traffic.points["svc"]); n != 2 {
		t.Fatalf("%d points kept", n)
	}
	now := t0.Add(3*time.Minute + 10*time.Second)
	out := g.trafficFor([]string{"svc", "other"}, time.Hour, time.Minute, now)
	if !out.Since.Equal(t0) {
		t.Fatalf("since %v", out.Since)
	}
	// The series starts with the minute the traffic kept begins in.
	if len(out.Series) != 4 || !out.Series[0].T.Equal(t0.Truncate(time.Minute)) {
		t.Fatalf("series: %+v", out.Series)
	}
	p := out.Series[1]
	// rank 30 of 60: the 30th request is the last under 10ms.
	if p.RPM != 60 || p.Errors != 6 || p.ErrorsPct != 10 || p.P50ms != 10 {
		t.Fatalf("minute 1: %+v", p)
	}
	if q := out.Series[2]; q.RPM != 12 || q.Errors != 0 || q.P50ms != 5 {
		t.Fatalf("after the reset: %+v", q)
	}
	if q := out.Series[3]; q.RPM != 0 || q.P50ms != 0 {
		t.Fatalf("an idle minute: %+v", q)
	}
	// Over the 3m10s held: 72 requests, 6 errors.
	if out.Errors != 6 || out.ErrorsPct != round(6.0/72*100, 2) || out.RPM != round(72/(now.Sub(t0).Minutes()), 2) {
		t.Fatalf("totals: %+v", out)
	}
	// Another service's traffic is not this app's.
	if out := g.trafficFor([]string{"other"}, time.Hour, time.Minute, now); out.RPM != 0 || out.Errors != 0 {
		t.Fatalf("other: %+v", out)
	}
}

func TestTrafficDayInQuarters(t *testing.T) {
	g := &Gateway{}
	start := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	total := 0.0
	g.recordTraffic(start, metricsAt("svc", total, 0, nil))
	// 30 requests a minute for 26 hours.
	for i := 1; i <= 26*60; i++ {
		total += 30
		g.recordTraffic(start.Add(time.Duration(i)*time.Minute), metricsAt("svc", total, 0, nil))
	}
	now := start.Add(26*time.Hour + 5*time.Minute)
	out := g.trafficFor([]string{"svc"}, 24*time.Hour, 15*time.Minute, now)
	// A day is kept: since is 24h back, and 96 quarters cover it.
	if !out.Since.Equal(now.Add(-24 * time.Hour)) {
		t.Fatalf("since %v", out.Since)
	}
	if len(out.Series) != 96 {
		t.Fatalf("%d points", len(out.Series))
	}
	if !out.Series[95].T.Equal(time.Date(2026, 12, 10, 2, 0, 0, 0, time.UTC)) {
		t.Fatalf("last quarter %v", out.Series[95].T)
	}
	for _, p := range out.Series[1:94] {
		if p.RPM != 30 {
			t.Fatalf("a full quarter: %+v", p)
		}
	}
	// The quarter in progress holds the read at 02:00 only, 30 requests:
	// per minute of the quarter, 2.
	if p := out.Series[95]; p.RPM != 2 {
		t.Fatalf("the quarter in progress: %+v", p)
	}
	hour := g.trafficFor([]string{"svc"}, time.Hour, time.Minute, now)
	// The hour runs from 01:06 to now, 02:05; the reads stopped at 02:00:
	// 55 reads of 30 over 59 minutes.
	if len(hour.Series) != 60 || hour.Series[53].RPM != 30 || hour.Series[58].RPM != 0 || hour.RPM != round(55*30/59.0, 2) {
		t.Fatalf("the last hour: %d points, rpm %v, %+v", len(hour.Series), hour.RPM, hour.Series[58])
	}
	// Older than a day is forgotten.
	if p := g.traffic.points["svc"][0]; !p.t.Equal(start.Add(2*time.Hour + time.Minute)) {
		t.Fatalf("kept a point from %v", p.t)
	}
}

// The 7d window: a point an hour from the hourly sums, which keep 7 days
// while the minutes keep one; since is 7 days back once that much is held,
// and a new gateway (a restart) holds nothing until its first read.
func TestTrafficWeekInHours(t *testing.T) {
	g := &Gateway{}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	total := 0.0
	g.recordTraffic(start, metricsAt("svc", total, 0, map[float64]float64{0.1: total, math.Inf(1): total}))
	// 30 requests a minute, 3 of them errors, for 8 days and 2 hours.
	errs := 0.0
	for i := 1; i <= (8*24+2)*60; i++ {
		total += 30
		errs += 3
		g.recordTraffic(start.Add(time.Duration(i)*time.Minute), metricsAt("svc", total, errs, map[float64]float64{0.1: total, math.Inf(1): total}))
	}
	now := start.Add((8*24+2)*time.Hour + 30*time.Minute)
	week := trafficWindows["7d"]
	if week.window != 7*24*time.Hour || week.step != time.Hour {
		t.Fatalf("7d window %+v", week)
	}
	out := g.trafficFor([]string{"svc"}, week.window, week.step, now)
	if !out.Since.Equal(now.Add(-7 * 24 * time.Hour)) {
		t.Fatalf("since %v", out.Since)
	}
	if len(out.Series) != 168 {
		t.Fatalf("%d points", len(out.Series))
	}
	// The last point is the hour in progress, 02:00 on day 9: one read.
	if last := out.Series[167]; !last.T.Equal(time.Date(2026, 12, 9, 2, 0, 0, 0, time.UTC)) || last.RPM != 0.5 {
		t.Fatalf("the hour in progress: %+v", last)
	}
	for _, p := range out.Series[1:167] {
		if p.RPM != 30 || p.Errors != 180 || p.ErrorsPct != 10 || p.P50ms != 50 {
			t.Fatalf("a full hour: %+v", p)
		}
		if p.T.Minute() != 0 || p.T.Second() != 0 {
			t.Fatalf("a point not on the hour: %v", p.T)
		}
	}
	// Hours older than 7 days are forgotten; minutes older than a day too.
	if h := g.traffic.hours["svc"]; len(h) > 7*24+2 || h[0].t.Before(now.Add(-7*24*time.Hour-2*time.Hour)) {
		t.Fatalf("%d hours kept, from %v", len(h), h[0].t)
	}
	if p := g.traffic.points["svc"]; len(p) > 24*60 {
		t.Fatalf("%d minutes kept", len(p))
	}
	// The 24h window still reads minutes.
	if day := g.trafficFor([]string{"svc"}, 24*time.Hour, 15*time.Minute, now); len(day.Series) != 96 || day.Series[50].RPM != 30 {
		t.Fatalf("24h after a week: %d points", len(day.Series))
	}
	// After a restart nothing is held; since is the first read's time.
	fresh := &Gateway{}
	if out := fresh.trafficFor([]string{"svc"}, week.window, week.step, now); !out.Since.IsZero() || len(out.Series) != 0 {
		t.Fatalf("a new gateway: %+v", out)
	}
	fresh.recordTraffic(now, metricsAt("svc", 0, 0, nil))
	fresh.recordTraffic(now.Add(time.Minute), metricsAt("svc", 60, 0, nil))
	out = fresh.trafficFor([]string{"svc"}, week.window, week.step, now.Add(2*time.Minute))
	if !out.Since.Equal(now) || len(out.Series) != 1 || out.Series[0].RPM != 1 {
		t.Fatalf("after a restart: %+v", out)
	}
}

// A gateway that restarts holds nothing: since is its first read, and a
// failed read takes a new baseline instead of putting the gap in a minute.
func TestTrafficAfterRestartAndFailedRead(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	g := &Gateway{}
	if out := g.trafficFor([]string{"svc"}, time.Hour, time.Minute, t0); !out.Since.IsZero() || len(out.Series) != 0 || out.Series == nil {
		t.Fatalf("nothing held: %+v", out)
	}
	clock := &testClock{now: t0}
	g.opts.Now = clock.Now
	counts := 100.0
	fail := false
	read := g.CountingRequests(func(context.Context) (TraefikRead, error) {
		if fail {
			return TraefikRead{}, errors.New("unreachable")
		}
		return metricsAt("svc", counts, 0, nil), nil
	})
	if v, err := read(context.Background()); err != nil || v["svc"] != 100 {
		t.Fatalf("visits %v %v", v, err)
	}
	out := g.trafficFor([]string{"svc"}, time.Hour, time.Minute, t0.Add(30*time.Second))
	if !out.Since.Equal(t0) || len(out.Series) != 1 || out.RPM != 0 {
		t.Fatalf("after the first read: %+v", out)
	}
	clock.add(time.Minute)
	fail = true
	if _, err := read(context.Background()); err == nil {
		t.Fatal("a failed read had no error")
	}
	counts = 400
	fail = false
	clock.add(time.Minute)
	read(context.Background()) // a new baseline: the 300 are not put in one minute
	counts = 430
	clock.add(time.Minute)
	read(context.Background())
	out = g.trafficFor([]string{"svc"}, time.Hour, time.Minute, clock.Now())
	if !out.Since.Equal(t0) || out.Series[3].RPM != 30 || out.Series[2].RPM != 0 {
		t.Fatalf("after a failed read: %+v", out.Series)
	}
}

func TestParseTraefikMetrics(t *testing.T) {
	body := `traefik_service_requests_total{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 40
traefik_service_requests_total{code="502",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 3
traefik_service_requests_total{code="200",method="HEAD",protocol="http",service="app-chat-chat-8080@kubernetes"} 7
traefik_service_request_duration_seconds_bucket{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes",le="0.1"} 30
traefik_service_request_duration_seconds_bucket{code="502",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes",le="0.1"} 1
traefik_service_request_duration_seconds_bucket{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes",le="+Inf"} 47
traefik_service_request_duration_seconds_bucket{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes",le="bad"} 47
traefik_service_request_duration_seconds_sum{code="200",method="GET",protocol="http",service="app-chat-chat-8080@kubernetes"} 9.5
`
	m, err := ParseTraefikMetrics(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	s := m.Services["app-chat-chat-8080"]
	if s == nil || s.Requests != 50 || s.Errors != 3 || s.Visits != 43 || s.Heads != 7 || s.HeadErrors != 0 || s.Buckets[0.1] != 31 || s.Buckets[math.Inf(1)] != 47 || len(s.Buckets) != 2 {
		t.Fatalf("parsed %+v", s)
	}
}

func TestAppTrafficThroughTheAPI(t *testing.T) {
	h := newSleepHarness(t)
	inf := math.Inf(1)
	n := 0.0
	read := h.g.CountingRequests(func(context.Context) (TraefikRead, error) {
		return TraefikRead{Services: TraefikMetrics{
			chatSvc:                          {Requests: n, Visits: n, Errors: n / 10, Buckets: map[float64]float64{0.05: n / 2, 0.1: n, inf: n}},
			"hatchyard-hatchyard-gateway-80": {Requests: 5 * n, Visits: 5 * n},
		}}, nil
	})
	read(context.Background())
	h.clock.add(time.Minute)
	n = 100
	read(context.Background())
	code, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/traffic", nil)
	var out AppTraffic
	json.Unmarshal([]byte(raw), &out)
	if code != http.StatusOK || len(out.Series) != 2 || out.Series[1].RPM != 100 || out.Series[1].Errors != 10 || out.Series[1].ErrorsPct != 10 || out.Series[1].P50ms != 50 {
		t.Fatalf("traffic: %d %s", code, raw)
	}
	for _, field := range []string{`"since":`, `"rpm":`, `"p50_ms":`, `"errors_pct":`, `"errors":`, `"series":[{"t":`} {
		if !strings.Contains(raw, field) {
			t.Errorf("no %s in %s", field, raw)
		}
	}
	if code, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/traffic?window=24h", nil); code != http.StatusOK || !strings.Contains(raw, `"rpm":6.67`) {
		t.Fatalf("24h: %d %s", code, raw)
	}
	// 7d: a point an hour, from the hourly sums; 100 requests in an hour.
	if code, _, raw := h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/traffic?window=7d", nil); code != http.StatusOK || !strings.Contains(raw, `"rpm":1.67`) {
		t.Fatalf("7d: %d %s", code, raw)
	}
	if code, _, _ := h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/traffic?window=30d", nil); code != http.StatusBadRequest {
		t.Fatalf("window=30d: %d", code)
	}
	// Asleep, the app serves nothing: 0 a minute, and no state field.
	h.idle(40 * time.Minute)
	if a := h.app(t); a.State != "sleeping" {
		t.Fatalf("state %s", a.State)
	}
	code, _, raw = h.do(t, h.operator, "GET", "/api/apps/"+h.id+"/traffic", nil)
	json.Unmarshal([]byte(raw), &out)
	if code != http.StatusOK || out.Series[len(out.Series)-1].RPM != 0 || strings.Contains(raw, "state") || strings.Contains(raw, "sleep") {
		t.Fatalf("asleep: %d %s", code, raw)
	}
}
