package console

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/stripe"
)

// periodEnd is the period end every Billing page test puts on the
// subscription.
var periodEnd = time.Date(2027, 1, 12, 0, 0, 0, 0, time.UTC)

// setSub writes the team's stored subscription as Stripe's events would,
// with a newer stamp than the last write.
func (e *billingEnv) setSub(team int64, f func(*billingSub)) billingSub {
	e.t.Helper()
	sub := e.sub(team)
	f(&sub)
	sub.StripeUpdated++
	if written, err := e.store.UpdateSubscription(sub, planStandard, e.clock.Now()); err != nil || !written {
		e.t.Fatalf("subscription not written: %v %v", written, err)
	}
	return e.sub(team)
}

// hatchTokens signs b in to Hatch and returns its access token.
func (e *billingEnv) hatchTokens(b *browser) string {
	e.t.Helper()
	if e.hatchSecret == "" {
		e.hatchSecret = e.addClient(oidcHatch)
	}
	te := &tokenEnv{oidcEnv: &oidcEnv{testEnv: e.testEnv, acct: e.accountOf(b)}, secret: e.hatchSecret, b: b}
	return te.tokensOf(b).AccessToken
}

// apiWorkspace is GET /api/workspace with token, decoded.
func (e *billingEnv) apiWorkspace(token string) map[string]any {
	e.t.Helper()
	rec := e.bearerGet("/api/workspace", token)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("workspace: %d %s", rec.Code, rec.Body.String())
	}
	return jsonMap(e.t, rec)
}

// formsTo counts the forms on body that post to action.
func formsTo(body, action string) int {
	return strings.Count(body, `method="post" action="`+action+`"`)
}

// formKeyField finds a form key on a page.
var formKeyField = regexp.MustCompile(`name="key" value="([0-9a-f]{32})"`)

// keyOn is the form key on the page at path, as b sees it.
func (e *billingEnv) keyOn(b *browser, path string) string {
	e.t.Helper()
	rec := b.do("GET", path, nil)
	m := formKeyField.FindStringSubmatch(rec.Body.String())
	if m == nil {
		e.t.Fatalf("no form key on %s: %d %s", path, rec.Code, plainText(rec.Body.String()))
	}
	return m[1]
}

func TestBillingPageStates(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*billingSub)
		held string
		// summary is the line under the plan's name, "" when the plan has
		// ended; alert the line above it, "" when all is well, and warn
		// whether that line has the warning tone.
		summary, alert string
		warn           bool
		// The buttons: Choose or Change plan link to the plans, card and
		// resume post, cancel links to Cancel plan.
		choose, change, card, resume, cancel bool
	}{
		{"active", func(s *billingSub) {}, "", "$490 a year. Renews on 12 Jan 2027.", "", false, false, true, true, false, true},
		{"cancel at period end", func(s *billingSub) { s.CancelAtPeriodEnd = true }, "", "$490 a year.",
			"Your plan ends on 12 Jan 2027.", false, false, false, true, true, false},
		{"past due", func(s *billingSub) { s.Status = subPastDue }, "", "$490 a year.",
			"Your payment didn't go through. Update your card to keep your apps running.", true, false, false, true, false, false},
		{"unpaid in the grace period", func(s *billingSub) { s.Status = subUnpaid }, "", "$490 a year.",
			"Your payment didn't go through. Update your card to keep your apps running.", true, false, false, true, false, false},
		{"unpaid, held", func(s *billingSub) { s.Status = subUnpaid }, holdUnpaid, "$490 a year.",
			"Your workspace is stopped because the plan is unpaid. Your data is kept. Update your card to start it again.", true, false, false, true, false, false},
		// Canceled but not held yet: the apps still run (ruling I1).
		{"canceled, not held", func(s *billingSub) { s.Status = subCanceled }, "", "",
			"Your plan has ended. Choose a plan to keep your workspace running.", true, true, false, false, false, false},
		{"canceled, held", func(s *billingSub) { s.Status = subCanceled }, holdEnded, "",
			"Your plan has ended, so your workspace's apps are stopped. Their data is kept. Choose a plan to start them again.", true, true, false, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newBillingEnv(t)
			team, _ := e.subscribed("plus", intervalYear)
			e.setSub(team, func(s *billingSub) { s.PeriodEnd = periodEnd; tc.set(s) })
			if tc.held != "" {
				if err := e.store.PutHold(team, tc.held, e.clock.Now()); err != nil {
					t.Fatal(err)
				}
			}
			rec := e.admin().do("GET", "/billing", nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			raw := rec.Body.String()
			body := plainText(raw)
			for _, want := range []string{"Billing", "Plus plan", tc.summary, tc.alert, "Invoices", "No invoices yet."} {
				if !strings.Contains(body, want) {
					t.Errorf("the page lacks %q:\n%s", want, body)
				}
			}
			// Each fact once, and no status badge.
			for _, once := range []string{"Plus", "12 Jan 2027", "$490 a year"} {
				if n := strings.Count(pageContent(t, body), once); n > 1 {
					t.Errorf("%q is stated %d times:\n%s", once, n, body)
				}
			}
			for what, got := range map[string][2]bool{
				// The card paying for a live plan (Checkout set it on the
				// plan); an ended plan pays with nothing.
				"the card":          {!tc.choose, strings.Contains(raw, "<span>Visa ending in 4242</span>")},
				"Choose a plan":     {tc.choose, strings.Contains(raw, `<a class="btn" href="/billing/plans">Choose a plan</a>`)},
				"Change plan":       {tc.change, strings.Contains(raw, `<a class="btn" href="/billing/plans">Change plan</a>`)},
				"Update card":       {tc.card, formsTo(raw, "/billing/card") == 1},
				"Undo":              {tc.resume, formsTo(raw, "/billing/resume") == 1 && strings.Contains(raw, `class="secondary">Undo</button>`)},
				"Cancel plan":       {tc.cancel, strings.Contains(raw, `<a class="bill-quiet" href="/billing/cancel">Cancel plan</a>`)},
				"an alert":          {tc.alert != "", strings.Contains(raw, `bill-alert" role="status"`)},
				"the warning tone":  {tc.warn, strings.Contains(raw, `callout-warn bill-alert`)},
				"card is primary":   {tc.card && !tc.change && !tc.resume, strings.Contains(raw, `<button type="submit">Update card</button>`)},
				"a local date":      {strings.Contains(tc.summary, "Renews") || tc.resume, strings.Contains(raw, `<time datetime="2027-01-12T00:00:00Z" data-local-date>12 Jan 2027</time>`)},
				"a status badge":    {false, strings.Contains(raw, `class="st st-`) || strings.Contains(raw, `class="pill`)},
				"Stripe's reassure": {false, strings.Contains(body, "never see")},
			} {
				if got[0] != got[1] {
					t.Errorf("%s shown %t, want %t", what, got[1], got[0])
				}
			}
			for _, bad := range []string{"GB", "CPU", "memory", "droplet", "bundle", "failed", "past_due", "canceled", "unpaid ",
				"sleeping", "portal", "Portal", "Manage payment", "proration", "setup intent", "Running", "Needs your input", " · "} {
				if strings.Contains(pageContent(t, body), bad) {
					t.Errorf("the page shows %q", bad)
				}
			}
			if strings.Contains(withoutConsoleJS(raw), "<script") || strings.Contains(raw, "js.stripe.com") {
				t.Error("the page loads a script")
			}
			if tc.held == "" && (strings.Contains(body, "Stopped") || strings.Contains(body, "start your workspace again")) {
				t.Errorf("a workspace that is not held is shown as stopped: %s", body)
			}
		})
	}
}

func TestBillingPageEnterpriseAndNoPlan(t *testing.T) {
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	// No plan: Choose a plan.
	if rec := e.admin().do("GET", "/billing", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing/plans" {
		t.Fatalf("no plan: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	rec := e.admin().do("GET", "/billing", nil)
	raw := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(plainText(raw), "Your team is on Enterprise.") {
		t.Fatalf("enterprise: %d %s", rec.Code, raw)
	}
	if strings.Contains(raw, "<button") && strings.Contains(raw, "/billing/") || strings.Contains(raw, "Change plan") || strings.Contains(raw, "Invoices") {
		t.Errorf("enterprise sees billing buttons:\n%s", raw)
	}
	if rec := e.admin().do("GET", "/billing/plans", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing" {
		t.Errorf("enterprise plans: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestSwitchPlanRequest(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("standard", intervalMonth)
	before := e.sub(team)
	b := e.admin()
	oldPrice, _ := e.subPriceAndInvoice(subID)

	rec := b.do("GET", "/billing/plans", nil)
	raw := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("change plan page: %d %s", rec.Code, raw)
	}
	body := plainText(raw)
	for _, want := range []string{changeTitle, changeIntro, "Current plan", "Review the switch to Plus", "Billing"} {
		if !strings.Contains(body, want) {
			t.Errorf("Change plan lacks %q", want)
		}
	}
	// Change plan only leads to Switch plan: a GET, without the CSRF token.
	if strings.Contains(raw, `action="/billing/checkout"`) || strings.Count(raw, `<form method="get" action="/billing/plan"`) != len(billingPlans) ||
		strings.Contains(raw, `name="csrf"`) && strings.Contains(raw, `method="post" action="/billing/plan"`) {
		t.Errorf("Change plan forms do not lead to Switch plan:\n%s", raw)
	}
	if strings.Count(body, "Current plan") != 1 {
		t.Errorf("more than one current plan:\n%s", body)
	}

	// The same plan and interval: nothing to change, on the page and in a post.
	if rec := b.do("GET", "/billing/plan?plan=standard&interval=month", nil); rec.Code != http.StatusBadRequest ||
		!strings.Contains(plainText(rec.Body.String()), lineSamePlan) {
		t.Errorf("same plan page: %d %s", rec.Code, plainText(rec.Body.String()))
	}
	tok := b.csrf("/billing/plans")
	if rec := b.do("POST", "/billing/plan", url.Values{"csrf": {tok}, "plan": {"standard"}, "interval": {intervalMonth}, "key": {formKey()}}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(plainText(rec.Body.String()), lineSamePlan) {
		t.Errorf("same plan: %d %s", rec.Code, rec.Body.String())
	}
	if n := len(e.stripeCalls("POST", "/v1/subscriptions/")); n != 0 {
		t.Fatalf("%d subscription updates for the same plan", n)
	}
	// Unknown plans and intervals are refused.
	for _, q := range []string{"plan=gold&interval=month", "plan=plus&interval=week", ""} {
		if rec := b.do("GET", "/billing/plan?"+q, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("GET /billing/plan?%s: %d", q, rec.Code)
		}
	}

	// Switch plan says the new price and when it applies, before anything
	// changes.
	page := b.do("GET", "/billing/plan?plan=plus&interval=year", nil)
	text := plainText(page.Body.String())
	for _, want := range []string{switchTitle, "Standard, $19 a month", "Plus, $490 a year", "Plus, paid yearly, starts today.",
		"The first year, $490, is charged now for the difference", "Your plan then renews on", switchFailedNote, "Switch to Plus, yearly", "Back to Billing"} {
		if !strings.Contains(text, want) {
			t.Errorf("Switch plan lacks %q:\n%s", want, text)
		}
	}
	if n := len(e.stripeCalls("POST", "/v1/subscriptions/")); n != 0 {
		t.Fatal("Switch plan changed the plan before it was confirmed")
	}
	key := formKeyField.FindStringSubmatch(page.Body.String())[1]
	form := url.Values{"csrf": {tok}, "plan": {"plus"}, "interval": {intervalYear}, "key": {key}}
	// A post without its key is refused before Stripe is asked.
	noKey := url.Values{"csrf": {tok}, "plan": {"plus"}, "interval": {intervalYear}, "key": {"not-a-key"}}
	if rec := b.do("POST", "/billing/plan", noKey); rec.Code != http.StatusBadRequest {
		t.Errorf("no key: %d", rec.Code)
	}
	wantLoc := "/billing?done=plan&interval=year&plan=plus"
	// A double click: the second post finds Stripe on the new plan already,
	// while the stored copy is not yet, so it sends nothing and says
	// Updating.
	for i := 0; i < 2; i++ {
		rec = b.do("POST", "/billing/plan", form)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != wantLoc {
			t.Fatalf("change %d: %d %q %s", i, rec.Code, rec.Header().Get("Location"), rec.Body.String())
		}
	}
	calls := e.stripeCalls("POST", "/v1/subscriptions/"+subID)
	if len(calls) != 1 {
		t.Fatalf("subscription updates: %+v", calls)
	}
	price := e.prices[lookupKey("plus", intervalYear)]
	f := calls[0].Form
	if f.Get("proration_behavior") != "always_invoice" || f.Get("payment_behavior") != "pending_if_incomplete" ||
		f.Get("items[0][price]") != price || f.Get("items[0][id]") == "" || len(f) != 4 {
		t.Errorf("update form %v", f)
	}
	want := "plan:" + subID + ":" + oldPrice + ":" + price + ":" + key
	for _, c := range calls {
		if c.IdempotencyKey != want {
			t.Errorf("Idempotency-Key %q, want %q", c.IdempotencyKey, want)
		}
	}
	if len(e.stripeCalls("GET", "/v1/subscriptions/"+subID)) == 0 {
		t.Error("the subscription was not read again before the change")
	}
	// Nothing is written until Stripe's events say so: Updating.
	if got := e.sub(team); got.Plan != "standard" || got.Interval != intervalMonth || got.StripeUpdated != before.StripeUpdated {
		t.Errorf("the change was written locally: %+v", got)
	}
	if body := plainText(b.do("GET", wantLoc, nil).Body.String()); !strings.Contains(body, lineChangePending) ||
		!strings.Contains(body, noticeUpdating) || !strings.Contains(body, "Standard") {
		t.Errorf("after the change:\n%s", body)
	}
	e.subEvent("evt_switched", "customer.subscription.updated", subID, e.clock.Now())
	if body := plainText(b.do("GET", wantLoc, nil).Body.String()); !strings.Contains(body, "Your plan is now Plus, paid yearly.") ||
		strings.Contains(body, noticeUpdating) {
		t.Errorf("after the event:\n%s", body)
	}
	if body := plainText(b.do("GET", "/billing", nil).Body.String()); strings.Contains(body, noticeUpdating) || strings.Contains(body, "Your plan is now") {
		t.Error("the change notice shows without ?done=plan")
	}
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'billing_plan_change'`).Scan(&n); err != nil || n != 1 {
		t.Errorf("%d plan change audits, %v", n, err)
	}
}

func TestSwitchLines(t *testing.T) {
	now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	cur := billingSub{Plan: "standard", Interval: intervalMonth, PeriodEnd: periodEnd}
	plus, _ := planByID("plus")
	standard, _ := planByID("standard")
	for _, tc := range []struct {
		name     string
		cur      billingSub
		plan     billingPlan
		interval string
		want     []string
	}{
		{"up, same interval", cur, plus, intervalMonth, []string{
			"Plus starts once it is paid. For the rest of this period, until 12 Jan 2027, you are charged now for the difference.", "After that you pay $49 a month.", switchFailedNote}},
		{"down, same interval", billingSub{Plan: "plus", Interval: intervalYear, PeriodEnd: periodEnd}, standard, intervalYear, []string{
			"Standard starts now, and nothing is charged now. The unused part of what you paid for Plus, until 12 Jan 2027, is credited on your next invoice; any credit left over is used for the invoices after it.",
			"After that you pay $190 a year."}},
		{"to yearly", cur, standard, intervalYear, []string{
			"Standard, paid yearly, starts today. The first year, $190, is charged now for the difference: less a credit for the unused part of your current plan. Any credit left over is used for your next invoices.",
			"Your plan then renews on 20 Dec 2027.", switchFailedNote}},
		{"to monthly", billingSub{Plan: "plus", Interval: intervalYear, PeriodEnd: periodEnd}, plus, intervalMonth, []string{
			"Plus, paid monthly, starts today. The first month, $49, is charged now for the difference: less a credit for the unused part of your current plan. Any credit left over is used for your next invoices.",
			"Your plan then renews on 20 Jan 2027.", switchFailedNote}},
	} {
		got := switchLines(tc.cur, tc.plan, tc.interval, now)
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
		for _, bad := range []string{"prorat", "Proration", "subscription", "invoice item"} {
			if strings.Contains(strings.Join(got, " "), bad) {
				t.Errorf("%s says %q", tc.name, bad)
			}
		}
	}
}

// subPriceAndInvoice are the fake subscription's current price and latest
// invoice.
func (e *billingEnv) subPriceAndInvoice(subID string) (price, invoice string) {
	e.t.Helper()
	var sub stripe.Subscription
	if err := json.Unmarshal(e.stripe.SubscriptionJSON(subID), &sub); err != nil {
		e.t.Fatal(err)
	}
	return sub.Items.Data[0].Price.ID, string(sub.LatestInvoice)
}

// A to B, back to A and to B again before any sync: every switch is its
// own visit to Switch plan, so it reaches Stripe as its own request and is
// made (ruling I2), even though a same-interval switch makes no invoice.
func TestChangePlanBackAndForthBeforeSync(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("standard", intervalMonth)
	before := e.sub(team)
	b := e.admin()
	tok := b.csrf("/billing/plans")
	keys := map[string]bool{}
	for i, plan := range []string{"plus", "standard", "plus"} {
		// The stored copy still says Standard, so Switch plan to Standard
		// is "no change" there; the post goes by Stripe's word.
		key := formKey()
		if i != 1 {
			key = e.keyOn(b, "/billing/plan?plan="+plan+"&interval=month")
		}
		rec := b.do("POST", "/billing/plan", url.Values{"csrf": {tok}, "plan": {plan}, "interval": {intervalMonth}, "key": {key}})
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/billing?done=plan") {
			t.Fatalf("switch %d to %s: %d %s", i, plan, rec.Code, rec.Body.String())
		}
		if got, _ := e.subPriceAndInvoice(subID); got != e.prices[lookupKey(plan, intervalMonth)] {
			t.Fatalf("switch %d to %s: Stripe is on %s", i, plan, got)
		}
		calls := e.stripeCalls("POST", "/v1/subscriptions/"+subID)
		if len(calls) != i+1 {
			t.Fatalf("switch %d: %d updates", i, len(calls))
		}
		keys[calls[i].IdempotencyKey] = true
	}
	if len(keys) != 3 {
		t.Errorf("idempotency keys reused: %v", keys)
	}
	// Stripe is on Plus now while the stored copy still says Standard:
	// Plus is no change by Stripe's word, so nothing is sent, and Billing
	// says Updating until the event lands.
	if got := e.sub(team); got.Plan != before.Plan || got.StripeUpdated != before.StripeUpdated {
		t.Fatalf("written locally: %+v", got)
	}
	plus := url.Values{"csrf": {tok}, "plan": {"plus"}, "interval": {intervalMonth}, "key": {formKey()}}
	if rec := b.do("POST", "/billing/plan", plus); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing?done=plan&interval=month&plan=plus" {
		t.Errorf("same as Stripe's plan: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if n := len(e.stripeCalls("POST", "/v1/subscriptions/"+subID)); n != 3 {
		t.Errorf("%d updates; a switch to Stripe's own plan was sent", n)
	}
	// Once the stored copy says Plus too, it is refused as no change.
	e.subEvent("evt_on_plus", "customer.subscription.updated", subID, e.clock.Now())
	plus.Set("key", formKey())
	if rec := b.do("POST", "/billing/plan", plus); rec.Code != http.StatusBadRequest || !strings.Contains(plainText(rec.Body.String()), lineSamePlan) {
		t.Errorf("same plan after the sync: %d", rec.Code)
	}
}

func TestChangePlanRefusedWhilePastDue(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("standard", intervalMonth)
	b := e.admin()
	tok := b.csrf("/account")
	change := func() *http.Response {
		rec := b.do("POST", "/billing/plan", url.Values{"csrf": {tok}, "plan": {"plus"}, "interval": {intervalMonth}, "key": {formKey()}})
		return rec.Result()
	}
	// Stripe says past_due while the stored copy still says active: the
	// re-read decides.
	e.setStatus(subID, "past_due")
	if res := change(); res.StatusCode != http.StatusConflict {
		t.Fatalf("Stripe past_due: %d", res.StatusCode)
	}
	// Stored past_due: refused before Stripe is asked.
	e.setSub(team, func(s *billingSub) { s.Status = subPastDue })
	reads := len(e.stripeCalls("GET", "/v1/subscriptions/"))
	rec := b.do("POST", "/billing/plan", url.Values{"csrf": {tok}, "plan": {"plus"}, "interval": {intervalMonth}, "key": {formKey()}})
	if rec.Code != http.StatusConflict || !strings.Contains(plainText(rec.Body.String()), lineUpdateCardFirst) {
		t.Fatalf("stored past_due: %d %s", rec.Code, rec.Body.String())
	}
	if len(e.stripeCalls("GET", "/v1/subscriptions/")) != reads {
		t.Error("Stripe was asked for a past_due plan change")
	}
	if n := len(e.stripeCalls("POST", "/v1/subscriptions/")); n != 0 {
		t.Errorf("%d subscription updates while past_due", n)
	}
	// The plans page and Switch plan send a past_due team to Billing
	// (Update card).
	for _, p := range []string{"/billing/plans", "/billing/plan?plan=plus&interval=month"} {
		if rec := b.do("GET", p, nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing" {
			t.Errorf("%s while past_due: %d %q", p, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// The customer portal is gone: its route is the console's 404, and no
// billing page links to or mentions it.
func TestPortalGone(t *testing.T) {
	e := newBillingEnv(t)
	e.subscribed("standard", intervalMonth)
	b := e.admin()
	tok := b.csrf("/billing")
	rec := b.do("POST", "/billing/portal", url.Values{"csrf": {tok}})
	if rec.Code != http.StatusNotFound || !strings.Contains(plainText(rec.Body.String()), "Page not found") {
		t.Errorf("POST /billing/portal: %d", rec.Code)
	}
	for _, p := range []string{"/billing", "/billing/plans", "/billing/plan?plan=plus&interval=year", "/billing/cancel"} {
		raw := b.do("GET", p, nil).Body.String()
		if strings.Contains(strings.ToLower(raw), "portal") || strings.Contains(raw, "billing.stripe.com") || strings.Contains(raw, "Manage payment") {
			t.Errorf("%s mentions the portal", p)
		}
	}
	if n := len(e.stripeCalls("POST", "/v1/billing_portal")); n != 0 {
		t.Errorf("%d portal sessions", n)
	}
}

func TestBillingFormsCSP(t *testing.T) {
	e := newBillingEnv(t)
	want := cspWith("https://checkout.stripe.com")
	if rec := e.admin().do("GET", "/billing/plans", nil); rec.Header().Get("Content-Security-Policy") != want {
		t.Errorf("Choose a plan CSP %q", rec.Header().Get("Content-Security-Policy"))
	}
	e.subscribed("standard", intervalMonth)
	for _, p := range []string{"/billing", "/billing/plans", "/billing/plan?plan=plus&interval=month", "/billing/cancel"} {
		rec := e.admin().do("GET", p, nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Security-Policy") != want {
			t.Errorf("%s: %d CSP %q", p, rec.Code, rec.Header().Get("Content-Security-Policy"))
		}
	}
}
func TestWorkspaceAPIPlanStatus(t *testing.T) {
	// The order of the checks, for every role.
	for _, tc := range []struct {
		f            workspaceFacts
		role         Role
		status, line string
	}{
		{workspaceFacts{Servers: true, PastDue: true}, RoleAdmin, "Needs your input", linePastDueAdmin},
		{workspaceFacts{Servers: true, Ended: true}, RoleAdmin, "Needs your input", lineCanceledAdmin},
		{workspaceFacts{Servers: true, Ended: true}, RoleDeveloper, "Needs your input", lineCanceledMember},
		{workspaceFacts{Servers: true, PastDue: true}, RoleDeveloper, "Needs your input", linePastDueMember},
		{workspaceFacts{Servers: true, PastDue: true, Held: holdUnpaid}, RoleAdmin, "Stopped", lineUnpaidAdmin},
		{workspaceFacts{Servers: true, Held: holdUnpaid}, RoleContributor, "Stopped", lineUnpaidMember},
		{workspaceFacts{Servers: true, Held: holdEnded}, RoleAdmin, "Stopped",
			"Your plan has ended, so your workspace's apps are stopped. Their data is kept. Choose a plan to start them again."},
		{workspaceFacts{Held: holdEnded}, RoleDeveloper, "Stopped",
			"Your team's plan has ended, so the workspace's apps are stopped. Their data is kept. Ask a team admin to choose a plan in Billing."},
	} {
		if got := workspaceWords(tc.f, tc.role); got.Status != tc.status || got.Line != tc.line || got.ServerExists != tc.f.Servers {
			t.Errorf("%+v as %s: %+v, want %s %q", tc.f, tc.role, got, tc.status, tc.line)
		}
	}

	e := newBillingEnv(t)
	team, _ := e.subscribed("standard", intervalMonth)
	dev := e.memberAs(RoleDeveloper)
	adminTok, devTok := e.hatchTokens(e.admin()), e.hatchTokens(dev)
	check := func(name, status, planName, adminLine, devLine, word string) {
		t.Helper()
		for who, tok := range map[string]string{"admin": adminTok, "developer": devTok} {
			m := e.apiWorkspace(tok)
			p, _ := m["plan"].(map[string]any)
			if p["status"] != status || (planName != "" && p["name"] != planName) {
				t.Errorf("%s, %s: plan %v", name, who, m["plan"])
			}
			ws, _ := m["workspace"].(map[string]any)
			line := adminLine
			if who == "developer" {
				line = devLine
			}
			if ws["status"] != word || ws["line"] != line {
				t.Errorf("%s, %s: workspace %v, want %s %q", name, who, ws, word, line)
			}
		}
	}
	e.setSub(team, func(s *billingSub) { s.PeriodEnd = periodEnd })
	st, err := e.srv.teamWorkspace(team, RoleAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status == "Stopped" || st.Line == linePastDueAdmin {
		t.Errorf("active: %+v", st)
	}
	devSt, err := e.srv.teamWorkspace(team, RoleDeveloper)
	if err != nil {
		t.Fatal(err)
	}
	check("active", subActive, "Standard", st.Line, devSt.Line, st.Status)
	e.setSub(team, func(s *billingSub) { s.Status = subPastDue })
	check("past_due", subPastDue, "Standard", linePastDueAdmin, linePastDueMember, "Needs your input")
	e.setSub(team, func(s *billingSub) { s.Status = subUnpaid })
	check("unpaid, not held yet", subUnpaid, "Standard", linePastDueAdmin, linePastDueMember, "Needs your input")
	if err := e.store.PutHold(team, holdUnpaid, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	check("unpaid, held", subUnpaid, "Standard", lineUnpaidAdmin, lineUnpaidMember, "Stopped")
	if err := e.store.DeleteHold(team); err != nil {
		t.Fatal(err)
	}
	e.setSub(team, func(s *billingSub) { s.Status = subCanceled })
	// Canceled, not held yet: the apps still run (ruling I1).
	check("canceled, not held", subCanceled, "Standard", lineCanceledAdmin, lineCanceledMember, "Needs your input")
	if err := e.store.PutHold(team, holdEnded, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	check("canceled, held", subCanceled, "Standard", lineEndedAdmin, lineEndedMember, "Stopped")
	if err := e.store.DeleteHold(team); err != nil {
		t.Fatal(err)
	}
	// Enterprise is active on Enterprise, and billing never holds it.
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	m := e.apiWorkspace(adminTok)
	if p, _ := m["plan"].(map[string]any); p["status"] != subActive || p["name"] != "Enterprise" {
		t.Errorf("enterprise plan %v", m["plan"])
	}
	if ws, _ := m["workspace"].(map[string]any); ws["status"] == "Stopped" {
		t.Errorf("enterprise workspace %v", ws)
	}

	// No plan: none.
	e2 := newBillingEnv(t)
	_, team2 := e2.adminTeam()
	if p, err := e2.srv.teamPlan(team2); err != nil || p == nil || p.Status != planNone {
		t.Errorf("no plan: %+v %v", p, err)
	}
	if st, err := e2.srv.teamWorkspace(team2, RoleAdmin); err != nil || st.Line != lineNoPlanAdmin {
		t.Errorf("no plan words: %+v %v", st, err)
	}
	// Billing off: plan is null.
	off := newTokenEnv(t)
	if v, ok := jsonMap(t, off.workspace(off.signInTokens().AccessToken))["plan"]; !ok || v != nil {
		t.Errorf("billing off: plan %v", v)
	}
}

func TestBillingLinkOnlyForAdmins(t *testing.T) {
	e := newBillingEnv(t)
	e.subscribed("standard", intervalMonth)
	link := `href="/billing"`
	if body := e.admin().do("GET", "/credentials", nil).Body.String(); !strings.Contains(body, link) || !strings.Contains(body, ">Billing</a>") {
		t.Error("a team admin's sidebar has no Billing link")
	}
	if body := e.admin().do("GET", "/billing", nil).Body.String(); !strings.Contains(body, link+` aria-current="page"`) {
		t.Error("Billing is not marked in the sidebar on its page")
	}
	if m := e.apiWorkspace(e.hatchTokens(e.admin())); m["links"].(map[string]any)["billing"] != testPublicURL+"/billing" {
		t.Errorf("admin links %v", m["links"])
	}
	for _, role := range []Role{RoleDeveloper, RoleContributor} {
		b := e.memberAs(role)
		if body := b.do("GET", "/credentials", nil).Body.String(); strings.Contains(body, link) {
			t.Errorf("%s sees the Billing link", role)
		}
		if rec := b.do("GET", "/billing", nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s GET /billing: %d", role, rec.Code)
		}
		if role == RoleDeveloper {
			if m := e.apiWorkspace(e.hatchTokens(b)); m["links"] != nil {
				t.Errorf("%s links %v", role, m["links"])
			}
		}
	}
}

// pageContent is body after the account menu, where the page's own content
// starts; the test fails when the menu's "Sign out" is not found.
func pageContent(t *testing.T, body string) string {
	t.Helper()
	i := strings.Index(body, "Sign out")
	if i < 0 {
		t.Fatalf("no account menu on the page:\n%s", body)
	}
	return body[i:]
}
