package console

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/registrar/registrartest"
)

// renewOrder is name's only renewal order.
func (e *domainsEnv) renewOrder(name string) domainOrder {
	e.t.Helper()
	os, err := e.store.domainOrders(`SELECT `+domainOrderCols+` FROM domain_orders WHERE kind = 'renew' AND domain = ?`, name)
	if err != nil || len(os) != 1 {
		e.t.Fatalf("renewal orders %+v, %v", os, err)
	}
	return os[0]
}

// intentLooks is how many times Stripe was asked for a payment intent,
// one by one or listed.
func (e *domainsEnv) intentLooks() int {
	n := 0
	for _, r := range e.stripe.Requests() {
		if r.Method == "GET" && strings.HasPrefix(r.Path, "/v1/payment_intents") {
			n++
		}
	}
	return n
}

// I1: an answer lost after Stripe charged is looked up, never charged again.
func TestDomainRenewLostChargeAnswerIsLookedUp(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 29*oneDay, "pm_card_visa")
	e.stripe.LoseNextIntent()
	e.sweep()
	if n := len(e.charges()); n != 1 || e.renewals() != 0 {
		t.Fatalf("%d charges, %d renewals after a lost answer", n, e.renewals())
	}
	if o := e.renewOrder(renewName); o.State != domainPendingPayment {
		t.Fatalf("order %+v after a lost answer", o)
	}
	for range 3 {
		e.clock.Advance(domainRenewRetryMost)
		e.sweep()
	}
	if n := len(e.charges()); n != 1 {
		t.Errorf("%d charges, want the lost one only", n)
	}
	if e.intentLooks() == 0 {
		t.Error("the charge was not looked up")
	}
	o := e.renewOrder(renewName)
	if o.State != domainRegistered || o.PaymentIntentID == "" || e.renewals() != 1 {
		t.Errorf("order %+v, %d renewals", o, e.renewals())
	}
	if n := e.count("audit", "action = 'domain_renew_charged' AND detail LIKE ?", "%payment_intent "+o.PaymentIntentID+" amount 1799"); n != 1 {
		t.Errorf("%d domain_renew_charged audit lines", n)
	}
}

// I1: a processing charge is read again by its id until it settles.
func TestDomainRenewProcessingChargeWaits(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 29*oneDay, "pm_card_processing")
	e.sweep()
	o := e.renewOrder(renewName)
	if o.State != domainPendingPayment || o.PaymentIntentID == "" {
		t.Fatalf("order %+v while processing", o)
	}
	e.clock.Advance(domainRenewUnknownAfter + time.Minute)
	e.sweep()
	if n := len(e.charges()); n != 1 {
		t.Fatalf("%d charges while processing", n)
	}
	if len(e.stripeCalls("GET", "/v1/payment_intents/"+o.PaymentIntentID)) == 0 {
		t.Error("the processing charge was not read by its id")
	}
	if !e.problemOpen(domainChargeUnknownKey(o.ID)) {
		t.Error("no Health problem for a charge left processing")
	}
	e.stripe.SetIntentStatus(o.PaymentIntentID, "succeeded")
	e.clock.Advance(domainRenewRetryMost)
	e.sweep()
	if n := len(e.charges()); n != 1 || e.renewals() != 1 {
		t.Errorf("%d charges, %d renewals once settled", n, e.renewals())
	}
	if e.problemOpen(domainChargeUnknownKey(o.ID)) {
		t.Error("the problem stays open once settled")
	}
}

// I2: a charge that went through is refunded when auto-renew was turned
// off meanwhile, and when domain buying was turned off.
func TestDomainRenewPendingChargeResolvedWhenUnwanted(t *testing.T) {
	for _, off := range []string{"auto-renew", "domain buying"} {
		t.Run(off, func(t *testing.T) {
			e := newRegisterEnv(t)
			_, team := e.adminTeam()
			e.renewable(team, renewName, 29*oneDay, "pm_card_visa")
			e.stripe.LoseNextIntent()
			e.sweep()
			id := e.renewOrder(renewName).ID
			if off == "auto-renew" {
				if err := e.store.SetBoughtAutoRenew(team, renewName, false, e.clock.Now().Add(-domainRenewAfterExpiry)); err != nil {
					t.Fatal(err)
				}
			} else {
				e.srv.domains = nil
			}
			e.clock.Advance(domainRenewRetryMost)
			e.sweep()
			e.wantRefunded(id)
			if e.renewals() != 0 || len(e.charges()) != 1 {
				t.Errorf("%d renewals, %d charges", e.renewals(), len(e.charges()))
			}
		})
	}
}

// I3: a renewal clears a lapse, and a name with an order under way is
// not lapsed.
func TestDomainRenewalClearsLapse(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, -oneDay, "pm_card_visa")
	now := e.clock.Now()
	o := domainOrder{ID: "lapse-order", TeamID: team, Kind: domainKindRenew, Domain: renewName, Years: 1, CostCents: 1299, PriceCents: 1799,
		State: domainPendingPayment, CreatedAt: now, UpdatedAt: now}
	if err := e.store.CreateDomainOrder(o); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetBoughtAutoRenew(team, renewName, false, now.Add(-domainRenewAfterExpiry)); err != nil {
		t.Fatal(err)
	}
	if got, err := e.store.LapseBought(now, now.Add(-domainRenewAfterExpiry)); err != nil || len(got) != 0 {
		t.Fatalf("lapsed %+v, %v with an order under way", got, err)
	}
	mark := func() {
		if _, err := e.store.db.Exec(`UPDATE bought_domains SET lapsed_at = ? WHERE name = ?`, ts(now), renewName); err != nil {
			t.Fatal(err)
		}
	}
	mark()
	if _, err := e.store.db.Exec(`UPDATE domain_orders SET state = ? WHERE id = ?`, domainRegistering, o.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.store.RecordRenewal(o, now.AddDate(1, 0, 0), now); err != nil {
		t.Fatal(err)
	}
	if d := e.boughtNow(team, renewName); d.LapsedAt != nil {
		t.Error("still lapsed after a renewal")
	}
	mark()
	if err := e.store.SyncBoughtExpiry(renewName, now.AddDate(2, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if d := e.boughtNow(team, renewName); d.LapsedAt != nil {
		t.Error("still lapsed after the registrar showed it renewed")
	}
}

// I4: the registrar is read before the charge.
func TestDomainRenewCheckedAtRegistrarFirst(t *testing.T) {
	t.Run("renewed elsewhere", func(t *testing.T) {
		e := newRegisterEnv(t)
		_, team := e.adminTeam()
		e.renewable(team, renewName, 29*oneDay, "pm_card_visa")
		later := e.boughtNow(team, renewName).ExpiresAt.AddDate(1, 0, 0)
		e.reg.AddDomain(renewName, later)
		e.sweep()
		if n := len(e.charges()); n != 0 {
			t.Errorf("%d charges for a domain renewed elsewhere", n)
		}
		if d := e.boughtNow(team, renewName); !d.ExpiresAt.Equal(later) {
			t.Errorf("expiry %s, want %s", d.ExpiresAt, later)
		}
	})
	t.Run("not on the account", func(t *testing.T) {
		e := newRegisterEnv(t)
		_, team := e.adminTeam()
		// The team's card comes with another name; renewName is bought
		// here but not on the registrar's account.
		e.renewable(team, "example.net", 400*oneDay, "pm_card_visa")
		e.bought(team, renewName)
		if _, err := e.store.db.Exec(`UPDATE bought_domains SET expires_at = ? WHERE name = ?`, ts(e.clock.Now().Add(29*oneDay)), renewName); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			e.sweep()
			e.clock.Advance(domainRenewRetryMost)
		}
		if n := len(e.charges()); n != 0 {
			t.Errorf("%d charges for a domain the registrar refuses", n)
		}
		if d := e.boughtNow(team, renewName); !d.RenewHalted {
			t.Error("tries not stopped")
		}
		if n := e.count("mail_outbox", "key LIKE ?", "domain-halted:"+renewName+":%"); n != 1 {
			t.Errorf("%d refusal emails, want 1", n)
		}
		if !e.problemOpen(domainRenewKey(renewName)) {
			t.Error("no Health problem")
		}
	})
}

// I5: a hard decline stops until the card changes.
func TestDomainRenewHardDeclineBlocksCard(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	cus := e.renewable(team, renewName, 29*oneDay, "pm_card_lost")
	e.sweep()
	if d := e.boughtNow(team, renewName); d.RenewBlockedCard != "pm_card_lost" {
		t.Fatalf("bought %+v after a lost card", d)
	}
	for range 5 {
		e.clock.Advance(domainRenewDeclineWait)
		e.sweep()
	}
	if n := len(e.charges()); n != 1 {
		t.Errorf("%d charges on a lost card", n)
	}
	e.stripe.SetDefaultCard(cus, "pm_card_visa")
	e.clock.Advance(domainRenewBlockedRecheck)
	e.sweep()
	if n := len(e.charges()); n != 2 || e.renewals() != 1 {
		t.Errorf("%d charges, %d renewals after the card changed", n, e.renewals())
	}
}

// I5: soft declines are tried at most once a day, domainRenewDeclineMost
// times.
func TestDomainRenewSoftDeclinesCapped(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 29*oneDay, "pm_card_declined")
	for i := range 24 * 12 {
		e.sweep()
		if n := len(e.charges()); i == 11 && n != 1 {
			t.Fatalf("%d charges within the first day", n)
		}
		e.clock.Advance(2 * time.Hour)
	}
	if n := len(e.charges()); n != domainRenewDeclineMost {
		t.Errorf("%d charges in 24 days, want %d", n, domainRenewDeclineMost)
	}
	if d := e.boughtNow(team, renewName); d.RenewBlockedCard != "pm_card_declined" {
		t.Errorf("bought %+v after the cap", d)
	}
}

// I6: the admins are told before an automatic charge, once.
func TestDomainRenewNoticeBeforeCharge(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 61*oneDay, "pm_card_visa")
	e.sweep()
	if n := e.notices(renewName); n != 0 {
		t.Errorf("%d notices more than %s ahead", n, domainRenewNoticeLead)
	}
	e.clock.Advance(2 * oneDay)
	e.sweep()
	e.sweep()
	if n := e.notices(renewName); n != 1 || len(e.charges()) != 0 {
		t.Fatalf("%d notices, %d charges 59 days ahead", n, len(e.charges()))
	}
	d := e.boughtNow(team, renewName)
	var body string
	if err := e.store.db.QueryRow(`SELECT body FROM mail_outbox WHERE key LIKE ?`, "%:"+mailKindNotice+":%").Scan(&body); err != nil {
		t.Fatal(err)
	}
	if want := renewName + " renews on " + renewOn(d).Format(domainDateLayout) + " for $17.99"; !strings.Contains(body, want) || !strings.Contains(body, "turn auto-renew off") {
		t.Errorf("notice %q lacks %q", body, want)
	}
	e.clock.Advance(renewOn(d).Sub(e.clock.Now()) + time.Hour)
	e.sweep()
	if n := e.notices(renewName); n != 1 || len(e.charges()) != 1 {
		t.Errorf("%d notices, %d charges on the renewal date", n, len(e.charges()))
	}
}

// Minor: turning auto-renew on keeps a declined card's wait.
func TestDomainAutoRenewOnKeepsDeclineWait(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 29*oneDay, "pm_card_declined")
	e.sweep()
	for _, on := range []bool{false, true} {
		if err := e.store.SetBoughtAutoRenew(team, renewName, on, e.clock.Now().Add(-domainRenewAfterExpiry)); err != nil {
			t.Fatal(err)
		}
	}
	if d := e.boughtNow(team, renewName); d.RenewNextAt == nil {
		t.Error("turning auto-renew on cleared a declined card's wait")
	}
	e.sweep()
	if n := len(e.charges()); n != 1 {
		t.Errorf("%d charges", n)
	}
}

// Minor: the page says a renewal already paid for finishes.
func TestDomainRenewPaidFinishesWhenOff(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 29*oneDay, "pm_card_visa")
	e.reg.FailNext(":renew", http.StatusInternalServerError, `{"message":"Internal Error"}`)
	e.sweep()
	if o := e.renewOrder(renewName); o.State != domainPaid {
		t.Fatalf("order %+v", o)
	}
	b := e.freshAdmin()
	if page := plainText(b.do("GET", "/domains/"+renewName, nil).Body.String()); !strings.Contains(page, domainPaidFinishes) {
		t.Errorf("the page lacks %q: %s", domainPaidFinishes, page)
	}
	res := b.do("POST", "/domains/"+renewName+"/renew", url.Values{"csrf": {b.csrf("/domains/" + renewName)}, "auto_renew": {"off"}})
	if page := plainText(res.Body.String()); !strings.Contains(page, "Auto-renew is off. "+domainPaidFinishes) {
		t.Errorf("turning it off does not say so: %s", page)
	}
}

// Minor: Stripe refusing the request closes the order; nothing is
// charged, so nothing is left unknown.
func TestDomainRenewStripeRefusalCloses(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 29*oneDay, "pm_bad_request")
	e.sweep()
	if o := e.renewOrder(renewName); o.State != domainPaymentFailed {
		t.Errorf("order %+v after a refusal", o)
	}
	if d := e.boughtNow(team, renewName); d.RenewError != renewFailOurs || d.RenewFailures != 1 {
		t.Errorf("bought %+v", d)
	}
}

// Minor: when the price moved, only the term quoted is offered.
func TestDomainPriceMovedShowsChosenTerm(t *testing.T) {
	e := newDomainsEnv(t)
	e.place()
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "10.99"})
	b := e.admin()
	e.reg.SetPrice("example.org", registrartest.Price{Purchase: "12.99"})
	f := buyForm(b.csrf("/domains"), "example.org", 1599, "")
	f.Set("years", "2")
	rec := e.buy(b, f)
	text := plainText(rec.Body.String())
	if rec.Code != http.StatusConflict || !strings.Contains(text, "2 years ($35.98)") || strings.Contains(text, "1 year (") || strings.Contains(text, "3 years (") {
		t.Errorf("price moved: %d %s", rec.Code, text)
	}
}
