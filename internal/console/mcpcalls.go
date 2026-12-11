package console

// The Overview's MCP tool calls: a line of calls per day over callDays
// days (on a gateway older than v0.3.8, over the days the plan keeps, at
// most callDays), Recent tool calls of members' keys, and, on a workspace
// that builds code, the builds chart beside the line.

import (
	"context"
	"errors"
	"html/template"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const (
	// callDays is the days the MCP tool calls chart covers, today
	// included. On a gateway older than v0.3.8, a plan that keeps fewer
	// days gets a shorter chart.
	callDays = 14
	// maxStatKeys is how many API keys the chart reads the numbers of on
	// a gateway older than v0.3.8, the most recently used first: one read
	// per key, all at once.
	maxStatKeys = 25
	// recentRead is how many of the newest calls the Overview reads (for
	// Recent tool calls and the freshness version); recentShown how many
	// MCP tool calls it lists.
	recentRead  = 60
	recentShown = 10
)

// lineDay is one day of the MCP tool calls chart. Day is 2006-01-02 (UTC).
type lineDay struct {
	Label, Day string
	Calls      int
}

// mcpUsage is the workspace's MCP tool calls per day. Days holds callDays
// days, oldest first, the last labelled "Today"; from a gateway older than
// v0.3.8, min(callDays, ShownDays) days (callDays when ShownDays is not
// known).
type mcpUsage struct {
	Days              []lineDay
	Total, Keys, Peak int
	PeakDay           string
	PerKey            map[string]int // calls per API key in Days
	// ShownDays is how many days of tool call records the gateway shows:
	// its stats' retain_days, a name kept for older gateways, which has
	// carried the days shown (audit.visible_days) since v0.3.11. 0: not known.
	ShownDays int
}

// recentCall is one row of Recent tool calls.
type recentCall struct {
	ID, When, At, Tool, App, Key, MemberName, Result, Reason, Duration string
	Member                                                             Avatar
	HasMember                                                          bool
	Refused                                                            bool
}

// mcpView is the Overview's MCP tool calls section.
type mcpView struct {
	// Span is the number of days in the title; Chart the line, "" when
	// the numbers are not known; Line the figures above it.
	Span  int
	Chart template.HTML
	Line  string
	// Recent is Recent tool calls, when CallsRead.
	Recent    []recentCall
	CallsRead bool
	// Kept is "Shown for <n> days on this plan.", "" when not known.
	Kept string
	// Calls is the Activity page's address.
	Calls string
	// Builds is the builds chart and BuildsLine its figures, only when the
	// workspace builds code.
	Builds     template.HTML
	BuildsLine string
	BuildsCode bool
	// Quiet is no MCP tool calls in the chart's days: the page says so in
	// a line instead of drawing an empty chart. NoBuilds is the same for
	// the builds chart.
	Quiet, NoBuilds bool
}

// spanOf is how many days the chart covers for a plan keeping retain days.
func spanOf(retain int) int {
	if retain > 0 && retain < callDays {
		return retain
	}
	return callDays
}

// usageTTL is how long a workspace's MCP tool calls per day are used
// before they are read again: the chart moves by the day, and on an older
// gateway each read costs one scan of the call log per API key.
const usageTTL = 60 * time.Second

// usageEntry is one workspace's cached numbers, read at at for the UTC day
// day.
type usageEntry struct {
	u   mcpUsage
	at  time.Time
	day string
}

// statKey reports whether k's calls count in the chart: any key but the
// operator's, the box's agent and the console's own overview keys, revoked
// keys included (their calls are still in the log and in Recent tool
// calls).
func statKey(k gateway.Key) bool {
	switch {
	case k.Name == "", k.Name == gateway.OperatorGrant, k.Name == gateway.AgentKeyName, strings.HasPrefix(k.Name, overviewKeyPrefix):
		return false
	case slices.Contains(k.Grants, gateway.OperatorGrant):
		return false
	}
	return true
}

// mcpUsageCached is mcpUsageOf, used for usageTTL within the same UTC day.
// A failed read is not kept.
func (s *Server) mcpUsageCached(ctx context.Context, in *Install, c *client.Client, keys []gateway.Key) (mcpUsage, error) {
	now := s.now()
	day := now.UTC().Format(time.DateOnly)
	s.usageMu.Lock()
	e, ok := s.usage[in.ID]
	s.usageMu.Unlock()
	if age := now.Sub(e.at); ok && e.day == day && age >= 0 && age < usageTTL {
		return e.u, nil
	}
	// Concurrent misses share one read, not tied to one browser.
	v, err, _ := s.usageFlight.Do(in.ID, func() (any, error) {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gatewayTimeout)
		defer cancel()
		u, err := s.mcpUsageOf(rctx, c, keys, now)
		if err != nil {
			return u, err
		}
		s.usageMu.Lock()
		if s.usage == nil {
			s.usage = map[string]usageEntry{}
		}
		s.usage[in.ID] = usageEntry{u: u, at: now, day: day}
		s.usageMu.Unlock()
		return u, nil
	})
	u, _ := v.(mcpUsage)
	return u, err
}

// usageDrop forgets a removed workspace's numbers.
func (s *Server) usageDrop(id string) {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	delete(s.usage, id)
}

// mcpUsageOf reads the workspace's MCP tool calls per day and per API key.
// A gateway from v0.3.8 answers it in one read: the last callDays days
// from its daily numbers, members' keys only, by key. An older one ignores
// those asks (its answer is not Daily); then the numbers are read per key
// (mcpUsagePerKey) over the days the plan keeps.
func (s *Server) mcpUsageOf(ctx context.Context, c *client.Client, keys []gateway.Key, now time.Time) (mcpUsage, error) {
	st, err := c.CallStats(ctx, gateway.CallFilter{Days: callDays, ExcludeInternal: true, GroupByKey: true})
	if err != nil {
		return mcpUsage{}, err
	}
	if !st.Daily {
		return s.mcpUsagePerKey(ctx, c, keys, now, st.RetainDays)
	}
	y, m, d := now.UTC().Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	u := mcpUsage{PerKey: map[string]int{}, ShownDays: st.RetainDays}
	first := today.AddDate(0, 0, -(callDays - 1)).Format(time.DateOnly)
	perDay := map[string]int{}
	for _, dc := range st.Days {
		if dc.Day >= first {
			perDay[dc.Day] += int(dc.Calls)
		}
	}
	for _, kc := range st.Keys {
		u.PerKey[kc.Key] += int(kc.Calls)
	}
	u.Days = chartDays(today, callDays, perDay)
	u.sum()
	return u, nil
}

// mcpUsagePerKey is mcpUsageOf on a gateway older than v0.3.8: it reads
// the MCP tool calls of each key that counts (statKey) and was used since
// the chart's first day (at most maxStatKeys, the most recently used
// first), all at once, and adds them up per day over min(callDays, the
// days the gateway shows). shown is the days it shows, as the first
// read said.
func (s *Server) mcpUsagePerKey(ctx context.Context, c *client.Client, keys []gateway.Key, now time.Time, shown int) (mcpUsage, error) {
	y, m, d := now.UTC().Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	day0 := today.AddDate(0, 0, -(callDays - 1))
	var ai []gateway.Key
	for _, k := range keys {
		// A key not used since the first day has no calls to add.
		if statKey(k) && !k.LastUsedAt.IsZero() && !k.LastUsedAt.Before(day0) {
			ai = append(ai, k)
		}
	}
	slices.SortStableFunc(ai, func(a, b gateway.Key) int { return b.LastUsedAt.Compare(a.LastUsedAt) })
	ai = ai[:min(len(ai), maxStatKeys)]
	u := mcpUsage{PerKey: map[string]int{}, ShownDays: shown}
	if len(ai) == 0 {
		u.Days = chartDays(today, spanOf(u.ShownDays), nil)
		return u, nil
	}
	stats := make([]gateway.CallStats, len(ai))
	errs := make([]error, len(ai))
	var wg sync.WaitGroup
	for i, k := range ai {
		wg.Go(func() { stats[i], errs[i] = c.CallStats(ctx, gateway.CallFilter{KeyName: k.Name, Since: day0}) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return mcpUsage{}, err
	}
	for _, st := range stats {
		if st.RetainDays > 0 {
			u.ShownDays = st.RetainDays
			break
		}
	}
	span := spanOf(u.ShownDays)
	first := today.AddDate(0, 0, -(span - 1)).Format(time.DateOnly)
	perDay := map[string]int{}
	for i, st := range stats {
		for _, dc := range st.Days {
			if dc.Day < first {
				continue
			}
			perDay[dc.Day] += int(dc.Calls)
			u.PerKey[ai[i].Name] += int(dc.Calls)
		}
	}
	u.Days = chartDays(today, span, perDay)
	u.sum()
	return u, nil
}

// sum works out the figures above the chart from Days and PerKey: the
// total, the keys that made calls and the peak day.
func (u *mcpUsage) sum() {
	for _, n := range u.PerKey {
		if n > 0 {
			u.Keys++
		}
	}
	for _, d := range u.Days {
		u.Total += d.Calls
		if d.Calls > 0 && d.Calls >= u.Peak {
			at, _ := time.Parse(time.DateOnly, d.Day)
			u.Peak, u.PeakDay = d.Calls, at.Format("Jan 2")
		}
	}
}

// chartDays lays calls per day out on span days ending today.
func chartDays(today time.Time, span int, perDay map[string]int) []lineDay {
	out := make([]lineDay, span)
	for i := range out {
		at := today.AddDate(0, 0, i-(span-1))
		day := at.Format(time.DateOnly)
		out[i] = lineDay{Label: at.Format("Jan 2"), Day: day, Calls: perDay[day]}
	}
	out[span-1].Label = "Today"
	return out
}

// usageLine is the figures above the chart: "220 calls · 2 API keys ·
// peak 31 on Dec 5", or "" with no calls (the chart says so).
func usageLine(u mcpUsage) string {
	if u.Total == 0 {
		return ""
	}
	return plural(u.Total, "call", "calls") + " · " + plural(u.Keys, "API key", "API keys") + " · peak " + strconv.Itoa(u.Peak) + " on " + u.PeakDay
}

// callReason says why a call did not complete, for the Result's hover.
func callReason(status string) string {
	switch status {
	case "refused":
		return "This API key is not allowed to call this tool."
	case "rate_limited":
		return "This API key made too many calls in a short time. It can call again in a moment."
	case "not_found":
		return "No app in this workspace has a tool by that name."
	case "upstream_timeout":
		return "The app took too long to answer."
	case "upstream_error", "handler_error":
		return "The app could not complete the call."
	case "unauthenticated":
		return "The API key was not valid."
	case "revoked":
		return "The API key was revoked."
	}
	return callWords(status) + "."
}

// callTime is when a call was made: the time today, else the day too.
func callTime(at, now time.Time) string {
	at, now = at.UTC(), now.UTC()
	if at.Format(time.DateOnly) == now.Format(time.DateOnly) {
		return at.Format("15:04:05")
	}
	return at.Format("Jan 2 15:04")
}

// recentCalls is Recent tool calls: the newest MCP tool calls in calls
// (newest first), each with its app, API key and the member who made the
// key. Every member sees the key's name and its maker's name and avatar
// (personName: never the email address).
func (s *Server) recentCalls(in *Install, calls []gateway.Call, apps []gateway.App) []recentCall {
	byName := map[string]string{}
	for _, a := range apps {
		byName[a.Name] = a.Name
	}
	var members map[string]Membership
	now := s.now()
	var out []recentCall
	for _, c := range calls {
		if len(out) == recentShown {
			break
		}
		if !aiCall(c) {
			continue
		}
		if members == nil {
			members = s.keyMembers(in.TeamID, in)
		}
		bundle := c.Bundle
		if bundle == "" {
			bundle, _, _ = strings.Cut(c.Tool, ".")
		}
		rc := recentCall{ID: strconv.FormatInt(c.ID, 10), When: callTime(c.At, now), At: day(c.At), Tool: shorten(c.Tool),
			Duration: strconv.FormatInt(c.DurationMS, 10) + " ms", Result: "Done"}
		switch {
		case byName[bundle] != "":
			rc.App = shorten(byName[bundle])
		case platformTitles[bundle] != "":
			rc.App = platformTitles[bundle]
		default:
			rc.App = shorten(bundle)
		}
		if c.Status != gateway.StatusOK {
			rc.Result, rc.Reason, rc.Refused = callWords(string(c.Status)), callReason(string(c.Status)), true
		}
		rc.Key, rc.MemberName = shorten(c.KeyName), "Not known"
		if m, known := members[c.KeyName]; known {
			rc.MemberName = personName(m.Email)
			rc.Member, rc.HasMember = avatarOf(m.AccountID, m.Email, m.AvatarStyle, m.AvatarColour, m.AvatarPhoto), true
		}
		out = append(out, rc)
	}
	return out
}

// keyMembers maps each API key name to the team member who made it, from
// the console's "key_created" rows for this workspace (any of the team's
// rows for the same gateway), the newest maker of a name first.
func (s *Server) keyMembers(teamID int64, in *Install) map[string]Membership {
	out := map[string]Membership{}
	members, err := s.store.TeamMembers(teamID)
	if err != nil || len(members) == 0 {
		return out
	}
	rows := map[string]bool{in.ID: true}
	if ins, err := s.store.ListInstalls(teamID); err == nil {
		for _, o := range ins {
			if o.InstallID != "" && o.InstallID == in.InstallID {
				rows[o.ID] = true
			}
		}
	}
	byID := map[int64]Membership{}
	var ids []int64
	for _, m := range members {
		byID[m.AccountID] = m
		ids = append(ids, m.AccountID)
	}
	audit, err := s.store.AuditOf(ids, []string{"key_created"}, 500)
	if err != nil {
		return out
	}
	for _, a := range audit { // newest first
		rest, ok := strings.CutPrefix(a.Detail, "install ")
		if !ok {
			continue
		}
		row, name, ok := strings.Cut(rest, " key ")
		if !ok || !rows[row] || name == "" {
			continue
		}
		if _, seen := out[name]; !seen {
			out[name] = byID[a.AccountID]
		}
	}
	return out
}

// buildsChart is the builds chart and its figures from the workspace's
// cached read: "<n> passed · <n> stopped by a check · <n> repositories".
func (s *Server) buildsChart(in *Install) (template.HTML, string) {
	daily := map[string][2]int{}
	repos := map[string]bool{}
	if c, err := s.store.OverviewCache(in.ID); err == nil {
		if sn := decodeSnap(c.Body); sn != nil {
			for _, r := range sn.Repos {
				repos[r.Name] = true
			}
			for _, d := range sn.Daily {
				x := daily[d.Day]
				daily[d.Day] = [2]int{x[0] + d.Passed, x[1] + d.Failed}
				repos[d.Repo] = true
			}
		}
	}
	days := lastDays(daily, s.now())
	passed, stopped := 0, 0
	for _, d := range days {
		passed += d.Passed
		stopped += d.Failed
	}
	line := ""
	if passed+stopped > 0 {
		line = strconv.Itoa(passed) + " passed · " + strconv.Itoa(stopped) + " stopped by a check · " + plural(len(repos), "repository", "repositories")
	}
	return stackedBars(days), line
}

// mcpSection fills the Overview's MCP tool calls section from its reads:
// the call log (errC its error), the apps and the numbers per key (errU).
func (s *Server) mcpSection(in *Install, calls []gateway.Call, errC error, apps []gateway.App, u mcpUsage, errU error) *mcpView {
	v := &mcpView{Span: callDays, Calls: "/installs/" + in.ID + "/calls"}
	v.BuildsCode = s.workspaceBuildsCode(in.TeamID, in)
	if v.BuildsCode {
		v.Builds, v.BuildsLine = s.buildsChart(in)
		v.NoBuilds = v.BuildsLine == ""
	}
	if errU == nil {
		v.Span = len(u.Days)
		v.Line = usageLine(u)
		w := lineWide
		if v.BuildsCode {
			w = lineNarrow
		}
		v.Chart = drawCallsLine(u, w)
		v.Quiet = u.Total == 0
		if u.ShownDays > 0 {
			v.Kept = "Shown for " + plural(u.ShownDays, "day", "days") + " on this plan."
		}
	}
	if errC == nil {
		v.CallsRead = true
		v.Recent = s.recentCalls(in, calls, apps)
	}
	return v
}
