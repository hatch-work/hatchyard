package gateway

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// The activity dashboard's reads: a filtered, paged call list and the
// numbers per tool and per day. Both take the same filter. See
// docs/connect-your-ai.md, "The activity API".

// DefaultStatsRange is the time CallStats covers when the filter sets no
// Since; MaxStatsRange is the longest it covers.
const (
	DefaultStatsRange = 7 * 24 * time.Hour
	MaxStatsRange     = 366 * 24 * time.Hour
)

// errBadFilter is a filter the gateway refuses, with the reason.
type errBadFilter struct{ msg string }

func (e errBadFilter) Error() string { return e.msg }

// CallStats sums up the audit log for the filter over [Since, Until):
// Until defaults to now, Since to DefaultStatsRange before Until. With
// f.Days set it reads the last Days UTC days from the daily roll-up
// instead (dailyStats).
func (g *Gateway) CallStats(ctx context.Context, f CallFilter) (CallStats, error) {
	if f.Days != 0 {
		return g.dailyStats(ctx, f)
	}
	if f.Until.IsZero() {
		f.Until = g.now()
	}
	if f.Since.IsZero() {
		f.Since = f.Until.Add(-DefaultStatsRange)
	}
	if !f.Since.Before(f.Until) {
		return CallStats{}, errBadFilter{"since must be before until"}
	}
	if f.Until.Sub(f.Since) > MaxStatsRange {
		return CallStats{}, errBadFilter{"the numbers cover at most 366 days at a time; narrow since and until"}
	}
	f.Limit, f.Before = 0, ""
	kinds, err := g.scopeKeys(ctx, &f)
	if err != nil {
		return CallStats{}, err
	}
	// The answer covers the range asked for; rows older than VisibleDays
	// are left out of it.
	asked := f.Since
	g.limitVisible(&f)
	a := newStatsAgg(f.GroupByKey, true)
	err = g.store.EachCall(f, func(at time.Time, key, tool, bundle string, status Status, ms int64) {
		a.addCall(at.UTC().Format(time.DateOnly), key, tool, bundle, status, ms)
	})
	if err != nil {
		return CallStats{}, err
	}
	out := a.stats(kinds)
	out.InstallID, out.Since, out.Until, out.RetainDays = g.installID, asked.UTC(), f.Until.UTC(), g.VisibleDays()
	return out, nil
}

// dailyStats is CallStats for f.Days: the last Days UTC days, today
// included. A day already rolled up is read from the roll-up; today, and
// any day not rolled up yet, from the audit log. The roll-up keeps no
// durations, so p50 and p95 are 0 throughout.
func (g *Gateway) dailyStats(ctx context.Context, f CallFilter) (CallStats, error) {
	switch {
	case f.Days < 1 || f.Days > MaxCallDays:
		return CallStats{}, errBadFilter{"days must be a whole number from 1 to " + strconv.Itoa(MaxCallDays)}
	case !f.Since.IsZero() || !f.Until.IsZero():
		return CallStats{}, errBadFilter{"days cannot be combined with since or until; use one or the other"}
	case f.Result != "":
		return CallStats{}, errBadFilter{"days cannot be combined with result: the daily counts keep each result's total, not a filter by it"}
	}
	kinds, err := g.scopeKeys(ctx, &f)
	if err != nil {
		return CallStats{}, err
	}
	now := g.now().UTC()
	today := utcDay(now)
	first := today.AddDate(0, 0, -(f.Days - 1))
	rolled, err := g.store.CallDaysRolled(first.Format(time.DateOnly))
	if err != nil {
		return CallStats{}, err
	}
	a := newStatsAgg(f.GroupByKey, false)
	// Nothing older than VisibleDays: a day that ended before it is left
	// out, and the day it falls in is counted from the rows after it.
	visible := g.visibleFrom()
	var fromRollup []string
	for d := first; !d.After(today); d = d.AddDate(0, 0, 1) {
		day := d.Format(time.DateOnly)
		next := d.AddDate(0, 0, 1)
		if !next.After(visible) {
			continue
		}
		if rolled[day] && !d.Before(visible) {
			fromRollup = append(fromRollup, day)
			continue
		}
		raw := f
		raw.Since, raw.Until, raw.Limit, raw.Before = d, next, 0, ""
		if d.Before(visible) {
			raw.Since = visible
		}
		if err := g.store.EachCall(raw, func(_ time.Time, key, tool, bundle string, status Status, ms int64) {
			a.addCall(day, key, tool, bundle, status, ms)
		}); err != nil {
			return CallStats{}, err
		}
	}
	if err := g.store.EachCallDay(f, fromRollup, a.addDay); err != nil {
		return CallStats{}, err
	}
	out := a.stats(kinds)
	out.InstallID, out.Since, out.Until, out.RetainDays, out.Daily = g.installID, first, now, g.VisibleDays(), true
	return out, nil
}

// utcDay is the start of t's UTC day.
func utcDay(t time.Time) time.Time {
	y, m, d := t.UTC().Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

// KeyKindOf is what a key is (a KeyKind word), from what the gateway
// already knows of it: its grants, the box's agent key, a console setup
// key (IsSetupKey), or a name of the form "<bundle>-<secret>" whose value
// is kept as that bundle's secret (toolKeys, from the store's
// SecretKeyNames), which is how a key is made for an installed bundle.
func KeyKindOf(k Key, toolKeys map[string]bool) string {
	switch {
	case IsAgent(k) || k.Name == AgentKeyName:
		return KeyKindAgent
	case k.IsOperator():
		return KeyKindOperator
	case k.IsObserver():
		return KeyKindObserver
	case IsSetupKey(k):
		return KeyKindSetup
	case toolKeys[k.Name]:
		return KeyKindTool
	}
	return KeyKindMember
}

// setupKeyName is the exact form of the names the console gives its
// short-lived template keys (internal/console, templates_flow.go and
// templates_run.go): "tmpl-plan-" and 10 hex digits for the key that reads
// what the tools already hold, and "tmpl-", the first 12 hex digits of the
// template install's ID, "-" (setting up) or "-rm-" (removing), and 6 hex
// digits for the key that sets an app up or removes it.
var setupKeyName = regexp.MustCompile(`^tmpl-(?:plan-[0-9a-f]{10}|[0-9a-f]{12}(?:-|-rm-)[0-9a-f]{6})$`)

// IsSetupKey reports whether k is one of the console's short-lived keys
// for setting up or removing an app from a template: a name of exactly
// that form, and an expiry, since the console makes every one of them to
// expire. A key named like one that never expires stays a member's key.
func IsSetupKey(k Key) bool {
	return !k.ExpiresAt.IsZero() && setupKeyName.MatchString(k.Name)
}

// KeyKinds is the kind of every key name the gateway has given out,
// revoked keys included, since their calls are still in the log. A name
// that more than one key had is internal when any of them was.
func (g *Gateway) KeyKinds(ctx context.Context) (map[string]string, error) {
	keys, err := g.store.ListKeys()
	if err != nil {
		return nil, err
	}
	toolKeys, err := g.store.SecretKeyNames()
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		kind := KeyKindOf(k, toolKeys)
		if prev, ok := out[k.Name]; !ok || prev == KeyKindMember {
			out[k.Name] = kind
		}
	}
	return out, nil
}

// scopeKeys narrows f to members' keys when it leaves out internal ones,
// and returns the key kinds when the answer needs them (nil otherwise).
func (g *Gateway) scopeKeys(ctx context.Context, f *CallFilter) (map[string]string, error) {
	if !f.ExcludeInternal && !f.GroupByKey {
		return nil, nil
	}
	kinds, err := g.KeyKinds(ctx)
	if err != nil {
		return nil, err
	}
	if f.ExcludeInternal {
		var want map[string]bool
		if f.Keys != nil {
			want = map[string]bool{}
			for _, k := range f.Keys {
				want[k] = true
			}
		}
		members := []string{}
		for name, kind := range kinds {
			if kind == KeyKindMember && (want == nil || want[name]) {
				members = append(members, name)
			}
		}
		// Members' access tokens (tokens.go) have no store row: all of
		// them, or those asked for by name.
		if want == nil {
			f.TokenMembers = true
		} else {
			for name := range want {
				if strings.HasPrefix(name, MemberKeyPrefix) {
					members = append(members, name)
				}
			}
		}
		sort.Strings(members)
		f.Keys = members
	}
	return kinds, nil
}

// statsAgg adds calls up per tool, per tool and day, and (when grouped)
// per key and per key and day.
type statsAgg struct {
	durations bool
	total     *counter
	tools     map[string]*counter
	bundles   map[string]string
	days      map[[2]string]*counter // day, tool
	keys      map[string]*counter    // nil unless grouped by key
	keyDays   map[[2]string]*counter // day, key
}

func newStatsAgg(byKey, durations bool) *statsAgg {
	a := &statsAgg{durations: durations, total: &counter{}, tools: map[string]*counter{}, bundles: map[string]string{}, days: map[[2]string]*counter{}}
	if byKey {
		a.keys, a.keyDays = map[string]*counter{}, map[[2]string]*counter{}
	}
	return a
}

func counterIn[K comparable](m map[K]*counter, k K) *counter {
	if m[k] == nil {
		m[k] = &counter{}
	}
	return m[k]
}

// counters are the counters one row adds to.
func (a *statsAgg) counters(day, key, tool, bundle string) []*counter {
	if _, ok := a.bundles[tool]; !ok {
		a.bundles[tool] = bundle
	}
	out := []*counter{a.total, counterIn(a.tools, tool), counterIn(a.days, [2]string{day, tool})}
	if a.keys != nil {
		out = append(out, counterIn(a.keys, key), counterIn(a.keyDays, [2]string{day, key}))
	}
	return out
}

// addCall adds one audit row.
func (a *statsAgg) addCall(day, key, tool, bundle string, status Status, ms int64) {
	if !a.durations {
		ms = -1
	}
	for _, c := range a.counters(day, key, tool, bundle) {
		c.add(status, ms)
	}
}

// addDay adds one roll-up row.
func (a *statsAgg) addDay(d store.CallDay) {
	for _, c := range a.counters(d.Day, d.KeyName, d.Tool, d.Bundle) {
		c.c.Calls += d.Calls
		c.c.OK += d.OK
		c.c.Errors += d.Errors
		c.c.Denied += d.Denied
		c.c.Running += d.Running
	}
}

// stats is the sorted answer; kinds names each key's kind.
func (a *statsAgg) stats(kinds map[string]string) CallStats {
	out := CallStats{Totals: a.total.counts(), Tools: []ToolCounts{}, Days: []DayCounts{}}
	for tool, c := range a.tools {
		out.Tools = append(out.Tools, ToolCounts{Tool: tool, Bundle: a.bundles[tool], CallCounts: c.counts()})
	}
	sort.Slice(out.Tools, func(i, j int) bool { return out.Tools[i].Tool < out.Tools[j].Tool })
	for k, c := range a.days {
		out.Days = append(out.Days, DayCounts{Day: k[0], Tool: k[1], Bundle: a.bundles[k[1]], CallCounts: c.counts()})
	}
	sort.Slice(out.Days, func(i, j int) bool {
		if out.Days[i].Day != out.Days[j].Day {
			return out.Days[i].Day < out.Days[j].Day
		}
		return out.Days[i].Tool < out.Days[j].Tool
	})
	if a.keys == nil {
		return out
	}
	out.Keys, out.KeyDays = []KeyCounts{}, []KeyDayCounts{}
	for key, c := range a.keys {
		out.Keys = append(out.Keys, KeyCounts{Key: key, Kind: kindOfName(kinds, key), CallCounts: c.counts()})
	}
	sort.Slice(out.Keys, func(i, j int) bool { return out.Keys[i].Key < out.Keys[j].Key })
	for k, c := range a.keyDays {
		out.KeyDays = append(out.KeyDays, KeyDayCounts{Day: k[0], Key: k[1], CallCounts: c.counts()})
	}
	sort.Slice(out.KeyDays, func(i, j int) bool {
		if out.KeyDays[i].Day != out.KeyDays[j].Day {
			return out.KeyDays[i].Day < out.KeyDays[j].Day
		}
		return out.KeyDays[i].Key < out.KeyDays[j].Key
	})
	return out
}

// rollupGrace is how long after a UTC day ends it is rolled up, so calls
// still running at midnight have finished.
const rollupGrace = 15 * time.Minute

// RollUpCalls counts every finished UTC day of the last MaxCallDays that
// is not rolled up yet into the daily roll-up, and drops the roll-up's
// days older than that. Prune calls it before it deletes audit rows.
func (g *Gateway) RollUpCalls(ctx context.Context) error {
	_, err := g.rollUp(g.now())
	return err
}

// rollUp is RollUpCalls at now. keepFrom is the start of the earliest day
// of the window that is not rolled up (today when every finished day is):
// the audit rows from then on must stay until it is.
func (g *Gateway) rollUp(now time.Time) (keepFrom time.Time, err error) {
	today := utcDay(now)
	first := today.AddDate(0, 0, -(MaxCallDays - 1))
	rolled, err := g.store.CallDaysRolled(first.Format(time.DateOnly))
	if err != nil {
		return first, err
	}
	keepFrom = today
	var errs []error
	for d := first; d.Before(today); d = d.AddDate(0, 0, 1) {
		day := d.Format(time.DateOnly)
		if rolled[day] {
			continue
		}
		if now.Before(d.AddDate(0, 0, 1).Add(rollupGrace)) {
			keepFrom = minTime(keepFrom, d)
			continue
		}
		if err := g.store.RollUpCallDay(day); err != nil {
			errs = append(errs, err)
			keepFrom = minTime(keepFrom, d)
		}
	}
	if _, err := g.store.DeleteCallDaysBefore(first.Format(time.DateOnly)); err != nil {
		errs = append(errs, err)
	}
	return keepFrom, errors.Join(errs...)
}

func minTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// counter adds up calls; durations only of calls that reached the tool.
type counter struct {
	c    CallCounts
	durs []int64
}

func (a *counter) add(status Status, ms int64) {
	a.c.Calls++
	switch model.ResultOf(status) {
	case ResultOK:
		a.c.OK++
		a.keep(ms)
	case ResultError:
		a.c.Errors++
		a.keep(ms)
	case ResultRunning:
		a.c.Running++
	default:
		a.c.Denied++
	}
}

// keep records a duration; a negative one is not known.
func (a *counter) keep(ms int64) {
	if ms >= 0 {
		a.durs = append(a.durs, ms)
	}
}

func (a *counter) counts() CallCounts {
	c := a.c
	if n := c.OK + c.Errors; n > 0 {
		c.ErrorRate = float64(c.Errors) / float64(n)
	}
	sort.Slice(a.durs, func(i, j int) bool { return a.durs[i] < a.durs[j] })
	c.P50MS = nearestRank(a.durs, 0.50)
	c.P95MS = nearestRank(a.durs, 0.95)
	return c
}

// nearestRank is the p-th percentile of sorted values: the smallest value
// with at least p of them at or below it. 0 for none.
func nearestRank(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[max(0, min(i, len(sorted)-1))]
}

// callFilterFrom reads the dashboard's query: key (or client), keys,
// tool, bundle, result, since, until, limit and before, and exclude,
// group and days.
func callFilterFrom(q url.Values) (CallFilter, error) {
	f := CallFilter{KeyName: q.Get("key"), Tool: q.Get("tool"), Bundle: q.Get("bundle"), Result: q.Get("result"), Before: q.Get("before")}
	if f.KeyName == "" {
		f.KeyName = q.Get("client")
	}
	if f.Result != "" && model.StatusesOf(f.Result) == nil && !model.KnownStatus(Status(f.Result)) {
		return f, errBadFilter{"result must be ok, error, denied or running, or one status such as upstream_timeout"}
	}
	if q.Has("keys") {
		f.Keys = []string{}
		for _, k := range strings.Split(q.Get("keys"), ",") {
			if k = strings.TrimSpace(k); k != "" {
				f.Keys = append(f.Keys, k)
			}
		}
	}
	switch q.Get("exclude") {
	case "":
	case "internal":
		f.ExcludeInternal = true
	default:
		return f, errBadFilter{"exclude must be internal: it leaves out the calls of the console's, the agent's and installed tools' own keys"}
	}
	switch q.Get("group") {
	case "":
	case "key":
		f.GroupByKey = true
	default:
		return f, errBadFilter{"group must be key"}
	}
	if s := q.Get("days"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > MaxCallDays {
			return f, errBadFilter{"days must be a whole number from 1 to " + strconv.Itoa(MaxCallDays)}
		}
		f.Days = n
	}
	for _, p := range []struct {
		name string
		into *time.Time
	}{{"since", &f.Since}, {"until", &f.Until}} {
		if s := q.Get(p.name); s != "" {
			t, err := time.Parse(time.RFC3339, s)
			if err != nil {
				return f, errBadFilter{p.name + " must be a time like 2026-01-31T12:00:00Z"}
			}
			*p.into = t
		}
	}
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > MaxCallPage {
			return f, errBadFilter{"limit must be a whole number from 1 to " + strconv.Itoa(MaxCallPage)}
		}
		f.Limit = n
	}
	return f, nil
}

// writeFilterError answers a refused filter with 400 and anything else
// with 500.
func writeFilterError(w http.ResponseWriter, err error) {
	var bad errBadFilter
	switch {
	case errors.As(err, &bad):
		writeError(w, http.StatusBadRequest, bad.msg)
	case errors.Is(err, store.ErrBadCursor):
		writeError(w, http.StatusBadRequest, "before must be the next value of an earlier page, unchanged")
	default:
		writeError(w, http.StatusInternalServerError, "the audit log could not be read")
	}
}

// GET /api/calls/page: one page of the filtered audit log.
func (g *Gateway) apiCallPage(w http.ResponseWriter, r *http.Request) {
	f, err := callFilterFrom(r.URL.Query())
	if err != nil {
		writeFilterError(w, err)
		return
	}
	page, err := g.CallPage(r.Context(), f)
	if err != nil {
		writeFilterError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// GET /api/calls/stats: the numbers per tool and per day.
func (g *Gateway) apiCallStats(w http.ResponseWriter, r *http.Request) {
	f, err := callFilterFrom(r.URL.Query())
	if err != nil {
		writeFilterError(w, err)
		return
	}
	stats, err := g.CallStats(r.Context(), f)
	if err != nil {
		writeFilterError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

// kindOfName is the kind of the key called name: from kinds, or member for
// the principal of a member's access token (tokens.go), which has no store
// row; "" when unknown.
func kindOfName(kinds map[string]string, name string) string {
	if k, ok := kinds[name]; ok {
		return k
	}
	if strings.HasPrefix(name, MemberKeyPrefix) {
		return KeyKindMember
	}
	return ""
}
