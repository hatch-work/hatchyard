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
)

// checkoutExpiry is how long a Checkout Session stays open. Stripe refuses
// less than 30 minutes, counted from when it receives the request, so a
// minute more keeps the request's travel time from taking it under.
const checkoutExpiry = 31 * time.Minute

// planCard is one plan on Choose a plan.
type planCard struct {
	ID, Name    string
	Month, Year string // "$19 a month", "$190 a year"
	Lines       []string
}

// dollars is cents in whole dollars, such as "$19".
func dollars(cents int64) string { return "$" + strconv.FormatInt(cents/100, 10) }

// planCards are the catalogue's plans as Choose a plan shows them.
func planCards() []planCard {
	out := make([]planCard, 0, len(billingPlans))
	for _, p := range billingPlans {
		out = append(out, planCard{ID: p.ID, Name: p.Name, Month: dollars(p.MonthCents) + " a month",
			Year: dollars(p.YearCents) + " a year", Lines: p.Lines})
	}
	return out
}

// billingPlansPage is GET /billing/plans. Stripe's cancel address comes
// back here with ?cancelled=1.
func (s *Server) billingPlansPage(w http.ResponseWriter, r *http.Request) {
	if s.paymentPending(w, r, http.StatusOK) {
		return
	}
	notice := ""
	if r.URL.Query().Get("cancelled") == "1" {
		notice = plansCancelled
	}
	s.renderPlans(w, r, http.StatusOK, notice, "")
}

func (s *Server) renderPlans(w http.ResponseWriter, r *http.Request, status int, notice, errMsg string) {
	st := stateOf(r)
	w.Header().Set("Content-Security-Policy", billingCSP)
	s.render(w, status, "billing_plans", page{Title: plansTitle, Account: st.account, CSRF: st.session.CSRF, TeamAdmin: true,
		Notice: notice, Error: errMsg, Plans: planCards(), Message: plansIntro, PlanNote: plansStripeNote})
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
		s.renderPlans(w, r, http.StatusBadRequest, "", plansPickOne)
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
	key := lookupKey(plan.ID, interval)
	price, err := s.billing.Stripe.PriceByLookupKey(ctx, key)
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the price could not be read from Stripe", "lookup_key", key, "err", err)
		s.paymentsOff(w)
		return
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
			fmt.Sprintf("The Stripe price %s (%s) does not match the plan's %d cents a %s, so checkouts for it are refused. Run hatchyard console billing-setup.",
				key, got, want, interval))
		s.paymentsOff(w)
		return
	}
	s.clearProblem(ctx, priceMismatchKey(key))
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
