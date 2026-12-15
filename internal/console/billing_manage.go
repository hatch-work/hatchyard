package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe"
)

// Managing a plan in the console (owner, 2026-12-14): a team admin updates
// the card, reads the invoices, switches plan or how often to pay, and
// cancels at the end of the period or undoes that, all on the console's own
// pages. Stripe's customer portal is never used, and there is no Stripe.js:
// a new card is entered on a Stripe Checkout page in setup mode.
//
// Stripe's webhooks stay the source of truth for the subscription: an
// action here changes it at Stripe, and the stored copy follows when the
// event lands (syncSubscription). Until then Billing says "Updating…".

// The routes.
const (
	billingCardPath       = "/billing/card"
	billingCardReturnPath = "/billing/card/return"
	billingSwitchPath     = "/billing/plan"
	billingCancelPath     = "/billing/cancel"
	billingResumePath     = "/billing/resume"
)

// What Billing says after an action: /billing?done=<one of these>.
const (
	doneCard     = "card"
	doneCardPaid = "card-retry"
	doneCardKept = "card-kept"
	doneCardWait = "card-wait"
	donePlan     = "plan"
	doneCancel   = "cancel"
	doneResume   = "resume"
)

// The words of managing a plan.
const (
	noticeCardUpdated  = "Your card is updated. Your next payment uses it."
	noticeCardRetried  = "Your card is updated, and your last payment is being tried again with it. Updating…"
	noticeCardKept     = "Your card was not changed."
	noticeUpdating     = "Updating… This page shows the change in a moment."
	lineCardOff        = "Your card can't be changed right now, and nothing was charged. Please try again later."
	lineCancelOff      = "Your plan was not changed. Please try again later."
	lineNothingToUndo  = "Your plan is not set to end, so there is nothing to undo."
	lineChooseFirst    = "Choose a plan first. You enter your card when you pay for it."
	lineFormExpired    = "This form is out of date. Open Billing and try again."
	lineInvoicesOff    = "Invoices can't be shown right now. Please try again later."
	lineNoInvoices     = "No invoices yet."
	cardTitle          = "Update card"
	switchTitle        = "Switch plan"
	cancelTitle        = "Cancel plan"
	cancelButton       = "Cancel at the end of the period"
	keepTitle          = "Undo the cancel"
	cancelKeptNote     = "Your workspace keeps running until then, and its data is kept. You can undo this on Billing until that day."
	cancelNothingMore  = "Nothing more is charged."
	switchFailedNote   = "If the payment does not go through, your plan stays as it is and nothing changes."
	switchCancelNote   = "Your plan is still set to end on %s. Undo the cancel on Billing to have it renew."
	billingCurrencyUSD = "usd"
)

// invoicePageSize is how many invoices Billing lists at a time, with a
// "Load more" link to the next ones.
const invoicePageSize = 20

// billingReadTimeout bounds the Stripe reads that only add to the Billing
// page (the card on file and the invoices), so a slow Stripe does not hold
// the page.
const billingReadTimeout = 5 * time.Second

// invoiceIDPattern is a Stripe invoice id, as "Load more" carries it.
var invoiceIDPattern = regexp.MustCompile(`^in_[A-Za-z0-9]{1,64}$`)

// formKeyPattern is a form key: newRowID's 32 hex characters.
var formKeyPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// invoiceStatuses are the words and tones of an invoice's status, as plain
// text: only an invoice the admin must look at gets a tone. A draft is never
// listed: it is not final and has no page to open. An open invoice that
// Stripe already tried to charge is invoiceNotPaid instead of Due.
var invoiceStatuses = map[string]struct{ Word, Tone string }{
	"paid":          {"Paid", ""},
	"open":          {"Due", ""},
	"uncollectible": invoiceNotPaid,
	"void":          {"Cancelled", ""},
}

// invoiceNotPaid is an invoice whose payment did not go through.
var invoiceNotPaid = struct{ Word, Tone string }{"Not paid", "bad"}

// formKey is a new key for one rendering of a form that changes the plan
// at Stripe. The form posts it back, and it is part of the idempotency key:
// a double click sends the same key and changes the plan once, while a new
// visit to the page is a new request.
func formKey() string {
	k, err := newRowID()
	if err != nil {
		panic(err)
	}
	return k
}

// postedKey is the form key a POST carries, "" when it is missing or not
// one formKey makes.
func postedKey(r *http.Request) string {
	if k := r.PostFormValue("key"); formKeyPattern.MatchString(k) {
		return k
	}
	return ""
}

// --- the card ---

// billingCard is POST /billing/card: a Stripe Checkout Session in setup
// mode for the team's customer, then 303 to it. The card entered there
// becomes the one for the team's invoices and plan once the browser comes
// back (billingCardReturn) or the webhook says so (applyCardSetup).
func (s *Server) billingCard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := stateOf(r)
	team := st.member.TeamID
	key := postedKey(r)
	if key == "" {
		s.message(w, http.StatusBadRequest, cardTitle, lineFormExpired)
		return
	}
	sub, enterprise, err := s.liveSubscription(team)
	if err != nil {
		panic(err)
	}
	if enterprise {
		s.message(w, http.StatusConflict, "Billing is arranged directly", enterpriseLine)
		return
	}
	customer, err := s.store.BillingCustomer(team)
	if errors.Is(err, ErrNotFound) || (err == nil && sub == nil) {
		// Nothing to pay with a card yet: choosing a plan takes the card.
		s.message(w, http.StatusConflict, cardTitle, lineChooseFirst)
		return
	}
	if err != nil {
		panic(err)
	}
	teamID := strconv.FormatInt(team, 10)
	cs, err := s.billing.Stripe.CreateCheckoutSession(ctx, stripe.CheckoutSessionParams{
		Mode: "setup", Customer: customer, Currency: billingCurrencyUSD,
		SuccessURL: s.publicURL + billingCardReturnPath + "?s={CHECKOUT_SESSION_ID}",
		CancelURL:  s.publicURL + "/billing?done=" + doneCardKept,
		ExpiresAt:  s.now().Add(checkoutExpiry),
		Metadata:   map[string]string{"team_id": teamID, "purpose": "card"},
		// The setup intent carries its team too, for the Stripe dashboard.
		SetupIntentMetadata: map[string]string{"team_id": teamID},
	}, "card:"+teamID+":"+key)
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the card page could not be opened", "team_id", team, "err", err)
		s.message(w, http.StatusServiceUnavailable, "Your card was not changed", lineCardOff)
		return
	}
	s.audit(st.account.ID, "billing_card_checkout", "team "+teamID+" session "+cs.ID)
	seeOther(w, cs.URL)
}

// billingCardReturn is GET /billing/card/return?s=<session>, the setup
// Checkout's success address. It applies the card as the webhook would, so
// nobody waits for it, then shows Billing. A session that is not this
// team's is "Page not found".
func (s *Server) billingCardReturn(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := stateOf(r)
	team := st.member.TeamID
	id := r.URL.Query().Get("s")
	customer, err := s.store.BillingCustomer(team)
	if errors.Is(err, ErrNotFound) || !strings.HasPrefix(id, "cs_") {
		s.notFound(w)
		return
	}
	if err != nil {
		panic(err)
	}
	cs, err := s.billing.Stripe.GetCheckoutSession(ctx, id)
	var se *stripe.Error
	if errors.As(err, &se) && se.HTTPStatus == http.StatusNotFound {
		s.notFound(w)
		return
	}
	if err != nil {
		s.log.ErrorContext(ctx, "billing: a card session could not be read on return; the webhook applies it", "team_id", team, "err", err)
		seeOther(w, "/billing?done="+doneCardWait)
		return
	}
	if cs.Mode != "setup" || string(cs.Customer) != customer || cs.Metadata["team_id"] != strconv.FormatInt(team, 10) {
		s.notFound(w)
		return
	}
	if cs.Status != "complete" {
		seeOther(w, "/billing?done="+doneCardKept)
		return
	}
	retried, err := s.applyCardSetup(ctx, cs, st.account.ID)
	if err != nil {
		s.log.ErrorContext(ctx, "billing: a new card could not be applied on return; the webhook applies it", "team_id", team, "session", cs.ID, "err", err)
		seeOther(w, "/billing?done="+doneCardWait)
		return
	}
	if retried {
		seeOther(w, "/billing?done="+doneCardPaid)
		return
	}
	seeOther(w, "/billing?done="+doneCard)
}

// applyCardSetup makes the card a completed setup Checkout Session saved
// the default for the team's invoices (the customer's
// invoice_settings.default_payment_method) and for its plan (the
// subscription's default_payment_method, which Stripe uses first). It runs
// for the return page and for the webhook, in any order and as often as
// they come: every step has an idempotency key from the setup intent, and
// a card older than the one already the default is never put back. While
// a payment has not gone through, the open invoice is tried again with the
// new card, and retried is true. actor is the account audited, 0 for the
// webhook. An error means "try again".
func (s *Server) applyCardSetup(ctx context.Context, cs *stripe.CheckoutSession, actor int64) (retried bool, err error) {
	team, err := strconv.ParseInt(cs.Metadata["team_id"], 10, 64)
	if err != nil || cs.Mode != "setup" || cs.Status != "complete" || cs.SetupIntent == "" {
		s.log.InfoContext(ctx, "billing: a setup Checkout Session the console did not start, or not complete, was ignored", "session", cs.ID)
		return false, nil
	}
	customer, err := s.store.BillingCustomer(team)
	if errors.Is(err, ErrNotFound) {
		s.log.WarnContext(ctx, "billing: a card was saved for a team with no Stripe customer; nothing was changed", "team_id", team, "session", cs.ID)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if string(cs.Customer) != customer {
		s.log.WarnContext(ctx, "billing: a card was saved for another customer than the team's; nothing was changed", "team_id", team, "session", cs.ID)
		return false, nil
	}
	si, err := s.billing.Stripe.GetSetupIntent(ctx, string(cs.SetupIntent))
	if err != nil {
		return false, err
	}
	pm := si.PaymentMethod
	if si.Status != "succeeded" || pm.ID == "" || string(si.Customer) != customer {
		s.log.InfoContext(ctx, "billing: a setup intent did not save a card for the team; nothing was changed", "team_id", team, "setup_intent", si.ID, "status", si.Status)
		return false, nil
	}
	cust, err := s.billing.Stripe.GetCustomer(ctx, customer)
	if err != nil {
		return false, err
	}
	// The plan's subscription, nil when the team has none live.
	var sub *stripe.Subscription
	row, err := s.store.Subscription(team)
	switch {
	case errors.Is(err, ErrNotFound):
	case err != nil:
		return false, err
	default:
		if sub, err = s.billing.Stripe.GetSubscription(ctx, row.SubscriptionID); err != nil {
			return false, err
		}
		if stripeStatus(sub.Status) == subCanceled {
			sub = nil
		}
	}
	// The card payments use now: the plan's, else the customer's. A card
	// saved later than this one is never replaced by it (a late webhook).
	cur := cust.InvoiceSettings.DefaultPaymentMethod
	if sub != nil && sub.DefaultPaymentMethod.ID != "" {
		cur = sub.DefaultPaymentMethod
	}
	if cur.ID != pm.ID && cur.Object != nil && pm.Object != nil && cur.Object.Created > pm.Object.Created {
		s.log.InfoContext(ctx, "billing: a card older than the team's current one was not made the default", "team_id", team, "setup_intent", si.ID)
		return false, nil
	}
	changed := false
	if cust.InvoiceSettings.DefaultPaymentMethod.ID != pm.ID {
		if _, err := s.billing.Stripe.SetCustomerPaymentMethod(ctx, customer, pm.ID, "card:"+si.ID+":customer"); err != nil {
			return false, err
		}
		changed = true
	}
	if sub == nil {
		if changed {
			s.audit(actor, "billing_card_update", "team "+strconv.FormatInt(team, 10)+" setup "+si.ID)
		}
		return false, nil
	}
	if sub.DefaultPaymentMethod.ID != pm.ID {
		if _, err := s.billing.Stripe.SetSubscriptionPaymentMethod(ctx, sub.ID, pm.ID, "card:"+si.ID+":subscription"); err != nil {
			return false, err
		}
		changed = true
	}
	if changed {
		s.audit(actor, "billing_card_update", "team "+strconv.FormatInt(team, 10)+" subscription "+sub.ID+" setup "+si.ID)
	}
	if status := stripeStatus(sub.Status); (status == subPastDue || status == subUnpaid) && sub.LatestInvoice != "" {
		// Stripe would try again on its own schedule; the admin just gave
		// a card, so try now. A decline is the admin's to see on Billing,
		// not an error to retry.
		invoice := string(sub.LatestInvoice)
		if _, err := s.billing.Stripe.PayInvoice(ctx, invoice, "card:"+si.ID+":pay:"+invoice); err != nil {
			s.log.InfoContext(ctx, "billing: the open invoice could not be paid with the new card", "team_id", team, "invoice", invoice, "err", err)
		}
		return true, nil
	}
	return false, nil
}

// cardOnFile is the card the team's payments use, in words: the plan's
// own card (which Stripe uses first, and which paying for the plan set),
// else the customer's default. "" when there is none, or Stripe cannot be
// read now.
func (s *Server) cardOnFile(ctx context.Context, team int64, sub *billingSub) string {
	customer, err := s.store.BillingCustomer(team)
	if errors.Is(err, ErrNotFound) {
		return ""
	}
	if err != nil {
		panic(err)
	}
	ctx, cancel := context.WithTimeout(ctx, billingReadTimeout)
	defer cancel()
	if sub != nil && sub.Status != subCanceled {
		got, err := s.billing.Stripe.GetSubscription(ctx, sub.SubscriptionID)
		if err != nil {
			s.log.WarnContext(ctx, "billing: the plan's card could not be read", "team_id", team, "err", err)
			return ""
		}
		if got.DefaultPaymentMethod.ID != "" {
			return cardLine(got.DefaultPaymentMethod.Object)
		}
	}
	c, err := s.billing.Stripe.GetCustomer(ctx, customer)
	if err != nil {
		s.log.WarnContext(ctx, "billing: the team's card could not be read", "team_id", team, "err", err)
		return ""
	}
	return cardLine(c.InvoiceSettings.DefaultPaymentMethod.Object)
}

// cardLine is the card on file in words, such as "Visa ending in 4242",
// "" when it is not known.
func cardLine(pm *stripe.PaymentMethod) string {
	if pm == nil || pm.Card == nil || pm.Card.Last4 == "" {
		return ""
	}
	brand := cardBrands[pm.Card.Brand]
	if brand == "" {
		brand = "Card"
	}
	return brand + " ending in " + pm.Card.Last4
}

// cardBrands are Stripe's card brands as people write them.
var cardBrands = map[string]string{
	"amex": "American Express", "diners": "Diners Club", "discover": "Discover", "eftpos_au": "eftpos",
	"jcb": "JCB", "mastercard": "Mastercard", "unionpay": "UnionPay", "visa": "Visa", "cartes_bancaires": "Cartes Bancaires",
}

// --- the invoices ---

// invoicesView is Billing's Invoices section.
type invoicesView struct {
	Rows []invoiceRow
	// Message is said in place of the rows when there are none: there are
	// no invoices yet, or Stripe could not be read.
	Message string
	// More is the address of the next, older invoices; Newest goes back to
	// the first page from a later one. "" when there is none.
	More, Newest string
}

// invoiceRow is one invoice.
type invoiceRow struct {
	Number, Amount, Status, Tone string
	// Date is when the invoice was made; From and To the time it bills,
	// nil for an invoice without a line period.
	Date     localDate
	From, To *localDate
	// View is Stripe's page of the invoice, PDF its PDF: https on
	// stripe.com only, else "".
	View, PDF string
}

// teamInvoices is the team's invoices after the invoice after ("" for
// the newest).
func (s *Server) teamInvoices(ctx context.Context, team int64, after string) *invoicesView {
	customer, err := s.store.BillingCustomer(team)
	if errors.Is(err, ErrNotFound) {
		return &invoicesView{Message: lineNoInvoices}
	}
	if err != nil {
		panic(err)
	}
	ctx, cancel := context.WithTimeout(ctx, billingReadTimeout)
	defer cancel()
	page, err := s.billing.Stripe.ListInvoices(ctx, customer, invoicePageSize, after)
	if err != nil {
		s.log.WarnContext(ctx, "billing: the team's invoices could not be read", "team_id", team, "err", err)
		return &invoicesView{Message: lineInvoicesOff}
	}
	v := &invoicesView{Message: lineNoInvoices}
	for _, in := range page.Data {
		if row, ok := invoiceRowOf(in); ok {
			v.Rows = append(v.Rows, row)
		}
	}
	if page.HasMore && len(page.Data) > 0 {
		v.More = "/billing?after=" + url.QueryEscape(page.Data[len(page.Data)-1].ID) + "#h-invoices"
	}
	if after != "" {
		v.Newest = "/billing#h-invoices"
	}
	return v
}

// invoiceRowOf is in as Billing lists it; ok is false for a draft.
func invoiceRowOf(in stripe.Invoice) (invoiceRow, bool) {
	st, known := invoiceStatuses[in.Status]
	if !known {
		return invoiceRow{}, false
	}
	if in.Status == "open" && in.AttemptCount > 0 {
		st = invoiceNotPaid
	}
	row := invoiceRow{Number: in.Number, Date: localDateOf(time.Unix(in.Created, 0)),
		Amount: money(in.Total, in.Currency), Status: st.Word, Tone: st.Tone,
		View: stripePage(in.HostedInvoiceURL), PDF: stripePage(in.InvoicePDF)}
	if start, end, ok := in.ServicePeriod(); ok {
		from, to := localDateOf(time.Unix(start, 0)), localDateOf(time.Unix(end, 0))
		row.From, row.To = &from, &to
	}
	return row, true
}

// stripePage is raw when it is an https address on stripe.com, else "":
// only Stripe's own invoice pages are linked.
func stripePage(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || (u.Hostname() != "stripe.com" && !strings.HasSuffix(u.Hostname(), ".stripe.com")) {
		return ""
	}
	return raw
}

// money is an amount in the smallest unit of currency: "$19", "-$9.50",
// or "12.50 EUR" for a currency other than the dollar.
func money(cents int64, currency string) string {
	sign := ""
	if cents < 0 {
		sign, cents = "-", -cents
	}
	if strings.EqualFold(currency, billingCurrencyUSD) || currency == "" {
		return sign + dollars(cents)
	}
	return fmt.Sprintf("%s%d.%02d %s", sign, cents/100, cents%100, strings.ToUpper(currency))
}

// --- switching plan ---

// confirmView is a page that says what an action does before it is done:
// switching plan, or cancelling it.
type confirmView struct {
	// Heading asks the question the button answers.
	Heading string
	// Rows are what changes, as a definition list.
	Rows []confirmRow
	// Lines say when it applies and what is charged.
	Lines []string
	// The form: its address, hidden fields and button.
	Action string
	Fields []confirmRow
	Button string
	Danger bool
}

// confirmRow is a name and a value.
type confirmRow struct{ Name, Value string }

// planPrice is a plan and interval in words: "Plus, $490 a year".
func planPrice(p billingPlan, interval string) string {
	return p.Name + ", " + intervalPrice(p, interval)
}

// intervalPrice is the price of p by interval: "$49 a month".
func intervalPrice(p billingPlan, interval string) string {
	if interval == intervalYear {
		return dollars(p.YearCents) + " a year"
	}
	return dollars(p.MonthCents) + " a month"
}

// centsOf is the price of p by interval in cents.
func centsOf(p billingPlan, interval string) int64 {
	if interval == intervalYear {
		return p.YearCents
	}
	return p.MonthCents
}

// intervalWord is "monthly" or "yearly".
func intervalWord(interval string) string {
	if interval == intervalYear {
		return "yearly"
	}
	return "monthly"
}

// switchCharges reports whether moving cur to plan on the same interval is
// charged now (a dearer plan) rather than credited (a cheaper one).
func switchCharges(cur billingSub, plan billingPlan, interval string) bool {
	from, _ := planByID(cur.Plan)
	return centsOf(plan, interval) >= centsOf(from, cur.Interval)
}

// switchLines say when a switch from cur to plan by interval applies and
// what it costs, as Stripe does it with proration_behavior=always_invoice:
// the change is invoiced at once. On the same interval a dearer plan is
// charged now for the rest of the period and starts once that is paid; a
// cheaper one starts now, and as that invoice comes to less than nothing,
// Stripe keeps the rest as credit on the account and takes it off the
// next invoices. A new interval starts a new period now, charged at once
// less a credit for the unused time.
func switchLines(cur billingSub, plan billingPlan, interval string, now time.Time) []string {
	from, _ := planByID(cur.Plan)
	if interval == cur.Interval {
		next := cur.PeriodEnd.Format(billingDate)
		if switchCharges(cur, plan, interval) {
			return []string{plan.Name + " starts once it is paid. For the rest of this period, until " + next + ", you are charged now for the difference.",
				"After that you pay " + intervalPrice(plan, interval) + ".", switchFailedNote}
		}
		return []string{plan.Name + " starts now, and nothing is charged now. The unused part of what you paid for " + from.Name + ", until " + next +
			", is credited on your next invoice; any credit left over is used for the invoices after it.",
			"After that you pay " + intervalPrice(plan, interval) + "."}
	}
	first, renews := "month", now.AddDate(0, 1, 0)
	if interval == intervalYear {
		first, renews = "year", now.AddDate(1, 0, 0)
	}
	return []string{
		plan.Name + ", paid " + intervalWord(interval) + ", starts today. The first " + first + ", " + dollars(centsOf(plan, interval)) +
			", is charged now for the difference: less a credit for the unused part of your current plan. Any credit left over is used for your next invoices.",
		"Your plan then renews on " + renews.Format(billingDate) + ".",
		switchFailedNote,
	}
}

// billingSwitchPage is GET /billing/plan?plan=&interval=: what switching
// to that plan does, and when, with the button that does it. A switch that
// is no change, or a team that cannot switch now, is sent back.
func (s *Server) billingSwitchPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	row, enterprise, err := s.liveSubscription(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	switch {
	case enterprise || (row != nil && row.Status != subActive):
		http.Redirect(w, r, "/billing", http.StatusSeeOther)
		return
	case row == nil:
		http.Redirect(w, r, "/billing/plans", http.StatusSeeOther)
		return
	}
	q := r.URL.Query()
	plan, known := planByID(q.Get("plan"))
	interval := q.Get("interval")
	if !known || (interval != intervalMonth && interval != intervalYear) {
		s.renderPlans(w, r, http.StatusBadRequest, row, "", plansPickOne)
		return
	}
	if plan.ID == row.Plan && interval == row.Interval {
		s.renderPlans(w, r, http.StatusBadRequest, row, "", lineSamePlan)
		return
	}
	from, _ := planByID(row.Plan)
	lines := switchLines(*row, plan, interval, s.now())
	if row.CancelAtPeriodEnd {
		lines = append(lines, fmt.Sprintf(switchCancelNote, row.PeriodEnd.Format(billingDate)))
	}
	v := confirmView{
		Heading: "Switch to " + plan.Name + ", paid " + intervalWord(interval) + "?",
		Rows:    []confirmRow{{"Now", planPrice(from, row.Interval)}, {"New", planPrice(plan, interval)}},
		Lines:   lines,
		Action:  billingSwitchPath,
		Fields:  []confirmRow{{"plan", plan.ID}, {"interval", interval}, {"key", formKey()}},
		Button:  "Switch to " + plan.Name + ", " + intervalWord(interval),
	}
	s.renderConfirmBilling(w, r, switchTitle, v)
}

// renderConfirmBilling draws a confirmView.
func (s *Server) renderConfirmBilling(w http.ResponseWriter, r *http.Request, title string, v confirmView) {
	st := stateOf(r)
	w.Header().Set("Content-Security-Policy", billingCSP)
	s.render(w, http.StatusOK, "billing_confirm", page{Title: title, Account: st.account, CSRF: st.session.CSRF,
		TeamAdmin: true, BillingConfirm: &v})
}

// --- cancelling at the end of the period, and undoing it ---

// billingCancelPage is GET /billing/cancel: what cancelling does, with the
// button that does it. Only a plan that is not set to end already.
func (s *Server) billingCancelPage(w http.ResponseWriter, r *http.Request) {
	st := stateOf(r)
	row, enterprise, err := s.liveSubscription(st.member.TeamID)
	if err != nil {
		panic(err)
	}
	switch {
	case enterprise || (row != nil && row.CancelAtPeriodEnd):
		http.Redirect(w, r, "/billing", http.StatusSeeOther)
		return
	case row == nil:
		http.Redirect(w, r, "/billing/plans", http.StatusSeeOther)
		return
	}
	plan, _ := planByID(row.Plan)
	ends := row.PeriodEnd.Format(billingDate)
	v := confirmView{
		Heading: "Cancel your plan at the end of the period?",
		Rows:    []confirmRow{{"Plan", planPrice(plan, row.Interval)}, {"Ends on", ends}},
		Lines:   []string{"Your plan stays on until " + ends + " and is not renewed. " + cancelNothingMore, cancelKeptNote},
		Action:  billingCancelPath,
		Fields:  []confirmRow{{"key", formKey()}},
		Button:  cancelButton,
		Danger:  true,
	}
	s.renderConfirmBilling(w, r, cancelTitle, v)
}

// billingCancel is POST /billing/cancel: the plan ends at the end of its
// period (cancel_at_period_end). Stripe's word decides whether it is set
// already; nothing is written here, the subscription's event brings it.
func (s *Server) billingCancel(w http.ResponseWriter, r *http.Request) {
	s.setPlanEnds(w, r, true)
}

// billingResume is POST /billing/resume: a cancel that has not taken
// effect yet is undone, and the plan renews as usual. Only while the
// cancel is pending.
func (s *Server) billingResume(w http.ResponseWriter, r *http.Request) {
	s.setPlanEnds(w, r, false)
}

// setPlanEnds sets cancel_at_period_end to cancel on the team's live
// subscription, by Stripe's word, once per form key.
func (s *Server) setPlanEnds(w http.ResponseWriter, r *http.Request, cancel bool) {
	ctx := r.Context()
	st := stateOf(r)
	title, action, done := cancelTitle, "billing_cancel", doneCancel
	if !cancel {
		title, action, done = keepTitle, "billing_resume", doneResume
	}
	key := postedKey(r)
	if key == "" {
		s.message(w, http.StatusBadRequest, title, lineFormExpired)
		return
	}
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
	}
	sub, err := s.billing.Stripe.GetSubscription(ctx, row.SubscriptionID)
	if err != nil {
		s.log.ErrorContext(ctx, "billing: the subscription could not be read to set its end", "team_id", row.TeamID, "subscription", row.SubscriptionID, "err", err)
		s.message(w, http.StatusServiceUnavailable, title, lineCancelOff)
		return
	}
	switch {
	case stripeStatus(sub.Status) == subCanceled:
		seeOther(w, "/billing")
		return
	case sub.CancelAtPeriodEnd == cancel:
		if !cancel {
			s.message(w, http.StatusConflict, title, lineNothingToUndo)
			return
		}
		// Set already (a second tab): nothing to send.
		seeOther(w, "/billing?done="+done)
		return
	}
	idem := action + ":" + sub.ID + ":" + key
	if _, err := s.billing.Stripe.SetCancelAtPeriodEnd(ctx, sub.ID, cancel, idem); err != nil {
		s.log.ErrorContext(ctx, "billing: the plan's end could not be set", "team_id", row.TeamID, "subscription", sub.ID, "cancel", cancel, "err", err)
		s.message(w, http.StatusServiceUnavailable, title, lineCancelOff)
		return
	}
	detail := "subscription " + sub.ID + " ends at the period end"
	if !cancel {
		detail = "subscription " + sub.ID + " renews again"
	}
	s.audit(st.account.ID, action, detail)
	seeOther(w, "/billing?done="+done)
}

// doneNotice is what Billing says after an action, done as the address
// carries it, against the stored subscription: "Updating…" until the
// webhook has brought the change.
func doneNotice(done string, q url.Values, sub billingSub) string {
	switch done {
	case doneCard:
		return noticeCardUpdated
	case doneCardPaid:
		return noticeCardRetried
	case doneCardWait:
		return noticeUpdating
	case doneCardKept:
		return noticeCardKept
	case doneCancel:
		if !sub.CancelAtPeriodEnd {
			return noticeUpdating
		}
	case doneResume:
		if sub.CancelAtPeriodEnd {
			return noticeUpdating
		}
	case donePlan:
		if p, ok := planByID(sub.Plan); ok && q.Get("plan") == sub.Plan && q.Get("interval") == sub.Interval {
			return "Your plan is now " + p.Name + ", paid " + intervalWord(sub.Interval) + "."
		}
		// A switch paid now (another interval, or a dearer plan) starts
		// once Stripe says the payment went through.
		if to, ok := planByID(q.Get("plan")); ok && (q.Get("interval") != sub.Interval || switchCharges(sub, to, sub.Interval)) {
			return lineChangePending + " " + noticeUpdating
		}
		return noticeUpdating
	}
	return ""
}
