package gateway

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// at is a wall time in zone, for the tests.
func at(t *testing.T, zone, s string) time.Time {
	t.Helper()
	loc, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func utc(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

var weekdays = []time.Weekday{time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday}

func TestNextLiveTime(t *testing.T) {
	const ams, ny = "Europe/Amsterdam", "America/New_York"
	office := []model.ChangeWindow{{Days: weekdays, Start: "09:00", End: "17:00"}}
	night := []model.ChangeWindow{{Days: []time.Weekday{time.Saturday}, Start: "22:00", End: "02:00"}}
	daily := []model.ChangeWindow{{Days: []time.Weekday{0, 1, 2, 3, 4, 5, 6}, Start: "22:00", End: "02:00"}}
	xmas := []model.ChangeFreeze{{ID: "xmas", From: "2026-12-24", To: "2026-12-26", Reason: "Christmas"}}
	for _, tc := range []struct {
		name string
		p    model.ChangePolicy
		now  time.Time
		want time.Time // zero: errNoWindow
	}{
		{"any time", model.ChangePolicy{TimeZone: ams, AnyTime: true}, at(t, ams, "2026-12-14 03:00"), at(t, ams, "2026-12-14 03:00")},
		{"any time in a freeze waits for its end", model.ChangePolicy{TimeZone: ams, AnyTime: true, Freezes: xmas}, at(t, ams, "2026-12-25 10:00"), at(t, ams, "2026-12-27 00:00")},
		{"freezes back to back are one", model.ChangePolicy{TimeZone: ams, AnyTime: true, Freezes: append([]model.ChangeFreeze{{ID: "nye", From: "2026-12-27", To: "2027-01-01"}}, xmas...)}, at(t, ams, "2026-12-25 10:00"), at(t, ams, "2027-01-02 00:00")},
		{"no windows set: nothing goes live", model.ChangePolicy{TimeZone: ams}, at(t, ams, "2026-12-14 10:00"), time.Time{}},
		{"before the window", model.ChangePolicy{TimeZone: ams, Windows: office}, at(t, ams, "2026-12-14 08:00"), at(t, ams, "2026-12-14 09:00")},
		{"inside the window", model.ChangePolicy{TimeZone: ams, Windows: office}, at(t, ams, "2026-12-14 12:00"), at(t, ams, "2026-12-14 12:00")},
		{"exactly the least time left", model.ChangePolicy{TimeZone: ams, Windows: office}, at(t, ams, "2026-12-14 16:50"), at(t, ams, "2026-12-14 16:50")},
		{"too little left", model.ChangePolicy{TimeZone: ams, Windows: office}, at(t, ams, "2026-12-14 16:55"), at(t, ams, "2026-12-15 09:00")},
		{"after Friday's window", model.ChangePolicy{TimeZone: ams, Windows: office}, at(t, ams, "2026-12-18 18:00"), at(t, ams, "2026-12-21 09:00")},
		{"the zone counts", model.ChangePolicy{TimeZone: ny, Windows: office}, utc(t, "2026-12-14T12:00:00Z"), at(t, ny, "2026-12-14 09:00")},
		{"crossing midnight, inside it", model.ChangePolicy{TimeZone: ams, Windows: night}, at(t, ams, "2026-12-13 01:00"), at(t, ams, "2026-12-13 01:00")},
		{"crossing midnight, too late in it", model.ChangePolicy{TimeZone: ams, Windows: night}, at(t, ams, "2026-12-13 01:55"), at(t, ams, "2026-12-19 22:00")},
		{"crossing midnight, before it", model.ChangePolicy{TimeZone: ams, Windows: night}, at(t, ams, "2026-12-12 21:00"), at(t, ams, "2026-12-12 22:00")},
		// Clocks go forward 02:00 -> 03:00 on 2026-03-08 in New York: a
		// start of 02:30 does not exist, so it is 03:00.
		{"a start in the spring gap", model.ChangePolicy{TimeZone: ny, Windows: []model.ChangeWindow{{Days: []time.Weekday{time.Sunday}, Start: "02:30", End: "04:00"}}}, at(t, ny, "2026-03-08 00:00"), utc(t, "2026-03-08T07:00:00Z")},
		{"a window wholly in the gap is none", model.ChangePolicy{TimeZone: ny, Windows: []model.ChangeWindow{{Days: []time.Weekday{time.Sunday}, Start: "02:00", End: "02:30"}}}, at(t, ny, "2026-03-08 00:00"), utc(t, "2026-03-15T06:00:00Z")},
		// Clocks go back 02:00 -> 01:00 on 2026-11-01: 01:30 happens twice,
		// and the window starts at the first.
		{"a start the clocks pass twice", model.ChangePolicy{TimeZone: ny, Windows: []model.ChangeWindow{{Days: []time.Weekday{time.Sunday}, Start: "01:30", End: "03:00"}}}, at(t, ny, "2026-11-01 00:00"), utc(t, "2026-11-01T05:30:00Z")},
		{"in the hour that repeats", model.ChangePolicy{TimeZone: ny, Windows: []model.ChangeWindow{{Days: []time.Weekday{time.Sunday}, Start: "01:30", End: "03:00"}}}, utc(t, "2026-11-01T06:40:00Z"), utc(t, "2026-11-01T06:40:00Z")},
		{"a freeze over the window's days", model.ChangePolicy{TimeZone: ams, Windows: office, Freezes: xmas}, at(t, ams, "2026-12-24 10:00"), at(t, ams, "2026-12-28 09:00")},
		{"a freeze in the middle of a window", model.ChangePolicy{TimeZone: ams, Windows: daily, Freezes: []model.ChangeFreeze{{ID: "f", From: "2026-12-25", To: "2026-12-25"}}}, at(t, ams, "2026-12-24 23:00"), at(t, ams, "2026-12-24 23:00")},
		{"too little left before a freeze", model.ChangePolicy{TimeZone: ams, Windows: daily, Freezes: []model.ChangeFreeze{{ID: "f", From: "2026-12-25", To: "2026-12-25"}}}, at(t, ams, "2026-12-24 23:55"), at(t, ams, "2026-12-26 00:00")},
		{"overlapping windows are one", model.ChangePolicy{TimeZone: ams, Windows: []model.ChangeWindow{{Days: weekdays, Start: "09:00", End: "09:08"}, {Days: weekdays, Start: "09:05", End: "09:12"}}}, at(t, ams, "2026-12-14 09:01"), at(t, ams, "2026-12-14 09:01")},
		{"every window ahead frozen", model.ChangePolicy{TimeZone: ams, Windows: office, Freezes: []model.ChangeFreeze{{ID: "f", From: "2026-12-01", To: "2028-12-31"}}}, at(t, ams, "2026-12-14 10:00"), time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NextLiveTime(tc.p, tc.now)
			if tc.want.IsZero() {
				if !errors.Is(err, errNoWindow) {
					t.Fatalf("got %v %v, want no window", got, err)
				}
				return
			}
			if err != nil || !got.Equal(tc.want) {
				t.Fatalf("got %v %v, want %v", got.UTC(), err, tc.want.UTC())
			}
		})
	}
}

func TestNextLiveTimeUnknownZone(t *testing.T) {
	if _, err := NextLiveTime(model.ChangePolicy{TimeZone: "Mars/Olympus", AnyTime: true}, time.Now()); err == nil {
		t.Fatal("an unknown zone is used")
	}
}

// Lock-downs and removals don't wait for a window; only a lock-down goes
// live in a freeze.
func TestLiveTimeOfKinds(t *testing.T) {
	const ams = "Europe/Amsterdam"
	p := model.ChangePolicy{TimeZone: ams, Windows: []model.ChangeWindow{{Days: weekdays, Start: "09:00", End: "17:00"}},
		Freezes: []model.ChangeFreeze{{ID: "x", From: "2026-12-24", To: "2026-12-26"}}}
	sat := at(t, ams, "2026-12-19 20:00")
	frozen := at(t, ams, "2026-12-25 12:00")
	for _, tc := range []struct {
		kind model.ChangeKind
		now  time.Time
		want time.Time
	}{
		{model.ChangeKindCode, sat, at(t, ams, "2026-12-21 09:00")},
		{model.ChangeKindSettings, sat, at(t, ams, "2026-12-21 09:00")},
		{model.ChangeKindLockdown, sat, sat},
		{model.ChangeKindRemove, sat, sat},
		{model.ChangeKindLockdown, frozen, frozen},
		{model.ChangeKindRemove, frozen, at(t, ams, "2026-12-27 00:00")},
		{model.ChangeKindCode, frozen, at(t, ams, "2026-12-28 09:00")},
	} {
		got, err := liveTimeOf(tc.kind, p, tc.now)
		if err != nil || !got.Equal(tc.want) {
			t.Errorf("%s at %v: got %v %v, want %v", tc.kind, tc.now, got, err, tc.want)
		}
	}
}

func TestFreezeAt(t *testing.T) {
	p := model.ChangePolicy{TimeZone: "Europe/Amsterdam", Freezes: []model.ChangeFreeze{{ID: "x", From: "2026-12-24", To: "2026-12-26", Reason: "Christmas"}}}
	if f, until, ok := FreezeAt(p, at(t, "Europe/Amsterdam", "2026-12-26 23:59")); !ok || f.ID != "x" || !until.Equal(at(t, "Europe/Amsterdam", "2026-12-27 00:00")) {
		t.Fatalf("in the freeze: %v %v %v", f, until, ok)
	}
	if _, _, ok := FreezeAt(p, at(t, "Europe/Amsterdam", "2026-12-27 00:00")); ok {
		t.Fatal("the day after is frozen")
	}
}

func TestCheckChangePolicy(t *testing.T) {
	good := model.ChangePolicy{Version: 1, ContentHash: "h", TimeZone: "Europe/Amsterdam",
		Windows: []model.ChangeWindow{{Days: weekdays, Start: "09:00", End: "17:00"}},
		Freezes: []model.ChangeFreeze{{ID: "x", From: "2026-12-24", To: "2026-12-26"}},
		Members: []model.ChangeMember{{Account: "7", Role: "admin"}, {Account: "8", Role: "developer", Approver: true}}}
	if err := checkChangePolicy(good); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		edit func(*model.ChangePolicy)
		want string
	}{
		"no version":     {func(p *model.ChangePolicy) { p.Version = 0 }, "version"},
		"no hash":        {func(p *model.ChangePolicy) { p.ContentHash = "" }, "content_hash"},
		"no zone":        {func(p *model.ChangePolicy) { p.TimeZone = "" }, "time_zone"},
		"unknown zone":   {func(p *model.ChangePolicy) { p.TimeZone = "Mars/Olympus" }, "time zone"},
		"no days":        {func(p *model.ChangePolicy) { p.Windows[0].Days = nil }, "days"},
		"a day twice":    {func(p *model.ChangePolicy) { p.Windows[0].Days = []time.Weekday{1, 1} }, "different weekdays"},
		"day 7":          {func(p *model.ChangePolicy) { p.Windows[0].Days = []time.Weekday{7} }, "different weekdays"},
		"bad start":      {func(p *model.ChangePolicy) { p.Windows[0].Start = "9:00" }, "start"},
		"bad end":        {func(p *model.ChangePolicy) { p.Windows[0].End = "24:00" }, "end"},
		"freeze reverse": {func(p *model.ChangePolicy) { p.Freezes[0].To = "2026-12-01" }, "ends before"},
		"freeze bad day": {func(p *model.ChangePolicy) { p.Freezes[0].From = "24-12-2026" }, "days like"},
		"freeze no id":   {func(p *model.ChangePolicy) { p.Freezes[0].ID = "" }, "id"},
		"member twice":   {func(p *model.ChangePolicy) { p.Members[1].Account = "7" }, "account"},
		"member role":    {func(p *model.ChangePolicy) { p.Members[0].Role = "owner" }, "role"},
		"too many windows": {func(p *model.ChangePolicy) {
			for range model.MaxChangeWindows {
				p.Windows = append(p.Windows, p.Windows[0])
			}
		}, "at most"},
	} {
		p := good
		p.Windows = append([]model.ChangeWindow{}, good.Windows...)
		p.Windows[0].Days = append([]time.Weekday{}, weekdays...)
		p.Freezes = append([]model.ChangeFreeze{}, good.Freezes...)
		p.Members = append([]model.ChangeMember{}, good.Members...)
		tc.edit(&p)
		if err := checkChangePolicy(p); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
