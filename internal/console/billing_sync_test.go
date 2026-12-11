package console

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
)

// subscribed is admin()'s team after it paid for plan and interval through
// the webhook: its team id and its Stripe subscription id.
func (e *billingEnv) subscribed(plan, interval string) (team int64, subID string) {
	e.t.Helper()
	_, team = e.adminTeam()
	_, sess := e.checkout(e.admin(), plan, interval)
	if rec := e.pay(sess); rec.Code != http.StatusOK {
		e.t.Fatalf("pay: %d", rec.Code)
	}
	return team, e.sub(team).SubscriptionID
}

// sub is the team's stored subscription.
func (e *billingEnv) sub(team int64) billingSub {
	e.t.Helper()
	b, err := e.store.Subscription(team)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

// subEvent posts a signed event of typ for the fake's subscription subID as
// it stands now, created at at.
func (e *billingEnv) subEvent(id, typ, subID string, at time.Time) {
	e.t.Helper()
	ev := stripetest.Event{ID: id, Type: typ, Created: at, Object: e.stripe.SubscriptionJSON(subID)}
	if rec := e.post(ev); rec.Code != http.StatusOK {
		e.t.Fatalf("%s %s: %d %s", typ, id, rec.Code, rec.Body.String())
	}
}

// invoiceEvent posts a signed invoice event of typ for the fake's
// subscription subID, created at at.
func (e *billingEnv) invoiceEvent(id, typ, subID string, at time.Time) {
	e.t.Helper()
	ev := stripetest.Event{ID: id, Type: typ, Created: at, Object: e.stripe.InvoiceJSON(subID, "in_"+id)}
	if rec := e.post(ev); rec.Code != http.StatusOK {
		e.t.Fatalf("%s %s: %d %s", typ, id, rec.Code, rec.Body.String())
	}
}

// setStatus sets the fake's subscription status.
func (e *billingEnv) setStatus(subID, status string) {
	e.stripe.SetSubscription(subID, func(sub map[string]any) { sub["status"] = status })
}

// setLookupKey puts the fake's subscription on the price with lookup key k.
func (e *billingEnv) setLookupKey(subID, k string) {
	e.stripe.SetSubscription(subID, func(sub map[string]any) {
		items := sub["items"].(map[string]any)["data"].([]map[string]any)
		items[0]["price"] = map[string]any{"id": e.prices[k] + "x", "object": "price", "lookup_key": k}
	})
}

func (e *billingEnv) teamTier(team int64) string {
	e.t.Helper()
	var plan string
	if err := e.store.db.QueryRow(`SELECT plan FROM teams WHERE id = ?`, team).Scan(&plan); err != nil {
		e.t.Fatal(err)
	}
	return plan
}

func TestOlderEventNeverReplacesNewer(t *testing.T) {
	e := newBillingEnv(t)
	t0 := e.clock.Now()
	team, sub := e.subscribed("standard", intervalMonth)
	e.setStatus(sub, "past_due")
	e.subEvent("evt_new", evSubUpdated, sub, t0.Add(10*time.Second))
	if got := e.sub(team); got.Status != subPastDue || got.StripeUpdated != t0.Add(10*time.Second).Unix() || got.PastDueSince == nil {
		t.Fatalf("after the newer event: %+v", got)
	}
	// A stale event, while Stripe says active again: not written.
	e.setStatus(sub, "active")
	e.subEvent("evt_stale", evSubUpdated, sub, t0.Add(5*time.Second))
	if got := e.sub(team); got.Status != subPastDue || got.StripeUpdated != t0.Add(10*time.Second).Unix() {
		t.Errorf("a stale event replaced a newer one: %+v", got)
	}
	// syncSubscription itself with the stale stamp writes nothing either.
	if err := e.srv.syncSubscription(t.Context(), sub, t0.Add(5*time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	if got := e.sub(team); got.Status != subPastDue {
		t.Errorf("syncSubscription with a stale stamp wrote: %+v", got)
	}
	// A newer one does.
	e.invoiceEvent("evt_paid", evInvoicePaid, sub, t0.Add(20*time.Second))
	if got := e.sub(team); got.Status != subActive || got.PastDueSince != nil {
		t.Errorf("invoice.paid after the stale event: %+v", got)
	}
}

func TestEventForOldSubscriptionIgnored(t *testing.T) {
	e := newBillingEnv(t)
	t0 := e.clock.Now()
	team, old := e.subscribed("standard", intervalMonth)
	e.setStatus(old, "canceled")
	e.subEvent("evt_end", evSubDeleted, old, t0.Add(time.Second))
	if got := e.sub(team); got.Status != subCanceled {
		t.Fatalf("not canceled: %+v", got)
	}
	// The team subscribes again.
	_, sess := e.checkout(e.admin(), "plus", intervalMonth)
	if rec := e.pay(sess); rec.Code != http.StatusOK {
		t.Fatalf("pay again: %d", rec.Code)
	}
	renewed := e.sub(team)
	if renewed.SubscriptionID == old || renewed.Status != subActive {
		t.Fatalf("after paying again: %+v", renewed)
	}
	// A late event for the old subscription leaves the new row alone.
	e.setStatus(old, "past_due")
	e.subEvent("evt_old", evSubUpdated, old, t0.Add(time.Hour))
	e.invoiceEvent("evt_old_inv", evInvoiceFailed, old, t0.Add(time.Hour))
	if got := e.sub(team); got != renewed {
		t.Errorf("an event for the old subscription changed the row:\n got %+v\nwant %+v", got, renewed)
	}
	if n := e.count("mail_outbox", "key LIKE 'plan-declined:%'"); n != 0 {
		t.Errorf("%d declined emails for an old subscription", n)
	}
}

func TestPastDueEmailsEachAdminPerAttempt(t *testing.T) {
	e := newBillingEnv(t)
	t0 := e.clock.Now()
	team, sub := e.subscribed("standard", intervalMonth)
	admin2 := e.accountOf(e.memberAs(RoleAdmin))
	dev := e.accountOf(e.memberAs(RoleDeveloper))
	owner, _ := e.adminTeam()
	e.setStatus(sub, "past_due")
	e.invoiceEvent("evt_f1", evInvoiceFailed, sub, t0.Add(time.Minute))
	e.invoiceEvent("evt_f2", evInvoiceFailed, sub, t0.Add(3*24*time.Hour))
	if n := e.count("mail_outbox", "key LIKE 'plan-declined:%'"); n != 4 {
		t.Errorf("%d declined emails, want 4 (two admins, two attempts)", n)
	}
	for _, ev := range []string{"evt_f1", "evt_f2"} {
		for _, acct := range []int64{owner, admin2} {
			if n, _, _, _ := e.queuedMail("plan-declined:" + ev + ":" + itoa(acct)); n != 1 {
				t.Errorf("%s: account %d has %d emails", ev, acct, n)
			}
		}
		if n, _, _, _ := e.queuedMail("plan-declined:" + ev + ":" + itoa(dev)); n != 0 {
			t.Errorf("%s: the developer got an email", ev)
		}
	}
	n, to, subject, body := e.queuedMail("plan-declined:evt_f1:" + itoa(owner))
	if n != 1 || to != "owner@example.test" || subject != "Your Hatchyard payment didn't go through" ||
		body != "We couldn't take this month's payment for your hosting plan. Your workspace keeps running for now. Update your card: "+testPublicURL+"/billing" {
		t.Errorf("the email: %q %q %q", to, subject, body)
	}
	// A replay, recorded or not, adds none.
	e.invoiceEvent("evt_f1", evInvoiceFailed, sub, t0.Add(time.Minute))
	if _, err := e.store.db.Exec(`DELETE FROM stripe_events WHERE id = 'evt_f2'`); err != nil {
		t.Fatal(err)
	}
	e.invoiceEvent("evt_f2", evInvoiceFailed, sub, t0.Add(3*24*time.Hour))
	if n := e.count("mail_outbox", "key LIKE 'plan-declined:%'"); n != 4 {
		t.Errorf("%d declined emails after replays, want 4", n)
	}
	if got := e.sub(team); got.Status != subPastDue {
		t.Errorf("status %q, want past_due", got.Status)
	}
	// The customer sees Needs your input at most: never a failure word.
	if strings.Contains(strings.ToLower(body), "fail") {
		t.Errorf("the email says fail: %q", body)
	}
}

func TestPastDueEmailOnYearlyPlan(t *testing.T) {
	e := newBillingEnv(t)
	_, sub := e.subscribed("plus", intervalYear)
	owner, _ := e.adminTeam()
	e.setStatus(sub, "past_due")
	e.invoiceEvent("evt_fy", evInvoiceFailed, sub, e.clock.Now().Add(time.Minute))
	_, _, _, body := e.queuedMail("plan-declined:evt_fy:" + itoa(owner))
	if !strings.HasPrefix(body, "We couldn't take this year's payment for your hosting plan.") {
		t.Errorf("yearly email: %q", body)
	}
}

func TestPlanChangeAppliesOnlyFromStripe(t *testing.T) {
	e := newBillingEnv(t)
	team, sub := e.subscribed("standard", intervalMonth)
	e.setLookupKey(sub, lookupKey("plus", intervalMonth))
	if got := e.sub(team); got.Plan != "standard" {
		t.Fatalf("the plan changed before Stripe said so: %+v", got)
	}
	e.subEvent("evt_plus", evSubUpdated, sub, e.clock.Now().Add(time.Second))
	if got := e.sub(team); got.Plan != "plus" || got.Interval != intervalMonth {
		t.Errorf("after the update: %+v", got)
	}
	if e.teamTier(team) != planStandard {
		t.Errorf("teams.plan = %q", e.teamTier(team))
	}
}

func TestUnknownLookupKeyKeepsPlan(t *testing.T) {
	e := newBillingEnv(t)
	team, sub := e.subscribed("plus", intervalMonth)
	e.setLookupKey(sub, "someone_elses_price")
	e.setStatus(sub, "past_due")
	e.subEvent("evt_odd", evSubUpdated, sub, e.clock.Now().Add(time.Second))
	got := e.sub(team)
	if got.Plan != "plus" || got.Interval != intervalMonth {
		t.Errorf("the plan changed: %+v", got)
	}
	if got.Status != subPastDue {
		t.Errorf("the status was not kept up to date: %q", got.Status)
	}
	if !e.problemOpen(subPlanUnknownKey(sub)) {
		t.Error("problemPlanUnknown is not open")
	}
	// Back on a known price: the problem clears.
	e.setLookupKey(sub, lookupKey("plus", intervalYear))
	e.subEvent("evt_known", evSubUpdated, sub, e.clock.Now().Add(2*time.Second))
	if e.problemOpen(subPlanUnknownKey(sub)) {
		t.Error("problemPlanUnknown stays open on a known price")
	}
	if got := e.sub(team); got.Interval != intervalYear {
		t.Errorf("interval %q, want year", got.Interval)
	}
}

func TestDeletedEventEndsPlan(t *testing.T) {
	e := newBillingEnv(t)
	team, sub := e.subscribed("standard", intervalMonth)
	e.setStatus(sub, "canceled")
	e.subEvent("evt_del", evSubDeleted, sub, e.clock.Now().Add(time.Second))
	got := e.sub(team)
	if got.Status != subCanceled || got.EndedAt == nil {
		t.Fatalf("after deleted: %+v", got)
	}
	if !e.problemOpen(planEndedKey(team)) {
		t.Error("no console problem for the ended plan")
	}
	// Nothing is stopped or deleted yet (Tasks 9 and 10).
	if e.count("orders", "team_id = ? AND state = 'deleting'", team) != 0 || e.count("billing_holds", "team_id = ?", team) != 0 {
		t.Error("an ended plan stopped or deleted something")
	}
	// Paying again clears it.
	_, sess := e.checkout(e.admin(), "standard", intervalMonth)
	e.pay(sess)
	if e.problemOpen(planEndedKey(team)) {
		t.Error("the ended-plan problem stays open after paying again")
	}
}

func TestUnpaidRaisesProblemAndPayingClearsIt(t *testing.T) {
	e := newBillingEnv(t)
	t0 := e.clock.Now()
	team, sub := e.subscribed("standard", intervalMonth)
	e.setStatus(sub, "unpaid")
	e.subEvent("evt_unpaid", evSubUpdated, sub, t0.Add(time.Second))
	if got := e.sub(team); got.Status != subUnpaid {
		t.Fatalf("status %q", got.Status)
	}
	if !e.problemOpen(planUnpaidKey(team)) {
		t.Error("no console problem for the unpaid plan")
	}
	if e.count("billing_holds", "team_id = ?", team) != 0 {
		t.Error("an unpaid plan held the workspace before Task 9")
	}
	e.setStatus(sub, "active")
	e.invoiceEvent("evt_repaid", evInvoicePaid, sub, t0.Add(2*time.Second))
	if e.problemOpen(planUnpaidKey(team)) {
		t.Error("the unpaid problem stays open after paying")
	}
}

func TestUnknownStatusIsNeverActive(t *testing.T) {
	e := newBillingEnv(t)
	team, sub := e.subscribed("standard", intervalMonth)
	e.setStatus(sub, "some_new_status")
	e.subEvent("evt_new_status", evSubUpdated, sub, e.clock.Now().Add(time.Second))
	if got := e.sub(team); got.Status != subPastDue {
		t.Errorf("an unknown Stripe status stored as %q, want past_due", got.Status)
	}
}

func TestEnterpriseNeverLowered(t *testing.T) {
	e := newBillingEnv(t)
	team, sub := e.subscribed("standard", intervalMonth)
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	e.setLookupKey(sub, lookupKey("plus", intervalYear))
	e.subEvent("evt_ent1", evSubUpdated, sub, e.clock.Now().Add(time.Second))
	e.setStatus(sub, "canceled")
	e.subEvent("evt_ent2", evSubDeleted, sub, e.clock.Now().Add(2*time.Second))
	if got := e.teamTier(team); got != planEnterprise {
		t.Errorf("teams.plan = %q, want enterprise", got)
	}
}

func TestUnknownSubscriptionDoesNothing(t *testing.T) {
	e := newBillingEnv(t)
	_, sub := e.subscribed("standard", intervalMonth)
	if _, err := e.store.db.Exec(`DELETE FROM billing_subscriptions`); err != nil {
		t.Fatal(err)
	}
	before := e.count("billing_subscriptions", "1")
	e.subEvent("evt_unknown", evSubUpdated, sub, e.clock.Now().Add(time.Second))
	if err := e.srv.syncSubscription(t.Context(), "sub_never", e.clock.Now().Unix()); err != nil {
		t.Errorf("an unknown subscription id: %v", err)
	}
	if e.count("billing_subscriptions", "1") != before {
		t.Error("an unknown subscription was written")
	}
}
