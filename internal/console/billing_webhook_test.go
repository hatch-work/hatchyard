package console

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
)

// paidSession is a checkout of the admin's team, paid at the fake, and the
// session as Stripe's event carries it. Nothing has reached the console yet.
func (e *billingEnv) paidSession() (row, sess string, obj json.RawMessage) {
	e.t.Helper()
	row, sess = e.checkout(e.admin(), "standard", intervalMonth)
	return row, sess, e.completed(sess)
}

// editObject is obj with change applied to its decoded map.
func editObject(t *testing.T, obj json.RawMessage, change func(map[string]any)) json.RawMessage {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(obj, &m); err != nil {
		t.Fatal(err)
	}
	change(m)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func completedEvent(id string, obj json.RawMessage) stripetest.Event {
	return stripetest.Event{ID: id, Type: evCheckoutCompleted, Object: obj}
}

func TestWebhookBadSignatureChangesNothing(t *testing.T) {
	e := newBillingEnv(t)
	_, _, obj := e.paidSession()
	now := e.clock.Now()
	ev := completedEvent("evt_sig", obj)
	ev.Created = now
	good, header := stripetest.SignedEvent(testWebhookSecret, now, ev)
	tampered := bytes.Replace(good, []byte(`"evt_sig"`), []byte(`"evt_sih"`), 1)
	old, oldHeader := stripetest.SignedEvent(testWebhookSecret, now.Add(-6*time.Minute), ev)
	_, wrongHeader := stripetest.SignedEvent("whsec_another", now, ev)
	before := dbSnapshot(t, e.store.db)
	calls := len(e.stripe.Requests())
	for name, c := range map[string]struct {
		body   []byte
		header string
	}{
		"tampered body": {tampered, header},
		"6 minutes old": {old, oldHeader},
		"wrong secret":  {good, wrongHeader},
		"no header":     {good, ""},
	} {
		if rec := e.postRaw(c.body, c.header); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, rec.Code)
		}
	}
	if dbSnapshot(t, e.store.db) != before {
		t.Error("a webhook call with a bad signature changed the database")
	}
	if len(e.stripe.Requests()) != calls || e.do.createdCount() != 0 {
		t.Error("a webhook call with a bad signature reached Stripe or ordered a server")
	}
	// The good one is still taken.
	if rec := e.postRaw(good, header); rec.Code != http.StatusOK || e.do.createdCount() != 1 {
		t.Errorf("the signed event: %d, %d servers", rec.Code, e.do.createdCount())
	}
}

func TestWebhookBodyCap(t *testing.T) {
	e := newBillingEnv(t)
	_, _, obj := e.paidSession()
	// Larger than a form, within Stripe's cap: read and handled.
	big := editObject(t, obj, func(m map[string]any) { m["padding"] = strings.Repeat("x", 100<<10) })
	if rec := e.post(completedEvent("evt_big", big)); rec.Code != http.StatusOK || e.do.createdCount() != 1 {
		t.Fatalf("a 100 KiB event: %d, %d servers", rec.Code, e.do.createdCount())
	}
	huge := editObject(t, obj, func(m map[string]any) { m["padding"] = strings.Repeat("x", 600<<10) })
	if rec := e.post(completedEvent("evt_huge", huge)); rec.Code != http.StatusBadRequest {
		t.Errorf("a 600 KiB event: %d, want 400", rec.Code)
	}
}

func TestWebhookVersionMismatchProcessesAnd200(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	row, _, obj := e.paidSession()
	ev := completedEvent("evt_old_version", obj)
	ev.APIVersion = "2024-06-20"
	if rec := e.post(ev); rec.Code != http.StatusOK {
		t.Fatalf("%d, want 200", rec.Code)
	}
	if c, err := e.store.Checkout(team, row); err != nil || c.State != checkoutPaid || e.do.createdCount() != 1 {
		t.Errorf("not applied: %+v %v, %d servers", c, err, e.do.createdCount())
	}
	if !e.problemOpen(stripeVersionProblem) {
		t.Error("problemStripeVersion is not open")
	}
	// An event of the pinned version clears it.
	e.post(stripetest.Event{ID: "evt_unhandled", Type: "customer.created", Object: json.RawMessage(`{"id":"cus_x"}`)})
	if e.problemOpen(stripeVersionProblem) {
		t.Error("problemStripeVersion stays open after an event of the pinned version")
	}
}

func TestWebhookLivemodeMismatchIgnored(t *testing.T) {
	e := newBillingEnv(t)
	_, _, obj := e.paidSession()
	before := dbSnapshot(t, e.store.db)
	ev := completedEvent("evt_live", obj)
	ev.Livemode = true
	if rec := e.post(ev); rec.Code != http.StatusOK {
		t.Fatalf("%d, want 200", rec.Code)
	}
	if dbSnapshot(t, e.store.db) != before || e.do.createdCount() != 0 {
		t.Error("a live-mode event changed a test-mode console")
	}
}

func TestWebhookUnknownTypeIgnored(t *testing.T) {
	e := newBillingEnv(t)
	e.admin()
	before := dbSnapshot(t, e.store.db)
	if rec := e.post(stripetest.Event{ID: "evt_other", Type: "charge.succeeded", Object: json.RawMessage(`{"id":"ch_1"}`)}); rec.Code != http.StatusOK {
		t.Fatalf("%d, want 200", rec.Code)
	}
	if dbSnapshot(t, e.store.db) != before {
		t.Error("an event type the console does not handle was recorded")
	}
}

func TestWebhookDuplicateEvent(t *testing.T) {
	e := newBillingEnv(t)
	_, _, obj := e.paidSession()
	if rec := e.post(completedEvent("evt_twice", obj)); rec.Code != http.StatusOK {
		t.Fatalf("first: %d", rec.Code)
	}
	calls := len(e.stripe.Requests())
	if rec := e.post(completedEvent("evt_twice", obj)); rec.Code != http.StatusOK {
		t.Fatalf("second: %d", rec.Code)
	}
	if e.do.createdCount() != 1 || e.count("stripe_events", "id = 'evt_twice'") != 1 {
		t.Errorf("%d servers", e.do.createdCount())
	}
	if len(e.stripe.Requests()) != calls {
		t.Error("a repeated event was handled again")
	}

	// The id decides: an event id seen before is not handled again, even
	// if handling it now would act.
	e2 := newBillingEnv(t)
	_, team2 := e2.adminTeam()
	row2, _, obj2 := e2.paidSession()
	unpaid := editObject(t, obj2, func(m map[string]any) { m["payment_status"] = "unpaid" })
	e2.post(completedEvent("evt_same", unpaid))
	if rec := e2.post(completedEvent("evt_same", obj2)); rec.Code != http.StatusOK {
		t.Fatalf("replayed id: %d", rec.Code)
	}
	if c, _ := e2.store.Checkout(team2, row2); c.State != checkoutOpen || e2.do.createdCount() != 0 {
		t.Errorf("a replayed event id was handled: %+v", c)
	}
}

func TestWebhookProcessingErrorIs500AndRetryable(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	row, _, obj := e.paidSession()
	e.stripe.FailNext(http.StatusInternalServerError, "api_error", "", "Something went wrong on Stripe's end.")
	if rec := e.post(completedEvent("evt_retry", obj)); rec.Code != http.StatusInternalServerError {
		t.Fatalf("%d, want 500", rec.Code)
	}
	if e.count("stripe_events", "id = 'evt_retry'") != 0 {
		t.Error("a failed event stays recorded, so Stripe's retry would be dropped")
	}
	if c, _ := e.store.Checkout(team, row); c.State != checkoutOpen || e.do.createdCount() != 0 {
		t.Errorf("a failed event changed things: %+v", c)
	}
	// The retry is applied, and the event is recorded only after: a
	// restart while it is being applied (here, while the server is being
	// asked for) leaves it unrecorded, so Stripe's next retry applies it.
	e.do.started = make(chan struct{})
	e.do.release = make(chan struct{})
	done := make(chan int)
	go func() { done <- e.post(completedEvent("evt_retry", obj)).Code }()
	<-e.do.started
	if n := e.count("stripe_events", "id = 'evt_retry'"); n != 0 {
		t.Error("the event is recorded before it is applied: a restart now would lose the payment")
	}
	close(e.do.release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("retry: %d", code)
	}
	if c, _ := e.store.Checkout(team, row); c.State != checkoutPaid || e.do.createdCount() != 1 {
		t.Errorf("the retry was not applied: %+v, %d servers", c, e.do.createdCount())
	}
	if n := e.count("stripe_events", "id = 'evt_retry'"); n != 1 {
		t.Errorf("%d records of the handled event", n)
	}
	// Exactly once: a further delivery does nothing.
	calls := len(e.stripe.Requests())
	if rec := e.post(completedEvent("evt_retry", obj)); rec.Code != http.StatusOK || len(e.stripe.Requests()) != calls ||
		e.do.createdCount() != 1 || e.count("billing_subscriptions", "1") != 1 {
		t.Errorf("a third delivery: %d, %d servers", rec.Code, e.do.createdCount())
	}
}

// A payment applied whose server was never ordered (a restart between the
// two) is caught by the sweep, which orders it, or reports it after 15
// minutes (problemPaidUnplaced).
func TestPaidCheckoutWithoutOrderIsCaught(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	row, sess, obj := e.paidSession()
	names := e.srv.names.Load()
	e.namesDown() // placeOrder fails, as if the console stopped before it
	if rec := e.post(completedEvent("evt_no_order", obj)); rec.Code != http.StatusOK {
		t.Fatalf("%d", rec.Code)
	}
	if c, _ := e.store.Checkout(team, row); c.State != checkoutPaid || e.count("orders", "1") != 0 {
		t.Fatalf("setup: %+v", c)
	}
	e.clock.Advance(paidUnplacedAfter)
	e.srv.SweepBilling(context.Background())
	if !e.problemOpen(paidUnplacedKey(row)) {
		t.Error("problemPaidUnplaced is not open")
	}
	e.srv.names.Store(names)
	e.srv.SweepBilling(context.Background())
	if _, err := e.store.OrderByPaidRef(sess); err != nil || e.do.createdCount() != 1 {
		t.Errorf("the sweep did not order the server: %v", err)
	}
}

func TestWebhookMetadataMismatch(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	_, otherID := e.signedInBrowser("other@example.test", "192.0.2.170")
	other := teamOf(t, e.testEnv, otherID)
	row, sess, obj := e.paidSession()
	for name, change := range map[string]func(map[string]any){
		"team":      func(m map[string]any) { m["metadata"].(map[string]any)["team_id"] = strconv.FormatInt(other, 10) },
		"checkout":  func(m map[string]any) { m["metadata"].(map[string]any)["checkout_id"] = "another" },
		"reference": func(m map[string]any) { m["client_reference_id"] = "another" },
	} {
		if rec := e.post(completedEvent("evt_mismatch_"+name, editObject(t, obj, change))); rec.Code != http.StatusOK {
			t.Errorf("%s: %d", name, rec.Code)
		}
	}
	if e.count("billing_subscriptions", "1") != 0 || e.count("orders", "1") != 0 || e.do.createdCount() != 0 {
		t.Error("a session that does not match its checkout was applied")
	}
	if c, _ := e.store.Checkout(team, row); c.State != checkoutOpen {
		t.Errorf("checkout %+v", c)
	}
	if !e.problemOpen(checkoutMismatchKey(sess)) {
		t.Error("problemCheckoutMismatch is not open")
	}
}

// A paid flag is what applies a checkout: an unpaid completion (a bank
// payment still on its way) waits for async_payment_succeeded.
func TestWebhookAppliesOnlyPaid(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	row, _, obj := e.paidSession()
	unpaid := editObject(t, obj, func(m map[string]any) { m["payment_status"] = "unpaid" })
	if rec := e.post(completedEvent("evt_unpaid", unpaid)); rec.Code != http.StatusOK {
		t.Fatalf("%d", rec.Code)
	}
	if c, _ := e.store.Checkout(team, row); c.State != checkoutOpen || e.do.createdCount() != 0 {
		t.Fatalf("an unpaid session was applied: %+v", c)
	}
	if pending, err := e.store.CheckoutPending(team); err != nil || !pending {
		t.Errorf("an unpaid completion is not marked as being confirmed: %v %v", pending, err)
	}
	if rec := e.post(stripetest.Event{ID: "evt_async", Type: evCheckoutAsyncPaid, Object: obj}); rec.Code != http.StatusOK {
		t.Fatalf("%d", rec.Code)
	}
	if c, _ := e.store.Checkout(team, row); c.State != checkoutPaid || e.do.createdCount() != 1 {
		t.Errorf("async_payment_succeeded was not applied: %+v", c)
	}
	// Payment mode is domain buying's: ignored here.
	payment := editObject(t, obj, func(m map[string]any) { m["id"] = "cs_test_domain"; m["mode"] = "payment" })
	if rec := e.post(completedEvent("evt_payment", payment)); rec.Code != http.StatusOK || e.do.createdCount() != 1 {
		t.Errorf("payment mode: %d", rec.Code)
	}
}

// Paying twice (two tabs): the second payment is recorded and answered 200,
// nothing else changes, and the owner is told to refund it.
func TestWebhookPaidTwice(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	b := e.admin()
	_, first := e.checkout(b, "standard", intervalMonth)
	second, secondSess := e.checkout(b, "plus", intervalMonth)
	if rec := e.pay(first); rec.Code != http.StatusOK {
		t.Fatalf("first: %d", rec.Code)
	}
	sub, _ := e.store.Subscription(team)
	if rec := e.pay(secondSess); rec.Code != http.StatusOK {
		t.Fatalf("second: %d, want 200", rec.Code)
	}
	if e.count("stripe_events", "id = ?", "evt_"+secondSess) != 1 {
		t.Error("the second payment's event was not recorded")
	}
	if !e.problemOpen(paidTwiceKey(second)) {
		t.Error("no problem for the second payment")
	}
	if now, _ := e.store.Subscription(team); now.SubscriptionID != sub.SubscriptionID || now.Plan != "standard" {
		t.Errorf("the second payment replaced the subscription: %+v", now)
	}
	if e.do.createdCount() != 1 {
		t.Errorf("%d servers", e.do.createdCount())
	}
}

func TestCheckoutExpired(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	row, sess := e.checkout(e.admin(), "standard", intervalMonth)
	obj := json.RawMessage(`{"id":"` + sess + `","object":"checkout.session","mode":"subscription","status":"expired","payment_status":"unpaid"}`)
	if rec := e.post(stripetest.Event{ID: "evt_expired", Type: evCheckoutExpired, Object: obj}); rec.Code != http.StatusOK {
		t.Fatalf("%d", rec.Code)
	}
	if c, err := e.store.Checkout(team, row); err != nil || c.State != checkoutExpired {
		t.Errorf("checkout %+v, %v", c, err)
	}
}
