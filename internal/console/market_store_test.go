package console

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

// marketEnv is an env with one account, its team id, and a helper that adds
// a done template install for that team at a time.
func marketEnv(t *testing.T) (*testEnv, int64, int64) {
	e := newEnv(t, "root@example.test")
	acct := e.addAccount("dev@example.test", "pw-pw-pw-pw", false)
	var team int64
	if err := e.store.db.QueryRow(`SELECT team_id FROM memberships WHERE account_id = ?`, acct).Scan(&team); err != nil {
		t.Fatal(err)
	}
	return e, acct, team
}

func addTemplateInstall(t *testing.T, e *testEnv, team int64, id, tmpl, state string, at time.Time) {
	t.Helper()
	_, err := e.store.db.Exec(`INSERT INTO template_installs (id, team_id, stack_id, stack_url, install_row, account_id, template, name, app_id, plan_json, state, started_at, created_at, updated_at)
		VALUES (?, ?, 'stk', 'https://gw.example.test', 'row', 1, ?, ?, 'app', '{}', ?, ?, ?, ?)`,
		id, team, tmpl, id, state, ts(at), ts(at), ts(at))
	if err != nil {
		t.Fatal(err)
	}
}

func addInstallRow(t *testing.T, e *testEnv, acct, team int64, at time.Time) {
	t.Helper()
	_, err := e.store.db.Exec(`INSERT INTO installs (id, account_id, team_id, name, url, install_id, sealed_key, created_at) VALUES ('i1', ?, ?, 'Box', 'https://a.example.test', 'gw-a', X'0a', ?)`, acct, team, ts(at))
	if err != nil {
		t.Fatal(err)
	}
}

func TestLikeNeedsWorkspace(t *testing.T) {
	e, acct, _ := marketEnv(t)
	err := e.store.SetLike(acct, "template", "blog", true, e.clock.Now())
	if !errors.Is(err, ErrNoWorkspace) {
		t.Fatalf("err = %v, want ErrNoWorkspace", err)
	}
	// Unliking is always allowed.
	if err := e.store.SetLike(acct, "template", "blog", false, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
}

func TestLikeOncePerAccount(t *testing.T) {
	e, acct, team := marketEnv(t)
	now := e.clock.Now()
	addInstallRow(t, e, acct, team, now)
	for i := 0; i < 2; i++ {
		if err := e.store.SetLike(acct, "template", "blog", true, now); err != nil {
			t.Fatal(err)
		}
	}
	c, err := e.store.MarketCounts(now)
	if err != nil {
		t.Fatal(err)
	}
	if c["template/blog"].Likes != 1 {
		t.Fatalf("likes = %d, want 1", c["template/blog"].Likes)
	}
	if ok, err := e.store.Liked(acct, "template", "blog"); err != nil || !ok {
		t.Fatalf("Liked = %v, %v", ok, err)
	}
	if err := e.store.SetLike(acct, "template", "blog", false, now); err != nil {
		t.Fatal(err)
	}
	c, _ = e.store.MarketCounts(now)
	if c["template/blog"].Likes != 0 {
		t.Fatalf("likes = %d, want 0", c["template/blog"].Likes)
	}
	if ok, _ := e.store.Liked(acct, "template", "blog"); ok {
		t.Fatal("still liked")
	}
}

func TestInstallCountedAfter24h(t *testing.T) {
	e, _, team := marketEnv(t)
	t0 := e.clock.Now()
	addTemplateInstall(t, e, team, "t1", "blog", "done", t0)
	addTemplateInstall(t, e, team, "t2", "wiki", "running", t0)
	e.srv.countInstallsOnce(t0.Add(23 * time.Hour))
	c, err := e.store.MarketCounts(t0.Add(23 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(c) != 0 {
		t.Fatalf("counted too early: %v", c)
	}
	late := t0.Add(25 * time.Hour)
	e.srv.countInstallsOnce(late)
	e.srv.countInstallsOnce(late)
	c, _ = e.store.MarketCounts(late)
	if got := c["template/blog"]; got.Week != 1 || got.Total != 1 {
		t.Fatalf("blog = %+v", got)
	}
	if _, ok := c["template/wiki"]; ok {
		t.Fatal("a running install was counted")
	}
}

func TestAppInstallCounted(t *testing.T) {
	e, _, team := marketEnv(t)
	t0 := e.clock.Now()
	for _, r := range []struct{ id, recipe string }{{"a1", "ghost"}, {"a2", ""}} {
		if err := e.store.InsertStackApp(stackApp{TeamID: team, StackID: "stk", AppID: r.id, URL: "https://gw.example.test", KeySHA256: "x", AppName: r.id, Recipe: r.recipe, CreatedAt: t0}); err != nil {
			t.Fatal(err)
		}
	}
	late := t0.Add(25 * time.Hour)
	e.srv.countInstallsOnce(late)
	c, _ := e.store.MarketCounts(late)
	if len(c) != 1 || c["app/ghost"].Total != 1 {
		t.Fatalf("counts = %v", c)
	}
}

func TestWeekWindow(t *testing.T) {
	e, _, team := marketEnv(t)
	t0 := e.clock.Now()
	if err := e.store.CountInstall(team, "app", "ghost", t0); err != nil {
		t.Fatal(err)
	}
	c, _ := e.store.MarketCounts(t0.Add(8 * 24 * time.Hour))
	if got := c["app/ghost"]; got.Week != 0 || got.Total != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestCountsCarryNoAccounts(t *testing.T) {
	typ := reflect.TypeOf(MarketCounts{})
	for i := 0; i < typ.NumField(); i++ {
		switch typ.Field(i).Name {
		case "Likes", "Week", "Total":
		default:
			t.Fatalf("unexpected field %s", typ.Field(i).Name)
		}
		if typ.Field(i).Type.Kind() != reflect.Int {
			t.Fatalf("field %s is not a count", typ.Field(i).Name)
		}
	}
}
