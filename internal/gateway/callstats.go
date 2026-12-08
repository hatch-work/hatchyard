package gateway

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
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
// Until defaults to now, Since to DefaultStatsRange before Until.
func (g *Gateway) CallStats(ctx context.Context, f CallFilter) (CallStats, error) {
	if f.Until.IsZero() {
		f.Until = time.Now()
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
	total := &counter{}
	tools := map[string]*counter{}
	type dayTool struct{ day, tool string }
	days := map[dayTool]*counter{}
	bundles := map[string]string{}
	err := g.store.EachCall(f, func(at time.Time, tool, bundle string, status Status, ms int64) {
		total.add(status, ms)
		if tools[tool] == nil {
			tools[tool] = &counter{}
			bundles[tool] = bundle
		}
		tools[tool].add(status, ms)
		k := dayTool{at.UTC().Format(time.DateOnly), tool}
		if days[k] == nil {
			days[k] = &counter{}
		}
		days[k].add(status, ms)
	})
	if err != nil {
		return CallStats{}, err
	}
	out := CallStats{InstallID: g.installID, Since: f.Since.UTC(), Until: f.Until.UTC(), RetainDays: g.RetainDays(),
		Totals: total.counts(), Tools: []ToolCounts{}, Days: []DayCounts{}}
	for tool, c := range tools {
		out.Tools = append(out.Tools, ToolCounts{Tool: tool, Bundle: bundles[tool], CallCounts: c.counts()})
	}
	sort.Slice(out.Tools, func(i, j int) bool { return out.Tools[i].Tool < out.Tools[j].Tool })
	for k, c := range days {
		out.Days = append(out.Days, DayCounts{Day: k.day, Tool: k.tool, Bundle: bundles[k.tool], CallCounts: c.counts()})
	}
	sort.Slice(out.Days, func(i, j int) bool {
		if out.Days[i].Day != out.Days[j].Day {
			return out.Days[i].Day < out.Days[j].Day
		}
		return out.Days[i].Tool < out.Days[j].Tool
	})
	return out, nil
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
		a.durs = append(a.durs, ms)
	case ResultError:
		a.c.Errors++
		a.durs = append(a.durs, ms)
	case ResultRunning:
		a.c.Running++
	default:
		a.c.Denied++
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

// callFilterFrom reads the dashboard's query: key (or client), tool,
// bundle, result, since, until, limit and before.
func callFilterFrom(q url.Values) (CallFilter, error) {
	f := CallFilter{KeyName: q.Get("key"), Tool: q.Get("tool"), Bundle: q.Get("bundle"), Result: q.Get("result"), Before: q.Get("before")}
	if f.KeyName == "" {
		f.KeyName = q.Get("client")
	}
	if f.Result != "" && model.StatusesOf(f.Result) == nil && !model.KnownStatus(Status(f.Result)) {
		return f, errBadFilter{"result must be ok, error, denied or running, or one status such as upstream_timeout"}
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
