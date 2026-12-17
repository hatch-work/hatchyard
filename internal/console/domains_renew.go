package console

import (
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
	// domainRenewChargeWindow is how long a renewal's charge is retried
	// under its idempotency key. Stripe remembers a key for 24 hours, so a
	// retry after that could charge twice: the order is closed first.
	domainRenewChargeWindow = 20 * time.Hour
	// domainRenewBatch is the most domains one renewal step looks at.
	domainRenewBatch = 200
	// domainDateLayout is how a domain's dates are written.
	domainDateLayout = "2 Jan 2006"
)

// domainExpiryWarnDays are the days before expiry at which the team's
// admins are emailed while a domain will not renew on its own.
var domainExpiryWarnDays = []int{30, 14, 7, 1}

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

// renewalLine is d's renewal in words at now, for its page.
func renewalLine(d boughtDomain, now time.Time) string {
	exp := d.ExpiresAt.Format(domainDateLayout)
	failing := d.AutoRenew && d.RenewFailures > 0
	switch {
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
)

// domainExpiryMailKey is the outbox key of one warning: one per domain,
// expiry date, threshold and admin, so each is sent once per term.
func domainExpiryMailKey(name string, expires time.Time, days int, accountID int64) string {
	return "domain-expiry:" + name + ":" + expires.UTC().Format(time.DateOnly) + ":" + strconv.Itoa(days) + ":" + strconv.FormatInt(accountID, 10)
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

// --- the sweep step ---

// sweepDomainRenewals is SweepDomains' step f: each bought domain within
// domainRenewLead of its expiry (or expired less than
// domainRenewAfterExpiry ago) with auto-renew on, and not waiting out a
// failure's back-off, is renewed or its renewal moved on; then its
// warnings are sent and its Health problem opened or cleared.
func (s *Server) sweepDomainRenewals(ctx context.Context, now time.Time) error {
	due, err := s.store.BoughtExpiringBetween(now.Add(-domainRenewAfterExpiry), now.Add(domainRenewLead), domainRenewBatch)
	if err != nil {
		return err
	}
	for _, d := range due {
		if ctx.Err() != nil {
			return nil
		}
		if d.AutoRenew && (d.RenewNextAt == nil || !now.Before(*d.RenewNextAt)) {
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

// renewDomain moves d's open renewal on, or starts one.
func (s *Server) renewDomain(ctx context.Context, d boughtDomain) {
	o, err := s.store.OpenRenewal(d.Name)
	switch {
	case err == nil:
		s.advanceRenewal(ctx, o)
		return
	case !errors.Is(err, ErrNotFound):
		s.log.ErrorContext(ctx, "domains: a domain's renewal could not be read; the next sweep tries again", "domain", d.Name, "err", err)
		return
	}
	s.startRenewal(ctx, d)
}

// advanceRenewal moves the open renewal order o on by one step.
func (s *Server) advanceRenewal(ctx context.Context, o domainOrder) {
	switch o.State {
	case domainPendingPayment:
		s.chargeRenewal(ctx, o)
	case domainPaid:
		s.advanceDomainOrder(ctx, o.ID)
	}
	// Renewing: its claim holds it, and sweepRegisteringDomains puts a
	// stuck one back.
}

// startRenewal quotes d's renewal, makes its order with the team's card
// and charges it. A failure before the order is made counts against d.
func (s *Server) startRenewal(ctx context.Context, d boughtDomain) {
	p, err := s.domains.Registrar.Pricing(ctx, d.Name, domainRenewYears)
	if err == nil && (p.Premium || !p.Renewal.OK() || p.Renewal.Cents <= 0) {
		err = fmt.Errorf("the registrar has no renewal price for %s", d.Name)
	}
	if err != nil {
		s.renewFailed(ctx, d.Name, d.TeamID, renewFailOurs, "the registrar did not price the renewal: "+capLen(errText(err), 200))
		return
	}
	customer, card, err := s.renewalCard(ctx, d.TeamID)
	if err != nil {
		s.renewFailed(ctx, d.Name, d.TeamID, renewFailOurs, "the team's card could not be read from Stripe: "+capLen(errText(err), 200))
		return
	}
	if card == "" {
		s.renewFailed(ctx, d.Name, d.TeamID, renewFailPayment, "the team has no card on file")
		return
	}
	id, err := newRowID()
	if err != nil {
		panic(err)
	}
	now := s.now()
	from := d.ExpiresAt
	o := domainOrder{ID: id, TeamID: d.TeamID, Kind: domainKindRenew, Domain: d.Name, Years: domainRenewYears,
		CostCents: p.Renewal.Cents, PriceCents: int64(domainRenewYears) * termPriceCents(p.Renewal.Cents, domainRenewYears),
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

// renewalCard is the Stripe customer and card a renewal of the team's
// charges: the plan's card, else the customer's default. "" for the card
// when there is none; an error when Stripe did not answer.
func (s *Server) renewalCard(ctx context.Context, teamID int64) (customer, card string, err error) {
	customer, err = s.store.BillingCustomer(teamID)
	if errors.Is(err, ErrNotFound) {
		return "", "", nil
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
	return customer, c.InvoiceSettings.DefaultPaymentMethod.ID, nil
}

// chargeRenewal charges the renewal order o, waiting for payment, under
// its claim: a charge that succeeded makes it paid and renews it; a
// declined one closes it and counts against its domain; one Stripe did
// not answer is tried again, under the same key, once the claim's lease
// ends. A domain gone or with auto-renew turned off is not charged.
func (s *Server) chargeRenewal(ctx context.Context, o domainOrder) {
	now := s.now()
	if o.NextTryAt != nil && now.Before(*o.NextTryAt) {
		return
	}
	d, err := s.store.BoughtDomain(o.TeamID, o.Domain)
	if err != nil && !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(ctx, "domains: a renewal's domain could not be read; the next sweep tries again", "order_id", o.ID, "err", err)
		return
	}
	if errors.Is(err, ErrNotFound) || !d.AutoRenew {
		if _, err := s.store.ExpireDomainOrder(o.ID, now); err != nil {
			s.log.ErrorContext(ctx, "domains: a renewal no longer wanted could not be closed", "order_id", o.ID, "err", err)
		}
		return
	}
	if now.Sub(o.CreatedAt) > domainRenewChargeWindow {
		s.closeUnknownCharge(ctx, o)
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
	pi, err := s.billing.Stripe.CreatePaymentIntent(ctx, stripe.PaymentIntentParams{
		Amount: o.PriceCents, Currency: "usd", Customer: o.Customer, PaymentMethod: o.PaymentMethod,
		OffSession: true, Confirm: true, Description: "Renewal of " + o.Domain + " for " + yearsWord(o.Years),
		Metadata: map[string]string{"domain_order_id": o.ID, "team_id": strconv.FormatInt(o.TeamID, 10)},
	}, "renew:"+o.ID)
	switch {
	case err == nil && pi.Status == "succeeded":
		if _, err := s.store.MarkRenewalPaid(o.ID, pi.ID, s.now()); err != nil {
			// The next try replays the same charge and marks it then.
			s.log.ErrorContext(ctx, "domains: a renewal's charge succeeded but could not be recorded; the next sweep records it", "order_id", o.ID, "err", err)
			return
		}
		s.log.InfoContext(ctx, "domains: a renewal was charged", "order_id", o.ID, "team_id", o.TeamID)
		s.advanceDomainOrder(ctx, o.ID)
	case err == nil && pi.Status == "processing":
		// Tried again (and replayed) once the lease ends.
		s.log.InfoContext(ctx, "domains: a renewal's charge is still processing", "order_id", o.ID)
	case err == nil || chargeDeclined(err):
		why, detail := "the payment did not go through", errText(err)
		if err == nil {
			why, detail = "the payment needs the card holder", "status "+capLen(pi.Status, 40)
		}
		if _, ferr := s.store.FailRenewalCharge(o.ID, capLen(why+": "+detail, 300), s.now()); ferr != nil {
			s.log.ErrorContext(ctx, "domains: a declined renewal could not be closed", "order_id", o.ID, "err", ferr)
			return
		}
		s.log.InfoContext(ctx, "domains: a renewal's payment was declined", "order_id", o.ID, "team_id", o.TeamID, "err", errText(err))
		s.renewFailed(ctx, o.Domain, o.TeamID, renewFailPayment, why)
	default:
		s.log.WarnContext(ctx, "domains: Stripe did not answer a renewal's charge; it is tried again", "order_id", o.ID, "err", errText(err))
	}
}

// chargeDeclined is whether err is Stripe refusing the charge itself (a
// declined or missing card), rather than not answering or refusing the
// console's own request.
func chargeDeclined(err error) bool {
	var se *stripe.Error
	if !errors.As(err, &se) || se.Type == "idempotency_error" {
		return false
	}
	return se.Type == "card_error" || se.HTTPStatus == http.StatusPaymentRequired ||
		(se.HTTPStatus == http.StatusBadRequest && se.Code == "resource_missing")
}

// closeUnknownCharge closes the renewal order o whose charge was not
// confirmed within domainRenewChargeWindow. A charge that was tried may
// have gone through unseen, so the owner is asked to check Stripe; the
// domain's next try is a new order.
func (s *Server) closeUnknownCharge(ctx context.Context, o domainOrder) {
	closed, err := s.store.ExpireDomainOrder(o.ID, s.now())
	if err != nil || !closed {
		if err != nil {
			s.log.ErrorContext(ctx, "domains: a renewal whose charge is not known could not be closed", "order_id", o.ID, "err", err)
		}
		return
	}
	if o.Attempts > 0 {
		s.raiseProblem(ctx, domainChargeUnknownKey(o.ID), problemDomainRenewChargeUnknown, o.TeamID,
			fmt.Sprintf("The renewal of %s (domain order %s) was charged %d times without an answer from Stripe, and was closed. Look for a payment with domain_order_id %s in the Stripe dashboard and refund it if there is one; the renewal is tried again as a new order.",
				o.Domain, o.ID, o.Attempts, o.ID))
	}
	s.renewFailed(ctx, o.Domain, o.TeamID, renewFailOurs, "Stripe did not confirm the charge")
}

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
	case code != "":
		s.log.WarnContext(ctx, "domains: the registrar refused a paid renewal; it is refunded", "order_id", o.ID, "code", code, "err", errText(err))
		s.renewRefund(ctx, o, code)
		s.syncExpiry(ctx, o)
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

// syncExpiry reads o's domain at the registrar after a refused renewal:
// one that expires later than the order's date was renewed some other way
// (by hand, say), and is recorded as such.
func (s *Server) syncExpiry(ctx context.Context, o domainOrder) {
	got, err := s.domains.Registrar.Get(context.WithoutCancel(ctx), o.Domain)
	if err != nil || o.RenewFrom == nil || !got.Expires.After(o.RenewFrom.Add(24*time.Hour)) {
		return
	}
	if err := s.store.SyncBoughtExpiry(o.Domain, got.Expires); err != nil {
		s.log.ErrorContext(ctx, "domains: a domain renewed elsewhere could not be recorded", "domain", o.Domain, "err", err)
		return
	}
	s.log.InfoContext(ctx, "domains: a domain was found renewed at the registrar", "domain", o.Domain)
	s.clearProblem(ctx, domainRenewKey(o.Domain))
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
		fmt.Sprintf("%s %s and its renewal has failed %s (last: %s). The console tries again on its own and emails the team's admins; if it keeps failing, renew it with the registrar and charge the team by hand.",
			d.Name, when, plural(d.RenewFailures, "time", "times"), capLen(detail, 300)))
}

// domainRenewNotices emails d's team's admins at the threshold d is
// within, once each, while d will not renew on its own: auto-renew is off,
// or renewing it keeps failing. Its Health problem stays open while it
// fails, and is cleared otherwise.
func (s *Server) domainRenewNotices(ctx context.Context, d boughtDomain, now time.Time) {
	failing := d.AutoRenew && d.RenewFailures > 0
	if !failing {
		s.clearProblem(ctx, domainRenewKey(d.Name))
	}
	warn := !d.AutoRenew || (failing && (d.RenewError == renewFailPayment || d.RenewFailures >= domainRenewWarnAfter))
	days := warnThreshold(d.ExpiresAt, now)
	if !warn || days == 0 {
		return
	}
	exp := d.ExpiresAt.Format(domainDateLayout)
	var subject, body string
	switch {
	case !d.AutoRenew:
		subject = fmt.Sprintf(domainOffSubject, d.Name, plural(days, "day", "days"))
		body = fmt.Sprintf(domainOffBody, d.Name, exp, s.publicURL, d.Name)
	case d.RenewError == renewFailPayment:
		subject = fmt.Sprintf(domainPaymentSubject, d.Name)
		body = fmt.Sprintf(domainPaymentBody, d.Name, exp, s.publicURL, d.Name)
	default:
		subject = fmt.Sprintf(domainOursSubject, d.Name)
		body = fmt.Sprintf(domainOursBody, d.Name, exp)
	}
	members, err := s.store.TeamMembers(d.TeamID)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: the team to warn of an expiry could not be read", "domain", d.Name, "err", err)
		return
	}
	sent := 0
	for _, m := range members {
		if m.Role != RoleAdmin || m.Expired(now) {
			continue
		}
		if err := s.enqueueMail(domainExpiryMailKey(d.Name, d.ExpiresAt, days, m.AccountID), m.Email, subject, body); err != nil {
			s.log.ErrorContext(ctx, "domains: an expiry warning could not be queued", "domain", d.Name, "err", err)
			return
		}
		sent++
	}
	if sent == 0 {
		s.log.WarnContext(ctx, "domains: a domain will not renew but its team has no admin to tell", "domain", d.Name, "team_id", d.TeamID)
	}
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
	if on == d.AutoRenew {
		s.renderDomain(w, r, http.StatusOK, d, nil, "Nothing was changed.", "")
		return
	}
	if err := s.store.SetBoughtAutoRenew(d.TeamID, d.Name, on); errors.Is(err, ErrNotFound) {
		s.notFound(w)
		return
	} else if err != nil {
		panic(err)
	}
	s.audit(st.account.ID, "domain_auto_renew", "domain "+d.Name+" "+map[bool]string{true: "on", false: "off"}[on])
	d.AutoRenew = on
	if on {
		d.RenewNextAt = nil
		s.renderDomain(w, r, http.StatusOK, d, nil, "Auto-renew is on. "+renewalLine(d, s.now()), "")
		return
	}
	s.renderDomain(w, r, http.StatusOK, d, nil, "Auto-renew is off. "+d.Name+" expires on "+d.ExpiresAt.Format(domainDateLayout)+
		", and your team's admins get an email before then.", "")
}
