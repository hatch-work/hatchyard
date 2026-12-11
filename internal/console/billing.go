package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe"
)

// BillingConfig turns billing on: team admins pay for hosting through
// Stripe Checkout. nil means billing is off: no billing route is registered,
// there is no Billing link, plan in /api/workspace is null, and ordering
// works as before.
type BillingConfig struct {
	// Stripe calls Stripe with the key HATCHYARD_CONSOLE_STRIPE_KEY_FILE
	// names.
	Stripe *stripe.Client
	// Webhook checks the signatures of Stripe's webhook calls with the
	// secret HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE names. New sets
	// its clock to the console's.
	Webhook *stripe.Webhook
}

// checkBilling refuses a billing setup the console cannot serve (R6). A
// payment makes a server, so billing needs ordering, and every ordered
// server gets its own name, so it needs workspace names too.
func checkBilling(b *BillingConfig, p *ProvisionConfig) error {
	if b.Stripe == nil || b.Webhook == nil {
		return errors.New("billing needs both HATCHYARD_CONSOLE_STRIPE_KEY_FILE and HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE")
	}
	if p == nil {
		return errors.New("billing makes a server for each payment, so it needs ordering servers: set HATCHYARD_CONSOLE_DO_TOKEN_FILE, or turn billing off")
	}
	if p.Names == nil {
		return errors.New("billing makes a server for each payment, and each one needs its own name: set HATCHYARD_WORKSPACE_DOMAIN and HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE, or turn billing off")
	}
	return nil
}

// requireBillingAdmin serves h to a team admin. A browser that is not
// signed in goes to the sign-in page. Anyone else, an account in no team or
// whose access ended included, gets the console's plain "Page not found",
// never a 403, so the billing pages are not shown to exist.
func (s *Server) requireBillingAdmin(h http.HandlerFunc) http.HandlerFunc {
	return s.requireSignedIn(func(w http.ResponseWriter, r *http.Request) {
		if m := stateOf(r).member; m == nil || m.Expired(s.now()) || m.Role != RoleAdmin {
			s.notFound(w)
			return
		}
		h(w, r)
	})
}

// notFound is the console's catch-all "Page not found".
func (s *Server) notFound(w http.ResponseWriter) {
	s.message(w, http.StatusNotFound, "Page not found", "There is no page at this address. Go to the start page.")
}

// withBrowserSession finds the session of a GET on one of ssoRoutes through
// the Lax sign-in cookie when the Strict cookie is missing, as it is when
// the browser comes back from Stripe (another site).
func (s *Server) withBrowserSession(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h(w, withState(r, s.browserSession(w, r)))
	}
}

// billingCSP is the policy of billing pages whose forms end at Stripe.
var billingCSP = cspWith("https://checkout.stripe.com", "https://billing.stripe.com")

// Billing's words (spec §5.6).
const (
	plansTitle      = "Choose a hosting plan"
	plansIntro      = "Your workspace is made as soon as the payment goes through. You can change or cancel the plan at any time in Billing."
	plansStripeNote = "Payments are handled by Stripe. We never see your card number."
	plansCancelled  = "Nothing was charged."
	plansPickOne    = "Choose a plan and how often to pay, then continue to payment."
	enterpriseLine  = "Your team is on Enterprise. Billing is arranged with us directly."
	noRoomLine      = "We can't take new workspaces right now, so nothing was charged. Please try again later."
	paymentsOffLine = "Payments can't be taken right now. Please try again later."
	// pendingTitle and linePaymentPending: Stripe completed a checkout whose
	// payment is still being confirmed.
	pendingTitle       = "Setting up"
	linePaymentPending = "Your payment is being confirmed. We set up your workspace as soon as it goes through; you can leave this page."

	// The Billing page and Change plan (spec §5.6).
	billingTitle        = "Billing"
	changeTitle         = "Change plan"
	changeIntro         = "A change is charged straight away, for the rest of the current period. Your new plan starts once that payment goes through."
	lineChangePending   = "Your new plan starts once the payment for it goes through."
	lineSamePlan        = "Your team is already on this plan. Choose another plan, or another way to pay."
	lineUpdateCardFirst = "Update your card first, then change the plan."
	lineChangeOff       = "Your plan was not changed, and nothing was charged. Please try again later."
	lineCardDeclined    = "Your card was declined, so your plan was not changed. Update your card in Manage payment and invoices, then try again."
	linePortalOff       = "Payment settings can't be opened right now. Please try again later."
)

// checkoutExpiry is how long a Checkout Session stays open. Stripe refuses
// less than 30 minutes, counted from when it receives the request, so a
// minute more keeps the request's travel time from taking it under.
const checkoutExpiry = 31 * time.Minute

// planCard is one plan on Choose a plan. Current is the interval the team
// pays this plan by, "" for a plan it is not on.
type planCard struct {
	ID, Name    string
	Month, Year string // "$19 a month", "$190 a year"
	Lines       []string
	Current     string
}

// planCards are the catalogue's plans as Choose a plan shows them, with
// current's plan marked when the team has one.
func planCards(current *billingSub) []planCard {
	out := make([]planCard, 0, len(billingPlans))
	for _, p := range billingPlans {
		c := planCard{ID: p.ID, Name: p.Name, Month: dollars(p.MonthCents) + " a month",
			Year: dollars(p.YearCents) + " a year", Lines: p.Lines}
		if current != nil && current.Plan == p.ID {
			c.Current = current.Interval
		}
		out = append(out, c)
	}
	return out
}

// billingPlansPage is GET /billing/plans. Stripe's cancel address comes
// back here with ?cancelled=1. A team with a live plan changes it here
// instead (POST /billing/plan); while its payment did not go through, or on
// Enterprise, Billing says what to do.
func (s *Server) billingPlansPage(w http.ResponseWriter, r *http.Request) {
	sub, enterprise, err := s.liveSubscription(stateOf(r).member.TeamID)
	if err != nil {
		panic(err)
	}
	switch {
	case enterprise || (sub != nil && sub.Status != subActive):
		http.Redirect(w, r, "/billing", http.StatusSeeOther)
		return
	case sub != nil:
		s.renderPlans(w, r, http.StatusOK, sub, "", "")
		return
	}
	if s.paymentPending(w, r, http.StatusOK) {
		return
	}
	notice := ""
	if r.URL.Query().Get("cancelled") == "1" {
		notice = plansCancelled
	}
	s.renderPlans(w, r, http.StatusOK, nil, notice, "")
}

// renderPlans draws Choose a plan, or Change plan when current is the
// team's live subscription.
func (s *Server) renderPlans(w http.ResponseWriter, r *http.Request, status int, current *billingSub, notice, errMsg string) {
	st := stateOf(r)
	w.Header().Set("Content-Security-Policy", billingCSP)
	p := page{Title: plansTitle, Account: st.account, CSRF: st.session.CSRF, TeamAdmin: true,
		Notice: notice, Error: errMsg, Plans: planCards(current), Message: plansIntro, PlanNote: plansStripeNote}
	if current != nil {
		p.Title, p.Message, p.ChangePlan = changeTitle, changeIntro, true
	}
	s.render(w, status, "billing_plans", p)
}

// billingCheckout is POST /billing/checkout: a new checkout row, the team's
// Stripe customer, a Checkout Session, then 303 to Stripe. Nothing is
// charged before Stripe's page, and every refusal here says so.
func (s *Server) billingCheckout(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := stateOf(r)
	teamID := st.member.TeamID
	plan, known := planByID(r.PostFormValue("plan"))
	interval := r.PostFormValue("interval")
	if !known || (interval != intervalMonth && interval != intervalYear) {
		s.renderPlans(w, r, http.StatusBadRequest, nil, "", plansPickOne)
		return
	}
	tier, err := s.store.TeamPlan(teamID)
	if err != nil {
		panic(err)
	}
	if tier == planEnterprise {
		s.message(w, http.StatusConflict, "Billing is arranged directly", enterpriseLine)
		return
	}
	switch sub, err := s.store.Subscription(teamID); {
	case err == nil && sub.Status != subCanceled:
		http.Redirect(w, r, "/billing", http.StatusSeeOther)
		return
	case err != nil && !errors.Is(err, ErrNotFound):
		panic(err)
	}
	if s.paymentPending(w, r, http.StatusConflict) {
		return
	}
	needs, err := s.teamNeedsServer(teamID)
	if err != nil {
		panic(err)
	}
	if needs {
		which, err := s.store.LiveOrderRoom(st.account.ID, s.orderLimits(), "")
		if err != nil {
			panic(err)
		}
		if which != "" {
			s.log.WarnContext(ctx, "billing: a checkout was refused because the limit on "+which+" is reached; nothing was charged", "team_id", teamID)
			s.message(w, http.StatusServiceUnavailable, "No room right now", noRoomLine)
			return
		}
	}
	price, ok := s.checkedPrice(ctx, plan, interval)
	if !ok {
		s.paymentsOff(w)
		return
	}
	rowID, err := newRowID()
	if err != nil {
		panic(err)
	}
	customer, err := s.store.BillingCustomer(teamID)
	if errors.Is(err, ErrNotFound) {
		customer, err = s.newStripeCustomer(ctx, teamID, st.account.Email, "customer:"+rowID)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the team's Stripe customer could not be read or made", "team_id", teamID, "err", err)
		s.paymentsOff(w)
		return
	}
	if err := s.store.CreateCheckout(billingCheckout{ID: rowID, TeamID: teamID, AccountID: st.account.ID,
		Plan: plan.ID, Interval: interval, CreatedAt: s.now()}); err != nil {
		panic(err)
	}
	team := strconv.FormatInt(teamID, 10)
	params := stripe.CheckoutSessionParams{
		Mode: "subscription", Customer: customer, ClientReferenceID: rowID,
		SuccessURL: s.publicURL + "/billing/return?c=" + rowID,
		CancelURL:  s.publicURL + "/billing/plans?cancelled=1",
		LineItems:  []stripe.LineItem{{Price: price.ID, Quantity: 1}},
		ExpiresAt:  s.now().Add(checkoutExpiry),
		Metadata:   map[string]string{"team_id": team, "checkout_id": rowID},
		// The subscription carries its team, for the Stripe dashboard.
		SubscriptionMetadata: map[string]string{"team_id": team},
	}
	cs, err := s.billing.Stripe.CreateCheckoutSession(ctx, params, rowID)
	if customerMissing(err) {
		// The stored customer was deleted in Stripe: make it again, once.
		s.log.WarnContext(ctx, "billing: the team's Stripe customer is gone; a new one is made", "team_id", teamID)
		if params.Customer, err = s.newStripeCustomer(ctx, teamID, st.account.Email, "customer:"+rowID+":2"); err == nil {
			cs, err = s.billing.Stripe.CreateCheckoutSession(ctx, params, rowID+":2")
		}
	}
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the Checkout Session could not be made", "team_id", teamID, "checkout_id", rowID, "err", err)
		s.paymentsOff(w)
		return
	}
	if err := s.store.SetCheckoutSession(rowID, cs.ID); err != nil {
		s.log.ErrorContext(ctx, "billing: the Checkout Session could not be recorded, so it is not used", "checkout_id", rowID, "err", err)
		s.paymentsOff(w)
		return
	}
	s.audit(st.account.ID, "billing_checkout", "checkout "+rowID+" plan "+plan.ID+" "+interval)
	seeOther(w, cs.URL)
}

// checkedPrice is the Stripe price of plan and interval, read by its
// lookup key. ok is false, with the cause logged, when Stripe cannot be read
// or the price differs from the catalogue; a difference also raises a
// problem, so nobody pays an amount the console did not show.
func (s *Server) checkedPrice(ctx context.Context, plan billingPlan, interval string) (price *stripe.Price, ok bool) {
	key := lookupKey(plan.ID, interval)
	price, err := s.billing.Stripe.PriceByLookupKey(ctx, key)
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the price could not be read from Stripe", "lookup_key", key, "err", err)
		return nil, false
	}
	want := plan.MonthCents
	if interval == intervalYear {
		want = plan.YearCents
	}
	if price.UnitAmount == nil || *price.UnitAmount != want || price.Recurring == nil || price.Recurring.Interval != interval {
		got := "no amount"
		if price.UnitAmount != nil {
			got = strconv.FormatInt(*price.UnitAmount, 10) + " cents"
		}
		s.raiseProblem(ctx, priceMismatchKey(key), problemPriceMismatch, 0,
			fmt.Sprintf("The Stripe price %s (%s) does not match the plan's %d cents a %s, so checkouts and plan changes for it are refused. Run hatchyard console billing-setup.",
				key, got, want, interval))
		return nil, false
	}
	s.clearProblem(ctx, priceMismatchKey(key))
	return price, true
}

// paymentPending answers with Setting up, and reports true, when the
// requester's team has a checkout whose payment is being confirmed: no new
// checkout is offered meanwhile, so nobody pays twice.
func (s *Server) paymentPending(w http.ResponseWriter, r *http.Request, status int) bool {
	st := stateOf(r)
	pending, err := s.store.CheckoutPending(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	if pending {
		s.render(w, status, "message", page{Title: pendingTitle, Message: linePaymentPending, Account: st.account,
			CSRF: st.session.CSRF, ToWorkspaces: true})
	}
	return pending
}

// paymentsOff answers a checkout that cannot go to Stripe.
func (s *Server) paymentsOff(w http.ResponseWriter) {
	s.message(w, http.StatusServiceUnavailable, "Payments are unavailable", paymentsOffLine)
}

// priceMismatchKey is the console problem key of a lookup key whose Stripe
// price differs from the catalogue.
func priceMismatchKey(lookupKey string) string { return "price-mismatch:" + lookupKey }

// customerMissing reports whether err is Stripe saying the customer given
// does not exist.
func customerMissing(err error) bool {
	var se *stripe.Error
	return errors.As(err, &se) && se.Code == "resource_missing" &&
		(se.Param == "customer" || strings.Contains(strings.ToLower(se.Message), "customer"))
}

// newStripeCustomer makes the team's Stripe customer with the paying
// admin's email, records it, and returns its id.
func (s *Server) newStripeCustomer(ctx context.Context, teamID int64, email, idemKey string) (string, error) {
	t, err := s.store.Team(teamID)
	if err != nil {
		return "", err
	}
	c, err := s.billing.Stripe.CreateCustomer(ctx, stripe.CustomerParams{Email: email, Name: t.Name,
		Metadata: map[string]string{"team_id": strconv.FormatInt(teamID, 10)}}, idemKey)
	if err != nil {
		return "", err
	}
	if err := s.store.PutBillingCustomer(teamID, c.ID, s.now()); err != nil {
		return "", err
	}
	return c.ID, nil
}

// billingReturn is GET /billing/return?c=<checkout>, Stripe's success
// address. It applies the session as the webhook would, so nobody waits for
// the webhook, then sends the browser back to the app its session
// remembered, or to the overview (Setting up).
func (s *Server) billingReturn(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := stateOf(r)
	c, err := s.store.Checkout(st.member.TeamID, r.URL.Query().Get("c"))
	if errors.Is(err, ErrNotFound) {
		s.notFound(w)
		return
	}
	if err != nil {
		panic(err)
	}
	if c.State == checkoutOpen && c.SessionID != "" {
		cs, err := s.billing.Stripe.GetCheckoutSession(ctx, c.SessionID)
		if err == nil {
			if cs.Status == "complete" {
				// Paid or being confirmed: until the payment is applied,
				// the team is shown Setting up, never Choose a plan.
				if err := s.store.MarkCheckoutPending(c.ID, s.now()); err != nil {
					s.log.ErrorContext(ctx, "billing: a completed checkout could not be marked as being confirmed", "checkout_id", c.ID, "err", err)
				}
			}
			// R7: the session's own time, never the console's clock.
			err = s.applyCheckout(ctx, cs, cs.Created)
		}
		if err != nil {
			s.log.ErrorContext(ctx, "billing: the payment could not be applied on return; the webhook applies it", "checkout_id", c.ID, "err", err)
		}
		if s.paymentPending(w, r, http.StatusOK) {
			return
		}
	}
	seeOther(w, s.clientReturnURL(ctx, st.session, "/workspaces"))
}

// teamUnplaced reports whether teamID has nothing to run on and nothing on
// its way (R4): no subscription row, no install, no live order, no payment
// being confirmed, and not Enterprise. Only such a team is sent to Choose a
// plan.
func (s *Server) teamUnplaced(teamID int64) (bool, error) {
	tier, err := s.store.TeamPlan(teamID)
	if err != nil || tier == planEnterprise {
		return false, err
	}
	if pending, err := s.store.CheckoutPending(teamID); err != nil || pending {
		return false, err
	}
	switch _, err := s.store.Subscription(teamID); {
	case err == nil:
		return false, nil
	case !errors.Is(err, ErrNotFound):
		return false, err
	}
	ins, err := s.store.ListInstalls(teamID)
	if err != nil || len(ins) > 0 {
		return false, err
	}
	return s.teamNeedsServer(teamID)
}

// afterPayment runs when a team that keeps its server pays (R8). It does
// nothing until held workspaces exist (Task 9 releases the hold here).
func (s *Server) afterPayment(ctx context.Context, teamID int64) {}

// dataKept is how long a team's data is kept after its plan ended (R10).
const dataKept = 30 * 24 * time.Hour

// deleteAt is when an ended plan's data is deleted: the end (EndedAt) plus
// dataKept (R10). Only a canceled subscription has an end, so call it only
// for one.
func deleteAt(sub billingSub) time.Time {
	return sub.EndedAt.Add(dataKept)
}

// billingLine is the Billing page's status word and line for sub, held as
// teamBilling gives it, with deleteAt for an ended plan (spec §5.6).
func billingLine(sub billingSub, held string, deleteAt time.Time) (status, line string) {
	switch {
	case held == holdEnded:
		return shownLabel(shownStopped), lineEndedAdmin(deleteAt)
	case held == holdUnpaid:
		return shownLabel(shownStopped), lineUnpaidAdmin
	case sub.Status == subCanceled:
		// Not held yet, so the apps still run: never "Stopped" (ruling I1).
		return shownLabel(shownNeedsInput), lineCanceledAdmin
	case sub.Status == subPastDue || sub.Status == subUnpaid:
		return shownLabel(shownNeedsInput), linePastDueAdmin
	case sub.CancelAtPeriodEnd:
		// Nothing stops the workspace at the period end until holds are
		// built (Task 9), so the line promises no stop.
		return shownLabel(shownRunning), "Your plan ends on " + sub.PeriodEnd.Format(billingDate) +
			". Choose a plan to keep your workspace running after that."
	}
	return shownLabel(shownRunning), "Your plan renews on " + sub.PeriodEnd.Format(billingDate) + "."
}

// liveSubscription is teamID's subscription unless it is canceled, nil
// otherwise, and whether the team is on Enterprise (then always nil).
func (s *Server) liveSubscription(teamID int64) (sub *billingSub, enterprise bool, err error) {
	tier, err := s.store.TeamPlan(teamID)
	if err != nil || tier == planEnterprise {
		return nil, tier == planEnterprise, err
	}
	row, err := s.store.Subscription(teamID)
	if errors.Is(err, ErrNotFound) || (err == nil && row.Status == subCanceled) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &row, false, nil
}

// teamBilling is teamID's subscription, nil when it has none or is on
// Enterprise (billing never holds Enterprise), and why billing holds its
// workspace: the stored hold only. Until a hold is stored the apps still
// run, so a canceled plan alone is never shown as stopped.
func (s *Server) teamBilling(teamID int64) (*billingSub, string, error) {
	tier, err := s.store.TeamPlan(teamID)
	if err != nil || tier == planEnterprise {
		return nil, "", err
	}
	sub, err := s.store.Subscription(teamID)
	if errors.Is(err, ErrNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	held, _, err := s.store.Hold(teamID)
	if errors.Is(err, ErrNotFound) {
		held, err = "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return &sub, held, nil
}

// billingView is the Billing page.
type billingView struct {
	// Enterprise teams see only enterpriseLine.
	Enterprise bool
	Plan       string
	Price      string // "$19 a month"
	Status     string // the status word
	StClass    string // its dot (stClass)
	Line       string
	// NextPayment is the next payment's date, "" when none is due.
	NextPayment string
	// The first button: Action's words, posting to the portal when
	// ActionPortal is set, else a link to ActionHref.
	Action       string
	ActionPortal bool
	ActionHref   string
}

// billingViewOf is the Billing page of sub, held as teamBilling gives it.
func billingViewOf(sub billingSub, held string) billingView {
	var until time.Time
	if sub.Status == subCanceled && sub.EndedAt != nil {
		until = deleteAt(sub)
	}
	status, line := billingLine(sub, held, until)
	v := billingView{Status: status, Line: line}
	if p, ok := planByID(sub.Plan); ok {
		v.Plan = p.Name
		v.Price = dollars(p.MonthCents) + " a month"
		if sub.Interval == intervalYear {
			v.Price = dollars(p.YearCents) + " a year"
		}
	}
	switch status {
	case shownLabel(shownRunning):
		v.StClass = stClass(shownRunning)
	case shownLabel(shownNeedsInput):
		v.StClass = stClass(shownNeedsInput)
	default:
		v.StClass = stClass(shownStopped)
	}
	switch {
	case held == holdEnded || sub.Status == subCanceled:
		v.Action, v.ActionHref = "Choose a plan", "/billing/plans"
	case held == holdUnpaid || sub.Status == subPastDue || sub.Status == subUnpaid:
		v.Action, v.ActionPortal = "Update card", true
	case sub.CancelAtPeriodEnd:
		// Stripe's portal renews a plan set to end (F12).
		v.Action, v.ActionPortal = "Choose a plan", true
	default:
		v.Action, v.ActionHref = "Change plan", "/billing/plans"
		v.NextPayment = sub.PeriodEnd.Format(billingDate)
	}
	return v
}

// billingPage is GET /billing: the team's plan, its status and line, and
// the ways to change the plan and the card. A team with no plan is sent to
// Choose a plan; one whose payment is being confirmed sees Setting up.
func (s *Server) billingPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	team := st.member.TeamID
	w.Header().Set("Content-Security-Policy", billingCSP)
	p := page{Title: billingTitle, Account: st.account, CSRF: st.session.CSRF, TeamAdmin: true}
	tier, err := s.store.TeamPlan(team)
	if err != nil {
		panic(err)
	}
	if tier == planEnterprise {
		p.Billing = &billingView{Enterprise: true, Plan: planName(planEnterprise), Line: enterpriseLine}
		s.render(w, http.StatusOK, "billing", p)
		return
	}
	sub, held, err := s.teamBilling(team)
	if err != nil {
		panic(err)
	}
	if sub == nil || sub.Status == subCanceled {
		if s.paymentPending(w, r, http.StatusOK) {
			return
		}
	}
	if sub == nil {
		http.Redirect(w, r, "/billing/plans", http.StatusSeeOther)
		return
	}
	v := billingViewOf(*sub, held)
	p.Billing = &v
	if r.URL.Query().Get("changed") == "1" && sub.Status == subActive {
		p.Notice = lineChangePending
	}
	s.render(w, http.StatusOK, "billing", p)
}

// billingChangePlan is POST /billing/plan: the live subscription moves to
// another plan or interval, charged at once. Nothing is written here: the
// subscription's events bring the new plan once its payment goes through.
func (s *Server) billingChangePlan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := stateOf(r)
	row, enterprise, err := s.liveSubscription(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	switch {
	case enterprise:
		s.message(w, http.StatusConflict, "Billing is arranged directly", enterpriseLine)
		return
	case row == nil:
		http.Redirect(w, r, "/billing/plans", http.StatusSeeOther)
		return
	case row.Status != subActive:
		s.message(w, http.StatusConflict, "Update your card first", lineUpdateCardFirst)
		return
	}
	plan, known := planByID(r.PostFormValue("plan"))
	interval := r.PostFormValue("interval")
	if !known || (interval != intervalMonth && interval != intervalYear) {
		s.renderPlans(w, r, http.StatusBadRequest, row, "", plansPickOne)
		return
	}
	price, ok := s.checkedPrice(ctx, plan, interval)
	if !ok {
		s.message(w, http.StatusServiceUnavailable, "The plan was not changed", lineChangeOff)
		return
	}
	// Read the subscription again: Stripe's word, not the stored copy,
	// decides whether it can change and which item it changes.
	sub, err := s.billing.Stripe.GetSubscription(ctx, row.SubscriptionID)
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the subscription could not be read for a plan change", "team_id", row.TeamID, "subscription", row.SubscriptionID, "err", err)
		s.message(w, http.StatusServiceUnavailable, "The plan was not changed", lineChangeOff)
		return
	}
	if stripeStatus(sub.Status) != subActive {
		s.message(w, http.StatusConflict, "Update your card first", lineUpdateCardFirst)
		return
	}
	if len(sub.Items.Data) == 0 {
		s.log.ErrorContext(ctx, "billing: the subscription has no item to change", "team_id", row.TeamID, "subscription", sub.ID)
		s.message(w, http.StatusServiceUnavailable, "The plan was not changed", lineChangeOff)
		return
	}
	// Same plan, and the key, by Stripe's word, not the stored copy (ruling
	// I2): every applied or attempted change makes a new latest invoice, so
	// A to B, back to A and to B again before a sync are three requests,
	// while a double click reads the same subscription and is one.
	current := sub.Items.Data[0].Price.ID
	if current == price.ID {
		s.renderPlans(w, r, http.StatusBadRequest, row, "", lineSamePlan)
		return
	}
	idem := sub.ID + ":" + current + ":" + price.ID + ":" + string(sub.LatestInvoice)
	if _, err := s.billing.Stripe.ChangeSubscriptionPrice(ctx, sub.ID, sub.Items.Data[0].ID, price.ID, idem); err != nil {
		var se *stripe.Error
		if errors.As(err, &se) && se.Type == "card_error" {
			s.log.InfoContext(ctx, "billing: a plan change was declined", "team_id", row.TeamID, "subscription", sub.ID, "err", err)
			s.message(w, http.StatusPaymentRequired, "The plan was not changed", lineCardDeclined)
			return
		}
		s.log.ErrorContext(ctx, "billing: the plan could not be changed", "team_id", row.TeamID, "subscription", sub.ID, "err", err)
		s.message(w, http.StatusServiceUnavailable, "The plan was not changed", lineChangeOff)
		return
	}
	s.audit(st.account.ID, "billing_plan_change", "subscription "+sub.ID+" to "+plan.ID+" "+interval)
	seeOther(w, "/billing?changed=1")
}

// billingPortal is POST /billing/portal: a Stripe customer portal session
// for the team's customer, where the card, the invoices and cancelling
// are, then 303 to it. Stripe sends the browser back to Billing.
func (s *Server) billingPortal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := stateOf(r)
	team := st.member.TeamID
	customer, err := s.store.BillingCustomer(team)
	if errors.Is(err, ErrNotFound) {
		// Nobody in the team has paid yet: nothing to manage.
		http.Redirect(w, r, "/billing/plans", http.StatusSeeOther)
		return
	}
	if err != nil {
		panic(err)
	}
	key, err := newRowID()
	if err != nil {
		panic(err)
	}
	ps, err := s.billing.Stripe.CreatePortalSession(ctx, stripe.PortalSessionParams{Customer: customer,
		ReturnURL: s.publicURL + "/billing"}, "portal:"+key)
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the customer portal could not be opened", "team_id", team, "err", err)
		s.message(w, http.StatusServiceUnavailable, "Payment settings are unavailable", linePortalOff)
		return
	}
	seeOther(w, ps.URL)
}
