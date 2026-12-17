package console

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/hatch-work/hatchyard/internal/registrar"
	"github.com/hatch-work/hatchyard/internal/stripe"
)

// Domain terms and renewals. A bought domain with auto-renew on is renewed
// domainRenewLead before it expires, by SweepDomains: the team's card is
// charged first (an off-session PaymentIntent, keyed by the renewal
// order), and only a charge that succeeded is renewed at the registrar.
// Two consoles, or a restart, never renew twice: one open order per name
// (domain_orders_open), a claim with a lease on the charge, a claim on the
// renewal, and the registrar renewing only while the domain still expires
// on the date the order was made against. A renewal that fails is tried
// again with back-off; while it keeps failing, or while auto-renew is off,
// the team's admins are emailed at each of domainExpiryWarnDays, and a
// failing renewal is listed on the admin Health page.

// The caps, timings and thresholds of domain terms and renewals, in one
// place. The buy page's choices are rendered from these.
const (
	// domainYearsMin and domainYearsMax are the terms a domain may be
	// bought for. The registrar may sell fewer years for some endings; a
	// term it does not price is refused at checkout.
	domainYearsMin = 1
	domainYearsMax = 5
	// domainRenewYears is the term of an automatic renewal.
	domainRenewYears = 1
	// domainRenewLead is how long before expiry a domain is renewed.
	domainRenewLead = 30 * 24 * time.Hour
	// domainRenewAfterExpiry is how long after expiry renewing is still
	// tried (most endings' registrar grace period). After that the domain
	// is left to the owner, with its Health problem open.
	domainRenewAfterExpiry = 30 * 24 * time.Hour
	// domainRenewRetryFirst is the wait after a renewal's first failure;
	// each later failure doubles it, up to domainRenewRetryMost.
	domainRenewRetryFirst = time.Hour
	domainRenewRetryMost  = 12 * time.Hour
	// domainRenewWarnAfter is how many failures on our side (the
	// registrar, or Stripe not answering) a renewal makes before the team
	// is emailed. A declined payment is emailed at once.
	domainRenewWarnAfter = 2
	// domainRenewChargeLease is how long a claimed charge is left to the
	// console that claimed it before another may try it again.
	domainRenewChargeLease = 2 * time.Minute
	// domainRenewUnknownAfter is how long a renewal's charge may stay
	// unsettled (processing, or Stripe not answering) before it is raised
	// on the Health page. It is never charged again meanwhile.
	domainRenewUnknownAfter = time.Hour
	// domainChargeLookback is how long before its order a renewal's
	// payment intent is looked for, for clocks that differ.
	domainChargeLookback = 10 * time.Minute
	// domainRenewNoticeLead is how long before a domain's renewal date its
	// team's admins are told it renews, and for how much.
	domainRenewNoticeLead = 30 * 24 * time.Hour
	// domainRenewDeclineWait is the wait after a declined renewal charge:
	// a declined card is tried at most once a day.
	domainRenewDeclineWait = 24 * time.Hour
	// domainRenewDeclineMost is how many declined charges a renewal makes
	// on one card before that card is not charged again until the team's
	// card changes.
	domainRenewDeclineMost = 8
	// domainRenewBlockedRecheck is how often the team's card is read again
	// while the card a renewal charged is blocked.
	domainRenewBlockedRecheck = time.Hour
	// domainRenewBatch is the most domains one renewal step looks at.
	domainRenewBatch = 200
	// domainDateLayout is how a domain's dates are written.
	domainDateLayout = "2 Jan 2006"
)

// domainExpiryWarnDays are the days before expiry at which the team's
// admins are emailed while a domain will not renew on its own.
var domainExpiryWarnDays = []int{30, 14, 7, 1}

// domainHardDeclines are Stripe's decline codes after which a card is not
// charged again for a renewal until the team's card changes: the card is
// gone, refused for good, or not usable. Any other decline is tried again
// after domainRenewDeclineWait, up to domainRenewDeclineMost times.
var domainHardDeclines = map[string]bool{
	"lost_card": true, "stolen_card": true, "pickup_card": true, "do_not_honor": true, "fraudulent": true,
	"invalid_account": true, "card_not_supported": true, "expired_card": true, "incorrect_number": true,
	"invalid_number": true, "restricted_card": true, "security_violation": true, "merchant_blacklist": true,
	"revocation_of_authorization": true, "revocation_of_all_authorizations": true, "stop_payment_order": true,
	"transaction_not_allowed": true, "new_account_information_available": true, "currency_not_supported": true,
	"authentication_required": true, "requires_action": true, stripeCardMissing: true,
}

// refundRenewUnwanted is the refund reason of a renewal charge that went
// through after the renewal was no longer wanted (auto-renew turned off,
// domain buying off, or the domain renewed some other way).
const refundRenewUnwanted = "renewal_not_wanted"

// Why a bought domain's last renewal failed (bought_domains.renew_error).
const (
	renewFailPayment = "payment" // the card was declined, or there is none
	renewFailOurs    = "ours"    // the registrar or Stripe did not answer, or refused
)

// Console problem keys of renewals.
func domainChargeUnknownKey(orderID string) string { return "domain:renewcharge:" + orderID }

// --- terms ---

// termOption is one choice of years on the buy page.
type termOption struct {
	Years    int
	Label    string
	Selected bool
}

// yearsWord is "1 year" or "3 years".
func yearsWord(n int) string { return plural(n, "year", "years") }

// termOptions are the terms a domain may be bought for, each with its
// total at perYear cents a year, selected marking selected.
func termOptions(perYear int64, selected int) []termOption {
	out := make([]termOption, 0, domainYearsMax-domainYearsMin+1)
	for n := domainYearsMin; n <= domainYearsMax; n++ {
		out = append(out, termOption{Years: n, Label: yearsWord(n) + " (" + dollars(int64(n)*perYear) + ")", Selected: n == selected})
	}
	return out
}

// domainYearsInvalid is the refusal of a term outside the caps.
var domainYearsInvalid = fmt.Sprintf("Choose %d to %d years.", domainYearsMin, domainYearsMax)

// parseYears is the term the buy form posted: empty is one year; anything
// that is not a whole number from domainYearsMin to domainYearsMax is
// refused.
func parseYears(raw string) (int, bool) {
	if raw == "" {
		return domainYearsMin, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < domainYearsMin || n > domainYearsMax || n > registrar.MaxYears {
		return 0, false
	}
	return n, true
}

// --- words ---

// renewOn is when d is renewed: domainRenewLead before it expires.
func renewOn(d boughtDomain) time.Time { return d.ExpiresAt.Add(-domainRenewLead) }

// domainRenewPaymentLine is the line of a domain whose renewal payment failed.
func domainRenewPaymentLine(expires time.Time) string {
	return "Expires on " + expires.Format(domainDateLayout) + " — renewal failed, update your payment method."
}

// renewableUntil is the last moment d can still be renewed here.
func renewableUntil(d boughtDomain) time.Time { return d.ExpiresAt.Add(domainRenewAfterExpiry) }

// domainExpiredWord is the status of a lapsed domain.
const domainExpiredWord = "Expired"

// domainExpiredLine is the line of a lapsed domain.
func domainExpiredLine(d boughtDomain) string {
	return d.Name + " expired on " + d.ExpiresAt.Format(domainDateLayout) + ". It stays on your account; its records and app are unchanged."
}

// canToggleRenew is whether d's page offers auto-renew: not once it can
// no longer be renewed.
func canToggleRenew(d boughtDomain, now time.Time) bool {
	return d.LapsedAt == nil || now.Before(renewableUntil(d))
}

// domainHaltedLine is the line at now of d, whose renewal the registrar
// refused, so that automatic tries stopped.
func domainHaltedLine(d boughtDomain, now time.Time) string {
	when := "Expires on "
	if !now.Before(d.ExpiresAt) {
		when = "Expired on "
	}
	return when + d.ExpiresAt.Format(domainDateLayout) + ". The registrar wouldn't renew it, so we stopped trying. " + haltedCharge(d) +
		" We're looking into it; turn auto-renew off and on again to try again."
}

// haltedCharge says what d's team paid for a renewal the registrar refused.
func haltedCharge(d boughtDomain) string {
	if d.RenewRefunded {
		return "You were charged and refunded."
	}
	return "You weren't charged."
}

// domainPaidFinishes is said of a domain whose renewal is paid for and
// still under way.
const domainPaidFinishes = "The renewal already paid for will finish."

// renewalLine is d's renewal in words at now, for its page.
func renewalLine(d boughtDomain, now time.Time) string {
	exp := d.ExpiresAt.Format(domainDateLayout)
	failing := d.AutoRenew && d.RenewFailures > 0
	switch {
	case d.LapsedAt != nil && !now.Before(renewableUntil(d)):
		return "Expired on " + exp + ". It can no longer be renewed here."
	case d.LapsedAt != nil:
		return "Expired on " + exp + ". Auto-renew is off. Turn it on by " + renewableUntil(d).Format(domainDateLayout) + " to renew it."
	case d.AutoRenew && d.RenewHalted:
		return domainHaltedLine(d, now)
	case !now.Before(d.ExpiresAt) && failing && d.RenewError == renewFailPayment:
		return "Expired on " + exp + " — renewal failed, update your payment method."
	case !now.Before(d.ExpiresAt) && failing:
		return "Expired on " + exp + ". We couldn't renew it yet and keep trying. You aren't charged unless it renews."
	case !now.Before(d.ExpiresAt) && d.AutoRenew:
		return "Expired on " + exp + ". We're renewing it now."
	case !now.Before(d.ExpiresAt):
		return "Expired on " + exp + ". Auto-renew is off."
	case !d.AutoRenew:
		return "Expires on " + exp + ". Auto-renew is off, so it won't renew."
	case failing && d.RenewError == renewFailPayment:
		return domainRenewPaymentLine(d.ExpiresAt)
	case failing:
		return "Expires on " + exp + " — we couldn't renew it yet and keep trying. You aren't charged unless it renews."
	case now.Before(renewOn(d)) && d.RenewPriceCents > 0:
		return "Renews on " + renewOn(d).Format(domainDateLayout) + " for " + dollars(d.RenewPriceCents) + "."
	case now.Before(renewOn(d)):
		return "Renews on " + renewOn(d).Format(domainDateLayout) + "."
	}
	return "Renewing now. Registered until " + exp + "."
}

// The emails of a domain that will not renew on its own.
const (
	domainOffSubject     = "%s expires in %s"
	domainOffBody        = "%s expires on %s. Auto-renew is off, so it won't renew, and it stops working after that date. To keep it, turn auto-renew on: %s/domains/%s"
	domainPaymentSubject = "We couldn't renew %s"
	domainPaymentBody    = "%s expires on %s. We tried to renew it, but the payment didn't go through. Update your payment method at %s/billing and we try again on our own. If it isn't renewed by then, %s stops working."
	domainOursSubject    = "%s isn't renewed yet"
	domainOursBody       = "%s expires on %s. We couldn't renew it yet because of a problem on our side, and we keep trying. You aren't charged unless it renews, and nothing is needed from you. We email again if it still isn't renewed."
	domainHaltedSubject  = "We couldn't renew %s"
	domainHaltedBody     = "%s expires on %s. The registrar wouldn't renew it, so we stopped trying on our own. %s We're looking into it. To try again, turn auto-renew off and on again: %s/domains/%s"
	domainNoticeSubject  = "%s renews on %s"
	domainNoticeBody     = "%s renews on %s for %s, charged to your team's billing card, or the card it was bought with if there's none. To stop it, turn auto-renew off on the domain's page: %s/domains/%s"
)

// The kinds of email about a domain's renewal, in their outbox keys.
const (
	mailKindNotice  = "notice"  // it renews on its own soon
	mailKindOff     = "off"     // auto-renew is off
	mailKindPayment = "payment" // the payment failed
	mailKindOurs    = "ours"    // it failed on our side
	mailKindHalted  = "halted"  // the registrar refused; tries stopped
)

// domainExpiryMailKey is the outbox key of one notice or warning: one per
// domain, expiry date, kind, threshold (0 for a notice) and admin, so each
// is sent once per term.
func domainExpiryMailKey(name string, expires time.Time, kind string, days int, accountID int64) string {
	return "domain-expiry:" + name + ":" + expires.UTC().Format(time.DateOnly) + ":" + kind + ":" + strconv.Itoa(days) + ":" + strconv.FormatInt(accountID, 10)
}

// domainHaltedMailKey is the outbox key of the email that the registrar
// refused name's renewal of the term ending expires, to one admin.
func domainHaltedMailKey(name string, expires time.Time, accountID int64) string {
	return "domain-halted:" + name + ":" + expires.UTC().Format(time.DateOnly) + ":" + strconv.FormatInt(accountID, 10)
}

// warnThreshold is the threshold of domainExpiryWarnDays that a domain
// expiring at expires is within at now: the smallest of them not less
// than the days left. 0 when none is (more than the largest left, or
// expired).
func warnThreshold(expires, now time.Time) int {
	left := expires.Sub(now)
	if left <= 0 {
		return 0
	}
	days := int((left + 24*time.Hour - 1) / (24 * time.Hour))
	best := 0
	for _, t := range domainExpiryWarnDays {
		if days <= t && (best == 0 || t < best) {
			best = t
		}
	}
	return best
}

// domainRenewRetryAfter is the wait after a renewal's failures-th failure:
// domainRenewRetryFirst × 2^(failures−1), at most domainRenewRetryMost.
func domainRenewRetryAfter(failures int) time.Duration {
	d := domainRenewRetryFirst
	for i := 1; i < failures; i++ {
		d *= 2
		if d >= domainRenewRetryMost {
			return domainRenewRetryMost
		}
	}
	return d
}

// --- the sweep steps ---

// sweepDomainRenewals is SweepDomains' step f: each bought domain within
// domainRenewLead of its expiry (or expired less than
// domainRenewAfterExpiry ago) with auto-renew on, automatic tries not
// stopped, and not waiting out a failure's back-off, is renewed or its
// renewal moved on, after its renewal notice; then its notices and
// warnings are sent and its Health problem opened or cleared. Domains
// within domainRenewNoticeLead of their renewal date only get the notice.
func (s *Server) sweepDomainRenewals(ctx context.Context, now time.Time) error {
	due, err := s.store.BoughtExpiringBetween(now.Add(-domainRenewAfterExpiry), now.Add(domainRenewLead+domainRenewNoticeLead), domainRenewBatch)
	if err != nil {
		return err
	}
	for _, d := range due {
		if ctx.Err() != nil {
			return nil
		}
		if d.AutoRenew && !d.RenewHalted && !now.Before(renewOn(d)) && (d.RenewNextAt == nil || !now.Before(*d.RenewNextAt)) {
			func() {
				sctx, cancel := context.WithTimeout(ctx, domainSweepBound)
				defer cancel()
				s.renewDomain(sctx, d)
			}()
			cur, err := s.store.BoughtDomain(d.TeamID, d.Name)
			if err != nil {
				s.log.ErrorContext(ctx, "domains: a domain could not be read after its renewal try", "domain", d.Name, "err", err)
				continue
			}
			d = cur
		}
		s.domainRenewNotices(ctx, d, s.now())
	}
	return nil
}

// sweepPendingRenewals is SweepDomains' step that moves on each renewal
// order waiting for its charge, whatever auto-renew and domain buying are
// set to: a charge that may have gone through is never dropped. It runs
// with domain buying off too, when such an order is closed (or its
// payment refunded) instead of charged.
func (s *Server) sweepPendingRenewals(ctx context.Context, now time.Time) error {
	orders, err := s.store.PendingRenewals(domainRenewBatch)
	if err != nil {
		return err
	}
	for _, o := range orders {
		if ctx.Err() != nil {
			return nil
		}
		func() {
			sctx, cancel := context.WithTimeout(ctx, domainSweepBound)
			defer cancel()
			s.chargeRenewal(sctx, o)
		}()
	}
	return nil
}

// renewDomain moves d's open renewal on, or starts one after its notice.
// A renewal waiting for its charge is left to sweepPendingRenewals.
func (s *Server) renewDomain(ctx context.Context, d boughtDomain) {
	o, err := s.store.OpenRenewal(d.Name)
	switch {
	case err == nil:
		if o.State == domainPaid {
			s.advanceDomainOrder(ctx, o.ID)
		}
		// Renewing: its claim holds it, and sweepRegisteringDomains puts a
		// stuck one back.
		return
	case !errors.Is(err, ErrNotFound):
		s.log.ErrorContext(ctx, "domains: a domain's renewal could not be read; the next sweep tries again", "domain", d.Name, "err", err)
		return
	}
	d = s.mailRenewNotice(ctx, d, s.now())
	s.startRenewal(ctx, d)
}

// startRenewal quotes d's renewal, makes its order with the team's card
// and charges it. A failure before the order is made counts against d. A
// card blocked after declines is not charged until the team's card
// changes, and is checked again every domainRenewBlockedRecheck.
func (s *Server) startRenewal(ctx context.Context, d boughtDomain) {
	p, err := s.domains.Registrar.Pricing(ctx, d.Name, domainRenewYears)
	if err == nil && (p.Premium || !p.Renewal.OK() || p.Renewal.Cents <= 0) {
		err = fmt.Errorf("the registrar has no renewal price for %s", d.Name)
	}
	if err != nil {
		s.renewFailed(ctx, d.Name, d.TeamID, renewFailOurs, "the registrar did not price the renewal: "+capLen(errText(err), 200))
		return
	}
	customer, card, err := s.renewalCard(ctx, d)
	if err != nil {
		s.renewFailed(ctx, d.Name, d.TeamID, renewFailOurs, "the team's card could not be read from Stripe: "+capLen(errText(err), 200))
		return
	}
	if card == "" {
		s.renewFailed(ctx, d.Name, d.TeamID, renewFailPayment, "the team has no card on file")
		return
	}
	if d.RenewBlockedCard != "" {
		if card == d.RenewBlockedCard {
			if err := s.store.HoldBoughtRenew(d.Name, s.now().Add(domainRenewBlockedRecheck)); err != nil {
				s.log.ErrorContext(ctx, "domains: a renewal waiting for a new card could not be held", "domain", d.Name, "err", err)
			}
			return
		}
		if err := s.store.ClearRenewBlock(d.Name); err != nil {
			s.log.ErrorContext(ctx, "domains: a new card could not be recorded for a renewal", "domain", d.Name, "err", err)
			return
		}
		s.log.InfoContext(ctx, "domains: the team's card changed; renewing is tried again", "domain", d.Name)
	}
	id, err := newRowID()
	if err != nil {
		panic(err)
	}
	now := s.now()
	from := d.ExpiresAt
	// The amount is fixed here, on the order, and every try charges it
	// under the order's one idempotency key.
	quoted := int64(domainRenewYears) * termPriceCents(p.Renewal.Cents, domainRenewYears)
	price := chargedPrice(d, quoted)
	if price < quoted {
		s.log.WarnContext(ctx, "domains: the renewal price rose after the team was told it; the difference is absorbed",
			"domain", d.Name, "noticed_cents", price, "quoted_cents", quoted)
	}
	o := domainOrder{ID: id, TeamID: d.TeamID, Kind: domainKindRenew, Domain: d.Name, Years: domainRenewYears,
		CostCents: p.Renewal.Cents, PriceCents: price, RenewPriceCents: quoted,
		State: domainPendingPayment, RenewFrom: &from, Customer: customer, PaymentMethod: card, CreatedAt: now, UpdatedAt: now}
	switch err := s.store.CreateDomainOrder(o); {
	case errors.Is(err, ErrDomainBusy):
		// Another console started it first.
		return
	case err != nil:
		s.log.ErrorContext(ctx, "domains: a renewal order could not be made; the next sweep tries again", "domain", d.Name, "err", err)
		return
	}
	s.chargeRenewal(ctx, o)
}

// chargedPrice is what a renewal of d quoted at quoted cents charges: never
// more than the price its notice gave (the difference is absorbed), and
// the lower price when it fell.
func chargedPrice(d boughtDomain, quoted int64) int64 {
	if noticed(d) {
		return min(quoted, int64(domainRenewYears)*d.RenewPriceCents)
	}
	return quoted
}

// renewalCard is the Stripe customer and card a renewal of d charges: the
// plan's card, else the team customer's default card, else the card d was
// bought with. "" for the card when there is none; an error when Stripe
// did not answer.
func (s *Server) renewalCard(ctx context.Context, d boughtDomain) (customer, card string, err error) {
	teamID := d.TeamID
	bought := func() (string, string, error) { return d.RenewCustomer, d.RenewPaymentMethod, nil }
	customer, err = s.store.BillingCustomer(teamID)
	if errors.Is(err, ErrNotFound) {
		return bought()
	}
	if err != nil {
		return "", "", err
	}
	row, err := s.store.Subscription(teamID)
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return "", "", err
	case row.Status != subCanceled:
		sub, err := s.billing.Stripe.GetSubscription(ctx, row.SubscriptionID)
		if err != nil {
			return "", "", err
		}
		if sub.DefaultPaymentMethod.ID != "" {
			return customer, sub.DefaultPaymentMethod.ID, nil
		}
	}
	c, err := s.billing.Stripe.GetCustomer(ctx, customer)
	if err != nil {
		return "", "", err
	}
	if id := c.InvoiceSettings.DefaultPaymentMethod.ID; id != "" {
		return customer, id, nil
	}
	return bought()
}

// keepDomainCard records, once the purchase order o is registered, the
// customer and card that paid it (saved on the customer at checkout), on
// its bought domain for the renewals. It is best effort: without it,
// renewals charge the team's plan card or default card.
func (s *Server) keepDomainCard(ctx context.Context, o domainOrder) {
	if o.PaymentIntentID == "" {
		return
	}
	got, err := s.billing.Stripe.GetPaymentIntent(ctx, o.PaymentIntentID)
	if err == nil && got.PaymentMethod != "" && got.Customer != "" {
		err = s.store.SetOrderCard(o.ID, string(got.Customer), string(got.PaymentMethod))
	}
	if err != nil {
		s.log.WarnContext(ctx, "domains: the card a domain was bought with could not be kept for its renewals", "order_id", o.ID, "err", errText(err))
	}
}

// --- the charge ---

// chargeOutcome is what became of a renewal's charge at Stripe.
type chargeOutcome int

const (
	chargeNone    chargeOutcome = iota // no payment was made
	chargePaid                         // it succeeded
	chargePending                      // Stripe is still processing it
	chargeFailed                       // it was declined, or needs the card holder
	chargeUnknown                      // Stripe did not answer
)

// outcomeOf is the outcome of the payment intent pi.
func outcomeOf(pi *stripe.PaymentIntent) chargeOutcome {
	switch pi.Status {
	case "succeeded":
		return chargePaid
	case "processing", "requires_capture":
		return chargePending
	}
	return chargeFailed
}

// declineOf is why the payment intent pi was not paid: its decline code,
// else its error code, else its status.
func declineOf(pi *stripe.PaymentIntent) string {
	if e := pi.LastPaymentError; e != nil {
		return cmp.Or(e.DeclineCode, e.Code, pi.Status)
	}
	return pi.Status
}

// chargeRenewal moves the renewal order o, waiting for its charge, on by
// one step under a claim with a lease, so only one console acts on it at
// a time. A charge tried before is first looked up at Stripe, by the
// payment intent's id, or else by the order's id in its metadata: Stripe
// replays an idempotent request's first answer, so the outcome is read,
// never asked for again. A charge that went through is renewed, or
// refunded when the renewal is no longer wanted; one Stripe has not
// settled or not answered keeps the order open, with a Health problem
// after domainRenewUnknownAfter, and nothing is charged again until it is
// known. Only when no charge was made is the order closed (renewal no
// longer wanted) or the card charged, after the registrar confirms the
// domain can be renewed.
func (s *Server) chargeRenewal(ctx context.Context, o domainOrder) {
	now := s.now()
	if o.NextTryAt != nil && now.Before(*o.NextTryAt) {
		return
	}
	won, err := s.store.ClaimRenewalCharge(o.ID, o.Attempts, now.Add(domainRenewChargeLease), now)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: a renewal's charge could not be claimed; the next sweep tries again", "order_id", o.ID, "err", err)
		return
	}
	if !won {
		return
	}
	tried := o.Attempts > 0
	o.Attempts++
	d, err := s.store.BoughtDomain(o.TeamID, o.Domain)
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(ctx, "domains: a renewal's domain could not be read; the next sweep tries again", "order_id", o.ID, "err", err)
		return
	}
	found := err == nil
	wanted := found && s.renewalWanted(o, d, now)
	if tried {
		pi, out, err := s.lookUpCharge(ctx, o)
		switch out {
		case chargePaid:
			s.renewalCharged(ctx, o, pi, wanted)
			return
		case chargePending, chargeUnknown:
			s.chargeUnsettled(ctx, o, out, err)
			return
		case chargeFailed:
			s.renewalDeclined(ctx, o, d, found, declineOf(pi))
			return
		}
		if o.PaymentIntentID != "" {
			// Stripe knows neither its payment intent nor one with the
			// order's id: no charge. The order's key may still replay its
			// first answer, so it is closed, and the next sweep makes a
			// new one.
			s.closeUncharged(ctx, o)
			return
		}
		// No charge was made: close the order, or charge it now.
	}
	if !wanted {
		if _, err := s.store.ExpireDomainOrder(o.ID, s.now()); err != nil {
			s.log.ErrorContext(ctx, "domains: a renewal no longer wanted could not be closed", "order_id", o.ID, "err", err)
			return
		}
		s.clearProblem(ctx, domainChargeUnknownKey(o.ID))
		return
	}
	if !s.renewableAtRegistrar(ctx, o, d) {
		return
	}
	pi, err := s.billing.Stripe.CreatePaymentIntent(ctx, stripe.PaymentIntentParams{
		Amount: o.PriceCents, Currency: "usd", Customer: o.Customer, PaymentMethod: o.PaymentMethod,
		OffSession: true, Confirm: true, Description: "Renewal of " + o.Domain + " for " + yearsWord(o.Years),
		Metadata: map[string]string{"domain_order_id": o.ID, "team_id": strconv.FormatInt(o.TeamID, 10)},
	}, "renew:"+o.ID)
	var se *stripe.Error
	errors.As(err, &se)
	switch {
	case err == nil:
		s.keepRenewalIntent(ctx, o, pi.ID)
		o.PaymentIntentID = pi.ID
		switch outcomeOf(pi) {
		case chargePaid:
			s.renewalCharged(ctx, o, pi, true)
		case chargePending:
			s.chargeUnsettled(ctx, o, chargePending, nil)
		default:
			s.renewalDeclined(ctx, o, d, true, declineOf(pi))
		}
	case chargeDeclined(se):
		s.keepRenewalIntent(ctx, o, se.PaymentIntentID)
		s.renewalDeclined(ctx, o, d, true, cmp.Or(se.DeclineCode, se.Code, "declined"))
	case cardMissing(se):
		// The card (or its customer) is gone from Stripe: the team needs
		// a new payment method, and this card is not tried again.
		s.renewalDeclined(ctx, o, d, true, stripeCardMissing)
	case chargeRefused(se):
		// Stripe refused the request itself: nothing was charged.
		if _, ferr := s.store.FailRenewalCharge(o.ID, capLen("Stripe refused the charge: "+errText(err), 300), s.now()); ferr != nil {
			s.log.ErrorContext(ctx, "domains: a refused renewal charge could not be closed", "order_id", o.ID, "err", ferr)
			return
		}
		s.log.WarnContext(ctx, "domains: Stripe refused a renewal's charge", "order_id", o.ID, "err", errText(err))
		s.clearProblem(ctx, domainChargeUnknownKey(o.ID))
		s.renewFailed(ctx, o.Domain, o.TeamID, renewFailOurs, "Stripe refused the charge: "+capLen(errText(err), 200))
	default:
		s.chargeUnsettled(ctx, o, chargeUnknown, err)
	}
}

// renewalWanted is whether the renewal order o of d should still be
// charged at now: domain buying is on, auto-renew is on and not stopped,
// d still expires on the order's date, and can still be renewed.
func (s *Server) renewalWanted(o domainOrder, d boughtDomain, now time.Time) bool {
	return s.domainsOn() && d.AutoRenew && !d.RenewHalted && o.RenewFrom != nil &&
		d.ExpiresAt.Equal(*o.RenewFrom) && now.Before(renewableUntil(d))
}

// lookUpCharge reads what became of the renewal order o's earlier charge:
// by its payment intent's id when known, else by listing its customer's
// payment intents since the order was made and matching domain_order_id.
// A payment intent found that way is recorded on the order.
func (s *Server) lookUpCharge(ctx context.Context, o domainOrder) (*stripe.PaymentIntent, chargeOutcome, error) {
	if o.PaymentIntentID != "" {
		pi, err := s.billing.Stripe.GetPaymentIntent(ctx, o.PaymentIntentID)
		var se *stripe.Error
		if err == nil {
			return pi, outcomeOf(pi), nil
		}
		if !errors.As(err, &se) || se.HTTPStatus != http.StatusNotFound {
			return nil, chargeUnknown, err
		}
		// Stripe does not know that id: it counts as no charge only if
		// the search by the order's id finds none either.
		s.log.WarnContext(ctx, "domains: Stripe does not know a renewal's payment intent; it is searched for", "order_id", o.ID, "payment_intent", o.PaymentIntentID)
	}
	if o.Customer == "" {
		return nil, chargeNone, nil
	}
	list, err := s.billing.Stripe.ListPaymentIntents(ctx, o.Customer, o.CreatedAt.Add(-domainChargeLookback).Unix())
	if err != nil {
		return nil, chargeUnknown, err
	}
	for i := range list {
		if list[i].Metadata["domain_order_id"] == o.ID {
			if o.PaymentIntentID != list[i].ID {
				if err := s.store.ReplaceRenewalIntent(o.ID, list[i].ID); err != nil {
					s.log.ErrorContext(ctx, "domains: a renewal's payment intent could not be recorded; it is looked up again", "order_id", o.ID, "err", err)
				}
			}
			return &list[i], outcomeOf(&list[i]), nil
		}
	}
	return nil, chargeNone, nil
}

// keepRenewalIntent records the payment intent id made for o.
func (s *Server) keepRenewalIntent(ctx context.Context, o domainOrder, id string) {
	if id == "" {
		return
	}
	if err := s.store.SetRenewalIntent(o.ID, id); err != nil {
		s.log.ErrorContext(ctx, "domains: a renewal's payment intent could not be recorded; it is looked up again", "order_id", o.ID, "err", err)
	}
}

// renewalCharged records the renewal order o as paid by pi, and renews
// it; or, when the renewal is no longer wanted, refunds the payment.
func (s *Server) renewalCharged(ctx context.Context, o domainOrder, pi *stripe.PaymentIntent, wanted bool) {
	marked, err := s.store.MarkRenewalPaid(o.ID, pi.ID, s.now())
	if err != nil {
		// The next try reads the same charge and records it then.
		s.log.ErrorContext(ctx, "domains: a renewal's charge succeeded but could not be recorded; the next sweep records it", "order_id", o.ID, "err", err)
		return
	}
	if !marked {
		// Another console recorded it first and moves it on.
		return
	}
	s.clearProblem(ctx, domainChargeUnknownKey(o.ID))
	s.log.InfoContext(ctx, "domains: a renewal was charged", "order_id", o.ID, "team_id", o.TeamID)
	detail := "order " + o.ID + " domain " + o.Domain + " payment_intent " + pi.ID + " amount " + strconv.FormatInt(pi.Amount, 10)
	if gap := o.RenewPriceCents - o.PriceCents; gap > 0 {
		detail += " absorbed " + strconv.FormatInt(gap, 10)
	}
	s.audit(o.AccountID, "domain_renew_charged", detail)
	o.State, o.PaymentIntentID = domainPaid, pi.ID
	if !wanted {
		s.log.InfoContext(ctx, "domains: a renewal charged after it was no longer wanted is refunded", "order_id", o.ID)
		s.refundFor(ctx, o, refundRenewUnwanted)
		return
	}
	s.advanceDomainOrder(ctx, o.ID)
}

// chargeUnsettled keeps the renewal order o open while its charge is
// processing (out chargePending) or Stripe did not answer (chargeUnknown,
// with err): it is looked up again after the back-off, never charged
// again. Past domainRenewUnknownAfter it is raised on the Health page.
func (s *Server) chargeUnsettled(ctx context.Context, o domainOrder, out chargeOutcome, err error) {
	now := s.now()
	if herr := s.store.HoldRenewal(o.ID, now.Add(domainRenewRetryAfter(o.Attempts))); herr != nil {
		s.log.ErrorContext(ctx, "domains: an unsettled renewal charge could not be held", "order_id", o.ID, "err", herr)
	}
	state := "is still processing at Stripe"
	if out == chargeUnknown {
		state = "could not be read from Stripe (" + capLen(errText(err), 200) + ")"
	}
	s.log.WarnContext(ctx, "domains: a renewal's charge is not settled; it is looked up again", "order_id", o.ID, "state", state)
	if now.Sub(o.CreatedAt) < domainRenewUnknownAfter {
		return
	}
	s.raiseProblem(ctx, domainChargeUnknownKey(o.ID), problemDomainRenewChargeUnknown, o.TeamID,
		fmt.Sprintf("The renewal charge of %s (domain order %s, payment intent %s) %s. The console looks it up again on its own and does not charge again until it is known; find it in the Stripe dashboard by domain_order_id %s if it stays.",
			o.Domain, o.ID, cmp.Or(o.PaymentIntentID, "not known yet"), state, o.ID))
}

// renewalDeclined closes the renewal order o whose charge was declined
// with code, and counts the decline against its domain d (when found): a
// hard decline, or the domainRenewDeclineMost-th, blocks the card until
// the team's card changes; another is tried again after
// domainRenewDeclineWait.
func (s *Server) renewalDeclined(ctx context.Context, o domainOrder, d boughtDomain, found bool, code string) {
	now := s.now()
	if _, err := s.store.FailRenewalCharge(o.ID, capLen("the payment did not go through: "+code, 300), now); err != nil {
		s.log.ErrorContext(ctx, "domains: a declined renewal could not be closed", "order_id", o.ID, "err", err)
		return
	}
	s.clearProblem(ctx, domainChargeUnknownKey(o.ID))
	s.log.InfoContext(ctx, "domains: a renewal's payment was declined", "order_id", o.ID, "team_id", o.TeamID, "decline_code", code)
	if !found {
		return
	}
	block := domainHardDeclines[code] || d.RenewDeclines+1 >= domainRenewDeclineMost
	next := now.Add(domainRenewDeclineWait)
	if block {
		next = now.Add(domainRenewBlockedRecheck)
	}
	if err := s.store.NoteRenewDecline(d.Name, o.PaymentMethod, block, next); err != nil {
		s.log.ErrorContext(ctx, "domains: a declined renewal could not be recorded", "domain", d.Name, "err", err)
		return
	}
	cur, err := s.store.BoughtDomain(d.TeamID, d.Name)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: a declined renewal's domain could not be read", "domain", d.Name, "err", err)
		return
	}
	detail := "the payment did not go through (" + code + ")"
	if block {
		detail += "; the card is not charged again until the team's card changes"
	}
	s.raiseRenewProblem(ctx, cur, detail, now)
}

// chargeDeclined is whether se is Stripe declining the charge itself.
func chargeDeclined(se *stripe.Error) bool {
	return se != nil && se.Type != "idempotency_error" && (se.Type == "card_error" || se.HTTPStatus == http.StatusPaymentRequired)
}

// stripeCardMissing is the decline code a renewal records when Stripe no
// longer has the card or customer it charges; it blocks that card.
const stripeCardMissing = "resource_missing"

// cardMissing is whether se is Stripe not finding the card or customer a
// renewal charges.
func cardMissing(se *stripe.Error) bool {
	return se != nil && se.HTTPStatus == http.StatusBadRequest && se.Code == stripeCardMissing &&
		(se.Param == "payment_method" || se.Param == "customer" || se.Param == "")
}

// chargeRefused is whether se is Stripe refusing the console's request
// (a 4xx that is not a decline): nothing was charged. A conflict, a rate
// limit or an idempotency error leaves the outcome unknown.
func chargeRefused(se *stripe.Error) bool {
	if se == nil || se.Type == "idempotency_error" {
		return false
	}
	switch se.HTTPStatus {
	case http.StatusConflict, http.StatusTooManyRequests:
		return false
	}
	return se.HTTPStatus >= 400 && se.HTTPStatus < 500
}

// renewableAtRegistrar reads o's domain d at the registrar before its
// card is charged, and reports whether it can be renewed: it is on the
// account and expires on the order's date. Otherwise the order is closed
// uncharged: a domain renewed some other way is recorded as such; one the
// registrar refuses stops automatic tries; one it did not answer for is
// tried again after the back-off.
func (s *Server) renewableAtRegistrar(ctx context.Context, o domainOrder, d boughtDomain) bool {
	got, err := s.domains.Registrar.Get(ctx, o.Domain)
	var problem string
	switch {
	case err != nil && registrar.CodeOf(err) == "":
		s.closeUncharged(ctx, o)
		s.renewFailed(ctx, d.Name, d.TeamID, renewFailOurs, "the registrar did not answer before the charge: "+capLen(errText(err), 200))
		return false
	case err != nil:
		problem = "the registrar refused to read it (" + capLen(errText(err), 200) + ")"
	case got.Expires.After(o.RenewFrom.Add(24 * time.Hour)):
		s.closeUncharged(ctx, o)
		s.syncExpiry(ctx, o)
		return false
	case got.Expires.Before(o.RenewFrom.Add(-24 * time.Hour)):
		problem = "the registrar says it expires on " + got.Expires.UTC().Format(time.DateOnly) + ", not " + o.RenewFrom.UTC().Format(time.DateOnly)
	default:
		return true
	}
	s.closeUncharged(ctx, o)
	s.haltRenewals(ctx, d, problem+"; nothing was charged", false)
	return false
}

// closeUncharged closes the renewal order o, waiting for a charge that
// was never made.
func (s *Server) closeUncharged(ctx context.Context, o domainOrder) {
	if _, err := s.store.ExpireDomainOrder(o.ID, s.now()); err != nil {
		s.log.ErrorContext(ctx, "domains: an uncharged renewal could not be closed", "order_id", o.ID, "err", err)
	}
	s.clearProblem(ctx, domainChargeUnknownKey(o.ID))
}

// haltRenewals stops automatic renewal tries of d after the registrar
// refused one: its failure is counted, its Health problem stays open, and
// its team's admins are emailed once. An admin turning auto-renew off and
// on again starts the tries again.
func (s *Server) haltRenewals(ctx context.Context, d boughtDomain, detail string, refunded bool) {
	first, err := s.store.HaltRenewals(d.Name, refunded)
	d.RenewHalted, d.RenewRefunded = true, refunded
	if err != nil {
		s.log.ErrorContext(ctx, "domains: a refused renewal could not stop the tries", "domain", d.Name, "err", err)
	}
	s.renewFailed(ctx, d.Name, d.TeamID, renewFailOurs, "the registrar refused the renewal: "+detail+"; automatic tries stopped")
	if !first {
		return
	}
	s.log.WarnContext(ctx, "domains: the registrar refused a renewal; automatic tries stopped", "domain", d.Name, "detail", detail)
	exp := d.ExpiresAt.Format(domainDateLayout)
	s.mailTeamAdmins(ctx, d.TeamID, d.Name, func(acct int64) string { return domainHaltedMailKey(d.Name, d.ExpiresAt, acct) },
		fmt.Sprintf(domainHaltedSubject, d.Name), fmt.Sprintf(domainHaltedBody, d.Name, exp, haltedCharge(d), s.publicURL, d.Name))
}

// --- the renewal at the registrar ---

// renewPaid renews the paid renewal order o at the registrar, under its
// claim. The registrar renews only while the domain still expires on the
// date the order was made against, so a retry never renews twice.
func (s *Server) renewPaid(ctx context.Context, o domainOrder) {
	now := s.now()
	won, err := s.store.ClaimDomainRegister(o.ID, o.Attempts, now)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: a renewal could not be claimed; the sweep tries again", "order_id", o.ID, "err", err)
		return
	}
	if !won {
		return
	}
	o.State, o.Attempts = domainRegistering, o.Attempts+1
	if o.RenewFrom == nil {
		s.log.ErrorContext(ctx, "domains: a renewal has no expiry date to renew from, so it is refunded", "order_id", o.ID)
		s.renewRefund(ctx, o, "no expiry date on the order")
		return
	}
	d, err := s.domains.Registrar.Renew(ctx, registrar.Renewal{Domain: o.Domain, Years: o.Years, MaxCents: o.CostCents,
		Expires: *o.RenewFrom, Key: o.ID})
	switch code := registrar.CodeOf(err); {
	case err == nil:
		s.recordRenewal(ctx, o, d)
	case code == registrar.CodeOvercharged:
		s.raiseProblem(ctx, domainOverKey(o.ID), problemDomainOvercharged, o.TeamID,
			fmt.Sprintf("The registrar charged %s to renew %s (domain order %s), more than the %d cents allowed. The domain is renewed; settle the difference with the registrar.",
				d.Paid.Raw, o.Domain, o.ID, o.CostCents))
		s.recordRenewal(ctx, o, d)
	case code == registrar.CodePriceChanged:
		// The price moved since the quote: refunded, and quoted again on
		// the next try.
		s.log.WarnContext(ctx, "domains: the renewal price changed at the registrar; it is refunded and tried again", "order_id", o.ID)
		s.renewRefund(ctx, o, code)
	case code != "":
		// Refused: refunded, and unless it was renewed some other way,
		// automatic tries stop, so the card is not charged and refunded
		// over and over.
		s.log.WarnContext(ctx, "domains: the registrar refused a paid renewal; it is refunded", "order_id", o.ID, "code", code, "err", errText(err))
		s.refundFor(ctx, o, code)
		if !s.syncExpiry(ctx, o) {
			cur, gerr := s.store.BoughtDomain(o.TeamID, o.Domain)
			if gerr != nil {
				s.log.ErrorContext(ctx, "domains: a refused renewal's domain could not be read", "order_id", o.ID, "err", gerr)
				return
			}
			s.haltRenewals(ctx, cur, code+": "+capLen(errText(err), 200)+"; the charge was refunded", true)
		}
	case o.Attempts < domainRegisterTries:
		s.log.WarnContext(ctx, "domains: the registrar did not answer a renewal; it is tried again", "order_id", o.ID, "attempt", o.Attempts, "err", errText(err))
		s.retryLater(ctx, o, capLen(errText(err), 300))
	default:
		s.log.ErrorContext(ctx, "domains: the registrar did not answer a renewal after every try; it is refunded", "order_id", o.ID, "err", errText(err))
		s.renewRefund(ctx, o, capLen(errText(err), 300))
	}
}

// renewRefund refunds the renewal order o in full and counts the failure
// against its domain.
func (s *Server) renewRefund(ctx context.Context, o domainOrder, reason string) {
	s.refundFor(ctx, o, reason)
	s.renewFailed(ctx, o.Domain, o.TeamID, renewFailOurs, "the registrar did not renew it ("+capLen(reason, 200)+"), so the charge was refunded")
}

// syncExpiry reads o's domain at the registrar: one that expires later
// than the order's date was renewed some other way (by hand, say), and is
// recorded as such. It reports whether it was.
func (s *Server) syncExpiry(ctx context.Context, o domainOrder) bool {
	got, err := s.domains.Registrar.Get(context.WithoutCancel(ctx), o.Domain)
	if err != nil || o.RenewFrom == nil || !got.Expires.After(o.RenewFrom.Add(24*time.Hour)) {
		return false
	}
	if err := s.store.SyncBoughtExpiry(o.Domain, got.Expires); err != nil {
		s.log.ErrorContext(ctx, "domains: a domain renewed elsewhere could not be recorded", "domain", o.Domain, "err", err)
		return false
	}
	s.log.InfoContext(ctx, "domains: a domain was found renewed at the registrar", "domain", o.Domain)
	s.clearProblem(ctx, domainRenewKey(o.Domain))
	return true
}

// recordRenewal records the renewing order o's domain as renewed to d's
// expiry. A store error leaves it renewing, for the sweep, which finds it
// renewed at the registrar without renewing again.
func (s *Server) recordRenewal(ctx context.Context, o domainOrder, d registrar.Domain) {
	if err := s.store.RecordRenewal(o, d.Expires, s.now()); err != nil {
		s.log.ErrorContext(ctx, "domains: a renewal could not be recorded; the sweep records it", "order_id", o.ID, "err", err)
		return
	}
	s.log.InfoContext(ctx, "domains: a domain was renewed", "order_id", o.ID, "team_id", o.TeamID)
	s.audit(o.AccountID, "domain_renewed", "order "+o.ID+" domain "+o.Domain+" until "+d.Expires.UTC().Format(time.DateOnly))
	s.clearProblem(ctx, domainRenewKey(o.Domain))
}

// renewFailed counts a failed renewal try of name against it, holds the
// next try for the back-off, and opens its Health problem.
func (s *Server) renewFailed(ctx context.Context, name string, teamID int64, why, detail string) {
	now := s.now()
	cur, err := s.store.BoughtDomain(teamID, name)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: a failed renewal's domain could not be read", "domain", name, "err", err)
		return
	}
	n, err := s.store.NoteRenewFailure(name, why, now.Add(domainRenewRetryAfter(cur.RenewFailures+1)), now)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: a failed renewal could not be recorded", "domain", name, "err", err)
		return
	}
	cur.RenewFailures, cur.RenewError = n, why
	s.raiseRenewProblem(ctx, cur, detail, now)
}

// raiseRenewProblem opens or updates d's failing-renewal Health problem.
func (s *Server) raiseRenewProblem(ctx context.Context, d boughtDomain, detail string, now time.Time) {
	when := "expires on " + d.ExpiresAt.Format(domainDateLayout)
	if !now.Before(d.ExpiresAt) {
		when = "expired on " + d.ExpiresAt.Format(domainDateLayout)
	}
	s.raiseProblem(ctx, domainRenewKey(d.Name), problemDomainRenewalDue, d.TeamID,
		fmt.Sprintf("%s %s and its renewal has failed %s (last: %s). The console tries again on its own unless that was stopped, and emails the team's admins; if it keeps failing, renew it with the registrar and charge the team by hand.",
			d.Name, when, plural(d.RenewFailures, "time", "times"), capLen(detail, 300)))
}

// --- notices and warnings ---

// renewFailing is whether d's automatic renewal is failing: auto-renew is
// on, and a try failed or tries were stopped.
func renewFailing(d boughtDomain) bool { return d.AutoRenew && (d.RenewFailures > 0 || d.RenewHalted) }

// domainRenewNotices emails d's team's admins, once each: the renewal
// notice within domainRenewNoticeLead of an automatic renewal, and the
// warning at the threshold d is within while d will not renew on its own
// (auto-renew is off, or renewing it keeps failing). Its Health problem
// stays open while it fails, and is cleared otherwise.
func (s *Server) domainRenewNotices(ctx context.Context, d boughtDomain, now time.Time) {
	failing := renewFailing(d)
	if !failing {
		s.clearProblem(ctx, domainRenewKey(d.Name))
	}
	if d.AutoRenew && !failing && now.Before(renewOn(d)) {
		if !now.Before(renewOn(d).Add(-domainRenewNoticeLead)) {
			s.mailRenewNotice(ctx, d, now)
		}
		return
	}
	warn := !d.AutoRenew || (failing && (d.RenewHalted || d.RenewError == renewFailPayment || d.RenewFailures >= domainRenewWarnAfter))
	days := warnThreshold(d.ExpiresAt, now)
	if !warn || days == 0 {
		return
	}
	exp := d.ExpiresAt.Format(domainDateLayout)
	var kind, subject, body string
	switch {
	case !d.AutoRenew:
		kind = mailKindOff
		subject = fmt.Sprintf(domainOffSubject, d.Name, plural(days, "day", "days"))
		body = fmt.Sprintf(domainOffBody, d.Name, exp, s.publicURL, d.Name)
	case d.RenewHalted:
		kind = mailKindHalted
		subject = fmt.Sprintf(domainHaltedSubject, d.Name)
		body = fmt.Sprintf(domainHaltedBody, d.Name, exp, haltedCharge(d), s.publicURL, d.Name)
	case d.RenewError == renewFailPayment:
		kind = mailKindPayment
		subject = fmt.Sprintf(domainPaymentSubject, d.Name)
		body = fmt.Sprintf(domainPaymentBody, d.Name, exp, s.publicURL, d.Name)
	default:
		kind = mailKindOurs
		subject = fmt.Sprintf(domainOursSubject, d.Name)
		body = fmt.Sprintf(domainOursBody, d.Name, exp)
	}
	s.mailTeamAdmins(ctx, d.TeamID, d.Name, func(acct int64) string { return domainExpiryMailKey(d.Name, d.ExpiresAt, kind, days, acct) },
		subject, body)
}

// noticed is whether d's renewal notice for its current term went out.
func noticed(d boughtDomain) bool {
	return d.RenewNoticedFor != nil && d.RenewNoticedFor.Equal(d.ExpiresAt) && d.RenewPriceCents > 0
}

// mailRenewNotice emails d's team's admins, once per renewal, that d
// renews on its own, when and for how much, before it is charged. The
// price is quoted again now and recorded as the noticed price, which the
// renewal never charges more than (startRenewal). With no quote the
// notice waits for the next sweep. It returns d as recorded.
func (s *Server) mailRenewNotice(ctx context.Context, d boughtDomain, now time.Time) boughtDomain {
	if noticed(d) || !s.domainsOn() {
		return d
	}
	p, err := s.domains.Registrar.Pricing(ctx, d.Name, domainRenewYears)
	if err != nil || p.Premium || !p.Renewal.OK() || p.Renewal.Cents <= 0 {
		s.log.WarnContext(ctx, "domains: a renewal notice waits for the registrar's price", "domain", d.Name, "err", errText(err))
		return d
	}
	price := termPriceCents(p.Renewal.Cents, domainRenewYears)
	on := renewOn(d).Format(domainDateLayout)
	if now.After(renewOn(d)) {
		on = now.Format(domainDateLayout)
	}
	if !s.mailTeamAdmins(ctx, d.TeamID, d.Name, func(acct int64) string { return domainExpiryMailKey(d.Name, d.ExpiresAt, mailKindNotice, 0, acct) },
		fmt.Sprintf(domainNoticeSubject, d.Name, on), fmt.Sprintf(domainNoticeBody, d.Name, on, dollars(price), s.publicURL, d.Name)) {
		return d
	}
	if err := s.store.NoteRenewNotice(d.Name, price, d.ExpiresAt); err != nil {
		s.log.ErrorContext(ctx, "domains: a renewal notice's price could not be recorded", "domain", d.Name, "err", err)
		return d
	}
	exp := d.ExpiresAt
	d.RenewPriceCents, d.RenewNoticedFor = price, &exp
	return d
}

// mailTeamAdmins queues subject and body to each admin of team, under the
// outbox key key(account), so each is sent once. It reports whether every
// admin's email was queued (true too when there is no admin to tell).
func (s *Server) mailTeamAdmins(ctx context.Context, teamID int64, name string, key func(int64) string, subject, body string) bool {
	now := s.now()
	members, err := s.store.TeamMembers(teamID)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: the team to email about a domain could not be read", "domain", name, "err", err)
		return false
	}
	sent := 0
	for _, m := range members {
		if m.Role != RoleAdmin || m.Expired(now) {
			continue
		}
		if err := s.enqueueMail(key(m.AccountID), m.Email, subject, body); err != nil {
			s.log.ErrorContext(ctx, "domains: an email about a domain could not be queued", "domain", name, "err", err)
			return false
		}
		sent++
	}
	if sent == 0 {
		s.log.WarnContext(ctx, "domains: a domain's email has no admin to go to", "domain", name, "team_id", teamID)
	}
	return true
}

// --- auto-renew on the domain page ---

// domainSetAutoRenew is POST /domains/{name}/renew: auto_renew "on" or
// "off". With it off the console never renews the domain, and the team's
// admins are emailed before it expires instead.
func (s *Server) domainSetAutoRenew(w http.ResponseWriter, r *http.Request) {
	d, ok := s.teamBought(w, r)
	if !ok {
		return
	}
	st := stateOf(r)
	var on bool
	switch r.PostFormValue("auto_renew") {
	case "on":
		on = true
	case "off":
	default:
		s.renderDomain(w, r, http.StatusBadRequest, d, nil, "", "Choose whether "+d.Name+" renews on its own. Nothing was changed.")
		return
	}
	now := s.now()
	if !canToggleRenew(d, now) {
		s.renderDomain(w, r, http.StatusConflict, d, nil, "", d.Name+" expired on "+d.ExpiresAt.Format(domainDateLayout)+
			" and can no longer be renewed here. Nothing was changed.")
		return
	}
	if on == d.AutoRenew {
		s.renderDomain(w, r, http.StatusOK, d, nil, "Nothing was changed.", "")
		return
	}
	if err := s.store.SetBoughtAutoRenew(d.TeamID, d.Name, on, now.Add(-domainRenewAfterExpiry)); errors.Is(err, ErrNotFound) {
		s.notFound(w)
		return
	} else if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "domain_auto_renew", "domain "+d.Name+" "+map[bool]string{true: "on", false: "off"}[on])
	if cur, err := s.store.BoughtDomain(d.TeamID, d.Name); err == nil {
		d = cur
	}
	if on {
		s.renderDomain(w, r, http.StatusOK, d, nil, "Auto-renew is on. "+renewalLine(d, now), "")
		return
	}
	if s.renewalPaidFor(d.Name) {
		s.renderDomain(w, r, http.StatusOK, d, nil, "Auto-renew is off. "+domainPaidFinishes+" After that, "+d.Name+
			" won't renew, and your team's admins get an email before it expires.", "")
		return
	}
	s.renderDomain(w, r, http.StatusOK, d, nil, "Auto-renew is off. "+d.Name+" expires on "+d.ExpiresAt.Format(domainDateLayout)+
		", and your team's admins get an email before then.", "")
}

// renewalPaidFor is whether name has a renewal paid for and still under
// way, which finishes whatever auto-renew is set to.
func (s *Server) renewalPaidFor(name string) bool {
	o, err := s.store.OpenRenewal(name)
	return err == nil && (o.State == domainPaid || o.State == domainRegistering)
}

// --- expired domains ---

// The email of a domain that expired without being renewed.
const (
	domainExpiredSubject = "%s has expired"
	domainExpiredOffBody = "%s expired on %s and was not renewed, because auto-renew is off. It stays on your account and its records and app are unchanged, but it stops working once the registry takes it down. To keep it, turn auto-renew on by %s: %s/domains/%s"
	domainExpiredBody    = "%s expired on %s because we couldn't renew it. We keep trying until %s. If the domain's page asks for it, update your payment method at %s/billing. The domain: %s/domains/%s"
)

// domainExpiredMailKey is the outbox key of the expiry email of name's
// term ending expires to one admin, so it is sent once.
func domainExpiredMailKey(name string, expires time.Time, accountID int64) string {
	return "domain-expired:" + name + ":" + expires.UTC().Format(time.DateOnly) + ":" + strconv.FormatInt(accountID, 10)
}

// sweepExpiredDomains is SweepDomains' step g: each domain that expired
// without being renewed is emailed to its team's admins once, on the day
// it expires (or the first sweep after), and a domain that will not be
// renewed (auto-renew off, or past domainRenewAfterExpiry) is marked
// lapsed: shown as Expired and left out of the renewal step. Nothing is
// deleted, and its records and app are left as they are.
func (s *Server) sweepExpiredDomains(ctx context.Context, now time.Time) error {
	expired, err := s.store.BoughtExpiredBetween(now.Add(-domainRenewAfterExpiry), now, domainRenewBatch)
	if err != nil {
		return err
	}
	for _, d := range expired {
		if ctx.Err() != nil {
			return nil
		}
		if d.AutoRenew && d.RenewFailures == 0 && d.LapsedAt == nil {
			// Being renewed right now; emailed once a try fails.
			continue
		}
		s.mailDomainExpired(ctx, d)
	}
	lapsed, err := s.store.LapseBought(now, now.Add(-domainRenewAfterExpiry))
	if err != nil {
		return err
	}
	for _, d := range lapsed {
		s.log.InfoContext(ctx, "domains: a domain expired and is not renewed", "domain", d.Name, "team_id", d.TeamID)
	}
	return nil
}

// mailDomainExpired queues d's expiry email to its team's admins.
func (s *Server) mailDomainExpired(ctx context.Context, d boughtDomain) {
	exp, until := d.ExpiresAt.Format(domainDateLayout), renewableUntil(d).Format(domainDateLayout)
	subject := fmt.Sprintf(domainExpiredSubject, d.Name)
	body := fmt.Sprintf(domainExpiredBody, d.Name, exp, until, s.publicURL, s.publicURL, d.Name)
	if !d.AutoRenew {
		body = fmt.Sprintf(domainExpiredOffBody, d.Name, exp, until, s.publicURL, d.Name)
	}
	s.mailTeamAdmins(ctx, d.TeamID, d.Name, func(acct int64) string { return domainExpiredMailKey(d.Name, d.ExpiresAt, acct) }, subject, body)
}
