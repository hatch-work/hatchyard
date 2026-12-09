package backup

import (
	"context"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// Before may skip an item for one round (a sleeping app nobody used): its
// status stays as it was, and the other items go as usual.
func TestScheduledBeforeSkips(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	c.secrets["hatchyard/hatchyard-master-key"] = map[string][]byte{"key": []byte("k")}
	items := []Item{pgItem(t), GatewayItem()}
	var st model.BackupStatus
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	sched := Schedule{Minute: 7, PruneEvery: 24 * time.Hour, VerifyEvery: 7 * 24 * time.Hour}
	if failed := r.Scheduled(context.Background(), items, &st, sched, func() time.Time { return now }); failed != 0 {
		t.Fatalf("failed %d", failed)
	}
	first := st.Items[0].LastGood
	var seen []time.Time
	r.Before = func(_ context.Context, it Item, lastGood time.Time) bool {
		if it.ID == items[0].ID {
			seen = append(seen, lastGood)
			return true
		}
		return false
	}
	later := now.Add(time.Hour)
	if failed := r.Scheduled(context.Background(), items, &st, sched, func() time.Time { return later }); failed != 0 {
		t.Fatalf("failed %d", failed)
	}
	if len(seen) != 1 || !seen[0].Equal(first) {
		t.Fatalf("Before saw %v, want the last good backup %v", seen, first)
	}
	if !st.Items[0].LastGood.Equal(first) || st.Items[0].LastError != "" || len(st.Items[0].Snapshots) != 1 {
		t.Errorf("the skipped item changed: %+v", st.Items[0])
	}
	if !st.Items[1].LastGood.Equal(later) {
		t.Errorf("the other item was not backed up: %+v", st.Items[1])
	}
}
