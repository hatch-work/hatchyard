package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/registrar"
	"github.com/hatch-work/hatchyard/internal/stripe"
)

// From payment to registration (spec §6.4). The webhook and /domains/return
// share applyDomainCheckout, which marks the order paid and tries the
// registration inline; SweepDomains finishes what is left. A claim decides
// who calls the registrar, every money step has an idempotency key, and a
// purchase that cannot complete is refunded in full. A domain the
// registrar already holds is attached to an order only under the three
// conditions of ownedByOrder, so a paying team never receives another
// team's domain.

const (
	// domainRegisterTries is how many registrar tries a paid order gets
	// for errors that may pass (outages, rate limits) before it is
	// refunded.
	domainRegisterTries = 6
	// domainSessionGrace is how long a pending order waits for the webhook
	// before the sweep asks Stripe about its session: a little longer than
	// the session lives (checkoutExpiry).
	domainSessionGrace = 35 * time.Minute
	// domainStuckRegistering is how long a registering order may go
	// unchanged before the sweep asks the registrar what happened.
	domainStuckRegistering = 10 * time.Minute

	// domainRetryWait is the wait between registrar tries, and between
	// the first refund tries.
	domainRetryWait = 5 * time.Minute
	// domainRefundSlowWait is the wait between refund tries after the
	// first domainRefundQuickTries.
	domainRefundSlowWait   = time.Hour
	domainRefundQuickTries = 6
	// domainInlineBound bounds the registration the webhook and the
	// return page try inline (D8).
	domainInlineBound = 20 * time.Second
	// domainSweepBound bounds one order's step in the sweep.
	domainSweepBound = time.Minute
	// domainSweepBatch is the most rows one sweep step takes.
	domainSweepBatch = 50
)

// Refund reasons kept in last_error (registrar refusal codes are kept as
// they are).
const (
	refundAmount      = "amount"
	refundLatePayment = "late_payment"
	refundDomainsOff  = "domains_off"
	refundContact     = "contact_unreadable"
	stripeRefunded    = "charge_already_refunded"
)

// Console problem keys of domain buying.
const domainSweepKey = "domain:sweep"

func domainNotOursKey(orderID string) string { return "domain:" + orderID }
func domainAmountKey(orderID string) string  { return "domain:amount:" + orderID }
func domainGaveUpKey(orderID string) string  { return "domain:gaveup:" + orderID }
func domainOverKey(orderID string) string    { return "domain:over:" + orderID }
func domainOffKey(orderID string) string     { return "domain:off:" + orderID }
func domainOffRegisteringKey(orderID string) string {
	return "domain:offregistering:" + orderID
}
func domainRefundStuckKey(orderID string) string { return "domain:refundstuck:" + orderID }
func domainByHandKey(orderID string) string      { return "domain:refund:" + orderID }
func domainRenewKey(name string) string          { return "domain:renew:" + name }

// applyDomainCheckout applies a payment-mode Checkout Session to its domain
// order, for the webhook and /domains/return, however often and in
// whatever order they come. The order comes from the console's own row,
// which the session must match. A paid session marks the order paid and
// then tries the registration inline, bounded and detached from the
// caller (D8); whatever is left goes to SweepDomains. A payment that must
// not be registered (a wrong amount, a late payment on a closed order, or
// domain buying off) is refunded. An error means "try again later".
func (s *Server) applyDomainCheckout(ctx context.Context, cs *stripe.CheckoutSession) error {
	o, err := s.store.DomainOrderBySession(cs.ID)
	if errors.Is(err, ErrNotFound) {
		if cs.Mode == "payment" && cs.PaymentStatus == "paid" && cs.Metadata["domain_order_id"] != "" {
			// A domain payment the console has no record of (its session
			// was never stored on the order): never silence.
			s.raiseProblem(ctx, checkoutMismatchKey(cs.ID), problemCheckoutMismatch, 0,
				fmt.Sprintf("A domain payment (Checkout Session %s, order %s in its metadata) is not recorded on any domain order, so no domain was registered and nothing was refunded. Refund it in the Stripe dashboard.",
					cs.ID, capLen(cs.Metadata["domain_order_id"], 40)))
			return nil
		}
		s.log.InfoContext(ctx, "domains: a Checkout Session the console did not start was ignored", "session", cs.ID)
		return nil
	}
	if err != nil {
		return err
	}
	if cs.ClientReferenceID != o.ID || cs.Metadata["domain_order_id"] != o.ID ||
		cs.Metadata["team_id"] != strconv.FormatInt(o.TeamID, 10) {
		s.raiseProblem(ctx, checkoutMismatchKey(cs.ID), problemCheckoutMismatch, o.TeamID,
			fmt.Sprintf("A domain payment's Checkout Session %s does not match the console's domain order %s (its reference or metadata differ), so nothing was applied. Check it in the Stripe dashboard.", cs.ID, o.ID))
		return nil
	}
	if cs.Mode != "payment" || cs.PaymentStatus != "paid" {
		return nil
	}
	pi := string(cs.PaymentIntent)
	switch {
	case o.State == domainExpired || o.State == domainPaymentFailed:
		// Paid after the order closed: the name may be someone else's
		// now, so the payment is refunded, never dropped.
		s.log.WarnContext(ctx, "domains: a payment came after its order closed; it is refunded", "order_id", o.ID, "team_id", o.TeamID)
		return s.refundPayment(ctx, o, pi, refundLatePayment)
	case o.State == domainRefunding && !s.domainsOn():
		// No sweep runs with domain buying off: each delivery of the
		// event tries the refund again.
		return s.refundPayment(ctx, o, pi, o.LastError)
	case o.State != domainPendingPayment && o.State != domainPaid:
		// Registering, registered, refunding or refunded: applied before.
		return nil
	case cs.Currency != "usd" || cs.AmountTotal != o.PriceCents:
		s.raiseProblem(ctx, domainAmountKey(o.ID), problemDomainAmount, o.TeamID,
			fmt.Sprintf("Domain order %s for %s was paid %d %s, not the %d usd quoted, so it was not registered and the payment is refunded in full.",
				o.ID, o.Domain, cs.AmountTotal, capLen(cs.Currency, 8), o.PriceCents))
		return s.refundPayment(ctx, o, pi, refundAmount)
	case !s.domainsOn():
		s.raiseProblem(ctx, domainOffKey(o.ID), problemDomainPaidWhileOff, o.TeamID,
			fmt.Sprintf("Domain order %s for %s was paid while domain buying is off (no registrar settings), so it was not registered and the payment is refunded in full.", o.ID, o.Domain))
		return s.refundPayment(ctx, o, pi, refundDomainsOff)
	}
	if _, err := s.store.MarkDomainPaid(o.ID, pi, s.now()); err != nil {
		return err
	}
	// Whether this call won the mark or not: the claim decides who
	// registers. After the mark, nothing here is an error.
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), domainInlineBound)
	defer cancel()
	s.advanceDomainOrder(actx, o.ID)
	return nil
}

// refundPayment refunds the payment pi made for the order o, which must not
// be registered: the order becomes refunding (in one step from waiting,
// closed or, with domain buying off, paid) and the refund is made. With
// domain buying off no sweep retries a refund, so one not made yet is an
// error, and Stripe sends the event again.
func (s *Server) refundPayment(ctx context.Context, o domainOrder, pi, reason string) error {
	if _, err := s.store.RefundPayment(o.ID, pi, reason, s.now()); err != nil {
		return err
	}
	if !s.domainsOn() {
		// Paid before domain buying was turned off: nothing registers it.
		if err := s.store.StartDomainRefund(o.ID, reason, s.now()); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	cur, err := s.store.DomainOrder(o.ID)
	if err != nil {
		return err
	}
	if cur.State != domainRefunding {
		return nil
	}
	s.refundDomainOrder(ctx, cur)
	if s.domainsOn() {
		return nil
	}
	if cur, err = s.store.DomainOrder(o.ID); err != nil {
		return err
	}
	if cur.State == domainRefunding {
		return errors.New("the domain payment's refund is not made yet; Stripe sends the event again")
	}
	return nil
}

// advanceDomainOrder moves the paid order id on, once: it claims the
// registration (only one caller wins), registers the name and records it,
// or schedules another try, or refunds. It never returns an error; what
// goes wrong is logged, and the sweep picks the order up again.
func (s *Server) advanceDomainOrder(ctx context.Context, id string) {
	if !s.domainsOn() {
		return
	}
	o, err := s.store.DomainOrder(id)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: an order could not be read; the sweep tries again", "order_id", id, "err", err)
		return
	}
	now := s.now()
	if o.State != domainPaid || (o.NextTryAt != nil && now.Before(*o.NextTryAt)) {
		return
	}
	if o.Kind == domainKindRenew {
		s.renewPaid(ctx, o)
		return
	}
	won, err := s.store.ClaimDomainRegister(id, o.Attempts, now)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: an order's registration could not be claimed; the sweep tries again", "order_id", id, "err", err)
		return
	}
	if !won {
		return
	}
	o.State, o.Attempts = domainRegistering, o.Attempts+1
	contact, err := s.openContact(o.ID, o.SealedContact)
	if err != nil || o.PaidAt == nil {
		s.log.ErrorContext(ctx, "domains: a paid order's registrant could not be read, so it is refunded", "order_id", id, "err", err)
		s.refundFor(ctx, o, refundContact)
		return
	}
	d, err := s.domains.Registrar.Register(ctx, registrar.Registration{Domain: o.Domain, Years: o.Years, Contact: contact,
		MaxCents: o.CostCents, Key: o.ID, Since: *o.PaidAt})
	switch code := registrar.CodeOf(err); {
	case err == nil:
		s.recordBought(ctx, o, d)
	case code == registrar.CodeOvercharged:
		s.raiseProblem(ctx, domainOverKey(o.ID), problemDomainOvercharged, o.TeamID,
			fmt.Sprintf("The registrar charged %s for %s (domain order %s), more than the %d cents allowed. The domain is registered; settle the difference with the registrar.",
				d.Paid.Raw, o.Domain, o.ID, o.CostCents))
		s.recordBought(ctx, o, d)
	case code == registrar.CodeAlreadyOwned:
		exists, err := s.store.BoughtDomainExists(o.Domain)
		if err != nil {
			s.log.ErrorContext(ctx, "domains: bought domains could not be read; the try is repeated later", "order_id", id, "err", err)
			s.retryLater(ctx, o, "bought domains could not be read")
			return
		}
		if ownedByOrder(o, o.ID, d, exists) {
			s.recordBought(ctx, o, d)
			return
		}
		s.refundNotOurs(ctx, o, d)
	case code == registrar.CodePriceChanged:
		s.log.WarnContext(ctx, "domains: the registrar's price rose above what was paid; the order is refunded", "order_id", id, "err", errText(err))
		s.refundFor(ctx, o, registrar.CodePriceChanged)
	case code != "":
		s.log.WarnContext(ctx, "domains: the registrar refused a paid order; it is refunded", "order_id", id, "code", code, "err", errText(err))
		s.refundFor(ctx, o, code)
	case o.Attempts < domainRegisterTries:
		s.log.WarnContext(ctx, "domains: the registrar did not answer; the order is tried again", "order_id", id, "attempt", o.Attempts, "err", errText(err))
		s.retryLater(ctx, o, capLen(errText(err), 300))
	default:
		s.log.ErrorContext(ctx, "domains: the registrar did not answer after every try; the order is refunded", "order_id", id, "err", errText(err))
		if s.refundFor(ctx, o, capLen(errText(err), 300)) {
			s.raiseProblem(ctx, domainGaveUpKey(o.ID), problemDomainGaveUp, o.TeamID,
				fmt.Sprintf("Domain order %s for %s could not be registered after %d tries (the registrar did not answer: %s), so it was refunded.",
					o.ID, o.Domain, o.Attempts, capLen(errText(err), 200)))
		}
	}
}

// retryLater puts the registering order o back to paid, to be tried again
// after domainRetryWait. If that fails, the order stays registering and the
// sweep reconciles it after domainStuckRegistering.
func (s *Server) retryLater(ctx context.Context, o domainOrder, lastErr string) {
	now := s.now()
	if err := s.store.RetryDomainLater(o.ID, now.Add(domainRetryWait), lastErr, now); err != nil {
		s.log.ErrorContext(ctx, "domains: an order's next try could not be recorded; the sweep reconciles it", "order_id", o.ID, "err", err)
	}
}

// ownedByOrder is the three-condition rule for a name the registrar already
// holds (CodeAlreadyOwned, or a stuck registration found in the account):
// it is the order's only when the name was created at or after the order's
// paid time, with no slack (D5); no bought_domains row exists for it; and
// the idempotency key this attempt sent is the order's id, for the one open
// order of the name (D6). Otherwise the order is refunded: a paying team
// never receives another team's domain.
func ownedByOrder(o domainOrder, sentKey string, d registrar.Domain, rowExists bool) bool {
	return sentKey != "" && sentKey == o.ID &&
		(o.State == domainPaid || o.State == domainRegistering) &&
		strings.EqualFold(strings.TrimSuffix(d.Name, "."), o.Domain) &&
		o.PaidAt != nil && !d.Created.IsZero() && !d.Created.Before(*o.PaidAt) &&
		!rowExists
}

// recordBought records the registered domain d of the registering order o
// for o's team. A name some team already holds is refunded with a problem;
// a store error leaves the order registering, for the sweep.
func (s *Server) recordBought(ctx context.Context, o domainOrder, d registrar.Domain) {
	err := s.store.RecordBoughtDomain(o, d.Expires, s.now())
	switch {
	case err == nil:
		s.log.InfoContext(ctx, "domains: a domain was registered", "order_id", o.ID, "team_id", o.TeamID)
		s.audit(o.AccountID, "domain_registered", "order "+o.ID+" domain "+o.Domain)
		s.keepDomainCard(ctx, o)
		s.pointRegistered(ctx, o)
	case errors.Is(err, ErrDomainBusy):
		s.refundNotOurs(ctx, o, d)
	default:
		s.log.ErrorContext(ctx, "domains: a registered domain could not be recorded; the sweep records it", "order_id", o.ID, "err", err)
	}
}

// refundNotOurs refunds the order o for a name it may not have, and raises
// problemDomainNotOurs.
func (s *Server) refundNotOurs(ctx context.Context, o domainOrder, d registrar.Domain) {
	s.log.WarnContext(ctx, "domains: the name is already registered and is not this order's; it is refunded", "order_id", o.ID, "team_id", o.TeamID)
	if !s.refundFor(ctx, o, registrar.CodeAlreadyOwned) {
		return
	}
	created := "unknown"
	if !d.Created.IsZero() {
		created = ts(d.Created)
	}
	paid := "unknown"
	if o.PaidAt != nil {
		paid = ts(*o.PaidAt)
	}
	s.raiseProblem(ctx, domainNotOursKey(o.ID), problemDomainNotOurs, o.TeamID,
		fmt.Sprintf("Domain order %s for %s was refunded: the name is already registered (created %s; the order was paid %s), and it was created before the payment or another team holds it, so it was not attached. Check the registrar account.",
			o.ID, o.Domain, created, paid))
}

// refundFor moves the order o to refunding with reason and makes the
// refund. It reports whether the order is refunding or refunded by this
// call; false when someone else moved it on first (it was recorded, say).
func (s *Server) refundFor(ctx context.Context, o domainOrder, reason string) bool {
	if err := s.store.StartDomainRefund(o.ID, reason, s.now()); err != nil && !errors.Is(err, ErrNotFound) {
		s.log.ErrorContext(ctx, "domains: an order's refund could not be started; the sweep tries again", "order_id", o.ID, "err", err)
		return false
	}
	cur, err := s.store.DomainOrder(o.ID)
	if err != nil {
		s.log.ErrorContext(ctx, "domains: an order could not be read after its refund started", "order_id", o.ID, "err", err)
		return false
	}
	if cur.State != domainRefunding {
		return false
	}
	s.refundDomainOrder(ctx, cur)
	return true
}

// refundDomainOrder refunds the refunding order o in full. The key carries
// the try number, because Stripe replays a stored error for a repeated key
// (D7); a payment Stripe says is already refunded counts as refunded. A
// failed try is retried every domainRetryWait at first, then hourly, and
// raises problemDomainRefundStuck from the domainRefundQuickTries-th try.
func (s *Server) refundDomainOrder(ctx context.Context, o domainOrder) {
	if o.State != domainRefunding {
		return
	}
	try := o.RefundAttempts + 1
	_, err := s.billing.Stripe.CreateRefund(ctx, stripe.RefundParams{PaymentIntent: o.PaymentIntentID, Full: true,
		Metadata: map[string]string{"domain_order_id": o.ID}}, "refund:"+o.ID+":"+strconv.Itoa(try))
	var se *stripe.Error
	if err == nil || (errors.As(err, &se) && se.Code == stripeRefunded) {
		if err := s.store.FinishDomainRefund(o.ID, s.now()); err != nil && !errors.Is(err, ErrNotFound) {
			s.log.ErrorContext(ctx, "domains: a refund was made but could not be recorded; the next try records it", "order_id", o.ID, "err", err)
			return
		}
		s.clearProblem(ctx, domainRefundStuckKey(o.ID))
		s.log.InfoContext(ctx, "domains: an order was refunded in full", "order_id", o.ID, "team_id", o.TeamID)
		s.audit(o.AccountID, "domain_refunded", "order "+o.ID+" domain "+o.Domain+" reason "+refundReason(o.LastError))
		return
	}
	wait := domainRetryWait
	if try >= domainRefundQuickTries {
		wait = domainRefundSlowWait
	}
	now := s.now()
	lastErr := refundReason(o.LastError) + refundFailedSep + capLen(errText(err), 200)
	if nerr := s.store.NoteRefundTry(o.ID, now.Add(wait), lastErr, now); nerr != nil {
		s.log.ErrorContext(ctx, "domains: a failed refund try could not be recorded", "order_id", o.ID, "err", nerr)
	}
	s.log.WarnContext(ctx, "domains: a refund could not be made yet; it is tried again", "order_id", o.ID, "try", try, "err", errText(err))
	if try >= domainRefundQuickTries {
		s.raiseProblem(ctx, domainRefundStuckKey(o.ID), problemDomainRefundStuck, o.TeamID,
			fmt.Sprintf("Domain order %s for %s is owed a full refund, and %d tries have failed (last: %s). It is tried again every hour; refund it in the Stripe dashboard if it keeps failing.",
				o.ID, o.Domain, try, capLen(errText(err), 200)))
	}
}

// refundFailedSep separates an order's refund reason from its last failed
// refund try in last_error.
const refundFailedSep = "; refund failed: "

// refundReason is why the order is refunded, without a failed try's error.
func refundReason(lastErr string) string {
	reason, _, _ := strings.Cut(lastErr, refundFailedSep)
	return reason
}

// domainChargeRefunded is charge.refunded. A refund made in the Stripe
// dashboard for a domain the console registered, or is registering, is
// raised for the owner: the team keeps a domain nobody paid for. Refunds
// the console made itself (refunding, refunded) and charges of no domain
// order change nothing.
func (s *Server) domainChargeRefunded(ctx context.Context, ev *stripe.Event) error {
	var ch stripe.Charge
	if err := json.Unmarshal(ev.Data.Object, &ch); err != nil || ch.ID == "" {
		s.log.ErrorContext(ctx, "billing: a webhook event's charge could not be read, so it was dropped", "event_id", ev.ID, "type", ev.Type)
		return nil
	}
	o, err := s.store.DomainOrderByPaymentIntent(string(ch.PaymentIntent))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	switch o.State {
	case domainRegistered, domainPaid, domainRegistering:
		s.raiseProblem(ctx, domainByHandKey(o.ID), problemDomainRefundedByHand, o.TeamID,
			fmt.Sprintf("The payment for %s (domain order %s, %s) was refunded in the Stripe dashboard (%d of %d cents), but the console registered the domain or is registering it. Decide whether the team keeps it.",
				o.Domain, o.ID, o.State, ch.AmountRefunded, ch.Amount))
	}
	return nil
}

// SweepDomains finishes what payments and the registrar left, so a paid
// domain is never lost or kept without the owner knowing. The console runs
// it every SweepEvery when domain buying is on; everything it needs is in
// the database. In order, at most domainSweepBatch rows a step:
//   - a. pending orders past domainSessionGrace: Stripe is asked about the
//     session (a lost webhook), and an unpaid one past its expiry closes
//   - b. paid orders due a try are registered
//   - c. orders registering for domainStuckRegistering are looked up at the
//     registrar and recorded, tried again or refunded
//   - d. refunds due a try are made
//   - e. bought domains whose workspace or app is gone point at no app
//     (sweepGoneTargets, sweepGoneApps); bought domains not pointed at their app yet are
//     pointed (sweepPointDomains), raising problemDomainPointStuck after an
//     hour
//   - f. bought domains expiring within domainRenewLead are renewed
//     (sweepDomainRenewals): charged, then renewed at the registrar, with
//     warnings by email and on the Health page while renewal keeps failing
//     or auto-renew is off
//   - g. bought domains that expired without renewing are emailed once and,
//     when they will not be renewed, marked Expired (sweepExpiredDomains)
//
// With domain buying off it still runs while billing is on: a pending
// order's payment and a paid order are refunded, refunds are retried, and
// an order left registering is raised for a check by hand.
//
// It never panics: an error is logged and raises problemDomainSweep.
func (s *Server) SweepDomains(ctx context.Context) {
	if s.billing == nil {
		return
	}
	var failed []string
	defer func() {
		if r := recover(); r != nil {
			s.log.ErrorContext(ctx, "domains: the sweep stopped on an unexpected error; the next sweep runs again", "err", fmt.Sprint(r))
			failed = append(failed, "an unexpected error")
		}
		if len(failed) == 0 {
			s.clearProblem(ctx, domainSweepKey)
			return
		}
		s.raiseProblem(ctx, domainSweepKey, problemDomainSweep, 0,
			"The domain sweep could not read "+strings.Join(failed, ", ")+". It runs again every few minutes; check the console's log.")
	}()
	steps := []struct {
		name string
		run  func(context.Context, time.Time) error
	}{
		{"orders waiting for payment", s.sweepPendingDomains},
		{"renewals waiting for their charge", s.sweepPendingRenewals},
		{"paid orders", s.sweepPaidDomains},
		{"orders being registered", s.sweepRegisteringDomains},
		{"refunds", s.sweepDomainRefunds},
		{"domains whose workspace is gone", s.sweepGoneTargets},
		{"domains whose app is gone", s.sweepGoneApps},
		{"domains to point at apps", s.sweepPointDomains},
		{"domains to renew", s.sweepDomainRenewals},
		{"domains that expired", s.sweepExpiredDomains},
	}
	if !s.domainsOn() {
		// Domain buying was turned off with orders under way: payments
		// still come in and refunds need only Stripe, but nothing can be
		// registered or looked up at the registrar.
		steps = []struct {
			name string
			run  func(context.Context, time.Time) error
		}{
			{"orders waiting for payment", s.sweepPendingDomains},
			{"renewals waiting for their charge", s.sweepPendingRenewals},
			{"paid orders", s.sweepPaidWhileOff},
			{"orders being registered", s.sweepRegisteringWhileOff},
			{"refunds", s.sweepDomainRefunds},
		}
	}
	for _, st := range steps {
		if ctx.Err() != nil {
			return
		}
		if err := st.run(ctx, s.now()); err != nil {
			s.log.ErrorContext(ctx, "domains: a sweep step could not read its rows; the next sweep tries again", "step", st.name, "err", err)
			failed = append(failed, st.name)
		}
	}
}

// sweepPaidWhileOff refunds, with domain buying off, each paid order: it
// can never be registered. Each raises problemDomainPaidWhileOff.
func (s *Server) sweepPaidWhileOff(ctx context.Context, now time.Time) error {
	orders, err := s.store.DomainOrdersIn(domainPaid, domainSweepBatch)
	if err != nil {
		return err
	}
	for _, o := range orders {
		if ctx.Err() != nil {
			return nil
		}
		s.raiseProblem(ctx, domainOffKey(o.ID), problemDomainPaidWhileOff, o.TeamID,
			fmt.Sprintf("Domain order %s for %s was paid but domain buying is off (no registrar settings), so it was not registered and the payment is refunded in full.", o.ID, o.Domain))
		func() {
			sctx, cancel := context.WithTimeout(ctx, domainSweepBound)
			defer cancel()
			s.refundFor(sctx, o, refundDomainsOff)
		}()
	}
	return nil
}

// sweepRegisteringWhileOff raises, with domain buying off, each order that
// was being registered: the registrar may have bought the name, and with no
// registrar settings the console cannot look, so it is neither refunded nor
// recorded. The owner checks it by hand.
func (s *Server) sweepRegisteringWhileOff(ctx context.Context, now time.Time) error {
	orders, err := s.store.DomainOrdersIn(domainRegistering, domainSweepBatch)
	if err != nil {
		return err
	}
	for _, o := range orders {
		s.raiseProblem(ctx, domainOffRegisteringKey(o.ID), problemDomainOffRegistering, o.TeamID,
			fmt.Sprintf("Domain order %s for %s was being registered when domain buying was turned off. The registrar may have bought it, so it was not refunded. Check the registrar account: turn domain buying back on to finish it, or refund it in the Stripe dashboard.", o.ID, o.Domain))
	}
	return nil
}

// sweepPendingDomains is step a.
func (s *Server) sweepPendingDomains(ctx context.Context, now time.Time) error {
	orders, err := s.store.DomainOrdersIn(domainPendingPayment, domainSweepBatch)
	if err != nil {
		return err
	}
	for _, o := range orders {
		if ctx.Err() != nil {
			return nil
		}
		if o.Kind == domainKindRenew {
			// A renewal's charge has no Checkout Session: it is made, and
			// tried again, by sweepDomainRenewals.
			continue
		}
		if now.Sub(o.UpdatedAt) < domainSessionGrace {
			continue
		}
		if o.SessionID == "" {
			// No session was recorded, and any made has expired by now.
			if _, err := s.store.ExpireDomainOrder(o.ID, now); err != nil {
				s.log.ErrorContext(ctx, "domains: an order with no checkout could not be closed", "order_id", o.ID, "err", err)
			}
			continue
		}
		func() {
			sctx, cancel := context.WithTimeout(ctx, domainSweepBound)
			defer cancel()
			cs, err := s.billing.Stripe.GetCheckoutSession(sctx, o.SessionID)
			if err != nil {
				s.log.WarnContext(ctx, "domains: Stripe did not answer about an order's checkout; the next sweep asks again", "order_id", o.ID, "err", errText(err))
				return
			}
			if err := s.applyDomainCheckout(sctx, cs); err != nil {
				s.log.ErrorContext(ctx, "domains: an order's payment could not be applied; the next sweep tries again", "order_id", o.ID, "err", err)
				return
			}
			unpaid := cs.PaymentStatus != "paid" && cs.Status != "complete"
			if unpaid && (cs.Status == "expired" || (cs.ExpiresAt > 0 && now.Unix() >= cs.ExpiresAt)) {
				if _, err := s.store.ExpireDomainOrder(o.ID, now); err != nil {
					s.log.ErrorContext(ctx, "domains: an unpaid order could not be closed", "order_id", o.ID, "err", err)
				}
			}
		}()
	}
	return nil
}

// sweepPaidDomains is step b.
func (s *Server) sweepPaidDomains(ctx context.Context, now time.Time) error {
	orders, err := s.store.DomainOrdersIn(domainPaid, domainSweepBatch)
	if err != nil {
		return err
	}
	for _, o := range orders {
		if ctx.Err() != nil {
			return nil
		}
		if o.NextTryAt != nil && now.Before(*o.NextTryAt) {
			continue
		}
		func() {
			sctx, cancel := context.WithTimeout(ctx, domainSweepBound)
			defer cancel()
			s.advanceDomainOrder(sctx, o.ID)
		}()
	}
	return nil
}

// sweepRegisteringDomains is step c: an order left registering (the
// console stopped mid-call, or the record failed) is looked up at the
// registrar. Found and the order's by ownedByOrder: recorded. Not there:
// tried again now. Found but not the order's: refunded. No answer: left
// for the next sweep.
func (s *Server) sweepRegisteringDomains(ctx context.Context, now time.Time) error {
	orders, err := s.store.DomainOrdersIn(domainRegistering, domainSweepBatch)
	if err != nil {
		return err
	}
	for _, o := range orders {
		if ctx.Err() != nil {
			return nil
		}
		if now.Sub(o.UpdatedAt) < domainStuckRegistering {
			continue
		}
		if o.Kind == domainKindRenew {
			// Tried again: the registrar renews only while the domain
			// still expires on the date the order was made against, so a
			// renewal that went through is found, not sent twice.
			if err := s.store.RetryDomainLater(o.ID, now, "", now); err != nil {
				s.log.ErrorContext(ctx, "domains: a stuck renewal could not be put back to try again", "order_id", o.ID, "err", err)
			}
			continue
		}
		func() {
			sctx, cancel := context.WithTimeout(ctx, domainSweepBound)
			defer cancel()
			d, err := s.domains.Registrar.Get(sctx, o.Domain)
			switch {
			case err == nil:
				exists, err := s.store.BoughtDomainExists(o.Domain)
				if err != nil {
					s.log.ErrorContext(ctx, "domains: bought domains could not be read; the next sweep tries again", "order_id", o.ID, "err", err)
					return
				}
				if ownedByOrder(o, o.ID, d, exists) {
					s.recordBought(sctx, o, d)
					return
				}
				s.refundNotOurs(sctx, o, d)
			case registrar.CodeOf(err) == registrar.CodeNotFound:
				if err := s.store.RetryDomainLater(o.ID, now, "", now); err != nil {
					s.log.ErrorContext(ctx, "domains: a stuck order could not be put back to try again", "order_id", o.ID, "err", err)
				}
			default:
				s.log.WarnContext(ctx, "domains: the registrar did not answer about a stuck order; the next sweep asks again", "order_id", o.ID, "err", errText(err))
			}
		}()
	}
	return nil
}

// sweepDomainRefunds is step d.
func (s *Server) sweepDomainRefunds(ctx context.Context, now time.Time) error {
	orders, err := s.store.DomainOrdersIn(domainRefunding, domainSweepBatch)
	if err != nil {
		return err
	}
	for _, o := range orders {
		if ctx.Err() != nil {
			return nil
		}
		if o.NextTryAt != nil && now.Before(*o.NextTryAt) {
			continue
		}
		func() {
			sctx, cancel := context.WithTimeout(ctx, domainSweepBound)
			defer cancel()
			s.refundDomainOrder(sctx, o)
		}()
	}
	return nil
}
