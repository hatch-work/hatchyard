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
	stripeVersionProblem = "stripe-version"
)

// handledEvents are the types handleEvent has a case for.
var handledEvents = map[string]bool{
	evCheckoutCompleted: true,
	evCheckoutAsyncPaid: true,
	evCheckoutExpired:   true,
	evCheckoutAsyncFail: true,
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
		if !ok || cs.Mode != "subscription" {
			return nil // payment mode is domain buying's, later
		}
		return s.applyCheckout(ctx, cs, ev.Created)
	case evCheckoutExpired, evCheckoutAsyncFail:
		// A delayed payment that failed ends the checkout like an expiry:
		// the admin may choose a plan again.
		cs, ok := s.eventSession(ctx, ev)
		if !ok {
			return nil
		}
		return s.store.ExpireCheckout(cs.ID)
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
