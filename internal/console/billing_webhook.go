package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe"
)

// Stripe's webhook (billing spec §5.4) and the checkout it applies. The
// webhook and /billing/return share applyCheckout, which records a payment
// once however often, and in whatever order, the two arrive.

// The Stripe event types the webhook acts on. Every other type is answered
// 200 and dropped before anything is written.
const (
	evCheckoutCompleted  = "checkout.session.completed"
	evCheckoutAsyncPaid  = "checkout.session.async_payment_succeeded"
	evCheckoutExpired    = "checkout.session.expired"
	evCheckoutAsyncFail  = "checkout.session.async_payment_failed"
	evSubCreated         = "customer.subscription.created"
	evSubUpdated         = "customer.subscription.updated"
	evSubDeleted         = "customer.subscription.deleted"
	evInvoicePaid        = "invoice.paid"
	evInvoiceFailed      = "invoice.payment_failed"
	evChargeRefunded     = "charge.refunded"
	stripeVersionProblem = "stripe-version"
)

// handledEvents are the types handleEvent has a case for.
var handledEvents = map[string]bool{
	evCheckoutCompleted: true,
	evCheckoutAsyncPaid: true,
	evCheckoutExpired:   true,
	evCheckoutAsyncFail: true,
	evSubCreated:        true,
	evSubUpdated:        true,
	evSubDeleted:        true,
	evInvoicePaid:       true,
	evInvoiceFailed:     true,
	evChargeRefunded:    true,
}

// stripeWebhook is POST /api/stripe/webhook, in §5.4's order: the
// signature on the raw body first (a bad one is 400 and changes nothing); an
// event for another API version is still handled, with a problem on Health
// (a 400 would make Stripe retry and in time turn the endpoint off); an
// event of the other mode, or of a type not handled, is 200 and dropped; an
// event id handled before is 200 and does nothing; otherwise it is handled,
// and its id recorded only after that succeeds. A handling error answers
// 500, so Stripe tries again.
func (s *Server) stripeWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	body, err := io.ReadAll(r.Body) // capped at stripe.MaxWebhookBody by sessionAndCSRF
	if err != nil {
		s.log.WarnContext(ctx, "billing: a webhook call's body could not be read", "err", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	ev, err := s.billing.Webhook.ConstructEvent(body, r.Header.Get("Stripe-Signature"))
	switch {
	case errors.Is(err, stripe.ErrVersionMismatch):
		s.raiseProblem(ctx, stripeVersionProblem, problemStripeVersion, 0,
			fmt.Sprintf("Stripe sent an event rendered for API version %q; this console reads %s. In the Stripe dashboard, delete the webhook endpoint, then run hatchyard console billing-setup to make it again at the right version.",
				capLen(ev.APIVersion, 40), stripe.APIVersion))
	case err != nil:
		s.log.WarnContext(ctx, "billing: a webhook call was refused: its signature is missing, wrong or too old, or it is not a Stripe event", "err", err)
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	default:
		s.clearProblem(ctx, stripeVersionProblem)
	}
	if ev.Livemode != s.billing.Stripe.Live() {
		s.log.WarnContext(ctx, "billing: a webhook event of the other Stripe mode was ignored", "event_id", ev.ID, "livemode", ev.Livemode)
		w.WriteHeader(http.StatusOK)
		return
	}
	if !handledEvents[ev.Type] {
		w.WriteHeader(http.StatusOK)
		return
	}
	seen, err := s.store.StripeEventSeen(ev.ID)
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the webhook's handled events could not be read; Stripe sends this one again", "event_id", ev.ID, "err", err)
		http.Error(w, "try again", http.StatusInternalServerError)
		return
	}
	if seen {
		w.WriteHeader(http.StatusOK)
		return
	}
	if err := s.handleEvent(ctx, ev); err != nil {
		s.log.ErrorContext(ctx, "billing: a webhook event could not be handled; Stripe sends it again", "event_id", ev.ID, "type", ev.Type, "err", err)
		http.Error(w, "try again", http.StatusInternalServerError)
		return
	}
	// Recorded only once handled: a restart in between leaves the event
	// unrecorded, so Stripe's retry handles it again (handling is
	// idempotent). A record that fails costs only a repeat.
	if _, err := s.store.NoteStripeEvent(ev.ID, ev.Type, s.now()); err != nil {
		s.log.ErrorContext(ctx, "billing: a handled webhook event could not be recorded; a repeat of it is handled again, harmlessly", "event_id", ev.ID, "err", err)
	}
	w.WriteHeader(http.StatusOK)
}

// handleEvent acts on one verified, first-seen event. An error means "try
// again later": the webhook leaves the event unrecorded so Stripe's retry is
// handled.
// What can never succeed (an object that does not decode) is logged and
// counts as handled.
func (s *Server) handleEvent(ctx context.Context, ev *stripe.Event) error {
	switch ev.Type {
	case evCheckoutCompleted, evCheckoutAsyncPaid:
		cs, ok := s.eventSession(ctx, ev)
		switch {
		case !ok:
			return nil
		case cs.Mode == "subscription":
			return s.applyCheckout(ctx, cs, ev.Created)
		case cs.Mode == "setup":
			// A new card, from Update card (billing_manage.go).
			_, err := s.applyCardSetup(ctx, cs, 0)
			return err
		case cs.Mode == "payment":
			// Payment mode is domain buying's (domains_register.go). It
			// is applied with domain buying off too: a paid domain is
			// registered or refunded, never dropped.
			return s.applyDomainCheckout(ctx, cs)
		}
		return nil
	case evCheckoutExpired, evCheckoutAsyncFail:
		// A delayed payment that failed ends the checkout like an expiry:
		// the admin may choose a plan, or buy the domain, again.
		cs, ok := s.eventSession(ctx, ev)
		switch {
		case !ok:
			return nil
		case cs.Mode == "payment":
			return s.expireDomainCheckout(ctx, cs)
		}
		return s.store.ExpireCheckout(cs.ID)
	case evSubCreated, evSubUpdated, evSubDeleted:
		var obj struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(ev.Data.Object, &obj); err != nil || obj.ID == "" {
			s.log.ErrorContext(ctx, "billing: a webhook event's subscription could not be read, so it was dropped", "event_id", ev.ID, "type", ev.Type)
			return nil
		}
		return s.syncSubscription(ctx, obj.ID, ev.Created)
	case evInvoicePaid, evInvoiceFailed:
		var in stripe.Invoice
		if err := json.Unmarshal(ev.Data.Object, &in); err != nil || in.ID == "" {
			s.log.ErrorContext(ctx, "billing: a webhook event's invoice could not be read, so it was dropped", "event_id", ev.ID, "type", ev.Type)
			return nil
		}
		subID := in.SubscriptionID()
		if subID == "" {
			return nil // not a plan's invoice
		}
		if err := s.syncSubscription(ctx, subID, ev.Created); err != nil {
			return err
		}
		if ev.Type == evInvoiceFailed {
			return s.mailPlanDeclined(ctx, ev.ID, subID)
		}
	case evChargeRefunded:
		return s.domainChargeRefunded(ctx, ev)
	}
	return nil
}

// eventSession decodes the Checkout Session an event carries.
func (s *Server) eventSession(ctx context.Context, ev *stripe.Event) (*stripe.CheckoutSession, bool) {
	var cs stripe.CheckoutSession
	if err := json.Unmarshal(ev.Data.Object, &cs); err != nil || cs.ID == "" {
		s.log.ErrorContext(ctx, "billing: a webhook event's Checkout Session could not be read, so it was dropped", "event_id", ev.ID, "type", ev.Type)
		return nil, false
	}
	return &cs, true
}

// Console problem keys of applyCheckout.
func checkoutMismatchKey(sessionID string) string { return "checkout-mismatch:" + sessionID }
func planUnknownKey(checkoutID string) string     { return "plan-unknown:" + checkoutID }
func paidTwiceKey(checkoutID string) string       { return "paid-twice:" + checkoutID }

// applyCheckout records the paid Checkout Session cs once, for the webhook
// (stamp: the event's time) and /billing/return (stamp: the session's own
// time, R7). The team comes from the console's checkout row, which the
// session must match; the session alone is never trusted. It needs a paid
// subscription-mode session whose subscription is on the row's plan. The
// customer, the subscription, the team's plan tier and the paid checkout are
// written in one transaction, before any server is ordered, so the server
// boots on the paid tier. Then a team with nothing to run on gets its server
// (placeOrder, whose failures the sweep retries). An error means "try again".
func (s *Server) applyCheckout(ctx context.Context, cs *stripe.CheckoutSession, stamp int64) error {
	row, err := s.store.CheckoutBySession(cs.ID)
	if errors.Is(err, ErrNotFound) {
		s.log.InfoContext(ctx, "billing: a Checkout Session the console did not start was ignored", "session", cs.ID)
		return nil
	}
	if err != nil {
		return err
	}
	if cs.ClientReferenceID != row.ID || cs.Metadata["checkout_id"] != row.ID ||
		cs.Metadata["team_id"] != strconv.FormatInt(row.TeamID, 10) {
		s.raiseProblem(ctx, checkoutMismatchKey(cs.ID), problemCheckoutMismatch, row.TeamID,
			fmt.Sprintf("A payment's Checkout Session %s does not match the console's checkout %s (its reference or metadata differ), so nothing was applied. Check it in the Stripe dashboard.", cs.ID, row.ID))
		return nil
	}
	if cs.Mode != "subscription" || row.State != checkoutOpen {
		return nil
	}
	if cs.PaymentStatus != "paid" {
		if cs.Status == "complete" {
			// A delayed payment method: the admin is shown Setting up
			// until async_payment_succeeded (or _failed) comes.
			return s.store.MarkCheckoutPending(row.ID, s.now())
		}
		return nil
	}
	sub, err := s.billing.Stripe.GetSubscription(ctx, string(cs.Subscription))
	if err != nil {
		return err
	}
	if len(sub.Items.Data) == 0 || sub.Items.Data[0].Price.LookupKey != lookupKey(row.Plan, row.Interval) {
		got := "none"
		if len(sub.Items.Data) > 0 {
			got = capLen(sub.Items.Data[0].Price.LookupKey, 80)
		}
		s.raiseProblem(ctx, planUnknownKey(row.ID), problemPlanUnknown, row.TeamID,
			fmt.Sprintf("A team paid, but its subscription %s is on price %q, not the %s plan it chose (checkout %s), so nothing was applied. Check it in the Stripe dashboard.",
				sub.ID, got, lookupKey(row.Plan, row.Interval), row.ID))
		return nil
	}
	plan, _ := planByID(row.Plan)
	item := sub.Items.Data[0]
	paid := billingSub{TeamID: row.TeamID, SubscriptionID: sub.ID, Plan: row.Plan, Interval: row.Interval,
		Status: stripeStatus(sub.Status), PeriodEnd: time.Unix(item.CurrentPeriodEnd, 0).UTC(),
		CancelAtPeriodEnd: sub.CancelAtPeriodEnd, StripeUpdated: stamp}
	applied, err := s.store.ApplyPaidCheckout(row, string(cs.Customer), paid, plan.Tier, s.now())
	if errors.Is(err, errLiveSubscription) {
		// Paid twice (two tabs, or Back): the checkout is claimed and nothing
		// else changes. Refunds are made by hand in Stripe.
		s.log.WarnContext(ctx, "billing: a team that already has a plan paid again; refund the payment in Stripe", "team_id", row.TeamID, "checkout_id", row.ID)
		s.raiseProblem(ctx, paidTwiceKey(row.ID), problemPaidTwice, row.TeamID,
			fmt.Sprintf("A team that already has a plan paid again (checkout %s, subscription %s). Cancel the new subscription and refund it in the Stripe dashboard.", row.ID, sub.ID))
		return nil
	}
	if err != nil || !applied {
		return err
	}
	s.afterSync(ctx, paid)
	s.audit(row.AccountID, "billing_paid", "checkout "+row.ID+" plan "+row.Plan+" "+row.Interval)
	needs, err := s.teamNeedsServer(row.TeamID)
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the team's orders could not be read; the sweep orders its server", "team_id", row.TeamID, "err", err)
		return nil
	}
	if !needs {
		s.afterPayment(ctx, row.TeamID)
		return nil
	}
	req, err := s.paidOrderRequest(row)
	if err == nil {
		_, err = s.placeOrder(ctx, req)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the paid server could not be ordered yet; the sweep tries again", "team_id", row.TeamID, "checkout_id", row.ID, "err", err)
	}
	return nil
}

// Console problem keys of subscription sync.
func subPlanUnknownKey(subID string) string { return "plan-unknown-sub:" + subID }
func planUnpaidKey(teamID int64) string     { return "plan-unpaid:" + strconv.FormatInt(teamID, 10) }
func planEndedKey(teamID int64) string      { return "plan-ended:" + strconv.FormatInt(teamID, 10) }

// syncSubscription brings the console's copy of the Stripe subscription
// subID up to date: it reads the subscription again (an event's object may
// be older than Stripe's present state), maps its status (R12: only active
// and trialing count as paid; a status Stripe adds later is past_due), takes
// plan and interval from items[0]'s lookup key, and writes it with
// UpdateSubscription, which keeps a newer stamp and never lowers Enterprise.
// stamp is the event's created time (R7), never the console's clock. A
// lookup key the catalogue does not know keeps the stored plan and opens
// problemPlanUnknown; the status is still written. A subscription the
// console does not hold (another team's old one, one made outside the
// console, or one whose checkout is not applied yet) is logged and does
// nothing. An error means "try again".
func (s *Server) syncSubscription(ctx context.Context, subID string, stamp int64) error {
	row, err := s.store.SubscriptionByStripeID(subID)
	if errors.Is(err, ErrNotFound) {
		s.log.InfoContext(ctx, "billing: an event for a subscription the console does not hold was ignored", "subscription", subID)
		return nil
	}
	if err != nil {
		return err
	}
	sub, err := s.billing.Stripe.GetSubscription(ctx, subID)
	var se *stripe.Error
	if errors.As(err, &se) && se.Code == "resource_missing" {
		s.log.WarnContext(ctx, "billing: Stripe no longer has a subscription the console holds; nothing was changed", "subscription", subID, "team_id", row.TeamID)
		return nil
	}
	if err != nil {
		return err
	}
	next := row
	next.Status = stripeStatus(sub.Status)
	next.CancelAtPeriodEnd = sub.CancelAtPeriodEnd
	next.StripeUpdated = stamp
	got := "none"
	if len(sub.Items.Data) > 0 {
		item := sub.Items.Data[0]
		got = capLen(item.Price.LookupKey, 80)
		if item.CurrentPeriodEnd > 0 {
			next.PeriodEnd = time.Unix(item.CurrentPeriodEnd, 0).UTC()
		}
	}
	planID, interval, known := "", "", false
	if len(sub.Items.Data) > 0 {
		planID, interval, known = parseLookupKey(sub.Items.Data[0].Price.LookupKey)
	}
	if known {
		next.Plan, next.Interval = planID, interval
	}
	var tier string
	if plan, ok := planByID(next.Plan); ok {
		tier = plan.Tier
	} else if tier, err = s.store.TeamPlan(row.TeamID); err != nil {
		return err
	}
	written, err := s.store.UpdateSubscription(next, tier, s.now())
	if err != nil {
		return err
	}
	if !written {
		s.log.InfoContext(ctx, "billing: an older or out-of-order subscription event was not written", "subscription", subID, "team_id", row.TeamID, "stamp", stamp)
		return nil
	}
	if known {
		s.clearProblem(ctx, subPlanUnknownKey(subID))
	} else {
		s.raiseProblem(ctx, subPlanUnknownKey(subID), problemPlanUnknown, row.TeamID,
			fmt.Sprintf("Subscription %s is on price %q, which is not one of this console's plans, so the team's plan was left at %s %s. Its status is still kept up to date. Put it back on a Hatchyard price in the Stripe dashboard.",
				subID, got, row.Plan, row.Interval))
	}
	if next.Status != row.Status {
		s.audit(0, "billing_status", fmt.Sprintf("team %d subscription %s %s -> %s", row.TeamID, subID, row.Status, next.Status))
	}
	if stored, err := s.store.Subscription(row.TeamID); err == nil {
		next = stored
	}
	s.afterSync(ctx, next)
	return nil
}

// afterSync runs after the team's subscription row is written, by the
// webhook or a paid checkout. Stopping an unpaid workspace and ending a
// canceled one are not built yet (Tasks 9 and 10, after launch): until they
// are, nothing is stopped or deleted, and a console problem tells the owner
// a team is unpaid or its plan has ended while its workspace keeps running.
// Task 9 holds and releases the workspace here (holdReasonFor); Task 10
// deletes from the billing sweep.
func (s *Server) afterSync(ctx context.Context, sub billingSub) {
	if sub.Status == subUnpaid {
		s.raiseProblem(ctx, planUnpaidKey(sub.TeamID), problemPlanUnpaid, sub.TeamID,
			fmt.Sprintf("Stripe marks the plan unpaid: every retry of its payment was declined (subscription %s). The workspace keeps running, because stopping unpaid workspaces is not built yet. Stop its apps by hand if it should not run, or wait for a team admin to update the card.", sub.SubscriptionID))
	} else {
		s.clearProblem(ctx, planUnpaidKey(sub.TeamID))
	}
	if sub.Status == subCanceled {
		ended := sub.PeriodEnd
		if sub.EndedAt != nil {
			ended = *sub.EndedAt
		}
		s.raiseProblem(ctx, planEndedKey(sub.TeamID), problemPlanEnded, sub.TeamID,
			fmt.Sprintf("The plan ended on %s (subscription %s). The workspace keeps running and its data is kept, because ending plans is not built yet. Stop or remove it by hand when it should go.",
				ended.UTC().Format("2 January 2006"), sub.SubscriptionID))
	} else {
		s.clearProblem(ctx, planEndedKey(sub.TeamID))
	}
}

// Plan payment declined (§7.3): the email to each team admin when a plan's
// payment is declined.
const (
	planDeclinedSubject = "Your Hatchyard payment didn't go through"
	planDeclinedBody    = "We couldn't take %s payment for your hosting plan. Your workspace keeps running for now. Update your card: %s/billing"
)

// planDeclinedKey is the outbox key of one declined attempt's email to one
// admin: a replayed event queues nothing more.
func planDeclinedKey(eventID string, accountID int64) string {
	return "plan-declined:" + eventID + ":" + strconv.FormatInt(accountID, 10)
}

// mailPlanDeclined queues the Plan payment declined email for the failed
// invoice event eventID to every admin of the team holding subscription
// subID. A subscription the console does not hold mails no one.
func (s *Server) mailPlanDeclined(ctx context.Context, eventID, subID string) error {
	sub, err := s.store.SubscriptionByStripeID(subID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	members, err := s.store.TeamMembers(sub.TeamID)
	if err != nil {
		return err
	}
	period := "this month's"
	if sub.Interval == intervalYear {
		period = "this year's"
	}
	body := fmt.Sprintf(planDeclinedBody, period, s.publicURL)
	now, sent := s.now(), 0
	for _, m := range members {
		if m.Role != RoleAdmin || m.Expired(now) {
			continue
		}
		if err := s.enqueueMail(planDeclinedKey(eventID, m.AccountID), m.Email, planDeclinedSubject, body); err != nil {
			return err
		}
		sent++
	}
	if sent == 0 {
		s.log.WarnContext(ctx, "billing: a plan's payment was declined but its team has no admin to tell", "team_id", sub.TeamID, "subscription", subID)
	}
	return nil
}
