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
	"fmt"
	"math"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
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

// trafficBaseReads is how many good reads in a row may miss a Traefik
// process before its baseline is forgotten: an hour of reads, a minute
// apart.
const trafficBaseReads = 60

// trafficBase is one Traefik process's counters at its last read.
type trafficBase struct {
	m TraefikMetrics
	// read is the number of the good read that last saw it.
	read int64
	// gap says a read failed since: what grew is counted in the days, not
	// put in one minute of the chart.
	gap bool
}

// trafficState is the traffic kept in memory.
type trafficState struct {
	mu sync.Mutex
	// bases are the counters of each Traefik process at its last read,
	// by processKey. Traefik is read through a Service, so with several
	// Traefik pods each read reaches one of them: each pod's counters are
	// compared with its own. A Traefik that exports no start time is one
	// process, "": then a read from another pod looks like a reset, as it
	// did before processes were told apart.
	bases map[string]*trafficBase
	// reads counts the good reads; retired are the processes forgotten
	// (trafficBaseReads), by when, so one that comes back is a baseline
	// only and never counted twice.
	reads   int64
	retired map[string]time.Time
	// heldFrom is when the traffic kept begins: the first baseline.
	heldFrom time.Time
	points   map[string][]trafficPoint
	// hours is each service's traffic summed per clock hour, stamped with
	// the hour's start, for 7 days: at most 168 points a service.
	hours map[string][]trafficPoint
	// unmapped is what each service served that is not yet added to its
	// app's day (traffic_days.go): the sleeper's tick maps it.
	unmapped map[string]trafficPoint
	// cluster names an app's Traefik services: the sleeper's (SetSleep).
	cluster SleepCluster
	// bytesKnown says the last read had Traefik's byte counters.
	bytesKnown bool
	// capWarned: the warning of a capped read was logged since the start.
	capWarned bool
}

// counterDelta is how much a counter grew; a counter that went down was
// reset (Traefik restarted), so all of it is new.
func counterDelta(cur, prev float64) float64 {
	if cur < prev {
		return cur
	}
	return cur - prev
}

// recordTraffic keeps what changed since the last read of the same
// Traefik process, and returns it by service. A capped read counts
// nothing and leaves the baselines. The first read of a process is a
// baseline only, unless the process started after the gateway began
// counting (and was never forgotten): then all of it is new.
func (g *Gateway) recordTraffic(now time.Time, r TraefikRead) map[string]trafficPoint {
	s := &g.traffic
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Capped {
		return nil
	}
	if s.points == nil {
		s.points = map[string][]trafficPoint{}
	}
	if s.bases == nil {
		s.bases, s.retired = map[string]*trafficBase{}, map[string]time.Time{}
	}
	s.bytesKnown = false
	for _, cur := range r.Services {
		if cur.Bytes {
			s.bytesKnown = true
			break
		}
	}
	s.reads++
	first := s.heldFrom.IsZero()
	if first {
		s.heldFrom = now
	}
	base := s.bases[r.Process]
	_, retired := s.retired[r.Process]
	s.bases[r.Process] = &trafficBase{m: r.Services, read: s.reads}
	s.forgetBases(now)
	if base == nil && (first || r.Process == "" || retired || !r.Started.After(s.heldFrom)) {
		return nil // a baseline
	}
	prevOf := TraefikMetrics{} // a process started since: everything is new
	gap := false
	if base != nil {
		prevOf, gap = base.m, base.gap
	}
	moved := map[string]trafficPoint{}
	for svc, cur := range r.Services {
		prev := prevOf[svc]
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
		moved[svc] = p
		s.addUnmapped(svc, p)
		if gap {
			continue // the days count it; no one minute of the chart does
		}
		s.points[svc] = append(s.points[svc], p)
		s.addHour(svc, p)
	}
	// Forget minutes older than a day, and hours older than 7 days.
	forget(s.points, now.Add(-trafficKeep))
	forget(s.hours, now.Add(-trafficHourKeep-time.Hour))
	return moved
}

// forgetBases forgets the processes no read has reached for
// trafficBaseReads good reads, and the retired ones older than a week.
func (s *trafficState) forgetBases(now time.Time) {
	for k, b := range s.bases {
		if s.reads-b.read > trafficBaseReads {
			delete(s.bases, k)
			s.retired[k] = now
		}
	}
	for k, at := range s.retired {
		if now.Sub(at) > trafficHourKeep {
			delete(s.retired, k)
		}
	}
}

// addUnmapped adds a service's point to what waits to be mapped to its
// app. At most model.TrafficMaxServices services wait.
func (s *trafficState) addUnmapped(svc string, p trafficPoint) {
	if s.unmapped == nil {
		s.unmapped = map[string]trafficPoint{}
	}
	u, ok := s.unmapped[svc]
	if !ok && len(s.unmapped) >= model.TrafficMaxServices {
		return
	}
	u.t = p.t
	u.requests += p.requests
	u.bytesIn += p.bytesIn
	u.bytesOut += p.bytesOut
	s.unmapped[svc] = u
}

// takeUnmapped hands over what waits to be mapped.
func (s *trafficState) takeUnmapped() map[string]trafficPoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.unmapped
	s.unmapped = nil
	return u
}

// putBackUnmapped puts back what could not be mapped yet.
func (s *trafficState) putBackUnmapped(u map[string]trafficPoint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for svc, p := range u {
		s.addUnmapped(svc, p)
	}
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

// trafficReadFailed marks a gap in every baseline: the next read of each
// process counts what grew meanwhile in the days (the counters are
// cumulative), but never puts it in a single minute of the chart.
func (g *Gateway) trafficReadFailed() {
	g.traffic.mu.Lock()
	for _, b := range g.traffic.bases {
		b.gap = true
	}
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
		if m.Capped {
			g.traffic.mu.Lock()
			warn := !g.traffic.capWarned
			g.traffic.capWarned = true
			g.traffic.mu.Unlock()
			if warn {
				g.sleepLog().Warn(fmt.Sprintf("traffic: Traefik's metrics hold more than %d services, so no traffic is counted while they do; sleep still works", model.TrafficMaxServices), "kind", "traffic")
			}
		}
		g.recordTraffic(g.now(), m)
		return m.Services.Visits(), nil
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
