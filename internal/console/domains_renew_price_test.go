package console

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/registrar/registrartest"
)

// The notice quotes the price again and records it.
func TestDomainRenewNoticeRequotesPrice(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 59*oneDay, "pm_card_visa")
	if _, err := e.store.db.Exec(`UPDATE bought_domains SET renew_price_cents = 1500 WHERE name = ?`, renewName); err != nil {
		t.Fatal(err)
	}
	e.sweep()
	var body string
	if err := e.store.db.QueryRow(`SELECT body FROM mail_outbox WHERE key LIKE ?`, "%:"+mailKindNotice+":%").Scan(&body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "for $17.99") {
		t.Errorf("notice %q is not at the price quoted now", body)
	}
	d := e.boughtNow(team, renewName)
	if d.RenewPriceCents != renewCents || d.RenewNoticedFor == nil || !d.RenewNoticedFor.Equal(d.ExpiresAt) {
		t.Errorf("bought %+v after the notice", d)
	}
}

// A renewal never charges more than its notice said, and charges less
// when the price fell.
func TestDomainRenewNeverChargesMoreThanNoticed(t *testing.T) {
	for _, tc := range []struct {
		renewal string
		want    int64
	}{
		{"20.99", renewCents},
		{"9.99", termPriceCents(999, 1)},
	} {
		t.Run(tc.renewal, func(t *testing.T) {
			e := newRegisterEnv(t)
			_, team := e.adminTeam()
			e.renewable(team, renewName, 59*oneDay, "pm_card_visa")
			e.sweep()
			if n := e.notices(renewName); n != 1 {
				t.Fatalf("%d notices", n)
			}
			e.reg.SetPrice(buyName, registrartest.Price{Purchase: "10.99", Renewal: tc.renewal})
			d := e.boughtNow(team, renewName)
			e.clock.Advance(renewOn(d).Sub(e.clock.Now()) + time.Hour)
			e.sweep()
			charges := e.charges()
			if len(charges) != 1 || charges[0].Get("amount") != strconv.FormatInt(tc.want, 10) {
				t.Fatalf("charges %v, want one of %d", charges, tc.want)
			}
			if e.renewals() != 1 {
				t.Errorf("%d renewals", e.renewals())
			}
			absorbed := e.count("audit", "action = 'domain_renew_charged' AND detail LIKE ?", "% absorbed %")
			if raised := tc.want == renewCents; raised != (absorbed == 1) {
				t.Errorf("%d audit lines noting an absorbed difference", absorbed)
			}
		})
	}
}

// A charge recorded by someone else first is not recorded, audited or
// renewed again.
func TestDomainRenewChargedRecordedOnce(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	cus := e.renewable(team, renewName, 29*oneDay, "pm_card_visa")
	e.stripe.LoseNextIntent()
	e.sweep()
	o := e.renewOrder(renewName)
	list, err := e.srv.billing.Stripe.ListPaymentIntents(context.Background(), cus, 0)
	if err != nil || len(list) != 1 {
		t.Fatalf("payment intents %+v, %v", list, err)
	}
	e.srv.renewalCharged(context.Background(), o, &list[0], true)
	e.srv.renewalCharged(context.Background(), o, &list[0], true)
	if n := e.count("audit", "action = 'domain_renew_charged'"); n != 1 {
		t.Errorf("%d domain_renew_charged audit lines", n)
	}
	if e.renewals() != 1 {
		t.Errorf("%d renewals", e.renewals())
	}
}

// After a charged renewal is refused, the team is told it was charged and
// refunded; a refused renewal says so before "we keep trying" once expired.
func TestDomainHaltedWording(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 10*oneDay, "pm_card_visa")
	e.reg.FailNext(":renew", 400, `{"message":"Bad Request","details":"Domain is locked"}`)
	e.sweep()
	page := plainText(e.admin().do("GET", "/domains/"+renewName, nil).Body.String())
	if !strings.Contains(page, "You were charged and refunded.") || strings.Contains(page, "You weren't charged") {
		t.Errorf("the page does not say the charge was refunded: %s", page)
	}
	var body string
	if err := e.store.db.QueryRow(`SELECT body FROM mail_outbox WHERE key LIKE ?`, "domain-halted:%").Scan(&body); err != nil || !strings.Contains(body, "You were charged and refunded.") {
		t.Errorf("refusal email %q, %v", body, err)
	}

	now := e.clock.Now()
	d := boughtDomain{Name: renewName, ExpiresAt: now.Add(-oneDay), AutoRenew: true, RenewFailures: 3, RenewError: renewFailOurs, RenewHalted: true}
	if got := renewalLine(d, now); !strings.Contains(got, "The registrar wouldn't renew it") || !strings.HasPrefix(got, "Expired on ") || !strings.Contains(got, "You weren't charged.") {
		t.Errorf("expired and stopped: %q", got)
	}
}

// A card Stripe no longer has asks for a new payment method.
func TestDomainRenewCardMissingAsksForCard(t *testing.T) {
	e := newRegisterEnv(t)
	_, team := e.adminTeam()
	e.renewable(team, renewName, 29*oneDay, "pm_card_missing")
	e.sweep()
	d := e.boughtNow(team, renewName)
	if d.RenewError != renewFailPayment || d.RenewBlockedCard != "pm_card_missing" {
		t.Errorf("bought %+v", d)
	}
	if page := plainText(e.admin().do("GET", "/domains/"+renewName, nil).Body.String()); !strings.Contains(page, domainRenewPaymentLine(d.ExpiresAt)) {
		t.Errorf("the page does not ask for a payment method: %s", page)
	}
}

// A saved payment intent Stripe does not know is searched for by the
// order's id: closed as no charge only when none is found.
func TestDomainRenewUnknownIntentSearched(t *testing.T) {
	t.Run("none found", func(t *testing.T) {
		e := newRegisterEnv(t)
		_, team := e.adminTeam()
		cus := e.renewable(team, renewName, 29*oneDay, "pm_card_processing")
		e.sweep()
		first := e.renewOrder(renewName)
		e.stripe.ForgetIntent(first.PaymentIntentID)
		e.stripe.SetDefaultCard(cus, "pm_card_visa")
		e.clock.Advance(domainRenewRetryMost)
		e.sweep()
		if o := e.orderNow(first.ID); o.State != domainExpired {
			t.Errorf("first order %+v", o)
		}
		if e.renewals() != 1 {
			t.Errorf("%d renewals after a new order", e.renewals())
		}
	})
	t.Run("found by the order's id", func(t *testing.T) {
		e := newRegisterEnv(t)
		_, team := e.adminTeam()
		e.renewable(team, renewName, 29*oneDay, "pm_card_processing")
		e.sweep()
		o := e.renewOrder(renewName)
		if _, err := e.store.db.Exec(`UPDATE domain_orders SET payment_intent_id = 'pi_unknown' WHERE id = ?`, o.ID); err != nil {
			t.Fatal(err)
		}
		e.stripe.SetIntentStatus(o.PaymentIntentID, "succeeded")
		e.clock.Advance(domainRenewRetryMost)
		e.sweep()
		got := e.orderNow(o.ID)
		if got.State != domainRegistered || got.PaymentIntentID != o.PaymentIntentID || len(e.charges()) != 1 {
			t.Errorf("order %+v, %d charges", got, len(e.charges()))
		}
	})
}
