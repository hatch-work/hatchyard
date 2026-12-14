package gateway

// An app's traffic, for the console's app page:
//
//	GET /api/apps/{id}/traffic?window=1h|24h|7d
//
// Each minute the sleeper reads Traefik's metrics (sleep_metrics.go); the
// same read feeds this. The gateway keeps, per Traefik service and in
// memory only, 24 hours of what changed between two reads: requests, 5xx
// errors, the request-duration histogram, and bytes in and out; and 7
// days of the same summed per clock hour, for the 7d window (a point an
// hour). A minute or hour with no request and no byte is not kept at all,
// so an idle service costs nothing. No Prometheus runs: a gateway that
// restarts starts empty, and Since says from when it holds traffic.
//
// Only each app's bytes and requests per UTC day are written to disk
// (traffic_days.go), for the month to date. Bytes in are what Traefik
// received for the app (its requests), bytes out what it sent (its
// responses). Not counted: the app's own outgoing calls, and traffic that
// does not pass Traefik as HTTP.
//
// An app's services are its Ingress backends, named as Traefik names them
// (SleepCluster.IngressServices), the way sleep maps them. The median is
// read from the histogram by linear interpolation inside the bucket that
// holds it, as Prometheus' histogram_quantile does.

import (
	"context"
	"math"
	"net/http"
	"sort"
	"sync"
	"time"
)

// trafficKeep is how long the traffic of each minute is kept;
// trafficHourKeep how long its sum per hour is, for the 7d window.
const (
	trafficKeep     = 24 * time.Hour
	trafficHourKeep = 7 * 24 * time.Hour
)

// trafficWindows are the windows, each with its step. A window longer
// than trafficKeep is read from the hourly sums.
var trafficWindows = map[string]struct{ window, step time.Duration }{
	"1h":  {time.Hour, time.Minute},
	"24h": {24 * time.Hour, 15 * time.Minute},
	"7d":  {trafficHourKeep, time.Hour},
}

// trafficPoint is what one service served between two reads, stamped
// with the time of the second.
type trafficPoint struct {
	t        time.Time
	requests float64
	errors   float64
	// buckets: by upper bound, requests that took at most that long.
	buckets map[float64]float64
	// bytesIn, bytesOut: bytes received and sent.
	bytesIn, bytesOut float64
}

// trafficState is the traffic kept in memory.
type trafficState struct {
	mu sync.Mutex
	// last is the previous read, at lastAt; zero after a failed read, so
	// the next one only takes a baseline.
	last   TraefikMetrics
	lastAt time.Time
	// heldFrom is when the traffic kept begins: the first baseline.
	heldFrom time.Time
	points   map[string][]trafficPoint
	// hours is each service's traffic summed per clock hour, stamped with
	// the hour's start, for 7 days: at most 168 points a service.
	hours map[string][]trafficPoint
	// cluster names an app's Traefik services: the sleeper's (SetSleep).
	cluster SleepCluster
	// bytesKnown says the last read had Traefik's byte counters.
	bytesKnown bool
}

// counterDelta is how much a counter grew; a counter that went down was
// reset (Traefik restarted), so all of it is new.
func counterDelta(cur, prev float64) float64 {
	if cur < prev {
		return cur
	}
	return cur - prev
}

// recordTraffic keeps what changed since the last read, and returns it
// by service.
func (g *Gateway) recordTraffic(now time.Time, m TraefikMetrics) map[string]trafficPoint {
	s := &g.traffic
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.points == nil {
		s.points = map[string][]trafficPoint{}
	}
	s.bytesKnown = false
	for _, cur := range m {
		if cur.Bytes {
			s.bytesKnown = true
			break
		}
	}
	if s.lastAt.IsZero() {
		s.last, s.lastAt = m, now
		if s.heldFrom.IsZero() {
			s.heldFrom = now
		}
		return nil
	}
	moved := map[string]trafficPoint{}
	for svc, cur := range m {
		prev := s.last[svc]
		if prev == nil {
			prev = &ServiceMetrics{} // a new service: everything is new
		}
		p := trafficPoint{t: now, requests: counterDelta(cur.Requests, prev.Requests), errors: counterDelta(cur.Errors, prev.Errors),
			bytesIn: counterDelta(cur.BytesIn, prev.BytesIn), bytesOut: counterDelta(cur.BytesOut, prev.BytesOut)}
		// A minute with bytes but no finished request (a long download)
		// still counts its bytes.
		if p.requests <= 0 && p.bytesIn <= 0 && p.bytesOut <= 0 {
			continue
		}
		if p.errors > p.requests {
			p.errors = p.requests
		}
		if len(cur.Buckets) > 0 {
			p.buckets = make(map[float64]float64, len(cur.Buckets))
			reset := false
			for le, c := range cur.Buckets {
				if c < prev.Buckets[le] {
					reset = true
				}
			}
			for le, c := range cur.Buckets {
				if reset {
					p.buckets[le] = c
				} else {
					p.buckets[le] = c - prev.Buckets[le]
				}
			}
		}
		s.points[svc] = append(s.points[svc], p)
		s.addHour(svc, p)
		moved[svc] = p
	}
	s.last, s.lastAt = m, now
	// Forget minutes older than a day, and hours older than 7 days.
	forget(s.points, now.Add(-trafficKeep))
	forget(s.hours, now.Add(-trafficHourKeep-time.Hour))
	return moved
}

// addHour adds a minute's point to its hour's sum.
func (s *trafficState) addHour(svc string, p trafficPoint) {
	if s.hours == nil {
		s.hours = map[string][]trafficPoint{}
	}
	hour := p.t.Truncate(time.Hour)
	hs := s.hours[svc]
	if n := len(hs); n == 0 || !hs[n-1].t.Equal(hour) {
		hs = append(hs, trafficPoint{t: hour})
	}
	h := &hs[len(hs)-1]
	h.requests += p.requests
	h.errors += p.errors
	h.bytesIn += p.bytesIn
	h.bytesOut += p.bytesOut
	for le, c := range p.buckets {
		if h.buckets == nil {
			h.buckets = map[float64]float64{}
		}
		h.buckets[le] += c
	}
	s.hours[svc] = hs
}

// forget drops the points at or before cut.
func forget(points map[string][]trafficPoint, cut time.Time) {
	for svc, ps := range points {
		i := sort.Search(len(ps), func(i int) bool { return ps[i].t.After(cut) })
		switch {
		case i == len(ps):
			delete(points, svc)
		case i > 0:
			points[svc] = append([]trafficPoint(nil), ps[i:]...)
		}
	}
}

// trafficReadFailed drops the baseline: the next read takes a new one, so
// what happened while Traefik could not be read is never put in a single
// minute.
func (g *Gateway) trafficReadFailed() {
	g.traffic.mu.Lock()
	g.traffic.last, g.traffic.lastAt = nil, time.Time{}
	g.traffic.mu.Unlock()
}

// CountingRequests is a RequestCounter for sleep over read that also keeps
// every read's traffic, so one read of Traefik a minute serves both.
func (g *Gateway) CountingRequests(read MetricsReader) RequestCounter {
	return func(ctx context.Context) (map[string]float64, error) {
		m, err := read(ctx)
		if err != nil {
			g.trafficReadFailed()
			return nil, err
		}
		now := g.now()
		g.keepTrafficDays(ctx, now, g.recordTraffic(now, m))
		return m.Visits(), nil
	}
}

// trafficSum adds points up.
type trafficSum struct {
	requests, errors  float64
	buckets           map[float64]float64
	bytesIn, bytesOut float64
}

func (s *trafficSum) add(p trafficPoint) {
	s.requests += p.requests
	s.errors += p.errors
	s.bytesIn += p.bytesIn
	s.bytesOut += p.bytesOut
	for le, c := range p.buckets {
		if s.buckets == nil {
			s.buckets = map[float64]float64{}
		}
		s.buckets[le] += c
	}
}

// median is the median response time in milliseconds, 0 without a
// histogram.
func (s trafficSum) median() float64 {
	return histogramQuantile(0.5, s.buckets) * 1000
}

func (s trafficSum) errorsPct() float64 {
	if s.requests <= 0 {
		return 0
	}
	return s.errors / s.requests * 100
}

// histogramQuantile is the q quantile of a cumulative histogram (upper
// bound to count, +Inf included): linear inside the bucket that holds it,
// from 0 for the first bucket. In the +Inf bucket it is the highest finite
// bound. 0 when the histogram is empty.
func histogramQuantile(q float64, buckets map[float64]float64) float64 {
	if len(buckets) == 0 {
		return 0
	}
	les := make([]float64, 0, len(buckets))
	for le := range buckets {
		les = append(les, le)
	}
	sort.Float64s(les)
	// The largest bound (+Inf when Traefik sends it) counts every request.
	total := buckets[les[len(les)-1]]
	if total <= 0 {
		return 0
	}
	rank := q * total
	prevLe, prevCount := 0.0, 0.0
	for _, le := range les {
		c := buckets[le]
		if c >= rank {
			if math.IsInf(le, 1) {
				return prevLe
			}
			if c == prevCount {
				return le
			}
			return prevLe + (le-prevLe)*(rank-prevCount)/(c-prevCount)
		}
		prevLe, prevCount = le, c
	}
	return prevLe
}

// round keeps n decimals.
func round(x float64, n int) float64 {
	p := math.Pow(10, float64(n))
	return math.Round(x*p) / p
}

// trafficFor sums the services' traffic over the window ending at now,
// in steps.
func (g *Gateway) trafficFor(services []string, window, step time.Duration, now time.Time) AppTraffic {
	s := &g.traffic
	s.mu.Lock()
	defer s.mu.Unlock()
	out := AppTraffic{Series: []AppTrafficPoint{}, BytesKnown: s.bytesKnown}
	if s.heldFrom.IsZero() {
		return out
	}
	points, keep := s.points, trafficKeep
	if window > trafficKeep {
		points, keep = s.hours, trafficHourKeep
	}
	since := s.heldFrom
	if from := now.Add(-keep); since.Before(from) {
		since = from
	}
	out.Since = since.UTC()
	n := int(window / step)
	// Steps end at the next whole step after now: the last one is the
	// step in progress.
	end := now.Truncate(step).Add(step)
	start := end.Add(-time.Duration(n) * step)
	sums := make([]trafficSum, n)
	for _, svc := range services {
		for _, p := range points[svc] {
			if p.t.Before(start) || !p.t.Before(end) {
				continue
			}
			sums[int(p.t.Sub(start)/step)].add(p)
		}
	}
	var total trafficSum
	for i, sum := range sums {
		t := start.Add(time.Duration(i) * step)
		if !t.Add(step).After(since) {
			continue // before the traffic kept
		}
		total.add(trafficPoint{requests: sum.requests, errors: sum.errors, buckets: sum.buckets, bytesIn: sum.bytesIn, bytesOut: sum.bytesOut})
		out.Series = append(out.Series, AppTrafficPoint{
			T:         t.UTC(),
			RPM:       round(sum.requests/step.Minutes(), 2),
			P50ms:     round(sum.median(), 1),
			ErrorsPct: round(sum.errorsPct(), 2),
			Errors:    int64(math.Round(sum.errors)),
			BytesIn:   int64(math.Round(sum.bytesIn)),
			BytesOut:  int64(math.Round(sum.bytesOut)),
		})
	}
	from := start
	if since.After(from) {
		from = since
	}
	if minutes := now.Sub(from).Minutes(); minutes > 0 {
		out.RPM = round(total.requests/math.Max(minutes, 1), 2)
	}
	out.P50ms = round(total.median(), 1)
	out.ErrorsPct = round(total.errorsPct(), 2)
	out.Errors = int64(math.Round(total.errors))
	out.BytesIn = int64(math.Round(total.bytesIn))
	out.BytesOut = int64(math.Round(total.bytesOut))
	return out
}

// AppTrafficFor is the app's traffic over window ("1h", "24h" or "7d").
func (g *Gateway) AppTrafficFor(ctx context.Context, id, window string) (AppTraffic, error) {
	if window == "" {
		window = "1h"
	}
	w, ok := trafficWindows[window]
	if !ok {
		return AppTraffic{}, refuse(http.StatusBadRequest, "window must be 1h, 24h or 7d")
	}
	a, err := g.GetApp(ctx, id)
	if err != nil {
		return AppTraffic{}, err
	}
	var services []string
	g.traffic.mu.Lock()
	cluster := g.traffic.cluster
	g.traffic.mu.Unlock()
	if cluster != nil && a.Placed && a.Namespace != "" {
		// An app whose Ingresses cannot be read shows no traffic rather
		// than an error: the page still works.
		services, _ = cluster.IngressServices(ctx, a.Namespace, a.ID)
	}
	now := g.now()
	out := g.trafficFor(services, w.window, w.step, now)
	// The month cannot be read: the page still shows the window.
	out.Month, _ = g.trafficMonth(ctx, a.ID, now)
	return out, nil
}

func (g *Gateway) apiAppTraffic(w http.ResponseWriter, r *http.Request) {
	out, err := g.AppTrafficFor(r.Context(), r.PathValue("id"), r.URL.Query().Get("window"))
	if err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
