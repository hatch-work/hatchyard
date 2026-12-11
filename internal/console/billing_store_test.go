package console

import (
	"errors"
	"testing"
	"time"
)

// billingStoreEnv is an env with one team admin and the team's id.
func billingStoreEnv(t *testing.T) (*testEnv, int64, int64) {
	t.Helper()
	e := newEnv(t, "root@example.test")
	acct := e.addAccount("owner@example.test", "pw-pw-pw-pw", false)
	var team int64
	if err := e.store.db.QueryRow(`SELECT team_id FROM memberships WHERE account_id = ?`, acct).Scan(&team); err != nil {
		t.Fatal(err)
	}
	return e, acct, team
}

func testCheckout(team, acct int64, id, session string, at time.Time) billingCheckout {
	return billingCheckout{ID: id, TeamID: team, AccountID: acct, Plan: "standard", Interval: "month", SessionID: session, State: checkoutOpen, CreatedAt: at}
}

func testSub(team int64, id, status string, periodEnd time.Time, stamp int64) billingSub {
	return billingSub{TeamID: team, SubscriptionID: id, Plan: "standard", Interval: "month", Status: status, PeriodEnd: periodEnd, StripeUpdated: stamp}
}

func TestBillingMigrationIsLast(t *testing.T) {
	e := newEnv(t, "root@example.test")
	var version int
	if err := e.store.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != len(migrations) {
		t.Fatalf("version %d (%v), want %d", version, err, len(migrations))
	}
	for _, tbl := range []string{"billing_customers", "billing_subscriptions", "billing_checkouts", "stripe_events",
		"billing_holds", "billing_held_apps", "mail_outbox", "console_problems"} {
		var n int
		if err := e.store.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, tbl).Scan(&n); err != nil || n != 1 {
			t.Errorf("table %s: %d (%v)", tbl, n, err)
		}
	}
	for _, col := range []struct{ tbl, name string }{
		{"orders", "paid_ref"}, {"orders", "create_attempts"}, {"billing_subscriptions", "ended_at"}, {"mail_outbox", "last_try_at"},
	} {
		var n int
		if err := e.store.db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, col.tbl, col.name).Scan(&n); err != nil || n != 1 {
			t.Errorf("column %s.%s: %d (%v)", col.tbl, col.name, n, err)
		}
	}
	for _, name := range []string{"orders_paid_ref", "billing_checkouts_team", "billing_checkouts_paid", "billing_held_apps_team", "mail_outbox_unsent"} {
		var idx int
		if err := e.store.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, name).Scan(&idx); err != nil || idx != 1 {
			t.Errorf("index %s: %d (%v)", name, idx, err)
		}
	}
}

func TestApplyPaidCheckoutOnce(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	c := testCheckout(team, acct, "chk1", "cs_test_1", now)
	if err := st.CreateCheckout(c); err != nil {
		t.Fatal(err)
	}
	sub := testSub(team, "sub_1", "active", now.Add(30*24*time.Hour), 100)
	applied, err := st.ApplyPaidCheckout(c, "cus_1", sub, "standard", now)
	if err != nil || !applied {
		t.Fatalf("first apply: %v %v", applied, err)
	}
	if cus, err := st.BillingCustomer(team); err != nil || cus != "cus_1" {
		t.Fatalf("customer %q %v", cus, err)
	}
	got, err := st.Subscription(team)
	if err != nil || got.SubscriptionID != "sub_1" || got.Status != "active" || got.StripeUpdated != 100 ||
		!got.PeriodEnd.Equal(sub.PeriodEnd) || got.PastDueSince != nil || got.EndedAt != nil || !got.UpdatedAt.Equal(now) {
		t.Fatalf("subscription %+v %v", got, err)
	}
	if bySub, err := st.SubscriptionByStripeID("sub_1"); err != nil || bySub.TeamID != team {
		t.Fatalf("by stripe id %+v %v", bySub, err)
	}
	ck, err := st.CheckoutBySession("cs_test_1")
	if err != nil || ck.State != checkoutPaid || ck.TeamID != team {
		t.Fatalf("checkout %+v %v", ck, err)
	}

	before := dbSnapshot(t, st.db)
	other := testSub(team, "sub_2", "active", now.Add(60*24*time.Hour), 500)
	applied, err = st.ApplyPaidCheckout(c, "cus_2", other, "standard", now.Add(time.Hour))
	if err != nil || applied {
		t.Fatalf("second apply: %v %v", applied, err)
	}
	if after := dbSnapshot(t, st.db); after != before {
		t.Fatalf("the second apply changed the database:\n%s\n---\n%s", before, after)
	}
}

func TestApplyPaidCheckoutReplacesEarlierSubscription(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	old := testCheckout(team, acct, "chk-old", "cs_old", now)
	if err := st.CreateCheckout(old); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyPaidCheckout(old, "cus_1", testSub(team, "sub_old", "active", now, 100), "standard", now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateSubscription(testSub(team, "sub_old", "canceled", now, 200), "standard", now); err != nil {
		t.Fatal(err)
	}
	c := testCheckout(team, acct, "chk-new", "cs_new", now)
	if err := st.CreateCheckout(c); err != nil {
		t.Fatal(err)
	}
	later := now.Add(48 * time.Hour)
	if applied, err := st.ApplyPaidCheckout(c, "cus_1", testSub(team, "sub_new", "active", later.Add(720*time.Hour), 50), "standard", later); err != nil || !applied {
		t.Fatalf("re-subscribe: %v %v", applied, err)
	}
	got, err := st.Subscription(team)
	if err != nil || got.SubscriptionID != "sub_new" || got.Status != "active" || got.EndedAt != nil || got.StripeUpdated != 50 {
		t.Fatalf("subscription %+v %v", got, err)
	}
	if _, err := st.SubscriptionByStripeID("sub_old"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old subscription: %v", err)
	}
}

func TestApplyPaidCheckoutNeverLowersEnterprise(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	if _, err := st.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	c := testCheckout(team, acct, "chk1", "cs_1", now)
	if err := st.CreateCheckout(c); err != nil {
		t.Fatal(err)
	}
	if applied, err := st.ApplyPaidCheckout(c, "cus_1", testSub(team, "sub_1", "active", now, 1), "standard", now); err != nil || !applied {
		t.Fatalf("apply: %v %v", applied, err)
	}
	if plan, err := st.TeamPlan(team); err != nil || plan != "enterprise" {
		t.Fatalf("plan after checkout %q %v", plan, err)
	}
	if written, err := st.UpdateSubscription(testSub(team, "sub_1", "active", now, 2), "standard", now); err != nil || !written {
		t.Fatalf("update: %v %v", written, err)
	}
	if plan, err := st.TeamPlan(team); err != nil || plan != "enterprise" {
		t.Fatalf("plan after update %q %v", plan, err)
	}
}

func TestUpdateSubscriptionOnlyNewerOrEqual(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	c := testCheckout(team, acct, "chk1", "cs_1", now)
	if err := st.CreateCheckout(c); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyPaidCheckout(c, "cus_1", testSub(team, "sub_1", "active", now, 200), "standard", now); err != nil {
		t.Fatal(err)
	}
	before := dbSnapshot(t, st.db)
	if written, err := st.UpdateSubscription(testSub(team, "sub_1", "past_due", now, 199), "standard", now); err != nil || written {
		t.Fatalf("older write: %v %v", written, err)
	}
	if written, err := st.UpdateSubscription(testSub(team, "sub_other", "canceled", now, 900), "standard", now); err != nil || written {
		t.Fatalf("another subscription's write: %v %v", written, err)
	}
	if after := dbSnapshot(t, st.db); after != before {
		t.Fatalf("a refused write changed the database:\n%s\n---\n%s", before, after)
	}
	sub := testSub(team, "sub_1", "active", now, 200)
	sub.CancelAtPeriodEnd = true
	if written, err := st.UpdateSubscription(sub, "standard", now); err != nil || !written {
		t.Fatalf("equal write: %v %v", written, err)
	}
	if got, _ := st.Subscription(team); !got.CancelAtPeriodEnd {
		t.Fatalf("equal write not kept: %+v", got)
	}
	sub.StripeUpdated, sub.Plan, sub.Interval = 201, "plus", "year"
	if written, err := st.UpdateSubscription(sub, "standard", now); err != nil || !written {
		t.Fatalf("newer write: %v %v", written, err)
	}
	if got, _ := st.Subscription(team); got.Plan != "plus" || got.Interval != "year" || got.StripeUpdated != 201 {
		t.Fatalf("newer write not kept: %+v", got)
	}
}

func TestPastDueSinceAndEndedAt(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	t0 := e.clock.Now()
	c := testCheckout(team, acct, "chk1", "cs_1", t0)
	if err := st.CreateCheckout(c); err != nil {
		t.Fatal(err)
	}
	end := t0.Add(30 * 24 * time.Hour)
	if _, err := st.ApplyPaidCheckout(c, "cus_1", testSub(team, "sub_1", "active", end, 1), "standard", t0); err != nil {
		t.Fatal(err)
	}
	stamp := int64(1)
	write := func(status string, periodEnd, at time.Time) billingSub {
		t.Helper()
		stamp++
		if written, err := st.UpdateSubscription(testSub(team, "sub_1", status, periodEnd, stamp), "standard", at); err != nil || !written {
			t.Fatalf("%s: %v %v", status, written, err)
		}
		got, err := st.Subscription(team)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	same := func(p *time.Time, want time.Time) bool { return p != nil && p.Equal(want) }

	t1 := t0.Add(time.Hour)
	if got := write("past_due", end, t1); !same(got.PastDueSince, t1) {
		t.Fatalf("past_due: %v", got.PastDueSince)
	}
	t2 := t1.Add(72 * time.Hour)
	if got := write("unpaid", end, t2); !same(got.PastDueSince, t1) {
		t.Fatalf("unpaid: %v, want %v", got.PastDueSince, t1)
	}
	if got := write("active", end, t2.Add(time.Hour)); got.PastDueSince != nil {
		t.Fatalf("active: %v", got.PastDueSince)
	}

	t3 := t2.Add(10 * 24 * time.Hour)
	if got := write("canceled", t3.Add(-5*24*time.Hour), t3); !same(got.EndedAt, t3) {
		t.Fatalf("canceled after the period end: %v, want %v", got.EndedAt, t3)
	}
	if got := write("canceled", t3.Add(-5*24*time.Hour), t3.Add(time.Hour)); !same(got.EndedAt, t3) {
		t.Fatalf("second canceled write: %v, want %v", got.EndedAt, t3)
	}

	// A fresh team, canceled before its period ends: ended_at is the period end.
	e2, acct2, team2 := billingStoreEnv(t)
	c2 := testCheckout(team2, acct2, "chk2", "cs_2", t0)
	if err := e2.store.CreateCheckout(c2); err != nil {
		t.Fatal(err)
	}
	if _, err := e2.store.ApplyPaidCheckout(c2, "cus_2", testSub(team2, "sub_2", "active", end, 1), "standard", t0); err != nil {
		t.Fatal(err)
	}
	if written, err := e2.store.UpdateSubscription(testSub(team2, "sub_2", "canceled", t3.Add(5*24*time.Hour), 2), "standard", t3); err != nil || !written {
		t.Fatal(written, err)
	}
	if got, _ := e2.store.Subscription(team2); !same(got.EndedAt, t3.Add(5*24*time.Hour)) {
		t.Fatalf("canceled before the period end: %v", got.EndedAt)
	}
}

func TestStripeEventDedupe(t *testing.T) {
	e := newEnv(t, "root@example.test")
	st := e.store
	now := e.clock.Now()
	if fresh, err := st.NoteStripeEvent("evt_1", "checkout.session.completed", now); err != nil || !fresh {
		t.Fatalf("first: %v %v", fresh, err)
	}
	if fresh, err := st.NoteStripeEvent("evt_1", "checkout.session.completed", now); err != nil || fresh {
		t.Fatalf("second: %v %v", fresh, err)
	}
	if err := st.ForgetStripeEvent("evt_1"); err != nil {
		t.Fatal(err)
	}
	if fresh, err := st.NoteStripeEvent("evt_1", "checkout.session.completed", now); err != nil || !fresh {
		t.Fatalf("after forget: %v %v", fresh, err)
	}
}

func TestCheckoutOfAnotherTeamIsNotFound(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	other := e.addAccount("other@example.test", "pw-pw-pw-pw", false)
	var otherTeam int64
	if err := st.db.QueryRow(`SELECT team_id FROM memberships WHERE account_id = ?`, other).Scan(&otherTeam); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCheckout(testCheckout(team, acct, "chk1", "", now)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Checkout(otherTeam, "chk1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other team: %v", err)
	}
	got, err := st.Checkout(team, "chk1")
	if err != nil || got.SessionID != "" || got.State != checkoutOpen || got.Plan != "standard" || !got.CreatedAt.Equal(now) {
		t.Fatalf("own team: %+v %v", got, err)
	}
	if _, err := st.CheckoutBySession(""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty session: %v", err)
	}
	if err := st.SetCheckoutSession("chk1", "cs_1"); err != nil {
		t.Fatal(err)
	}
	if got, err := st.CheckoutBySession("cs_1"); err != nil || got.ID != "chk1" {
		t.Fatalf("by session: %+v %v", got, err)
	}
}

func TestExpireCheckoutOnlyOpen(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	paid := testCheckout(team, acct, "chk-paid", "cs_paid", now)
	open := testCheckout(team, acct, "chk-open", "cs_open", now)
	for _, c := range []billingCheckout{paid, open} {
		if err := st.CreateCheckout(c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.ApplyPaidCheckout(paid, "cus_1", testSub(team, "sub_1", "active", now, 1), "standard", now); err != nil {
		t.Fatal(err)
	}
	for _, sess := range []string{"cs_paid", "cs_open"} {
		if err := st.ExpireCheckout(sess); err != nil {
			t.Fatal(err)
		}
	}
	if c, _ := st.CheckoutBySession("cs_paid"); c.State != checkoutPaid {
		t.Fatalf("paid checkout: %s", c.State)
	}
	c, _ := st.CheckoutBySession("cs_open")
	if c.State != checkoutExpired {
		t.Fatalf("open checkout: %s", c.State)
	}
	// An expired checkout is never applied.
	if applied, err := st.ApplyPaidCheckout(c, "cus_1", testSub(team, "sub_2", "active", now, 9), "standard", now); err != nil || applied {
		t.Fatalf("apply expired: %v %v", applied, err)
	}
}

func TestBillingCustomerUpsert(t *testing.T) {
	e, _, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	if _, err := st.BillingCustomer(team); !errors.Is(err, ErrNotFound) {
		t.Fatalf("none yet: %v", err)
	}
	for _, id := range []string{"cus_1", "cus_2"} {
		if err := st.PutBillingCustomer(team, id, now); err != nil {
			t.Fatal(err)
		}
		if got, err := st.BillingCustomer(team); err != nil || got != id {
			t.Fatalf("customer %q %v, want %s", got, err, id)
		}
	}
}

// addPaidOrder adds an order for team in state, paid by the checkout session ref.
func addPaidOrder(t *testing.T, e *testEnv, acct, team int64, id, state, ref string) {
	t.Helper()
	now := ts(e.clock.Now())
	var paidRef any
	if ref != "" {
		paidRef = ref
	}
	_, err := e.store.db.Exec(`INSERT INTO orders (id, account_id, team_id, name, state, token_expires_at, region, size, image, paid_ref, created_at, updated_at)
		VALUES (?, ?, ?, 'Box', ?, ?, 'r', 's', 'i', ?, ?, ?)`, id, acct, team, state, now, paidRef, now, now)
	if err != nil {
		t.Fatal(err)
	}
}

func TestPaidCheckoutsWithoutOrder(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	ids := func() []string {
		t.Helper()
		cs, err := st.PaidCheckoutsWithoutOrder()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range cs {
			out = append(out, c.ID)
		}
		return out
	}
	c1 := testCheckout(team, acct, "chk1", "cs_1", now)
	if err := st.CreateCheckout(c1); err != nil {
		t.Fatal(err)
	}
	if got := ids(); len(got) != 0 {
		t.Fatalf("an open checkout is listed: %v", got)
	}
	if _, err := st.ApplyPaidCheckout(c1, "cus_1", testSub(team, "sub_1", "active", now, 1), "standard", now); err != nil {
		t.Fatal(err)
	}
	if got := ids(); len(got) != 1 || got[0] != "chk1" {
		t.Fatalf("paid without order: %v", got)
	}
	addPaidOrder(t, e, acct, team, "o1", "creating", "cs_1")
	if got := ids(); len(got) != 0 {
		t.Fatalf("paid with its order: %v", got)
	}

	// The team pays again while its server is live (R8): no order, not listed.
	if _, err := st.UpdateSubscription(testSub(team, "sub_1", "canceled", now, 2), "standard", now); err != nil {
		t.Fatal(err)
	}
	c2 := testCheckout(team, acct, "chk2", "cs_2", now.Add(time.Hour))
	if err := st.CreateCheckout(c2); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyPaidCheckout(c2, "cus_1", testSub(team, "sub_2", "active", now, 1), "standard", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := ids(); len(got) != 0 {
		t.Fatalf("a team with a live server is listed: %v", got)
	}

	// Its server is deleted after it cancels again: the old checkout never
	// orders a server for a canceled subscription.
	if _, err := st.db.Exec(`UPDATE orders SET state = 'deleted' WHERE id = 'o1'`); err != nil {
		t.Fatal(err)
	}
	if got := ids(); len(got) != 1 || got[0] != "chk2" {
		t.Fatalf("active team with no live server: %v", got)
	}
	// Only an active subscription orders: past due or unpaid, no server.
	for i, status := range []string{"past_due", "unpaid"} {
		if _, err := st.UpdateSubscription(testSub(team, "sub_2", status, now, int64(3+i)), "standard", now); err != nil {
			t.Fatal(err)
		}
		if got := ids(); len(got) != 0 {
			t.Fatalf("a %s team is listed: %v", status, got)
		}
	}
	if _, err := st.UpdateSubscription(testSub(team, "sub_2", "active", now, 5), "standard", now); err != nil {
		t.Fatal(err)
	}
	if got := ids(); len(got) != 1 || got[0] != "chk2" {
		t.Fatalf("active again: %v", got)
	}
	if _, err := st.UpdateSubscription(testSub(team, "sub_2", "canceled", now, 6), "standard", now); err != nil {
		t.Fatal(err)
	}
	if got := ids(); len(got) != 0 {
		t.Fatalf("a canceled team is listed: %v", got)
	}
}

func TestHoldsAndHeldApps(t *testing.T) {
	e, _, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	if _, _, err := st.Hold(team); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no hold yet: %v", err)
	}
	if err := st.PutHold(team, holdUnpaid, now); err != nil {
		t.Fatal(err)
	}
	if err := st.PutHold(team, holdUnpaid, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if reason, at, err := st.Hold(team); err != nil || reason != holdUnpaid || !at.Equal(now) {
		t.Fatalf("hold %q %v %v", reason, at, err)
	}
	later := now.Add(2 * time.Hour)
	if err := st.PutHold(team, holdEnded, later); err != nil {
		t.Fatal(err)
	}
	if reason, at, err := st.Hold(team); err != nil || reason != holdEnded || !at.Equal(later) {
		t.Fatalf("hold %q %v %v", reason, at, err)
	}
	if err := st.PutHold(team, "sleeping", now); err == nil {
		t.Fatal("an unknown reason was stored")
	}

	if _, err := st.db.Exec(`INSERT INTO installs (id, account_id, team_id, name, url, install_id, sealed_key, created_at) VALUES ('row1', 1, ?, 'Box', 'https://a.example.test', 'gw-a', X'0a', ?)`, team, ts(now)); err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"b", "a", "a"} {
		if err := st.NoteHeldApp(team, "row1", app, now); err != nil {
			t.Fatal(err)
		}
	}
	apps, err := st.HeldApps(team)
	if err != nil || len(apps) != 2 || apps[0] != (heldApp{"row1", "a"}) || apps[1] != (heldApp{"row1", "b"}) {
		t.Fatalf("held apps %v %v", apps, err)
	}
	if err := st.ForgetHeldApp("row1", "a"); err != nil {
		t.Fatal(err)
	}
	if apps, _ := st.HeldApps(team); len(apps) != 1 || apps[0].AppID != "b" {
		t.Fatalf("after forget: %v", apps)
	}
	if err := st.DeleteHold(team); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Hold(team); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
	// Held apps go with their install (F13).
	if _, err := st.db.Exec(`DELETE FROM installs WHERE id = 'row1'`); err != nil {
		t.Fatal(err)
	}
	if apps, err := st.HeldApps(team); err != nil || len(apps) != 0 {
		t.Fatalf("after the install is deleted: %v %v", apps, err)
	}
}

func TestCanceledIsFinal(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	c := testCheckout(team, acct, "chk1", "cs_1", now)
	if err := st.CreateCheckout(c); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyPaidCheckout(c, "cus_1", testSub(team, "sub_1", "active", now, 1), "standard", now); err != nil {
		t.Fatal(err)
	}
	if written, err := st.UpdateSubscription(testSub(team, "sub_1", "canceled", now, 5), "standard", now); err != nil || !written {
		t.Fatalf("cancel: %v %v", written, err)
	}
	before := dbSnapshot(t, st.db)
	for _, stamp := range []int64{5, 6} {
		for _, status := range []string{"active", "past_due", "unpaid"} {
			if written, err := st.UpdateSubscription(testSub(team, "sub_1", status, now, stamp), "standard", now.Add(time.Hour)); err != nil || written {
				t.Fatalf("%s at %d over canceled: %v %v", status, stamp, written, err)
			}
		}
	}
	if after := dbSnapshot(t, st.db); after != before {
		t.Fatalf("a write out of canceled changed the database:\n%s\n---\n%s", before, after)
	}
	if got, _ := st.Subscription(team); got.Status != "canceled" || got.EndedAt == nil || !got.EndedAt.Equal(now) {
		t.Fatalf("subscription %+v", got)
	}
	// A later canceled write is still taken, and keeps ended_at.
	if written, err := st.UpdateSubscription(testSub(team, "sub_1", "canceled", now, 7), "standard", now.Add(time.Hour)); err != nil || !written {
		t.Fatalf("canceled again: %v %v", written, err)
	}
	if got, _ := st.Subscription(team); got.StripeUpdated != 7 || !got.EndedAt.Equal(now) {
		t.Fatalf("after canceled again %+v", got)
	}
}

func TestApplyPaidCheckoutSecondLiveSubscription(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	first := testCheckout(team, acct, "chk1", "cs_1", now)
	if err := st.CreateCheckout(first); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyPaidCheckout(first, "cus_1", testSub(team, "sub_1", "active", now, 1), "standard", now); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"active", "past_due", "unpaid"} {
		if status != "active" {
			if _, err := st.UpdateSubscription(testSub(team, "sub_1", status, now, 2), "standard", now); err != nil {
				t.Fatal(err)
			}
		}
		before, _ := st.Subscription(team)
		c := testCheckout(team, acct, "chk-"+status, "cs-"+status, now)
		if err := st.CreateCheckout(c); err != nil {
			t.Fatal(err)
		}
		applied, err := st.ApplyPaidCheckout(c, "cus_other", testSub(team, "sub-"+status, "active", now, 9), "standard", now)
		if !applied || !errors.Is(err, errLiveSubscription) {
			t.Fatalf("over %s: %v %v", status, applied, err)
		}
		if got, _ := st.Subscription(team); got.SubscriptionID != before.SubscriptionID || got.Status != before.Status || got.StripeUpdated != before.StripeUpdated {
			t.Fatalf("over %s the subscription changed: %+v", status, got)
		}
		if cus, _ := st.BillingCustomer(team); cus != "cus_1" {
			t.Fatalf("over %s the customer changed: %s", status, cus)
		}
		if ck, _ := st.Checkout(team, c.ID); ck.State != checkoutPaid {
			t.Fatalf("over %s the checkout is %s, want paid", status, ck.State)
		}
		// The second call finds the checkout claimed: nothing at all.
		if applied, err := st.ApplyPaidCheckout(c, "cus_other", testSub(team, "sub-"+status, "active", now, 9), "standard", now); applied || err != nil {
			t.Fatalf("over %s, again: %v %v", status, applied, err)
		}
	}
}

func TestApplyPaidCheckoutFreshRowStatus(t *testing.T) {
	for _, tc := range []struct {
		status       string
		periodEnd    time.Duration // from at
		wantPastDue  bool
		wantEndedOff *time.Duration
	}{
		{"active", 30 * 24 * time.Hour, false, nil},
		{"past_due", 30 * 24 * time.Hour, true, nil},
		{"unpaid", 30 * 24 * time.Hour, true, nil},
		{"canceled", 5 * 24 * time.Hour, false, ptrDur(5 * 24 * time.Hour)},
		{"canceled", -5 * 24 * time.Hour, false, ptrDur(0)},
	} {
		e, acct, team := billingStoreEnv(t)
		at := e.clock.Now()
		c := testCheckout(team, acct, "chk1", "cs_1", at)
		if err := e.store.CreateCheckout(c); err != nil {
			t.Fatal(err)
		}
		if applied, err := e.store.ApplyPaidCheckout(c, "cus_1", testSub(team, "sub_1", tc.status, at.Add(tc.periodEnd), 1), "standard", at); err != nil || !applied {
			t.Fatalf("%s: %v %v", tc.status, applied, err)
		}
		got, err := e.store.Subscription(team)
		if err != nil {
			t.Fatal(err)
		}
		if (got.PastDueSince != nil) != tc.wantPastDue || (tc.wantPastDue && !got.PastDueSince.Equal(at)) {
			t.Errorf("%s: past_due_since %v", tc.status, got.PastDueSince)
		}
		switch {
		case tc.wantEndedOff == nil && got.EndedAt != nil:
			t.Errorf("%s: ended_at %v, want none", tc.status, got.EndedAt)
		case tc.wantEndedOff != nil && (got.EndedAt == nil || !got.EndedAt.Equal(at.Add(*tc.wantEndedOff))):
			t.Errorf("%s (period end %v): ended_at %v, want %v", tc.status, tc.periodEnd, got.EndedAt, at.Add(*tc.wantEndedOff))
		}
	}
}

func ptrDur(d time.Duration) *time.Duration { return &d }

func TestPaidCheckoutsWithoutOrderNewestOnly(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	older := testCheckout(team, acct, "chk-a", "cs_a", now)
	newer := testCheckout(team, acct, "chk-b", "cs_b", now.Add(time.Minute))
	for _, c := range []billingCheckout{older, newer} {
		if err := st.CreateCheckout(c); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.ApplyPaidCheckout(older, "cus_1", testSub(team, "sub_1", "active", now, 1), "standard", now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateSubscription(testSub(team, "sub_1", "canceled", now, 2), "standard", now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyPaidCheckout(newer, "cus_1", testSub(team, "sub_2", "active", now, 3), "standard", now); err != nil {
		t.Fatal(err)
	}
	cs, err := st.PaidCheckoutsWithoutOrder()
	if err != nil || len(cs) != 1 || cs[0].ID != "chk-b" {
		t.Fatalf("listed %+v %v, want only chk-b", cs, err)
	}
}

func TestSetCheckoutSessionNeverSwaps(t *testing.T) {
	e, acct, team := billingStoreEnv(t)
	st := e.store
	now := e.clock.Now()
	if err := st.CreateCheckout(testCheckout(team, acct, "chk1", "", now)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCheckoutSession("chk1", "cs_1"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCheckoutSession("chk1", "cs_1"); err != nil {
		t.Fatalf("the same session again: %v", err)
	}
	if err := st.SetCheckoutSession("chk1", "cs_2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another session: %v", err)
	}
	c, _ := st.Checkout(team, "chk1")
	if _, err := st.ApplyPaidCheckout(c, "cus_1", testSub(team, "sub_1", "active", now, 1), "standard", now); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCheckoutSession("chk1", "cs_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a paid checkout: %v", err)
	}
	if got, _ := st.Checkout(team, "chk1"); got.SessionID != "cs_1" {
		t.Fatalf("session %q", got.SessionID)
	}
}
