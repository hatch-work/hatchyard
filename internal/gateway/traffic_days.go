package gateway

// Each app's bytes in and out per UTC day, kept in the store
// (app_traffic_days) so the month to date survives restarts; it feeds
// usage pricing. Each minute's traffic (traffic.go) is mapped from
// Traefik's services to apps the way the reads map them
// (SleepCluster.IngressServices), added up in memory per app and day, and
// written at most once a minute in one transaction. A failed write keeps
// the sums for the next one, up to model.TrafficMaxPendingDays (app, day)
// pairs. A service of no app is not kept. Days older than
// model.TrafficKeepDays go in the prune sweep (Prune), a removed app's
// too; removing an app does not delete them.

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

// trafficFlushEvery is the shortest time between two writes.
const trafficFlushEvery = time.Minute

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
	lastTry time.Time
}

// add adds an app's traffic at t to its day.
func (d *trafficDays) add(app string, t time.Time, p trafficPoint) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending == nil {
		d.pending = map[trafficDayKey]trafficPoint{}
	}
	k := trafficDayKey{app, trafficDay(t)}
	s := d.pending[k]
	s.requests += p.requests
	s.bytesIn += p.bytesIn
	s.bytesOut += p.bytesOut
	d.pending[k] = s
}

// flush writes the sums with write, unless the last try was less than
// trafficFlushEvery ago. A failed write keeps them, unless more than
// model.TrafficMaxPendingDays are waiting.
func (d *trafficDays) flush(ctx context.Context, now time.Time, write func(context.Context, []store.AppTrafficDay) error, log *slog.Logger) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.pending) == 0 || (!d.lastTry.IsZero() && now.Sub(d.lastTry) < trafficFlushEvery) {
		return
	}
	d.lastTry = now
	rows := make([]store.AppTrafficDay, 0, len(d.pending))
	for k, p := range d.pending {
		rows = append(rows, store.AppTrafficDay{AppID: k.app, Day: k.day,
			BytesIn: int64(math.Round(p.bytesIn)), BytesOut: int64(math.Round(p.bytesOut)), Requests: int64(math.Round(p.requests))})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].AppID != rows[j].AppID {
			return rows[i].AppID < rows[j].AppID
		}
		return rows[i].Day < rows[j].Day
	})
	err := write(ctx, rows)
	if err == nil {
		d.pending = nil
		return
	}
	if log == nil {
		log = slog.Default()
	}
	if len(d.pending) > model.TrafficMaxPendingDays {
		log.Warn(fmt.Sprintf("traffic: %d days of app traffic could not be written and were dropped: %v", len(d.pending), err), "kind", "traffic")
		d.pending = nil
		return
	}
	log.Warn("traffic: the apps' traffic could not be written; it is tried again in a minute: "+err.Error(), "kind", "traffic")
}

// pendingFor sums the app's waiting traffic from day from on, with the
// first such day ("" when none).
func (d *trafficDays) pendingFor(app, from string) (sum trafficPoint, first string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for k, p := range d.pending {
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
	return sum, first
}

// keepTrafficDays adds a minute's traffic, by service, to its apps' days
// and writes what waits.
func (g *Gateway) keepTrafficDays(ctx context.Context, now time.Time, moved map[string]trafficPoint) {
	if g.store == nil {
		return
	}
	for app, p := range g.trafficByApp(ctx, moved) {
		g.trafficDays.add(app, now, p)
	}
	g.trafficDays.flush(ctx, now, g.store.AddAppTrafficDays, g.sleepLog())
}

// trafficByApp sums the services' traffic per app. Only apps with a
// namespace that names one of the services are asked for theirs.
func (g *Gateway) trafficByApp(ctx context.Context, moved map[string]trafficPoint) map[string]trafficPoint {
	if len(moved) == 0 {
		return nil
	}
	g.traffic.mu.Lock()
	cluster := g.traffic.cluster
	g.traffic.mu.Unlock()
	if cluster == nil {
		return nil
	}
	apps, err := g.ListApps(ctx)
	if err != nil {
		g.sleepLog().Warn("traffic: the apps could not be read, so this minute's traffic is not kept: "+err.Error(), "kind", "traffic")
		return nil
	}
	out := map[string]trafficPoint{}
	for _, a := range apps {
		if !a.Placed || a.Namespace == "" || !namesAny(moved, a.Namespace+"-") {
			continue
		}
		svcs, err := cluster.IngressServices(ctx, a.Namespace, a.ID)
		if err != nil {
			continue
		}
		seen := map[string]bool{}
		var sum trafficPoint
		for _, svc := range svcs {
			p, ok := moved[svc]
			if !ok || seen[svc] {
				continue
			}
			seen[svc] = true
			sum.requests += p.requests
			sum.bytesIn += p.bytesIn
			sum.bytesOut += p.bytesOut
		}
		if len(seen) > 0 {
			out[a.ID] = sum
		}
	}
	return out
}

// namesAny says a service in moved starts with prefix.
func namesAny(moved map[string]trafficPoint, prefix string) bool {
	for svc := range moved {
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
