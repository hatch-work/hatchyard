package console

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// freshAdmin signs admin() in again on a new browser, after the fake
// clock has moved past its session.
func (e *domainsEnv) freshAdmin() *browser {
	e.t.Helper()
	e.admin()
	b := e.browser("192.0.2.151")
	b.mustSignIn("owner@example.test", "a long test password")
	return b
}

// expiredMails is how many expiry emails were queued for name.
func (e *domainsEnv) expiredMails(name string) int {
	return e.count("mail_outbox", "key LIKE ?", "domain-expired:"+name+":%")
}

func TestDomainCheckoutKeepsCardForRenewals(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	if _, err := e.store.BillingCustomer(team); err == nil {
		t.Fatal("the team has a Stripe customer before buying; the test wants none")
	}
	page := plainText(e.admin().do("GET", "/domains/buy?name="+buyName, nil).Body.String())
	if !strings.Contains(page, domainRenewCardNote) {
		t.Errorf("the buy page lacks the card note: %s", page)
	}
	o, sess := e.startBuy()
	calls := e.stripeCalls("POST", "/v1/checkout/sessions")
	f := calls[len(calls)-1].Form
	if f.Get("payment_intent_data[setup_future_usage]") != "off_session" || f.Get("customer") == "" {
		t.Fatalf("session %v: the card is not saved on a customer", f)
	}
	if rec := e.pay(sess); rec.Code != http.StatusOK {
		t.Fatalf("webhook: %d", rec.Code)
	}
	d := e.boughtNow(team, buyName)
	got := e.orderNow(o.ID)
	if d.RenewCustomer != f.Get("customer") || d.RenewPaymentMethod == "" || got.PaymentMethod != d.RenewPaymentMethod {
		t.Fatalf("bought %+v, order %+v: the card is not kept", d, got)
	}

	// No plan and no default card: the renewal charges the kept card.
	exp := e.clock.Now().Add(10 * oneDay)
	if _, err := e.store.db.Exec(`UPDATE bought_domains SET expires_at = ? WHERE name = ?`, ts(exp), buyName); err != nil {
		t.Fatal(err)
	}
	e.reg.AddDomain(buyName, exp)
	e.sweep()
	charges := e.charges()
	if len(charges) != 1 || charges[0].Get("payment_method") != d.RenewPaymentMethod || charges[0].Get("customer") != d.RenewCustomer {
		t.Fatalf("charges %v, want one on the kept card %s", charges, d.RenewPaymentMethod)
	}
	if e.renewals() != 1 {
		t.Errorf("%d renewals", e.renewals())
	}

	// A default card on Billing comes first.
	e.stripe.SetDefaultCard(d.RenewCustomer, "pm_billing_default")
	_, card, err := e.srv.renewalCard(context.Background(), e.boughtNow(team, buyName))
	if err != nil || card != "pm_billing_default" {
		t.Errorf("card %q, %v: the default card should come first", card, err)
	}
}

func TestDomainLapsesWhenAutoRenewOff(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 2*oneDay, "pm_card_visa")
	if err := e.store.SetBoughtAutoRenew(team, renewName, false, e.clock.Now().Add(-domainRenewAfterExpiry)); err != nil {
		t.Fatal(err)
	}
	exp := e.boughtNow(team, renewName).ExpiresAt
	e.sweep()
	if d := e.boughtNow(team, renewName); d.LapsedAt != nil || e.expiredMails(renewName) != 0 {
		t.Fatal("lapsed before expiry")
	}

	e.clock.Advance(2*oneDay + time.Hour) // the day it expires
	e.sweep()
	e.sweep()
	d := e.boughtNow(team, renewName)
	if d.LapsedAt == nil {
		t.Fatal("not marked expired")
	}
	if n := e.expiredMails(renewName); n != 1 {
		t.Errorf("%d expiry emails, want one", n)
	}
	var subject string
	if err := e.store.db.QueryRow(`SELECT subject FROM mail_outbox WHERE key = ?`, domainExpiredMailKey(renewName, exp, e.adminAcct())).Scan(&subject); err != nil || subject != renewName+" has expired" {
		t.Errorf("subject %q, %v", subject, err)
	}
	if n := len(e.charges()); n != 0 || e.renewals() != 0 {
		t.Errorf("%d charges, %d renewals", n, e.renewals())
	}
	// Kept, its records and app untouched.
	if n := e.count("bought_domains", "name = ?", renewName); n != 1 {
		t.Errorf("%d rows", n)
	}
	before := len(e.reg.Requests())

	// Expired on its page and in the list.
	b := e.freshAdmin()
	page := plainText(b.do("GET", "/domains/"+renewName, nil).Body.String())
	for _, want := range []string{domainExpiredWord, domainExpiredLine(d), "Turn on auto-renew"} {
		if !strings.Contains(page, want) {
			t.Errorf("the domain page lacks %q: %s", want, page)
		}
	}
	if list := plainText(b.do("GET", "/domains", nil).Body.String()); !strings.Contains(list, domainExpiredWord) {
		t.Errorf("the list does not say Expired: %s", list)
	}
	for range 3 {
		e.clock.Advance(oneDay)
		e.sweep()
	}
	if n := len(e.reg.Requests()) - before; n != 0 {
		t.Errorf("%d registrar calls for a lapsed domain", n)
	}
	if n := e.expiredMails(renewName); n != 1 {
		t.Errorf("%d expiry emails after more sweeps", n)
	}

	// Turned back on within the window: renewed.
	b = e.freshAdmin()
	rec := b.do("POST", "/domains/"+renewName+"/renew", url.Values{"csrf": {b.csrf("/domains/" + renewName)}, "auto_renew": {"on"}})
	if rec.Code != http.StatusOK || e.boughtNow(team, renewName).LapsedAt != nil {
		t.Fatalf("turn on: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	e.sweep()
	if e.renewals() != 1 {
		t.Errorf("%d renewals after turning auto-renew back on", e.renewals())
	}
	if d := e.boughtNow(team, renewName); !d.ExpiresAt.Equal(exp.AddDate(1, 0, 0)) || d.LapsedAt != nil {
		t.Errorf("bought %+v", d)
	}
}

func TestDomainLapsesAfterRenewWindow(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 3*oneDay, "pm_card_declined")
	exp := e.boughtNow(team, renewName).ExpiresAt
	e.sweep()
	e.clock.Advance(3*oneDay + time.Hour)
	e.sweep()
	if n := e.expiredMails(renewName); n != 1 {
		t.Errorf("%d expiry emails on the day a failing renewal expired", n)
	}
	if e.boughtNow(team, renewName).LapsedAt != nil {
		t.Fatal("lapsed while still renewable")
	}
	// Still tried within the window.
	e.clock.Advance(domainRenewDeclineWait)
	before := len(e.charges())
	e.sweep()
	if len(e.charges()) == before {
		t.Error("no try within the window")
	}
	// Past it: lapsed, out of the renewal step, the Health problem kept.
	e.clock.Advance(exp.Add(domainRenewAfterExpiry).Sub(e.clock.Now()) + time.Hour)
	e.sweep()
	d := e.boughtNow(team, renewName)
	if d.LapsedAt == nil {
		t.Fatal("not lapsed after the window")
	}
	n := len(e.charges())
	for range 3 {
		e.clock.Advance(domainRenewRetryMost)
		e.sweep()
	}
	if len(e.charges()) != n {
		t.Error("a lapsed domain was charged")
	}
	if !e.problemOpen(domainRenewKey(renewName)) {
		t.Error("the Health problem was cleared silently")
	}
	if n := e.expiredMails(renewName); n != 1 {
		t.Errorf("%d expiry emails", n)
	}
	b := e.freshAdmin()
	page := plainText(b.do("GET", "/domains/"+renewName, nil).Body.String())
	if !strings.Contains(page, "It can no longer be renewed here.") || strings.Contains(page, "auto-renew</button>") {
		t.Errorf("page: %s", page)
	}
	rec := b.do("POST", "/domains/"+renewName+"/renew", url.Values{"csrf": {b.csrf("/domains/" + renewName)}, "auto_renew": {"off"}})
	if rec.Code != http.StatusConflict {
		t.Errorf("toggle on a domain past renewing: %d", rec.Code)
	}
}
