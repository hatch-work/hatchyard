package backup

import (
	"hash/fnv"
	"strconv"
	"time"
)

// Retention is how many snapshots of each item are kept (Ruling B6).
type Retention struct {
	Hourly, Daily, Weekly int
}

// DefaultRetention keeps every hourly snapshot for 2 days, one a day for
// 30 days and one a week for 12 weeks.
var DefaultRetention = Retention{Hourly: 48, Daily: 30, Weekly: 12}

// forgetArgs are restic's forget arguments for r, grouped by stack and
// tags (one series per item and reason), with the prune that frees space.
func (r Retention) forgetArgs(host string) []string {
	return []string{"forget", "--json", "--host", host, "--group-by", "host,tags",
		"--keep-hourly", strconv.Itoa(r.Hourly), "--keep-daily", strconv.Itoa(r.Daily), "--keep-weekly", strconv.Itoa(r.Weekly),
		"--prune"}
}

// Schedule is when the agent runs backups, prunes and test restores.
type Schedule struct {
	// Minute is the stack's minute past each hour, from its install id,
	// so many stacks do not all write at :00.
	Minute int
	// PruneEvery and VerifyEvery are how often old snapshots are pruned
	// (a day) and every item is test-restored (a week).
	PruneEvery, VerifyEvery time.Duration
}

// NewSchedule is the schedule of the stack with this install id.
func NewSchedule(installID string) Schedule {
	h := fnv.New32a()
	h.Write([]byte(installID))
	return Schedule{Minute: int(h.Sum32() % 60), PruneEvery: 24 * time.Hour, VerifyEvery: 7 * 24 * time.Hour}
}

// Next is the first backup time after now: the stack's minute in the
// current hour if it is still ahead, or in the next hour.
func (s Schedule) Next(now time.Time) time.Time {
	t := now.Truncate(time.Hour).Add(time.Duration(s.Minute) * time.Minute)
	if !t.After(now) {
		t = t.Add(time.Hour)
	}
	return t
}

// Due reports whether last, the time of the last run of something done
// every every, is old enough to run again.
func Due(last, now time.Time, every time.Duration) bool {
	return last.IsZero() || now.Sub(last) >= every
}
