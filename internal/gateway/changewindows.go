package gateway

// When an approved change may go live (the change queue, changes.go): in
// the team's change windows, never in a freeze. Everything here is pure:
// it reads the policy and a time, nothing else.
//
// Windows and freezes are wall-clock times in the team's zone. A window's
// start that falls in a daylight-saving gap is the first valid instant
// after it; a wall time that happens twice (the clocks going back) is its
// first. A window piece with less than model.ChangeWindowMinLeft left is
// skipped, so a go-live never starts just before a window closes.

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"time"
	_ "time/tzdata" // the zones, so a minimal box knows them too
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

var (
	clockRe    = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)
	freezeIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// dateLayout is a freeze's day.
const dateLayout = "2006-01-02"

// errNoWindow is why nothing can go live: no window is set, or every
// window ahead is frozen.
var errNoWindow = errors.New("no change window is open to it: an admin sets the windows under Team, Changes")

// interval is [from, to).
type interval struct{ from, to time.Time }

// clockMinutes is "HH:MM" as minutes after midnight.
func clockMinutes(s string) (int, bool) {
	m := clockRe.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	return int(m[1][0]-'0')*600 + int(m[1][1]-'0')*60 + int(m[2][0]-'0')*10 + int(m[2][1]-'0'), true
}

// policyZone is the policy's zone; "" is UTC.
func policyZone(p model.ChangePolicy) (*time.Location, error) {
	if p.TimeZone == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(p.TimeZone)
	if err != nil {
		return nil, fmt.Errorf("the time zone %.60q is not one this server knows", p.TimeZone)
	}
	return loc, nil
}

// wallInstant is the instant the clocks in loc read y-m-d plus minutes: a
// time in a gap is the first instant after it, and a time that happens
// twice is its first.
func wallInstant(y int, m time.Month, d, minutes int, loc *time.Location) time.Time {
	naive := time.Date(y, m, d, 0, minutes, 0, 0, time.UTC)
	want := naive.Format("2006-01-02 15:04")
	_, before := naive.Add(-36 * time.Hour).In(loc).Zone()
	_, after := naive.Add(36 * time.Hour).In(loc).Zone()
	var best time.Time
	for _, off := range []int{before, after} {
		c := naive.Add(-time.Duration(off) * time.Second)
		if c.In(loc).Format("2006-01-02 15:04") == want && (best.IsZero() || c.Before(best)) {
			best = c
		}
	}
	if !best.IsZero() {
		return best
	}
	// In a gap: the clocks jumped over it. Read as the old offset, the
	// time is past the jump; the zone it falls in starts at the jump.
	start, _ := naive.Add(-time.Duration(before) * time.Second).In(loc).ZoneBounds()
	return start
}

// freezeIntervals are the policy's freezes as instants.
func freezeIntervals(p model.ChangePolicy, loc *time.Location) []interval {
	var out []interval
	for _, f := range p.Freezes {
		from, err1 := time.Parse(dateLayout, f.From)
		to, err2 := time.Parse(dateLayout, f.To)
		if err1 != nil || err2 != nil {
			continue // checkChangePolicy refuses these
		}
		out = append(out, interval{
			from: wallInstant(from.Year(), from.Month(), from.Day(), 0, loc),
			to:   wallInstant(to.Year(), to.Month(), to.Day()+1, 0, loc),
		})
	}
	return out
}

// FreezeAt is the freeze in force at t, if any, and when the freezes end
// that follow it without a gap.
func FreezeAt(p model.ChangePolicy, t time.Time) (model.ChangeFreeze, time.Time, bool) {
	loc, err := policyZone(p)
	if err != nil {
		return model.ChangeFreeze{}, time.Time{}, false
	}
	ivs := freezeIntervals(p, loc)
	for i, iv := range ivs {
		if !t.Before(iv.from) && t.Before(iv.to) {
			return p.Freezes[i], thawAt(ivs, t), true
		}
	}
	return model.ChangeFreeze{}, time.Time{}, false
}

// thawAt is the first instant at or after t that no freeze covers.
func thawAt(freezes []interval, t time.Time) time.Time {
	for moved := true; moved; {
		moved = false
		for _, f := range freezes {
			if !t.Before(f.from) && t.Before(f.to) {
				t, moved = f.to, true
			}
		}
	}
	return t
}

// NextLiveTime is the first instant at or after now when an approved
// change may start going live: now when the policy has no windows (any
// time) and no freeze is on; else the start of the first window piece,
// outside every freeze, with at least model.ChangeWindowMinLeft left.
// errNoWindow when there is none: no window is set (deny), or none is
// open within model.ChangeSearchDays.
func NextLiveTime(p model.ChangePolicy, now time.Time) (time.Time, error) {
	loc, err := policyZone(p)
	if err != nil {
		return time.Time{}, err
	}
	freezes := freezeIntervals(p, loc)
	if p.AnyTime {
		return thawAt(freezes, now), nil
	}
	if len(p.Windows) == 0 {
		return time.Time{}, errNoWindow
	}
	local := now.In(loc)
	y, m, d := local.Date()
	var wins []interval
	// From the day before (a window that crosses midnight) to the search's end.
	for i := -1; i <= model.ChangeSearchDays; i++ {
		day := time.Date(y, m, d+i, 12, 0, 0, 0, time.UTC)
		for _, w := range p.Windows {
			if !slices.Contains(w.Days, day.Weekday()) {
				continue
			}
			start, ok1 := clockMinutes(w.Start)
			end, ok2 := clockMinutes(w.End)
			if !ok1 || !ok2 {
				continue // checkChangePolicy refuses these
			}
			endDay := day.Day()
			if end <= start {
				endDay++
			}
			iv := interval{
				from: wallInstant(day.Year(), day.Month(), day.Day(), start, loc),
				to:   wallInstant(day.Year(), day.Month(), endDay, end, loc),
			}
			if iv.to.After(now) {
				wins = append(wins, iv)
			}
		}
	}
	for _, piece := range cutOut(merge(wins), freezes) {
		from := piece.from
		if from.Before(now) {
			from = now
		}
		if piece.to.Sub(from) >= model.ChangeWindowMinLeft {
			return from, nil
		}
	}
	return time.Time{}, errNoWindow
}

// merge joins overlapping or touching intervals, sorted by start.
func merge(ivs []interval) []interval {
	sort.Slice(ivs, func(i, j int) bool { return ivs[i].from.Before(ivs[j].from) })
	var out []interval
	for _, iv := range ivs {
		if n := len(out); n > 0 && !iv.from.After(out[n-1].to) {
			if iv.to.After(out[n-1].to) {
				out[n-1].to = iv.to
			}
			continue
		}
		out = append(out, iv)
	}
	return out
}

// cutOut is ivs (sorted, apart) without the parts any freeze covers.
func cutOut(ivs, freezes []interval) []interval {
	out := ivs
	for _, f := range freezes {
		var next []interval
		for _, iv := range out {
			if !f.from.Before(iv.to) || !iv.from.Before(f.to) {
				next = append(next, iv)
				continue
			}
			if iv.from.Before(f.from) {
				next = append(next, interval{iv.from, f.from})
			}
			if f.to.Before(iv.to) {
				next = append(next, interval{f.to, iv.to})
			}
		}
		out = next
	}
	return out
}

// liveTimeOf is when a change of kind k approved now may go live, by its
// kind's rules: a kind that skips windows goes at once, after any freeze
// unless it skips those too.
func liveTimeOf(k model.ChangeKind, p model.ChangePolicy, now time.Time) (time.Time, error) {
	rule := model.ChangeKindRules[k]
	switch {
	case rule.SkipsWindows && rule.SkipsFreezes:
		return now, nil
	case rule.SkipsWindows:
		loc, err := policyZone(p)
		if err != nil {
			return time.Time{}, err
		}
		return thawAt(freezeIntervals(p, loc), now), nil
	}
	return NextLiveTime(p, now)
}

// CheckChangePolicy checks a policy as PUT /api/change-policy will: the
// console checks with it before it saves, so it never keeps a policy a
// server would refuse.
func CheckChangePolicy(p model.ChangePolicy) error { return checkChangePolicy(p) }

// checkChangePolicy checks a policy the console sends.
func checkChangePolicy(p model.ChangePolicy) error {
	switch {
	case p.Version < 1:
		return errors.New("the version must be 1 or more")
	case p.ContentHash == "" || len(p.ContentHash) > model.MaxChangePolicyHash:
		return fmt.Errorf("content_hash must be the policy's hash, at most %d characters", model.MaxChangePolicyHash)
	case p.TimeZone == "":
		return errors.New("time_zone must be the team's time zone, such as Europe/Amsterdam")
	case len(p.Windows) > model.MaxChangeWindows:
		return fmt.Errorf("a team may have at most %d change windows", model.MaxChangeWindows)
	case len(p.Freezes) > model.MaxChangeFreezes:
		return fmt.Errorf("a team may have at most %d freezes", model.MaxChangeFreezes)
	case len(p.Members) > model.MaxChangeMembers:
		return fmt.Errorf("the policy may list at most %d members", model.MaxChangeMembers)
	}
	if _, err := policyZone(p); err != nil {
		return err
	}
	for i, w := range p.Windows {
		if len(w.Days) == 0 || len(w.Days) > 7 {
			return fmt.Errorf("window %d needs 1 to 7 days", i+1)
		}
		for j, d := range w.Days {
			if d < time.Sunday || d > time.Saturday || slices.Contains(w.Days[:j], d) {
				return fmt.Errorf("window %d's days must be different weekdays, 0 (Sunday) to 6 (Saturday)", i+1)
			}
		}
		if _, ok := clockMinutes(w.Start); !ok {
			return fmt.Errorf("window %d's start must be a time like 09:00", i+1)
		}
		if _, ok := clockMinutes(w.End); !ok {
			return fmt.Errorf("window %d's end must be a time like 17:00", i+1)
		}
	}
	ids := map[string]bool{}
	for i, f := range p.Freezes {
		from, err1 := time.Parse(dateLayout, f.From)
		to, err2 := time.Parse(dateLayout, f.To)
		switch {
		case len(f.ID) > model.MaxChangeFreezeID || !freezeIDRe.MatchString(f.ID) || ids[f.ID]:
			return fmt.Errorf("freeze %d needs its own id: letters, digits, dots, dashes or underscores, at most %d", i+1, model.MaxChangeFreezeID)
		case err1 != nil || err2 != nil:
			return fmt.Errorf("freeze %d's from and to must be days like 2026-12-24", i+1)
		case to.Before(from):
			return fmt.Errorf("freeze %d ends before it starts", i+1)
		case utf8.RuneCountInString(f.Reason) > model.MaxChangeItem || !utf8.ValidString(f.Reason):
			return fmt.Errorf("freeze %d's reason may be at most %d characters", i+1, model.MaxChangeItem)
		}
		ids[f.ID] = true
	}
	seen := map[string]bool{}
	for i, m := range p.Members {
		switch {
		case !memberSubRe.MatchString(m.Account) || seen[m.Account]:
			return fmt.Errorf("member %d needs its own account id", i+1)
		case !slices.Contains(model.MemberRoles, m.Role):
			return fmt.Errorf("member %d's role must be admin, developer or contributor", i+1)
		case len(m.Email) > model.MaxChangeEmail:
			return fmt.Errorf("member %d's email is too long", i+1)
		}
		seen[m.Account] = true
	}
	return nil
}
