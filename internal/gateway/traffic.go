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
// The uptime probe's own requests (probe.go) are left out, so a probe never
// counts as a customer's traffic: they are HEADs, which carry no body, so
// the bytes never hold them, and the prober tells how many of its requests
// reached each app (noteProbeRequests). Each read takes that many out of
// the app's HEAD requests of the minute (and their errors and times),
// never more than the minute's HEADs, so no other request is ever taken
// out. What a read cannot match yet (a probe that ended as Traefik was
// read, or reached another Traefik pod) waits for the next reads, for
// model.ProbeTrafficKeep.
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
	// started is when the process started (zero when not exported).
	started time.Time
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
	// (trafficBaseReads), so one that comes back is a baseline only and
	// never counted twice. At most model.TrafficMaxRetired, the oldest
	// dropped first; one that started after heldFrom is otherwise kept
	// for the gateway's life (it alone would be counted whole again),
	// others go after a week (a return would be a baseline anyway).
	reads   int64
	retired map[string]retiredProcess
	// heldFrom is when the traffic kept begins: the first baseline.
	heldFrom time.Time
	points   map[string][]trafficPoint
	// hours is each service's traffic summed per clock hour, stamped with
	// the hour's start, for 7 days: at most 168 points a service.
	hours map[string][]trafficPoint
	// unmapped is what each service served that is not yet added to its
	// app's day (traffic_days.go), by service and UTC day: the sleeper's
	// tick maps it. fullWarnedAt is the last warning of new services
	// dropped because model.TrafficMaxServices already wait.
	unmapped     map[string]map[string]trafficPoint
	fullWarnedAt time.Time
	// cluster names an app's Traefik services: the sleeper's (SetSleep).
	cluster SleepCluster
	// svcApp is the app of each Traefik service, as the sleeper's last
	// tick read them; probes are the probe's requests to each app not yet
	// taken out of its traffic, by app id, oldest first.
	svcApp map[string]string
	probes map[string][]probeRequests
	// bytesKnown says the last read had Traefik's byte counters.
	bytesKnown bool
	// capWarned, tooBigWarned: the warning of a read with too many
	// services, or too long a body, was logged since the start.
	capWarned, tooBigWarned bool
}

// probeRequests are n requests the probe sent to an app at.
type probeRequests struct {
	at time.Time
	n  float64
}

// noteProbeRequests tells the traffic that the probe's requests reached
// app id n times at at (probe.go).
func (g *Gateway) noteProbeRequests(id string, n int, at time.Time) {
	if n <= 0 {
		return
	}
	s := &g.traffic
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.probes == nil {
		s.probes = map[string][]probeRequests{}
	}
	s.probes[id] = append(s.probes[id], probeRequests{at: at, n: float64(n)})
}

// setServiceApps keeps which app each Traefik service is, from the
// services the sleeper read for each app (by app id).
func (s *trafficState) setServiceApps(known map[string][]string) {
	m := map[string]string{}
	for id, svcs := range known {
		for _, svc := range svcs {
			m[svc] = id
		}
	}
	s.mu.Lock()
	s.svcApp = m
	s.mu.Unlock()
}

// forgetProbes drops the probe's requests older than
// model.ProbeTrafficKeep. Caller holds mu.
func (s *trafficState) forgetProbes(now time.Time) {
	for id, rs := range s.probes {
		i := 0
		for i < len(rs) && now.Sub(rs[i].at) > model.ProbeTrafficKeep {
			i++
		}
		if i == len(rs) {
			delete(s.probes, id)
		} else if i > 0 {
			s.probes[id] = rs[i:]
		}
	}
}

// withoutProbes takes the probe's requests to svc's app out of p, at most
// heads of them (the HEADs that reached svc since the last read), and the
// same share of headErrs and headBuckets. Caller holds mu.
func (s *trafficState) withoutProbes(svc string, p *trafficPoint, heads, headErrs float64, headBuckets map[float64]float64) {
	id, ok := s.svcApp[svc]
	if !ok || heads <= 0 {
		return
	}
	rs := s.probes[id]
	take := 0.0
	for len(rs) > 0 && take < heads {
		n := math.Min(rs[0].n, heads-take)
		take += n
		if rs[0].n -= n; rs[0].n <= 0 {
			rs = rs[1:]
		}
	}
	if len(rs) == 0 {
		delete(s.probes, id)
	} else {
		s.probes[id] = rs
	}
	if take <= 0 {
		return
	}
	share := take / heads
	p.requests = math.Max(0, p.requests-take)
	p.errors = math.Max(0, p.errors-headErrs*share)
	for le, c := range headBuckets {
		if _, ok := p.buckets[le]; ok {
			p.buckets[le] = math.Max(0, p.buckets[le]-c*share)
		}
	}
}

// retiredProcess is a forgotten Traefik process: when it started, and
// when it was forgotten.
type retiredProcess struct{ started, at time.Time }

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
		s.bases, s.retired = map[string]*trafficBase{}, map[string]retiredProcess{}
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
	s.bases[r.Process] = &trafficBase{m: r.Services, started: r.Started, read: s.reads}
	s.forgetBases(now)
	s.forgetProbes(now)
	if base == nil && (first || r.Process == "" || retired || !r.Started.After(s.heldFrom)) {
		return nil // a baseline
	}
	prevOf := TraefikMetrics{} // a process started since: everything is new
	gap := false
	if base != nil {
		prevOf, gap = base.m, base.gap
	}
	moved := map[string]trafficPoint{}
	dropped := 0
	for svc, cur := range r.Services {
		prev := prevOf[svc]
		if prev == nil {
			prev = &ServiceMetrics{} // a new service: everything is new
		}
		p := trafficPoint{t: now, requests: counterDelta(cur.Requests, prev.Requests), errors: counterDelta(cur.Errors, prev.Errors),
			bytesIn: counterDelta(cur.BytesIn, prev.BytesIn), bytesOut: counterDelta(cur.BytesOut, prev.BytesOut)}
		if len(cur.Buckets) > 0 {
			p.buckets = bucketDelta(cur.Buckets, prev.Buckets)
		}
		s.withoutProbes(svc, &p, counterDelta(cur.Heads, prev.Heads), counterDelta(cur.HeadErrors, prev.HeadErrors), bucketDelta(cur.HeadBuckets, prev.HeadBuckets))
		// A minute with bytes but no finished request (a long download)
		// still counts its bytes.
		if p.requests <= 0 && p.bytesIn <= 0 && p.bytesOut <= 0 {
			continue
		}
		if p.errors > p.requests {
			p.errors = p.requests
		}
		moved[svc] = p
		if !s.addUnmapped(svc, p) {
			dropped++
		}
		if gap {
			continue // the days count it; no one minute of the chart does
		}
		s.points[svc] = append(s.points[svc], p)
		s.addHour(svc, p)
	}
	// Forget minutes older than a day, and hours older than 7 days.
	forget(s.points, now.Add(-trafficKeep))
	forget(s.hours, now.Add(-trafficHourKeep-time.Hour))
	if dropped > 0 && (s.fullWarnedAt.IsZero() || now.Sub(s.fullWarnedAt) >= trafficWarnEvery) {
		s.fullWarnedAt = now
		g.sleepLog().Warn(fmt.Sprintf("traffic: too many services wait to be matched to their apps (%d), so the traffic of %d new ones is not kept", model.TrafficMaxServices, dropped), "kind", "traffic")
	}
	return moved
}

// bucketDelta is how much each bucket of a histogram grew; a histogram
// with a bucket that went down was reset, so all of it is new.
func bucketDelta(cur, prev map[float64]float64) map[float64]float64 {
	out := make(map[float64]float64, len(cur))
	reset := false
	for le, c := range cur {
		if c < prev[le] {
			reset = true
		}
	}
	for le, c := range cur {
		if reset {
			out[le] = c
		} else {
			out[le] = c - prev[le]
		}
	}
	return out
}

// forgetBases forgets the processes no read has reached for
// trafficBaseReads good reads, and the retired ones older than a week
// that started before the gateway began counting (retiredProcess).
func (s *trafficState) forgetBases(now time.Time) {
	for k, b := range s.bases {
		if s.reads-b.read > trafficBaseReads {
			delete(s.bases, k)
			s.retire(k, b.started, now)
		}
	}
	for k, rp := range s.retired {
		if now.Sub(rp.at) > trafficHourKeep && !rp.started.After(s.heldFrom) {
			delete(s.retired, k)
		}
	}
}

// retire remembers a forgotten process, dropping the oldest past
// model.TrafficMaxRetired.
func (s *trafficState) retire(k string, started, at time.Time) {
	if s.retired == nil {
		s.retired = map[string]retiredProcess{}
	}
	s.retired[k] = retiredProcess{started: started, at: at}
	for len(s.retired) > model.TrafficMaxRetired {
		oldest := ""
		for k, rp := range s.retired {
			if o, ok := s.retired[oldest]; !ok || rp.at.Before(o.at) {
				oldest = k
			}
		}
		delete(s.retired, oldest)
	}
}

// addUnmapped adds a service's point to what waits to be mapped to its
// app, on the point's UTC day. At most model.TrafficMaxServices services
// wait: a new one past them is dropped (false).
func (s *trafficState) addUnmapped(svc string, p trafficPoint) bool {
	if s.unmapped == nil {
		s.unmapped = map[string]map[string]trafficPoint{}
	}
	days, ok := s.unmapped[svc]
	if !ok {
		if len(s.unmapped) >= model.TrafficMaxServices {
			return false
		}
		days = map[string]trafficPoint{}
		s.unmapped[svc] = days
	}
	day := trafficDay(p.t)
	u := days[day]
	u.t = p.t
	u.requests += p.requests
	u.bytesIn += p.bytesIn
	u.bytesOut += p.bytesOut
	days[day] = u
	return true
}

// takeUnmapped hands over what waits to be mapped.
func (s *trafficState) takeUnmapped() map[string]map[string]trafficPoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.unmapped
	s.unmapped = nil
	return u
}

// putBackUnmapped puts back what could not be mapped yet.
func (s *trafficState) putBackUnmapped(u map[string]map[string]trafficPoint) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for svc, days := range u {
		for _, p := range days {
			s.addUnmapped(svc, p)
		}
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
			flag := &g.traffic.capWarned
			msg := fmt.Sprintf("traffic: Traefik's metrics hold more than %d services, so no traffic is counted while they do; sleep still works", model.TrafficMaxServices)
			if m.TooBig {
				flag = &g.traffic.tooBigWarned
				msg = fmt.Sprintf("traffic: Traefik's metrics are larger than %d bytes, so no traffic is counted while they are; sleep still works", model.TrafficMaxMetricsBytes)
			}
			warn := !*flag
			*flag = true
			g.traffic.mu.Unlock()
			if warn {
				g.sleepLog().Warn(msg, "kind", "traffic")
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
	// A month that cannot be read leaves the window shown.
	month, err := g.trafficMonth(ctx, a.ID, now)
	if err != nil {
		// No month rather than a false 0: MonthKnown stays false.
		g.sleepLog().Warn("traffic: the month's traffic could not be read: "+err.Error(), "kind", "traffic", "app", a.ID)
	} else {
		out.Month, out.MonthKnown = month, true
	}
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
