package console

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/registrar"
	"github.com/hatch-work/hatchyard/internal/registrar/registrartest"
	"github.com/hatch-work/hatchyard/internal/stripe"
	"github.com/hatch-work/hatchyard/internal/stripe/stripetest"
)

// buyName is the name the registration tests buy. The env's workspace
// domain is example.com, which is never sold.
const buyName = "example.org"

// newRegisterEnv is a domains console whose team has a workspace, with the
// fake registrar on the console's clock and buyName at $10.99 ($15.99 to
// the team).
func newRegisterEnv(t *testing.T) *domainsEnv {
	t.Helper()
	e := newDomainsEnv(t)
	e.reg.Now = e.clock.Now
	e.reg.SetPrice(buyName, registrartest.Price{Purchase: "10.99", Renewal: "12.99"})
	e.place()
	return e
}

// startBuy posts the buy form for buyName as the admin and returns the
// pending order and its Checkout Session id.
func (e *domainsEnv) startBuy() (domainOrder, string) {
	e.t.Helper()
	b := e.admin()
	rec := e.buy(b, buyForm(b.csrf("/domains"), buyName, 1599, ""))
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(loc, e.stripe.URL+"/pay/") {
		e.t.Fatalf("checkout: %d %q %s", rec.Code, loc, plainText(rec.Body.String()))
	}
	sess := strings.TrimPrefix(loc, e.stripe.URL+"/pay/")
	o, err := e.store.DomainOrderBySession(sess)
	if err != nil {
		e.t.Fatal(err)
	}
	return o, sess
}

// orderNow is the order id as stored now.
func (e *domainsEnv) orderNow(id string) domainOrder {
	e.t.Helper()
	o, err := e.store.DomainOrder(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return o
}

// creates are the domain purchases the fake registrar received.
func creates(reg *registrartest.Server) []registrartest.Request {
	var out []registrartest.Request
	for _, r := range reg.Requests() {
		if r.Method == http.MethodPost && r.URI == "/core/v1/domains" {
			out = append(out, r)
		}
	}
	return out
}

// refundKeys are the idempotency keys of the refunds Stripe received.
func (e *domainsEnv) refundKeys() []string {
	var out []string
	for _, r := range e.stripeCalls("POST", "/v1/refunds") {
		out = append(out, r.IdempotencyKey)
	}
	return out
}

// sessionPI is the payment intent of a session as an event carries it.
func sessionPI(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var cs stripe.CheckoutSession
	if err := json.Unmarshal(raw, &cs); err != nil || cs.PaymentIntent == "" {
		t.Fatalf("session %s: %v", raw, err)
	}
	return string(cs.PaymentIntent)
}

// registrarDomain is name as the registrar reads it, created at created.
func registrarDomain(name string, created time.Time) registrar.Domain {
	return registrar.Domain{Name: name, Created: created, Expires: created.AddDate(1, 0, 0)}
}

// sweep runs SweepDomains once.
func (e *domainsEnv) sweep() { e.srv.SweepDomains(context.Background()) }

// wantRefunded fails unless the order id is refunded in full at Stripe, once.
func (e *domainsEnv) wantRefunded(id string) domainOrder {
	e.t.Helper()
	o := e.orderNow(id)
	if o.State != domainRefunded {
		e.t.Fatalf("order state %q (last error %q), want refunded", o.State, o.LastError)
	}
	calls := e.stripeCalls("POST", "/v1/refunds")
	if len(calls) == 0 {
		e.t.Fatal("no refund was sent to Stripe")
	}
	last := calls[len(calls)-1].Form
	if last.Get("payment_intent") != o.PaymentIntentID || last.Get("amount") != "" {
		e.t.Errorf("refund %v, want the whole of %s", last, o.PaymentIntentID)
	}
	if o.SealedContact != nil {
		e.t.Error("a refunded order keeps its contact")
	}
	return o
}

func TestDomainPaidRegistersOnce(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	_, team := e.adminTeam()
	if rec := e.pay(sess); rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d %s", rec.Code, rec.Body.String())
	}
	got := e.orderNow(o.ID)
	if got.State != domainRegistered || got.SealedContact != nil || got.Attempts != 1 || got.PaidAt == nil {
		t.Fatalf("order %+v", got)
	}
	d, err := e.store.BoughtDomain(team, buyName)
	if err != nil || d.OrderID != o.ID || !d.ExpiresAt.Equal(e.clock.Now().AddDate(1, 0, 0)) {
		t.Errorf("bought %+v, %v", d, err)
	}
	made := creates(e.reg)
	if len(made) != 1 {
		t.Fatalf("%d creates at the registrar", len(made))
	}
	dm, _ := made[0].Body["domain"].(map[string]any)
	if made[0].Key != o.ID || dm["privacyEnabled"] != true || dm["autorenewEnabled"] != false || made[0].Body["years"] != float64(1) {
		t.Errorf("create key %q body %v", made[0].Key, made[0].Body)
	}
	if len(e.refundKeys()) != 0 {
		t.Error("a registered order was refunded")
	}
	// The same event again, and the return page, change nothing.
	e.post(stripetest.Event{ID: "evt_again", Type: evCheckoutCompleted, Object: e.completedAgain(sess)})
	if rec := e.admin().do("GET", "/domains/return?o="+o.ID, nil); rec.Code != http.StatusSeeOther {
		t.Errorf("return: %d", rec.Code)
	}
	e.sweep()
	if n := len(creates(e.reg)); n != 1 {
		t.Errorf("%d creates after repeats", n)
	}
}

// completedAgain is the session as Stripe holds it now, without paying again.
func (e *domainsEnv) completedAgain(sess string) json.RawMessage {
	e.t.Helper()
	cs, err := e.srv.billing.Stripe.GetCheckoutSession(context.Background(), sess)
	if err != nil {
		e.t.Fatal(err)
	}
	raw, err := json.Marshal(cs)
	if err != nil {
		e.t.Fatal(err)
	}
	return raw
}

// returnAs is GET /domains/return?o=id as b, without changing b, so many
// may run at once.
func (e *domainsEnv) returnAs(b *browser, id string) int {
	req := httptest.NewRequest("GET", testPublicURL+"/domains/return?o="+id, nil)
	req.RemoteAddr = b.ip + ":40000"
	for _, c := range b.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec.Code
}

func TestDomainWebhookReturnAndSweepRace(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	raw := e.completed(sess)
	b := e.admin()
	var wg sync.WaitGroup
	codes := make(chan int, 10)
	for i := range 5 {
		wg.Go(func() {
			codes <- e.post(stripetest.Event{ID: "evt_race_" + strconv.Itoa(i), Type: evCheckoutCompleted, Object: raw}).Code
		})
		wg.Go(func() { codes <- e.returnAs(b, o.ID) })
		wg.Go(e.sweep)
	}
	wg.Wait()
	close(codes)
	for c := range codes {
		if c != http.StatusOK && c != http.StatusSeeOther {
			t.Errorf("a call answered %d", c)
		}
	}
	if n := len(creates(e.reg)); n != 1 {
		t.Errorf("%d creates at the registrar, want 1", n)
	}
	if n := e.count("bought_domains", "name = ?", buyName); n != 1 {
		t.Errorf("%d bought rows", n)
	}
	if got := e.orderNow(o.ID); got.State != domainRegistered {
		t.Errorf("order %q", got.State)
	}
}

func TestDomainLostWebhookFinishedBySweep(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	e.completed(sess) // paid, but neither the webhook nor the return comes
	e.sweep()
	if got := e.orderNow(o.ID); got.State != domainPendingPayment {
		t.Fatalf("swept before the grace: %q", got.State)
	}
	e.clock.Advance(36 * time.Minute)
	e.sweep()
	if got := e.orderNow(o.ID); got.State != domainRegistered {
		t.Fatalf("order %q (last error %q), want registered", got.State, got.LastError)
	}
	if n := len(creates(e.reg)); n != 1 {
		t.Errorf("%d creates", n)
	}

	// An order never paid closes once its session has expired.
	e.reg.SetPrice("example.net", registrartest.Price{Purchase: "10.99"})
	b := e.admin()
	rec := e.buy(b, buyForm(b.csrf("/domains"), "example.net", 1599, ""))
	sess2 := strings.TrimPrefix(rec.Header().Get("Location"), e.stripe.URL+"/pay/")
	o2, err := e.store.DomainOrderBySession(sess2)
	if err != nil {
		t.Fatal(err)
	}
	e.clock.Advance(36 * time.Minute)
	e.sweep()
	if got := e.orderNow(o2.ID); got.State != domainExpired || got.SealedContact != nil {
		t.Errorf("unpaid order after its expiry: %q", got.State)
	}
}

func TestDomainWrongAmountRefunds(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	var cs map[string]any
	if err := json.Unmarshal(e.completed(sess), &cs); err != nil {
		t.Fatal(err)
	}
	cs["amount_total"] = 1499
	raw, _ := json.Marshal(cs)
	if rec := e.post(stripetest.Event{ID: "evt_amount", Type: evCheckoutCompleted, Object: raw}); rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d", rec.Code)
	}
	got := e.wantRefunded(o.ID)
	if got.LastError != refundAmount {
		t.Errorf("last error %q", got.LastError)
	}
	if keys := e.refundKeys(); len(keys) != 1 || keys[0] != "refund:"+o.ID+":1" {
		t.Errorf("refund keys %v", keys)
	}
	if !e.problemOpen(domainAmountKey(o.ID)) {
		t.Error("no wrong-amount problem")
	}
	if n := len(creates(e.reg)); n != 0 || e.reg.Count(":getPricing") != 1 {
		t.Errorf("%d creates, %d quotes (only the checkout's)", n, e.reg.Count(":getPricing"))
	}
}

func TestDomainPriceRiseAfterPaymentRefunds(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	e.reg.SetPrice(buyName, registrartest.Price{Purchase: "20.00", Renewal: "20.00"})
	if rec := e.pay(sess); rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d", rec.Code)
	}
	if got := e.wantRefunded(o.ID); got.LastError != "price_changed" {
		t.Errorf("last error %q, want price_changed", got.LastError)
	}
	if n := len(creates(e.reg)); n != 0 {
		t.Errorf("%d creates", n)
	}
}

func TestDomainRefusedRefunds(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	_, team := e.adminTeam()
	// Registered long ago by someone else: the create is refused.
	e.reg.AddDomain(buyName, e.clock.Now().AddDate(0, 6, 0))
	e.pay(sess)
	got := e.wantRefunded(o.ID)
	if got.LastError != "unavailable" {
		t.Errorf("last error %q", got.LastError)
	}
	if n := len(creates(e.reg)); n != 1 {
		t.Errorf("%d creates", n)
	}
	if n := e.count("bought_domains", "team_id = ?", team); n != 0 {
		t.Errorf("%d bought rows", n)
	}
}

func TestDomainTransientRetriesThenGivesUp(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	e.reg.FailAlways(":getPricing", http.StatusServiceUnavailable, `{"message":"Service Unavailable"}`)
	e.pay(sess) // try 1
	for try := 1; try < domainRegisterTries; try++ {
		got := e.orderNow(o.ID)
		if got.State != domainPaid || got.Attempts != try || got.NextTryAt == nil || !got.NextTryAt.Equal(e.clock.Now().Add(domainRetryWait)) {
			t.Fatalf("after try %d: %+v", try, got)
		}
		e.sweep() // not due yet
		if n := e.orderNow(o.ID).Attempts; n != try {
			t.Fatalf("tried before the wait: %d", n)
		}
		e.clock.Advance(domainRetryWait)
		e.sweep()
	}
	got := e.wantRefunded(o.ID)
	if got.Attempts != domainRegisterTries {
		t.Errorf("attempts %d", got.Attempts)
	}
	if !e.problemOpen(domainGaveUpKey(o.ID)) {
		t.Error("no gave-up problem")
	}
	before := len(e.reg.Requests())
	e.clock.Advance(domainRetryWait)
	e.sweep()
	if after := len(e.reg.Requests()); after != before {
		t.Errorf("the registrar was called %d more times after the refund", after-before)
	}
}

func TestDomainLostAnswerClaimedWhenOurs(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	_, team := e.adminTeam()
	e.reg.FailNext(":getPricing", http.StatusServiceUnavailable, `{"message":"Service Unavailable"}`)
	e.pay(sess)
	paid := e.orderNow(o.ID)
	if paid.State != domainPaid || paid.PaidAt == nil {
		t.Fatalf("order %+v", paid)
	}
	// An earlier try's purchase went through and its answer was lost, and
	// Name.com has forgotten the key: the name is in the account, made
	// after the payment, so the next try is refused as taken.
	e.reg.AddDomain(buyName, paid.PaidAt.Add(time.Minute).AddDate(1, 0, 0))
	e.reg.ForgetKeys()
	e.clock.Advance(domainRetryWait)
	e.sweep()
	got := e.orderNow(o.ID)
	if got.State != domainRegistered {
		t.Fatalf("order %q (last error %q), want registered", got.State, got.LastError)
	}
	if d, err := e.store.BoughtDomain(team, buyName); err != nil || d.OrderID != o.ID {
		t.Errorf("bought %+v, %v", d, err)
	}
	if len(e.refundKeys()) != 0 || e.problemOpen(domainNotOursKey(o.ID)) {
		t.Error("an order that owns its name was refunded")
	}
}

func TestDomainAlreadyOwnedNeverGivesAnotherTeamsDomain(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	_, teamB := e.adminTeam()
	raw := e.completed(sess)
	// Team A holds the name; the registrar's copy was made after B pays.
	_, teamA := e.otherAdmin()
	e.bought(teamA, buyName)
	held, err := e.store.BoughtDomain(teamA, buyName)
	if err != nil {
		t.Fatal(err)
	}
	e.reg.AddDomain(buyName, e.clock.Now().Add(time.Minute).AddDate(1, 0, 0))
	if rec := e.post(stripetest.Event{ID: "evt_b", Type: evCheckoutCompleted, Object: raw}); rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d", rec.Code)
	}
	e.wantRefunded(o.ID)
	if !e.problemOpen(domainNotOursKey(o.ID)) {
		t.Error("no already-owned problem")
	}
	if now, err := e.store.BoughtDomain(teamA, buyName); err != nil || now != held {
		t.Errorf("A's row changed: %+v, %v", now, err)
	}
	if n := e.count("bought_domains", "team_id = ?", teamB); n != 0 {
		t.Errorf("team B has %d bought rows", n)
	}
	if recs := e.reg.Records(buyName); len(recs) != 0 {
		t.Errorf("records written: %v", recs)
	}
	// The stuck-registration path keeps the same rule.
	o2 := domainOrder{ID: "ord-b2", TeamID: teamB, State: domainRegistering, Domain: buyName, PaidAt: o.PaidAt}
	if ownedByOrder(o2, o2.ID, registrarDomain(buyName, e.clock.Now().Add(time.Hour)), true) {
		t.Error("a name with a bought row is claimed")
	}
}

func TestDomainAlreadyOwnedBeforePaidTimeRefunds(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	// Created a minute before the payment: inside the registrar's own
	// slack, so it answers already owned, but not after the paid time.
	e.reg.AddDomain(buyName, e.clock.Now().Add(-time.Minute).AddDate(1, 0, 0))
	e.pay(sess)
	e.wantRefunded(o.ID)
	if !e.problemOpen(domainNotOursKey(o.ID)) {
		t.Error("no already-owned problem")
	}
	if n := e.count("bought_domains", "name = ?", buyName); n != 0 {
		t.Errorf("%d bought rows", n)
	}
}

func TestOwnedByOrderThreeConditions(t *testing.T) {
	paid := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	o := domainOrder{ID: "ord-1", Domain: buyName, State: domainRegistering, PaidAt: &paid}
	if !ownedByOrder(o, o.ID, registrarDomain(buyName, paid), false) {
		t.Error("a name made at the paid time, with no row and the order's key, is not claimed")
	}
	for name, ok := range map[string]bool{
		"made a second before payment": ownedByOrder(o, o.ID, registrarDomain(buyName, paid.Add(-time.Second)), false),
		"a bought row exists":          ownedByOrder(o, o.ID, registrarDomain(buyName, paid.Add(time.Minute)), true),
		"another key was sent":         ownedByOrder(o, "ord-2", registrarDomain(buyName, paid.Add(time.Minute)), false),
		"no key was sent":              ownedByOrder(o, "", registrarDomain(buyName, paid.Add(time.Minute)), false),
		"another name":                 ownedByOrder(o, o.ID, registrarDomain("example.net", paid.Add(time.Minute)), false),
		"no paid time":                 ownedByOrder(domainOrder{ID: "ord-1", Domain: buyName, State: domainRegistering}, "ord-1", registrarDomain(buyName, paid), false),
		"a closed order":               ownedByOrder(domainOrder{ID: "ord-1", Domain: buyName, State: domainRefunding, PaidAt: &paid}, "ord-1", registrarDomain(buyName, paid), false),
	} {
		if ok {
			t.Errorf("claimed when %s", name)
		}
	}
}

func TestDomainStuckRegisteringReconciled(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	_, team := e.adminTeam()
	pi := sessionPI(t, e.completed(sess))
	now := e.clock.Now()
	if ok, err := e.store.MarkDomainPaid(o.ID, pi, now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := e.store.ClaimDomainRegister(o.ID, 0, now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	// The console stopped mid-call after the registrar bought the name.
	e.reg.AddDomain(buyName, now.Add(30*time.Second).AddDate(1, 0, 0))
	e.clock.Advance(9 * time.Minute)
	e.sweep()
	if got := e.orderNow(o.ID); got.State != domainRegistering {
		t.Fatalf("reconciled too soon: %q", got.State)
	}
	e.clock.Advance(2 * time.Minute)
	e.sweep()
	if got := e.orderNow(o.ID); got.State != domainRegistered {
		t.Fatalf("order %q (last error %q), want registered", got.State, got.LastError)
	}
	if _, err := e.store.BoughtDomain(team, buyName); err != nil {
		t.Error(err)
	}
	if n := len(creates(e.reg)); n != 0 {
		t.Errorf("%d creates", n)
	}
}

func TestDomainStuckRegisteringNotThereTriedAgain(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	pi := sessionPI(t, e.completed(sess))
	now := e.clock.Now()
	e.store.MarkDomainPaid(o.ID, pi, now)
	e.store.ClaimDomainRegister(o.ID, 0, now)
	e.clock.Advance(11 * time.Minute)
	e.sweep() // step c puts it back as due now; the next sweep registers it
	e.sweep()
	if got := e.orderNow(o.ID); got.State != domainRegistered || got.Attempts != 2 {
		t.Fatalf("order %q, %d attempts", got.State, got.Attempts)
	}
	if n := len(creates(e.reg)); n != 1 {
		t.Errorf("%d creates", n)
	}
}

func TestDomainRefundRetriesAndAlreadyRefunded(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	e.reg.SetPrice(buyName, registrartest.Price{Purchase: "20.00"})
	e.stripe.FailNext(http.StatusInternalServerError, "api_error", "", "Something went wrong on Stripe's end.")
	e.pay(sess)
	got := e.orderNow(o.ID)
	if got.State != domainRefunding || got.RefundAttempts != 1 || got.NextTryAt == nil ||
		!got.NextTryAt.Equal(e.clock.Now().Add(domainRetryWait)) || refundReason(got.LastError) != "price_changed" {
		t.Fatalf("after a failed refund: %+v", got)
	}
	e.sweep() // not due yet
	if n := len(e.refundKeys()); n != 1 {
		t.Fatalf("%d refund tries before the wait", n)
	}
	e.clock.Advance(domainRetryWait)
	e.sweep()
	e.wantRefunded(o.ID)
	if keys := e.refundKeys(); len(keys) != 2 || keys[0] != "refund:"+o.ID+":1" || keys[1] != "refund:"+o.ID+":2" {
		t.Errorf("refund keys %v", keys)
	}
	// Stripe saying the payment is already refunded counts as refunded.
	if _, err := e.store.db.Exec(`UPDATE domain_orders SET state = ?, refund_attempts = 6 WHERE id = ?`, domainRefunding, o.ID); err != nil {
		t.Fatal(err)
	}
	e.srv.refundDomainOrder(context.Background(), e.orderNow(o.ID))
	if got := e.orderNow(o.ID); got.State != domainRefunded {
		t.Errorf("after charge_already_refunded: %q (%q)", got.State, got.LastError)
	}
	if keys := e.refundKeys(); keys[len(keys)-1] != "refund:"+o.ID+":7" {
		t.Errorf("refund keys %v", keys)
	}
}

func TestDomainRefundStuckRaisesProblem(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	e.reg.SetPrice(buyName, registrartest.Price{Purchase: "20.00"})
	e.stripe.FailNext(http.StatusInternalServerError, "api_error", "", "down")
	e.pay(sess)
	for try := 2; try <= domainRefundQuickTries; try++ {
		e.stripe.FailNext(http.StatusInternalServerError, "api_error", "", "down")
		e.clock.Advance(domainRetryWait)
		e.sweep()
	}
	got := e.orderNow(o.ID)
	if got.RefundAttempts != domainRefundQuickTries || !got.NextTryAt.Equal(e.clock.Now().Add(domainRefundSlowWait)) {
		t.Fatalf("after %d tries: %+v", domainRefundQuickTries, got)
	}
	if !e.problemOpen(domainRefundStuckKey(o.ID)) {
		t.Fatal("no refund-stuck problem")
	}
	e.clock.Advance(domainRefundSlowWait)
	e.sweep()
	e.wantRefunded(o.ID)
	if e.problemOpen(domainRefundStuckKey(o.ID)) {
		t.Error("the refund-stuck problem stays open after the refund")
	}
}

func TestDomainDashboardRefundRaisesProblem(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	raw := e.completed(sess)
	pi := sessionPI(t, raw)
	e.post(stripetest.Event{ID: "evt_paid", Type: evCheckoutCompleted, Object: raw})
	if got := e.orderNow(o.ID); got.State != domainRegistered {
		t.Fatalf("order %q", got.State)
	}
	charge := func(pi string) json.RawMessage {
		return json.RawMessage(`{"id":"ch_1","object":"charge","payment_intent":"` + pi + `","amount":1599,"amount_refunded":1599,"refunded":true}`)
	}
	if rec := e.post(stripetest.Event{ID: "evt_ref", Type: evChargeRefunded, Object: charge(pi)}); rec.Code != http.StatusOK {
		t.Fatalf("charge.refunded: %d", rec.Code)
	}
	if !e.problemOpen(domainByHandKey(o.ID)) {
		t.Error("no refunded-by-hand problem for a registered domain")
	}
	// A refund the console made itself raises nothing.
	_, team := e.adminTeam()
	r := e.order(team, "example.net", domainRefunding)
	if _, err := e.store.db.Exec(`UPDATE domain_orders SET payment_intent_id = 'pi_console_refund' WHERE id = ?`, r.ID); err != nil {
		t.Fatal(err)
	}
	e.post(stripetest.Event{ID: "evt_ref2", Type: evChargeRefunded, Object: charge("pi_console_refund")})
	e.post(stripetest.Event{ID: "evt_ref3", Type: evChargeRefunded, Object: charge("pi_unknown")})
	if e.problemOpen(domainByHandKey(r.ID)) {
		t.Error("a console refund raised a problem")
	}
}

func TestDomainCheckoutExpiredEvent(t *testing.T) {
	e := newRegisterEnv(t)
	o, sess := e.startBuy()
	exp := e.post(stripetest.Event{ID: "evt_exp", Type: evCheckoutExpired,
		Object: []byte(`{"id":"` + sess + `","object":"checkout.session","mode":"payment","status":"expired"}`)})
	if exp.Code != http.StatusOK {
		t.Fatalf("expired event: %d", exp.Code)
	}
	if got := e.orderNow(o.ID); got.State != domainExpired {
		t.Fatalf("order %q", got.State)
	}
	// A payment that still arrives is refunded, never dropped or registered.
	if rec := e.pay(sess); rec.Code != http.StatusOK {
		t.Fatalf("late payment: %d", rec.Code)
	}
	if got := e.wantRefunded(o.ID); got.LastError != refundLatePayment || got.PaidAt == nil {
		t.Errorf("late payment: %+v", got)
	}
	if n := len(creates(e.reg)); n != 0 {
		t.Errorf("%d creates", n)
	}
	// The name is free again.
	_, other := e.otherAdmin()
	e.order(other, buyName, domainPendingPayment)
}

func TestDomainRenewalDueSeam(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.bought(team, "example.net")
	e.bought(team, buyName)
	if _, err := e.store.db.Exec(`UPDATE bought_domains SET expires_at = ? WHERE name = ?`, ts(e.clock.Now().AddDate(0, 0, 40)), "example.net"); err != nil {
		t.Fatal(err)
	}
	e.sweep()
	if !e.problemOpen(domainRenewKey("example.net")) {
		t.Error("no renewal problem for a domain expiring in 40 days")
	}
	if e.problemOpen(domainRenewKey(buyName)) {
		t.Error("a renewal problem for a domain expiring in a year")
	}
	if e.problemOpen(domainSweepKey) {
		t.Error("the sweep raised its own problem")
	}
}

func TestDomainSweepNeverPanics(t *testing.T) {
	e := newRegisterEnv(t)
	e.store.db.Close() // every read fails
	e.sweep()
	if !strings.Contains(e.log.String(), "a sweep step could not read its rows") {
		t.Errorf("the failure was not logged: %s", e.log.String())
	}
}

func TestDomainPaidWhileDomainsOffRefunds(t *testing.T) {
	e := newBillingEnv(t)
	ctx := context.Background()
	_, team := e.adminTeam()
	now := e.clock.Now()
	o := domainOrder{ID: "dom-off-1", TeamID: team, Kind: domainKindBuy, Domain: buyName, Years: 1, CostCents: 1099, PriceCents: 1599,
		State: domainPendingPayment, CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateDomainOrder(o); err != nil {
		t.Fatal(err)
	}
	cs, err := e.srv.billing.Stripe.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{Mode: "payment", ClientReferenceID: o.ID,
		SuccessURL: testPublicURL + "/domains/return?o=" + o.ID, CancelURL: testPublicURL + "/domains?cancelled=1",
		LineItems: []stripe.LineItem{{Quantity: 1, PriceData: &stripe.PriceData{Currency: "usd", UnitAmount: 1599, ProductName: buyName + " (1 year)"}}},
		Metadata:  map[string]string{"team_id": strconv.FormatInt(team, 10), "domain_order_id": o.ID}}, o.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetDomainOrderSession(o.ID, cs.ID, now); err != nil {
		t.Fatal(err)
	}
	raw := e.completed(cs.ID)
	// The refund fails at first: the webhook answers 500, so Stripe sends
	// the event again, because no sweep runs with domain buying off.
	e.stripe.FailNext(http.StatusInternalServerError, "api_error", "", "down")
	ev := stripetest.Event{ID: "evt_off", Type: evCheckoutCompleted, Object: raw}
	if rec := e.post(ev); rec.Code != http.StatusInternalServerError {
		t.Fatalf("webhook with the refund failing: %d", rec.Code)
	}
	if got, _ := e.store.DomainOrder(o.ID); got.State != domainRefunding {
		t.Fatalf("order %q", got.State)
	}
	if rec := e.post(ev); rec.Code != http.StatusOK {
		t.Fatalf("webhook again: %d", rec.Code)
	}
	got, _ := e.store.DomainOrder(o.ID)
	if got.State != domainRefunded || got.PaymentIntentID != sessionPI(t, raw) {
		t.Errorf("order %+v", got)
	}
	if calls := e.stripeCalls("POST", "/v1/refunds"); len(calls) != 2 || calls[1].IdempotencyKey != "refund:"+o.ID+":2" {
		t.Errorf("refunds %+v", calls)
	}
	if !e.problemOpen(domainOffKey(o.ID)) {
		t.Error("no paid-while-off problem")
	}
	// A paid domain session the console has no order for is raised.
	e.post(stripetest.Event{ID: "evt_unknown", Type: evCheckoutCompleted,
		Object: []byte(`{"id":"cs_unknown","object":"checkout.session","mode":"payment","status":"complete","payment_status":"paid","metadata":{"domain_order_id":"gone"}}`)})
	if !e.problemOpen(checkoutMismatchKey("cs_unknown")) {
		t.Error("a paid domain session with no order raised nothing")
	}
}

// offPaidOrder stores a paid order of team for name on a console with
// domain buying off, paid through a real session at the fake Stripe.
func offPaidOrder(t *testing.T, e *billingEnv, team int64, id, name string) domainOrder {
	t.Helper()
	ctx := context.Background()
	now := e.clock.Now()
	o := domainOrder{ID: id, TeamID: team, Kind: domainKindBuy, Domain: name, Years: 1, CostCents: 1099, PriceCents: 1599,
		State: domainPendingPayment, CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateDomainOrder(o); err != nil {
		t.Fatal(err)
	}
	cs, err := e.srv.billing.Stripe.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{Mode: "payment", ClientReferenceID: id,
		SuccessURL: testPublicURL + "/domains/return?o=" + id, CancelURL: testPublicURL + "/domains?cancelled=1",
		LineItems: []stripe.LineItem{{Quantity: 1, PriceData: &stripe.PriceData{Currency: "usd", UnitAmount: 1599, ProductName: name + " (1 year)"}}},
		Metadata:  map[string]string{"team_id": strconv.FormatInt(team, 10), "domain_order_id": id}}, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetDomainOrderSession(id, cs.ID, now); err != nil {
		t.Fatal(err)
	}
	if ok, err := e.store.MarkDomainPaid(id, sessionPI(t, e.completed(cs.ID)), now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	o, err = e.store.DomainOrder(id)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestDomainSweepWithDomainsOff(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	now := e.clock.Now()
	paid := offPaidOrder(t, e, team, "dom-off-paid", "example.org")
	reg := offPaidOrder(t, e, team, "dom-off-registering", "example.net")
	if ok, err := e.store.ClaimDomainRegister(reg.ID, 0, now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	refunding := offPaidOrder(t, e, team, "dom-off-refunding", "example.test")
	if err := e.store.StartDomainRefund(refunding.ID, "price_changed", now); err != nil {
		t.Fatal(err)
	}
	if err := e.store.NoteRefundTry(refunding.ID, now.Add(domainRetryWait), "price_changed", now); err != nil {
		t.Fatal(err)
	}
	if e.srv.domainsOn() {
		t.Fatal("domain buying is on")
	}

	e.srv.SweepDomains(context.Background())
	// Paid: refunded in full, with a problem.
	if got, _ := e.store.DomainOrder(paid.ID); got.State != domainRefunded || got.LastError != refundDomainsOff {
		t.Errorf("paid order: %q (%q)", got.State, got.LastError)
	}
	if !e.problemOpen(domainOffKey(paid.ID)) {
		t.Error("no paid-while-off problem")
	}
	// Registering: left alone, raised for a check by hand.
	if got, _ := e.store.DomainOrder(reg.ID); got.State != domainRegistering {
		t.Errorf("registering order: %q", got.State)
	}
	if !e.problemOpen(domainOffRegisteringKey(reg.ID)) {
		t.Error("no check-by-hand problem for the registering order")
	}
	// Refunding: not due yet, then retried with the next try's key.
	if got, _ := e.store.DomainOrder(refunding.ID); got.State != domainRefunding {
		t.Errorf("refunding order before its next try: %q", got.State)
	}
	e.clock.Advance(domainRetryWait)
	e.srv.SweepDomains(context.Background())
	if got, _ := e.store.DomainOrder(refunding.ID); got.State != domainRefunded {
		t.Errorf("refunding order: %q (%q)", got.State, got.LastError)
	}
	var keys []string
	for _, r := range e.stripeCalls("POST", "/v1/refunds") {
		keys = append(keys, r.IdempotencyKey)
	}
	if strings.Join(keys, " ") != "refund:"+paid.ID+":1 refund:"+refunding.ID+":2" {
		t.Errorf("refund keys %v", keys)
	}
	for _, id := range []string{reg.ID} {
		for _, k := range keys {
			if strings.Contains(k, id) {
				t.Error("the registering order was refunded")
			}
		}
	}
	if e.problemOpen(domainSweepKey) {
		t.Error("the sweep raised its own problem")
	}
}
