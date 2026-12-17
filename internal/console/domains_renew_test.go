package console

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/registrar"
	"github.com/hatch-work/hatchyard/internal/stripe"
)

// renewName is the bought domain the renewal tests renew; the fake
// registrar renews it at $12.99, so the team pays $17.99.
const (
	renewName  = buyName
	renewCents = 1799
	oneDay     = 24 * time.Hour
)

// renewable makes name a bought domain of team that expires left from
// now, held at the fake registrar, with card as the team's default card
// ("" for none). It returns the team's Stripe customer.
func (e *domainsEnv) renewable(team int64, name string, left time.Duration, card string) string {
	e.t.Helper()
	e.bought(team, name)
	exp := e.clock.Now().Add(left)
	if _, err := e.store.db.Exec(`UPDATE bought_domains SET expires_at = ? WHERE name = ?`, ts(exp), name); err != nil {
		e.t.Fatal(err)
	}
	e.reg.AddDomain(name, exp)
	cus, err := e.store.BillingCustomer(team)
	if errors.Is(err, ErrNotFound) {
		c, cerr := e.srv.billing.Stripe.CreateCustomer(context.Background(), stripe.CustomerParams{Email: "owner@example.test"}, "test-customer")
		if cerr != nil {
			e.t.Fatal(cerr)
		}
		cus = c.ID
		err = e.store.PutBillingCustomer(team, cus, e.clock.Now())
	}
	if err != nil {
		e.t.Fatal(err)
	}
	if card != "" {
		e.stripe.SetDefaultCard(cus, card)
	}
	return cus
}

// boughtNow is the team's bought domain name as stored now.
func (e *domainsEnv) boughtNow(team int64, name string) boughtDomain {
	e.t.Helper()
	d, err := e.store.BoughtDomain(team, name)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

// renewals is how many renewals the fake registrar received.
func (e *domainsEnv) renewals() int { return e.reg.Count(":renew") }

// charges are the payment intents Stripe received.
func (e *domainsEnv) charges() []url.Values {
	var out []url.Values
	for _, r := range e.stripeCalls("POST", "/v1/payment_intents") {
		out = append(out, r.Form)
	}
	return out
}

// warnings is how many expiry warnings were queued for name.
func (e *domainsEnv) warnings(name string) int {
	return e.count("mail_outbox", "key LIKE ? AND key NOT LIKE ?", "domain-expiry:"+name+":%", "%:"+mailKindNotice+":%")
}

// notices is how many renewal notices were queued for name.
func (e *domainsEnv) notices(name string) int {
	return e.count("mail_outbox", "key LIKE ?", "domain-expiry:"+name+":%:"+mailKindNotice+":%")
}

func TestDomainRenewChargesFirstThenRenewsOnce(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	cus := e.renewable(team, renewName, 31*oneDay, "pm_card_visa")
	exp := e.boughtNow(team, renewName).ExpiresAt

	// More than domainRenewLead ahead: nothing yet.
	e.sweep()
	if n := len(e.charges()); n != 0 || e.renewals() != 0 {
		t.Fatalf("%d charges, %d renewals 31 days ahead", n, e.renewals())
	}
	page := plainText(e.admin().do("GET", "/domains/"+renewName, nil).Body.String())
	if want := "Renews on " + exp.Add(-domainRenewLead).Format(domainDateLayout) + " for $17.99."; !strings.Contains(page, want) {
		t.Errorf("the domain page lacks %q: %s", want, page)
	}

	e.clock.Advance(2 * oneDay)
	e.sweep()
	charges := e.charges()
	if len(charges) != 1 {
		t.Fatalf("%d charges", len(charges))
	}
	o, err := e.store.domainOrders(`SELECT ` + domainOrderCols + ` FROM domain_orders WHERE kind = 'renew'`)
	if err != nil || len(o) != 1 {
		t.Fatalf("renewal orders %+v, %v", o, err)
	}
	f := charges[0]
	if f.Get("amount") != strconv.Itoa(renewCents) || f.Get("customer") != cus || f.Get("payment_method") != "pm_card_visa" ||
		f.Get("off_session") != "true" || f.Get("confirm") != "true" || f.Get("metadata[domain_order_id]") != o[0].ID {
		t.Errorf("charge %v", f)
	}
	if k := e.stripeCalls("POST", "/v1/payment_intents")[0].IdempotencyKey; k != "renew:"+o[0].ID {
		t.Errorf("charge key %q", k)
	}
	if e.renewals() != 1 {
		t.Fatalf("%d renewals", e.renewals())
	}
	got := e.orderNow(o[0].ID)
	if got.State != domainRegistered || got.PaymentIntentID == "" || got.Years != 1 || got.PriceCents != renewCents || got.CostCents != 1299 {
		t.Errorf("order %+v", got)
	}
	d := e.boughtNow(team, renewName)
	if !d.ExpiresAt.Equal(exp.AddDate(1, 0, 0)) || d.RenewFailures != 0 {
		t.Errorf("bought %+v, want expiring %s", d, exp.AddDate(1, 0, 0))
	}
	if e.problemOpen(domainRenewKey(renewName)) || e.warnings(renewName) != 0 {
		t.Error("a renewal that went through warned")
	}

	// Later sweeps change nothing.
	for range 3 {
		e.clock.Advance(oneDay)
		e.sweep()
	}
	if n := len(e.charges()); n != 1 || e.renewals() != 1 {
		t.Errorf("%d charges, %d renewals after more sweeps", n, e.renewals())
	}
}

func TestDomainRenewPaymentDeclinedNeverRenews(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 29*oneDay, "pm_card_declined")
	exp := e.boughtNow(team, renewName).ExpiresAt

	e.sweep()
	if n := len(e.charges()); n != 1 {
		t.Fatalf("%d charges", n)
	}
	if e.renewals() != 0 {
		t.Fatal("a declined renewal was renewed")
	}
	if n := e.count("domain_orders", "kind = 'renew' AND state = ?", domainPaymentFailed); n != 1 {
		t.Errorf("%d failed renewal orders", n)
	}
	d := e.boughtNow(team, renewName)
	if d.RenewFailures != 1 || d.RenewError != renewFailPayment || d.RenewNextAt == nil || !d.ExpiresAt.Equal(exp) {
		t.Errorf("bought %+v", d)
	}
	if !e.problemOpen(domainRenewKey(renewName)) {
		t.Error("no Health problem for a failing renewal")
	}
	if n := e.warnings(renewName); n != 1 {
		t.Errorf("%d warnings, want the 30-oneDay one to the one admin", n)
	}
	page := plainText(e.admin().do("GET", "/domains/"+renewName, nil).Body.String())
	for _, want := range []string{domainRenewPaymentLine(exp), "Update payment method", shownLabel(shownNeedsInput)} {
		if !strings.Contains(page, want) {
			t.Errorf("the domain page lacks %q: %s", want, page)
		}
	}

	// Within the day: no new charge, no second warning.
	e.clock.Advance(domainRenewRetryMost)
	e.sweep()
	if n := len(e.charges()); n != 1 || e.warnings(renewName) != 1 {
		t.Errorf("%d charges, %d warnings within the day", n, e.warnings(renewName))
	}
	// After it: charged again under a new order, still declined, the
	// same threshold not warned twice.
	e.clock.Advance(domainRenewDeclineWait - domainRenewRetryMost)
	e.sweep()
	if n := len(e.charges()); n != 2 || e.renewals() != 0 || e.warnings(renewName) != 1 {
		t.Errorf("%d charges, %d renewals, %d warnings after a day", n, e.renewals(), e.warnings(renewName))
	}
	if d := e.boughtNow(team, renewName); d.RenewFailures != 2 || d.RenewDeclines != 2 || !d.RenewNextAt.Equal(e.clock.Now().Add(domainRenewDeclineWait)) {
		t.Errorf("bought %+v after the second failure", d)
	}
	// The next thresholds, once each.
	for _, left := range []int{13, 6, 1} {
		e.clock.Advance(exp.Sub(e.clock.Now()) - time.Duration(left)*oneDay + time.Hour)
		e.sweep()
		e.sweep()
	}
	if n := e.warnings(renewName); n != 4 {
		t.Errorf("%d warnings, want one at each of 30, 14, 7 and 1 days", n)
	}
	for _, days := range domainExpiryWarnDays {
		if n := e.count("mail_outbox", "key = ?", domainExpiryMailKey(renewName, exp, mailKindPayment, days, e.adminAcct())); n != 1 {
			t.Errorf("%d warnings at %d days", n, days)
		}
	}
	if e.renewals() != 0 {
		t.Error("a renewal that was never paid for was renewed")
	}

	// A new card: the next try renews, and the problem clears.
	cus, _ := e.store.BillingCustomer(team)
	e.stripe.SetDefaultCard(cus, "pm_card_visa")
	e.clock.Advance(domainRenewDeclineWait)
	e.sweep()
	if e.renewals() != 1 {
		t.Fatalf("%d renewals with a good card", e.renewals())
	}
	if d := e.boughtNow(team, renewName); d.RenewFailures != 0 || d.RenewError != "" || !d.ExpiresAt.Equal(exp.AddDate(1, 0, 0)) {
		t.Errorf("bought %+v after renewing", d)
	}
	if e.problemOpen(domainRenewKey(renewName)) {
		t.Error("the problem stays open after renewing")
	}
}

// adminAcct is admin()'s account id.
func (e *domainsEnv) adminAcct() int64 {
	acct, _ := e.adminTeam()
	return acct
}

func TestDomainRenewNoCardWarns(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 20*oneDay, "")
	e.sweep()
	if n := len(e.charges()); n != 0 || e.renewals() != 0 {
		t.Fatalf("%d charges, %d renewals with no card", n, e.renewals())
	}
	if d := e.boughtNow(team, renewName); d.RenewError != renewFailPayment || d.RenewFailures != 1 {
		t.Errorf("bought %+v", d)
	}
	if e.warnings(renewName) != 1 || !e.problemOpen(domainRenewKey(renewName)) {
		t.Error("no card was not warned")
	}
}

func TestDomainRenewConcurrentSweepsRenewOnce(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 10*oneDay, "pm_card_visa")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(e.sweep)
	}
	wg.Wait()
	e.sweep()
	if n := len(e.charges()); n != 1 || e.renewals() != 1 {
		t.Errorf("%d charges, %d renewals from concurrent sweeps", n, e.renewals())
	}
	if n := e.count("domain_orders", "kind = 'renew'"); n != 1 {
		t.Errorf("%d renewal orders", n)
	}
}

func TestDomainRenewChargeLeaseHeldElsewhere(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	cus := e.renewable(team, renewName, 10*oneDay, "pm_card_visa")
	d := e.boughtNow(team, renewName)
	now := e.clock.Now()
	from := d.ExpiresAt
	o := domainOrder{ID: "renew-elsewhere", TeamID: team, Kind: domainKindRenew, Domain: renewName, Years: 1, CostCents: 1299,
		PriceCents: renewCents, State: domainPendingPayment, RenewFrom: &from, Customer: cus, PaymentMethod: "pm_card_visa",
		CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateDomainOrder(o); err != nil {
		t.Fatal(err)
	}
	// Another console claimed the charge and has not finished.
	if won, err := e.store.ClaimRenewalCharge(o.ID, 0, now.Add(domainRenewChargeLease), now); err != nil || !won {
		t.Fatalf("claim: %v %v", won, err)
	}
	if won, _ := e.store.ClaimRenewalCharge(o.ID, 0, now.Add(domainRenewChargeLease), now); won {
		t.Fatal("a claim was won twice")
	}
	e.sweep()
	if n := len(e.charges()); n != 0 {
		t.Fatalf("%d charges while another console holds the lease", n)
	}
	// The lease ends: this console charges under the order's own key.
	e.clock.Advance(domainRenewChargeLease)
	e.sweep()
	calls := e.stripeCalls("POST", "/v1/payment_intents")
	if len(calls) != 1 || calls[0].IdempotencyKey != "renew:"+o.ID || e.renewals() != 1 {
		t.Fatalf("%d charges, %d renewals after the lease", len(calls), e.renewals())
	}
	if got := e.orderNow(o.ID); got.State != domainRegistered {
		t.Errorf("order %+v", got)
	}
}

func TestDomainRenewStuckRenewingNotSentTwice(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 10*oneDay, "pm_card_visa")
	exp := e.boughtNow(team, renewName).ExpiresAt
	e.sweep()
	if e.renewals() != 1 {
		t.Fatalf("%d renewals", e.renewals())
	}
	os, err := e.store.domainOrders(`SELECT ` + domainOrderCols + ` FROM domain_orders WHERE kind = 'renew'`)
	if err != nil || len(os) != 1 {
		t.Fatalf("orders %+v %v", os, err)
	}
	o := os[0]
	// The console stopped after the registrar renewed and before the
	// renewal was recorded: the order is left renewing, the old expiry kept.
	if _, err := e.store.db.Exec(`UPDATE domain_orders SET state = ? WHERE id = ?`, domainRegistering, o.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`UPDATE bought_domains SET expires_at = ? WHERE name = ?`, ts(exp), renewName); err != nil {
		t.Fatal(err)
	}
	// After a restart the stuck order is tried again, finds the domain
	// renewed at the registrar and records it without renewing again.
	for range 3 {
		e.clock.Advance(domainStuckRegistering + domainRetryWait)
		e.sweep()
	}
	if e.renewals() != 1 {
		t.Errorf("%d renewals, want the one", e.renewals())
	}
	if got := e.orderNow(o.ID); got.State != domainRegistered {
		t.Errorf("order %+v", got)
	}
	if d := e.boughtNow(team, renewName); !d.ExpiresAt.Equal(exp.AddDate(1, 0, 0)) {
		t.Errorf("expires %s", d.ExpiresAt)
	}
	if n := len(e.charges()); n != 1 || len(e.refundKeys()) != 0 {
		t.Errorf("%d charges, %d refunds", n, len(e.refundKeys()))
	}
	if n := e.count("domain_orders", "kind = 'renew'"); n != 1 {
		t.Errorf("%d renewal orders", n)
	}
}

func TestDomainRenewRegistrarRefusesRefunds(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 10*oneDay, "pm_card_visa")
	e.reg.FailNext(":renew", http.StatusBadRequest, `{"message":"Bad Request","details":"Domain is locked"}`)
	e.sweep()
	os, _ := e.store.domainOrders(`SELECT ` + domainOrderCols + ` FROM domain_orders WHERE kind = 'renew'`)
	if len(os) != 1 {
		t.Fatalf("%d orders", len(os))
	}
	e.wantRefunded(os[0].ID)
	if d := e.boughtNow(team, renewName); d.RenewError != renewFailOurs || d.RenewFailures != 1 {
		t.Errorf("bought %+v", d)
	}
	if !e.problemOpen(domainRenewKey(renewName)) {
		t.Error("no Health problem")
	}
	// The refusal stops automatic tries: no charge-and-refund loop, the
	// problem kept open, the admins emailed once.
	if d := e.boughtNow(team, renewName); !d.RenewHalted {
		t.Error("tries not stopped after a refusal")
	}
	for range 3 {
		e.clock.Advance(domainRenewRetryMost)
		e.sweep()
	}
	if n := len(e.charges()); n != 1 {
		t.Errorf("%d charges after a refusal, want the one refunded", n)
	}
	if !e.problemOpen(domainRenewKey(renewName)) {
		t.Error("the Health problem closed while tries are stopped")
	}
	if n := e.count("mail_outbox", "key LIKE ?", "domain-halted:"+renewName+":%"); n != 1 {
		t.Errorf("%d refusal emails, want 1", n)
	}
	page := plainText(e.freshAdmin().do("GET", "/domains/"+renewName, nil).Body.String())
	if !strings.Contains(page, domainHaltedLine(e.boughtNow(team, renewName), e.clock.Now())) {
		t.Errorf("the page does not say so: %s", page)
	}
	// Turning auto-renew off and on starts the tries again.
	for _, v := range []string{"off", "on"} {
		b := e.freshAdmin()
		if res := b.do("POST", "/domains/"+renewName+"/renew", url.Values{"csrf": {b.csrf("/domains/" + renewName)}, "auto_renew": {v}}); res.Code != http.StatusOK {
			t.Fatalf("auto-renew %s: %d", v, res.Code)
		}
	}
	e.clock.Advance(domainRenewRetryMost)
	e.sweep()
	if e.renewals() < 2 || e.boughtNow(team, renewName).RenewHalted {
		t.Errorf("not tried again after auto-renew was turned on: %d renewals", e.renewals())
	}
}

func TestDomainAutoRenewOffWarnsInstead(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 40*oneDay, "pm_card_visa")
	exp := e.boughtNow(team, renewName).ExpiresAt
	b := e.admin()

	rec := b.do("POST", "/domains/"+renewName+"/renew", url.Values{"csrf": {b.csrf("/domains/" + renewName)}, "auto_renew": {"sometimes"}})
	if rec.Code != http.StatusBadRequest || !e.boughtNow(team, renewName).AutoRenew {
		t.Fatalf("a bad value: %d", rec.Code)
	}
	rec = b.do("POST", "/domains/"+renewName+"/renew", url.Values{"csrf": {b.csrf("/domains/" + renewName)}, "auto_renew": {"off"}})
	text := plainText(rec.Body.String())
	if rec.Code != http.StatusOK || !strings.Contains(text, "Auto-renew is off. "+renewName+" expires on "+exp.Format(domainDateLayout)) ||
		!strings.Contains(text, "Turn on auto-renew") {
		t.Fatalf("turn off: %d %s", rec.Code, text)
	}
	if e.boughtNow(team, renewName).AutoRenew {
		t.Fatal("auto-renew is still on")
	}
	post := func(v string) string {
		t.Helper()
		rec := b.do("POST", "/domains/"+renewName+"/renew", url.Values{"csrf": {b.csrf("/domains/" + renewName)}, "auto_renew": {v}})
		if rec.Code != http.StatusOK {
			t.Fatalf("auto_renew %s: %d", v, rec.Code)
		}
		return plainText(rec.Body.String())
	}
	if text := post("on"); !strings.Contains(text, "Auto-renew is on. Renews on "+exp.Add(-domainRenewLead).Format(domainDateLayout)) ||
		!e.boughtNow(team, renewName).AutoRenew {
		t.Fatalf("turn on: %s", text)
	}
	post("off")
	if n := e.count("audit", "action = 'domain_auto_renew'"); n != 3 {
		t.Errorf("%d audit rows", n)
	}

	e.clock.Advance(11 * oneDay) // 29 days left
	e.sweep()
	e.sweep()
	if n := len(e.charges()); n != 0 || e.renewals() != 0 {
		t.Fatalf("%d charges, %d renewals with auto-renew off", n, e.renewals())
	}
	if n := e.warnings(renewName); n != 1 {
		t.Errorf("%d warnings at 29 days, want 1", n)
	}
	if e.problemOpen(domainRenewKey(renewName)) {
		t.Error("a domain the team let go is a Health problem")
	}
	e.clock.Advance(23 * oneDay) // 6 days left
	e.sweep()
	if n := e.warnings(renewName); n != 2 {
		t.Errorf("%d warnings at 6 days, want 2", n)
	}
	var subject string
	if err := e.store.db.QueryRow(`SELECT subject FROM mail_outbox WHERE key = ?`, domainExpiryMailKey(renewName, exp, mailKindOff, 7, e.adminAcct())).Scan(&subject); err != nil || subject != renewName+" expires in 7 days" {
		t.Errorf("subject %q, %v", subject, err)
	}

	// On again (the page's session has long ended): renewed at the next
	// sweep.
	if err := e.store.SetBoughtAutoRenew(team, renewName, true, e.clock.Now().Add(-domainRenewAfterExpiry)); err != nil {
		t.Fatal(err)
	}
	e.sweep()
	if e.renewals() != 1 {
		t.Errorf("%d renewals after turning auto-renew on", e.renewals())
	}
}

func TestDomainAutoRenewOffBeforeChargeCloses(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	cus := e.renewable(team, renewName, 10*oneDay, "pm_card_visa")
	d := e.boughtNow(team, renewName)
	now := e.clock.Now()
	from := d.ExpiresAt
	o := domainOrder{ID: "renew-off", TeamID: team, Kind: domainKindRenew, Domain: renewName, Years: 1, CostCents: 1299,
		PriceCents: renewCents, State: domainPendingPayment, RenewFrom: &from, Customer: cus, PaymentMethod: "pm_card_visa",
		CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateDomainOrder(o); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetBoughtAutoRenew(team, renewName, false, e.clock.Now().Add(-domainRenewAfterExpiry)); err != nil {
		t.Fatal(err)
	}
	e.srv.chargeRenewal(context.Background(), o)
	if n := len(e.charges()); n != 0 {
		t.Errorf("%d charges after auto-renew was turned off", n)
	}
	if got := e.orderNow(o.ID); got.State != domainExpired {
		t.Errorf("order %+v", got)
	}
}

func TestDomainBuyYears(t *testing.T) {
	e := newRegisterEnv(t)
	b := e.admin()
	page := b.do("GET", "/domains/buy?name="+buyName, nil).Body.String()
	for n := domainYearsMin; n <= domainYearsMax; n++ {
		if !strings.Contains(page, `<option value="`+strconv.Itoa(n)+`"`) {
			t.Errorf("the buy page does not offer %d years", n)
		}
	}
	if strings.Contains(page, `<option value="`+strconv.Itoa(domainYearsMax+1)+`"`) {
		t.Error("the buy page offers more than the cap")
	}
	if !strings.Contains(page, "3 years ($47.97)") {
		t.Error("the buy page does not price 3 years as 3 × $15.99")
	}

	// Terms outside the caps are refused on the server, and nothing is made.
	for _, bad := range []string{"0", "6", "-1", "two", "1.5", "99999999999999999999"} {
		f := buyForm(b.csrf("/domains"), buyName, 1599, "")
		f.Set("years", bad)
		rec := e.buy(b, f)
		if rec.Code != http.StatusBadRequest || !strings.Contains(plainText(rec.Body.String()), domainYearsInvalid) {
			t.Errorf("years %q: %d %s", bad, rec.Code, plainText(rec.Body.String()))
		}
	}
	if n := e.count("domain_orders", "1 = 1"); n != 0 {
		t.Fatalf("%d orders from refused terms", n)
	}

	// A term the registrar does not sell for the ending.
	e.reg.FailNext("getPricing", http.StatusBadRequest, `{"message":"Bad Request","details":"Invalid years"}`)
	f := buyForm(b.csrf("/domains"), buyName, 1599, "")
	f.Set("years", "4")
	rec := e.buy(b, f)
	if rec.Code != http.StatusBadRequest || !strings.Contains(plainText(rec.Body.String()), domainTermNotSold(buyName, 4)) {
		t.Errorf("unsold term: %d %s", rec.Code, plainText(rec.Body.String()))
	}

	// Three years: Stripe charges 3 × $15.99, the registrar registers 3.
	f = buyForm(b.csrf("/domains"), buyName, 1599, "")
	f.Set("years", "3")
	rec = e.buy(b, f)
	loc := rec.Header().Get("Location")
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("checkout: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	sess := strings.TrimPrefix(loc, e.stripe.URL+"/pay/")
	o, err := e.store.DomainOrderBySession(sess)
	if err != nil {
		t.Fatal(err)
	}
	if o.Years != 3 || o.PriceCents != 3*1599 || o.CostCents != 3*1099 {
		t.Errorf("order %+v", o)
	}
	cs := e.stripeCalls("POST", "/v1/checkout/sessions")
	sf := cs[len(cs)-1].Form
	if sf.Get("line_items[0][quantity]") != "3" || sf.Get("line_items[0][price_data][unit_amount]") != "1599" {
		t.Errorf("session %v", sf)
	}
	if rec := e.pay(sess); rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d", rec.Code)
	}
	made := creates(e.reg)
	if len(made) != 1 || made[0].Body["years"] != float64(3) {
		t.Fatalf("creates %+v", made)
	}
	_, team := e.adminTeam()
	if d := e.boughtNow(team, buyName); !d.ExpiresAt.Equal(e.clock.Now().AddDate(3, 0, 0)) {
		t.Errorf("expires %s, want three years on", d.ExpiresAt)
	}
}

func TestParseYears(t *testing.T) {
	for raw, want := range map[string]int{"": 1, "1": 1, "5": 5} {
		if n, ok := parseYears(raw); !ok || n != want {
			t.Errorf("parseYears(%q) = %d, %v", raw, n, ok)
		}
	}
	for _, raw := range []string{"0", "6", "-3", "x", " 2", "2 "} {
		if _, ok := parseYears(raw); ok {
			t.Errorf("parseYears(%q) took it", raw)
		}
	}
	if domainYearsMax > registrar.MaxYears {
		t.Error("the console offers more years than the registrar client takes")
	}
}

func TestTermPriceCents(t *testing.T) {
	for _, c := range []struct {
		cost  int64
		years int
		want  int64
	}{
		{1099, 1, 1599},     // as one year always was
		{3 * 1099, 3, 1599}, // the same yearly price
		{1099 + 1299, 2, 1699},
		{100, 1, 599},
	} {
		if got := termPriceCents(c.cost, c.years); got != c.want {
			t.Errorf("termPriceCents(%d, %d) = %d, want %d", c.cost, c.years, got, c.want)
		}
	}
	o := domainOffer{Years: 4, PriceCents: 1599}
	if o.TotalCents() != 4*1599 {
		t.Errorf("total %d", o.TotalCents())
	}
}

func TestWarnThreshold(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		left time.Duration
		want int
	}{
		{31 * oneDay, 0}, {30 * oneDay, 30}, {29*oneDay + time.Hour, 30}, {14 * oneDay, 14}, {8 * oneDay, 14}, {7 * oneDay, 7},
		{2 * oneDay, 7}, {oneDay, 1}, {time.Hour, 1}, {0, 0}, {-oneDay, 0},
	} {
		if got := warnThreshold(now.Add(c.left), now); got != c.want {
			t.Errorf("%s left: %d, want %d", c.left, got, c.want)
		}
	}
}

func TestRenewalLine(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	exp := time.Date(2027, 3, 12, 0, 0, 0, 0, time.UTC)
	d := boughtDomain{Name: renewName, ExpiresAt: exp, AutoRenew: true}
	if got := renewalLine(d, now); got != "Renews on 10 Feb 2027." {
		t.Errorf("auto: %q", got)
	}
	d.RenewFailures, d.RenewError = 1, renewFailPayment
	if got := renewalLine(d, now); got != "Expires on 12 Mar 2027 — renewal failed, update your payment method." {
		t.Errorf("payment: %q", got)
	}
	d.AutoRenew = false
	if got := renewalLine(d, now); got != "Expires on 12 Mar 2027. Auto-renew is off, so it won't renew." {
		t.Errorf("off: %q", got)
	}
}
