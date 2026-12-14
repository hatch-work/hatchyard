package gateway

// Each app's bytes in and out per UTC day, kept in the store
// (app_traffic_days) so the month to date survives restarts; it feeds
// usage pricing. Each read's traffic (traffic.go) waits per service until
// the sleeper's tick, which reads every app's Traefik services
// (SleepCluster.IngressServices) for sleep anyway, maps it to apps with
// the same answers; it is added up in memory per app and day and written
// in one transaction about once a minute (each tick; a tick a little early
// still writes), and once more when the sleeper stops. A failed write
// keeps the sums for the next one, up to model.TrafficMaxPendingDays
// (app, day) pairs. A service of no app is not kept; a service whose app's
// services could not be read waits for the next tick, with a warning at
// most every trafficWarnEvery. Days older than model.TrafficKeepDays go in
// the prune sweep (Prune), a removed app's too; removing an app does not
// delete them.
//
// What is still lost, and why:
//   - What waits when the gateway stops, if the write at stop fails (the
//     store cannot be written): at most a minute or two of every app.
//   - What Traefik served after the gateway's last read before it stopped,
//     up to its first read after it starts (a baseline: the counters of a
//     process seen first are not known to be new), unless the Traefik
//     process itself started after the gateway did.
//   - What a Traefik process served since its last read when it restarts
//     or goes away before the next read reaches it; and with no process
//     start time exported, what a reset of the counters hides.
//   - What a Traefik process served while no read reached it for an hour of
//     reads (trafficBaseReads): its baseline is then forgotten.
//   - Every read past model.TrafficMaxServices services, or with a body
//     longer than model.TrafficMaxMetricsBytes, counts nothing until it is
//     back under; the baselines stay, so the next whole read counts the
//     growth since.
//   - New services past model.TrafficMaxServices already waiting to be
//     matched to apps (a warning says so, at most every trafficWarnEvery).
//
// Not lost, but on another day: what grew while reads failed, or while a
// process was not reached, is filed under the UTC day of the read that
// counts it (what waits to be matched keeps its own day).

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// trafficFlushEvery is about the time between two writes; a write comes
// up to trafficFlushSlack early, so the ticker's jitter never skips one.
// trafficWarnEvery spaces the warnings of services not matched to apps;
// trafficStopWrite bounds the write when the sleeper stops.
const (
	trafficFlushEvery = time.Minute
	trafficFlushSlack = 5 * time.Second
	trafficWarnEvery  = 10 * time.Minute
	trafficStopWrite  = 5 * time.Second
)

// trafficDay is t's UTC day, 2006-01-02: the one place days of traffic
// turn.
func trafficDay(t time.Time) string { return t.UTC().Format(time.DateOnly) }

// trafficMonthStart is the start of t's UTC month.
func trafficMonthStart(t time.Time) time.Time {
	y, m, _ := t.UTC().Date()
	return time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
}

type trafficDayKey struct{ app, day string }

// trafficDays are the sums waiting to be written.
type trafficDays struct {
	mu      sync.Mutex
	pending map[trafficDayKey]trafficPoint
	// inflight are the sums being written, without the lock: back into
	// pending if the write fails.
	inflight map[trafficDayKey]trafficPoint
	lastTry  time.Time
	// warnedAt is the last warning of services not matched to apps.
	warnedAt time.Time
}

// add adds an app's traffic at t to its day.
func (d *trafficDays) add(app string, t time.Time, p trafficPoint) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.addLocked(trafficDayKey{app, trafficDay(t)}, p)
}

func (d *trafficDays) addLocked(k trafficDayKey, p trafficPoint) {
	if d.pending == nil {
		d.pending = map[trafficDayKey]trafficPoint{}
	}
	s := d.pending[k]
	s.requests += p.requests
	s.bytesIn += p.bytesIn
	s.bytesOut += p.bytesOut
	d.pending[k] = s
}

// flush writes the sums with write, unless a write is under way or the
// last try was less than trafficFlushEvery (less trafficFlushSlack) ago.
// The lock is not held while writing: the month and new minutes go on. A
// failed write puts the sums back, unless more than
// model.TrafficMaxPendingDays would then wait.
func (d *trafficDays) flush(ctx context.Context, now time.Time, write func(context.Context, []store.AppTrafficDay) error, log *slog.Logger) {
	d.mu.Lock()
	if d.inflight != nil || len(d.pending) == 0 || (!d.lastTry.IsZero() && now.Sub(d.lastTry) < trafficFlushEvery-trafficFlushSlack) {
		d.mu.Unlock()
		return
	}
	d.lastTry = now
	d.inflight, d.pending = d.pending, nil
	rows := make([]store.AppTrafficDay, 0, len(d.inflight))
	for k, p := range d.inflight {
		rows = append(rows, store.AppTrafficDay{AppID: k.app, Day: k.day,
			BytesIn: int64(math.Round(p.bytesIn)), BytesOut: int64(math.Round(p.bytesOut)), Requests: int64(math.Round(p.requests))})
	}
	d.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].AppID != rows[j].AppID {
			return rows[i].AppID < rows[j].AppID
		}
		return rows[i].Day < rows[j].Day
	})
	err := write(ctx, rows)
	d.mu.Lock()
	defer d.mu.Unlock()
	written := d.inflight
	d.inflight = nil
	if err == nil {
		return
	}
	if log == nil {
		log = slog.Default()
	}
	for k, p := range written {
		d.addLocked(k, p)
	}
	if len(d.pending) > model.TrafficMaxPendingDays {
		log.Warn(fmt.Sprintf("traffic: %d days of app traffic could not be written and were dropped: %v", len(d.pending), err), "kind", "traffic")
		d.pending = nil
		return
	}
	log.Warn("traffic: the apps' traffic could not be written; it is tried again in a minute: "+err.Error(), "kind", "traffic")
}

// flushNow writes what waits whenever the last write was (the sleeper
// stops), with a context of its own.
func (d *trafficDays) flushNow(write func(context.Context, []store.AppTrafficDay) error, log *slog.Logger) {
	d.mu.Lock()
	d.lastTry = time.Time{}
	d.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), trafficStopWrite)
	defer cancel()
	d.flush(ctx, time.Now(), write, log)
}

// pendingFor sums the app's waiting traffic (being written included)
// from day from on, with the first such day ("" when none).
func (d *trafficDays) pendingFor(app, from string) (sum trafficPoint, first string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, m := range []map[trafficDayKey]trafficPoint{d.pending, d.inflight} {
		for k, p := range m {
			if k.app != app || k.day < from {
				continue
			}
			sum.requests += p.requests
			sum.bytesIn += p.bytesIn
			sum.bytesOut += p.bytesOut
			if first == "" || k.day < first {
				first = k.day
			}
		}
	}
	return sum, first
}

// keepTrafficDays adds what waits per service to its apps' days and
// writes what waits. The sleeper's tick calls it with the apps it read
// and the services it read for them (known, by app id); other apps are
// asked only when their namespace names a service that waits.
func (g *Gateway) keepTrafficDays(ctx context.Context, apps []App, known map[string][]string) {
	if g.store == nil {
		return
	}
	g.traffic.setServiceApps(known)
	if u := g.traffic.takeUnmapped(); len(u) > 0 {
		g.traffic.putBackUnmapped(g.mapTraffic(ctx, apps, known, u))
	}
	g.trafficDays.flush(ctx, g.now(), g.store.AddAppTrafficDays, g.sleepLog())
}

// mapTraffic adds each service's traffic in u to its app's day, and
// returns what must wait: the services of apps whose services could not
// be read. The rest maps to no app and is dropped.
func (g *Gateway) mapTraffic(ctx context.Context, apps []App, known map[string][]string, u map[string]map[string]trafficPoint) map[string]map[string]trafficPoint {
	g.traffic.mu.Lock()
	cluster := g.traffic.cluster
	g.traffic.mu.Unlock()
	var failed []string
	var why error
	for _, a := range apps {
		if !a.Placed || a.Namespace == "" {
			continue
		}
		svcs, ok := known[a.ID]
		if !ok {
			if cluster == nil || !namesAny(u, a.Namespace+"-") {
				continue
			}
			var err error
			if svcs, err = cluster.IngressServices(ctx, a.Namespace, a.ID); err != nil {
				failed, why = append(failed, a.Namespace+"-"), err
				continue
			}
		}
		for _, svc := range svcs {
			if days, ok := u[svc]; ok {
				for _, p := range days {
					g.trafficDays.add(a.ID, p.t, p)
				}
				delete(u, svc)
			}
		}
	}
	wait := map[string]map[string]trafficPoint{}
	for svc, days := range u {
		for _, prefix := range failed {
			if strings.HasPrefix(svc, prefix) {
				wait[svc] = days
				break
			}
		}
	}
	if len(failed) > 0 && g.trafficDays.warnNow(g.now()) {
		g.sleepLog().Warn(fmt.Sprintf("traffic: the traffic of %d apps could not be matched to their apps, so it waits for the next minute: %v", len(failed), why), "kind", "traffic")
	}
	return wait
}

// warnNow says a warning of unmatched services is due, at most every
// trafficWarnEvery.
func (d *trafficDays) warnNow(now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.warnedAt.IsZero() && now.Sub(d.warnedAt) < trafficWarnEvery {
		return false
	}
	d.warnedAt = now
	return true
}

// namesAny says a service in u starts with prefix.
func namesAny(u map[string]map[string]trafficPoint, prefix string) bool {
	for svc := range u {
		if strings.HasPrefix(svc, prefix) {
			return true
		}
	}
	return false
}

// trafficMonth is the app's month to date at now: what the store holds
// and what waits to be written. nil when neither holds a day of this
// month.
func (g *Gateway) trafficMonth(ctx context.Context, appID string, now time.Time) (*AppTrafficMonth, error) {
	if g.store == nil {
		return nil, nil
	}
	start := trafficMonthStart(now)
	from := trafficDay(start)
	sum, err := g.store.AppTrafficMonth(ctx, appID, from)
	if err != nil {
		return nil, err
	}
	p, pfirst := g.trafficDays.pendingFor(appID, from)
	first := sum.First
	if pfirst != "" && (first == "" || pfirst < first) {
		first = pfirst
	}
	if first == "" {
		return nil, nil
	}
	since, err := time.Parse(time.DateOnly, first)
	if err != nil || since.Before(start) {
		since = start
	}
	return &AppTrafficMonth{Since: since, In: sum.BytesIn + int64(math.Round(p.bytesIn)), Out: sum.BytesOut + int64(math.Round(p.bytesOut))}, nil
}

// pruneTrafficDays deletes the days older than model.TrafficKeepDays.
func (g *Gateway) pruneTrafficDays(ctx context.Context, now time.Time) error {
	if _, err := g.store.PruneAppTrafficDays(ctx, trafficDay(now.AddDate(0, 0, -model.TrafficKeepDays))); err != nil {
		return fmt.Errorf("the apps' daily traffic could not be pruned: %w", err)
	}
	return nil
}
