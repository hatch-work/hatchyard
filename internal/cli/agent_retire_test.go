package cli

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

// fakeShared is the shared instances as the retire round sees them.
type fakeShared struct {
	apps     []gateway.App
	dbs      map[string]string // instance -> DatabasesCommand output
	queryErr error
	marks    map[string]time.Time
	access   map[string]int
	there    map[string]bool
	retired  []string
}

func (f *fakeShared) env() *retireEnv {
	return &retireEnv{
		apps: func(context.Context) ([]gateway.App, error) { return f.apps, nil },
		query: func(_ context.Context, in string, _ []string) (string, error) {
			if !f.there[in] {
				return "", cluster.ErrNoSharedInstance
			}
			return f.dbs[in], f.queryErr
		},
		unusedSince: func(_ context.Context, in string) (time.Time, error) {
			if !f.there[in] {
				return time.Time{}, cluster.ErrNoSharedInstance
			}
			return f.marks[in], nil
		},
		mark: func(_ context.Context, in string, t time.Time) error {
			if t.IsZero() {
				delete(f.marks, in)
			} else {
				f.marks[in] = t
			}
			return nil
		},
		access: func(_ context.Context, in string) (int, error) { return f.access[in], nil },
		retire: func(_ context.Context, in string) ([]string, error) {
			f.retired = append(f.retired, in)
			f.there[in] = false
			return []string{"Deployment/" + in}, nil
		},
	}
}

func TestRetireSharedWaitsADayAndNeverTakesData(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := &fakeShared{dbs: map[string]string{"postgres": "ok\n", "mysql": "hy0123456789abcdef0123456789\nok\n"},
		marks: map[string]time.Time{}, access: map[string]int{}, there: map[string]bool{"postgres": true, "mysql": true}}
	env := f.env()

	// First seen empty: marked, not retired. MySQL holds a database.
	if r, err := retireShared(ctx, env, now); err != nil || len(r) != 0 {
		t.Fatalf("first look: %v %v", r, err)
	}
	if !f.marks["postgres"].Equal(now) || !f.marks["mysql"].IsZero() {
		t.Fatalf("marks: %v", f.marks)
	}
	// Not yet a day.
	if r, _ := retireShared(ctx, env, now.Add(23*time.Hour)); len(r) != 0 {
		t.Fatalf("retired early: %v", r)
	}
	// An app is recorded on it again (installing): the mark goes.
	f.apps = []gateway.App{{Name: "notes", State: "installing", Dependencies: []gateway.AppDependency{{As: "db", Shared: true, Instance: "postgres"}}}}
	if r, _ := retireShared(ctx, env, now.Add(25*time.Hour)); len(r) != 0 || !f.marks["postgres"].IsZero() {
		t.Fatalf("in use: %v %v", r, f.marks)
	}
	// Removed with its data: not in use. Marked again, retired a day on.
	f.apps[0].State = "removed"
	retireShared(ctx, env, now.Add(26*time.Hour))
	if r, err := retireShared(ctx, env, now.Add(50*time.Hour)); err != nil || !slices.Equal(r, []string{"postgres"}) {
		t.Fatalf("retire: %v %v", r, err)
	}
	if !slices.Equal(f.retired, []string{"postgres"}) {
		t.Fatalf("retired: %v", f.retired)
	}
	// MySQL's database stays, however long: it is never retired.
	if r, _ := retireShared(ctx, env, now.Add(1000*time.Hour)); len(r) != 0 {
		t.Fatalf("retired one holding a database: %v", r)
	}
}

func TestRetireSharedLeavesWhatItCannotRead(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	f := &fakeShared{dbs: map[string]string{"postgres": "ok\n"}, marks: map[string]time.Time{"postgres": now.Add(-48 * time.Hour)},
		access: map[string]int{}, there: map[string]bool{"postgres": true}}
	env := f.env()
	// The list cannot be read: not retired, and the wait starts again.
	f.queryErr = errors.New("the pod is not ready")
	if r, err := retireShared(ctx, env, now); len(r) != 0 || err == nil || !f.marks["postgres"].IsZero() {
		t.Fatalf("query error: %v %v %v", r, err, f.marks)
	}
	// An answer cut short is not "no databases".
	f.queryErr, f.dbs["postgres"] = nil, "hy01"
	f.marks["postgres"] = now.Add(-48 * time.Hour)
	if r, err := retireShared(ctx, env, now); len(r) != 0 || err == nil {
		t.Fatalf("cut short: %v %v", r, err)
	}
	// An app still has a way to it: not retired.
	f.dbs["postgres"] = "ok"
	f.access["postgres"] = 1
	f.marks["postgres"] = now.Add(-48 * time.Hour)
	if r, _ := retireShared(ctx, env, now); len(r) != 0 || !f.marks["postgres"].IsZero() {
		t.Fatalf("access left: %v %v", r, f.marks)
	}
}
