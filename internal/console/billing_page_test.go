package console

import (
	"encoding/json"
	"net/http"
	"net/url"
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

// portalForms counts the forms on body that post to the portal.
func portalForms(body string) int {
	return strings.Count(body, `action="/billing/portal"`)
}

func TestBillingPageStates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		set    func(*billingSub)
		held   string
		status string
		line   string
		// action is the first button's words; portal is whether it posts
		// to the portal (else it links to Choose or Change plan).
		action string
		portal bool
		next   bool
	}{
		{"active", func(s *billingSub) {}, "", "Running", "Your plan renews on 12 Jan 2027.", "Change plan", false, true},
		{"cancel at period end", func(s *billingSub) { s.CancelAtPeriodEnd = true }, "", "Running",
			"Your plan ends on 12 Jan 2027. Choose a plan to keep your workspace running after that.", "Choose a plan", true, false},
		{"past due", func(s *billingSub) { s.Status = subPastDue }, "", "Needs your input",
			"Your last payment didn't go through. Update your card to keep your workspace running.", "Update card", true, false},
		{"unpaid in the grace period", func(s *billingSub) { s.Status = subUnpaid }, "", "Needs your input",
			"Your last payment didn't go through. Update your card to keep your workspace running.", "Update card", true, false},
		{"unpaid, held", func(s *billingSub) { s.Status = subUnpaid }, holdUnpaid, "Stopped",
			"Your workspace is stopped because the plan is unpaid. Your data is kept. Update your card to start it again.", "Update card", true, false},
		// Canceled but not held yet: the apps still run (ruling I1).
		{"canceled, not held", func(s *billingSub) { s.Status = subCanceled }, "", "Needs your input",
			"Your plan has ended. Choose a plan to keep your workspace running.", "Choose a plan", false, false},
		{"canceled, held", func(s *billingSub) { s.Status = subCanceled }, holdEnded, "Stopped",
			"Your plan has ended. Your data is kept until 11 Feb 2027. Choose a plan to start your workspace again.", "Choose a plan", false, false},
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
			for _, want := range []string{"Billing", "Plus", "$490 a year", tc.status, tc.line, "Manage payment and invoices", tc.action} {
				if !strings.Contains(body, want) {
					t.Errorf("the page lacks %q:\n%s", want, body)
				}
			}
			if got := strings.Contains(raw, "<dt>Next payment</dt><dd>12 Jan 2027</dd>"); got != tc.next {
				t.Errorf("next payment shown %t, want %t", got, tc.next)
			}
			wantPortal := 1
			if tc.portal {
				wantPortal = 2
			}
			if n := portalForms(raw); n != wantPortal {
				t.Errorf("%d forms post to the portal, want %d", n, wantPortal)
			}
			if !tc.portal && !strings.Contains(raw, `href="/billing/plans"`) {
				t.Error("no link to the plans")
			}
			for _, bad := range []string{"GB", "CPU", "memory", "droplet", "bundle", "failed", "past_due", "canceled", "unpaid ", "sleeping"} {
				if strings.Contains(body, bad) {
					t.Errorf("the page shows %q", bad)
				}
			}
			if strings.Contains(withoutConsoleJS(raw), "<script") {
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
	if strings.Contains(raw, "<button") && strings.Contains(raw, "/billing/") || strings.Contains(raw, "Change plan") {
		t.Errorf("enterprise sees billing buttons:\n%s", raw)
	}
	if rec := e.admin().do("GET", "/billing/plans", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing" {
		t.Errorf("enterprise plans: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestChangePlanSendsAlwaysInvoice(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("standard", intervalMonth)
	before := e.sub(team)
	b := e.admin()
	oldPrice, invoice := e.subPriceAndInvoice(subID)

	rec := b.do("GET", "/billing/plans", nil)
	raw := rec.Body.String()
	if rec.Code != http.StatusOK {
		t.Fatalf("change plan page: %d %s", rec.Code, raw)
	}
	body := plainText(raw)
	for _, want := range []string{changeTitle, changeIntro, "Current plan", "Change to Plus", "Billing"} {
		if !strings.Contains(body, want) {
			t.Errorf("Change plan lacks %q", want)
		}
	}
	if strings.Contains(raw, `action="/billing/checkout"`) || strings.Count(raw, `action="/billing/plan"`) != len(billingPlans) {
		t.Errorf("Change plan forms do not post to /billing/plan:\n%s", raw)
	}
	if strings.Count(body, "Current plan") != 1 {
		t.Errorf("more than one current plan:\n%s", body)
	}

	// The same plan and interval: nothing to change.
	tok := b.csrf("/billing/plans")
	if rec := b.do("POST", "/billing/plan", url.Values{"csrf": {tok}, "plan": {"standard"}, "interval": {intervalMonth}}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(plainText(rec.Body.String()), lineSamePlan) {
		t.Errorf("same plan: %d %s", rec.Code, rec.Body.String())
	}
	if n := len(e.stripeCalls("POST", "/v1/subscriptions/")); n != 0 {
		t.Fatalf("%d subscription updates for the same plan", n)
	}

	rec = b.do("POST", "/billing/plan", url.Values{"csrf": {tok}, "plan": {"plus"}, "interval": {intervalYear}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing?changed=1" {
		t.Fatalf("change: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	calls := e.stripeCalls("POST", "/v1/subscriptions/"+subID)
	if len(calls) != 1 {
		t.Fatalf("subscription updates: %+v", calls)
	}
	price := e.prices[lookupKey("plus", intervalYear)]
	f := calls[0].Form
	if f.Get("proration_behavior") != "always_invoice" || f.Get("payment_behavior") != "pending_if_incomplete" ||
		f.Get("items[0][price]") != price || f.Get("items[0][id]") == "" {
		t.Errorf("update form %v", f)
	}
	if want := subID + ":" + oldPrice + ":" + price + ":" + invoice; calls[0].IdempotencyKey != want {
		t.Errorf("Idempotency-Key %q, want %q", calls[0].IdempotencyKey, want)
	}
	if len(e.stripeCalls("GET", "/v1/subscriptions/"+subID)) == 0 {
		t.Error("the subscription was not read again before the change")
	}
	// Nothing is written until Stripe's events say so.
	if got := e.sub(team); got.Plan != "standard" || got.Interval != intervalMonth || got.StripeUpdated != before.StripeUpdated {
		t.Errorf("the change was written locally: %+v", got)
	}
	if body := plainText(b.do("GET", "/billing?changed=1", nil).Body.String()); !strings.Contains(body, lineChangePending) ||
		!strings.Contains(body, "Standard") {
		t.Errorf("after the change:\n%s", body)
	}
	if body := plainText(b.do("GET", "/billing", nil).Body.String()); strings.Contains(body, lineChangePending) {
		t.Error("the change notice shows without ?changed=1")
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

// A to B, back to A and to B again before any sync: every switch reaches
// Stripe as its own request and is made (ruling I2).
func TestChangePlanBackAndForthBeforeSync(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("standard", intervalMonth)
	before := e.sub(team)
	b := e.admin()
	tok := b.csrf("/billing/plans")
	keys := map[string]bool{}
	for i, plan := range []string{"plus", "standard", "plus"} {
		rec := b.do("POST", "/billing/plan", url.Values{"csrf": {tok}, "plan": {plan}, "interval": {intervalMonth}})
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing?changed=1" {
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
	// Plus is the same plan, Standard is a change.
	if got := e.sub(team); got.Plan != before.Plan || got.StripeUpdated != before.StripeUpdated {
		t.Fatalf("written locally: %+v", got)
	}
	if rec := b.do("POST", "/billing/plan", url.Values{"csrf": {tok}, "plan": {"plus"}, "interval": {intervalMonth}}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(plainText(rec.Body.String()), lineSamePlan) {
		t.Errorf("same as Stripe's plan: %d", rec.Code)
	}
}

func TestChangePlanRefusedWhilePastDue(t *testing.T) {
	e := newBillingEnv(t)
	team, subID := e.subscribed("standard", intervalMonth)
	b := e.admin()
	tok := b.csrf("/account")
	change := func() *http.Response {
		rec := b.do("POST", "/billing/plan", url.Values{"csrf": {tok}, "plan": {"plus"}, "interval": {intervalMonth}})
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
	rec := b.do("POST", "/billing/plan", url.Values{"csrf": {tok}, "plan": {"plus"}, "interval": {intervalMonth}})
	if rec.Code != http.StatusConflict || !strings.Contains(plainText(rec.Body.String()), lineUpdateCardFirst) {
		t.Fatalf("stored past_due: %d %s", rec.Code, rec.Body.String())
	}
	if len(e.stripeCalls("GET", "/v1/subscriptions/")) != reads {
		t.Error("Stripe was asked for a past_due plan change")
	}
	if n := len(e.stripeCalls("POST", "/v1/subscriptions/")); n != 0 {
		t.Errorf("%d subscription updates while past_due", n)
	}
	// The plans page sends a past_due team to Billing (Update card).
	if rec := b.do("GET", "/billing/plans", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing" {
		t.Errorf("plans while past_due: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestPortalReturnURLFromPublicURL(t *testing.T) {
	e := newBillingEnv(t)
	e.subscribed("standard", intervalMonth)
	b := e.admin()
	b.header.Set("X-Forwarded-Host", "evil.example.test")
	b.header.Set("X-Forwarded-Proto", "http")
	b.header.Set("Forwarded", "host=evil.example.test")
	tok := b.csrf("/billing")
	for i := 0; i < 2; i++ {
		rec := b.do("POST", "/billing/portal", url.Values{"csrf": {tok}})
		if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), e.stripe.URL+"/portal/") {
			t.Fatalf("portal: %d %q %s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
		}
	}
	calls := e.stripeCalls("POST", "/v1/billing_portal/sessions")
	if len(calls) != 2 {
		t.Fatalf("portal sessions: %+v", calls)
	}
	for _, c := range calls {
		if got := c.Form.Get("return_url"); got != testPublicURL+"/billing" {
			t.Errorf("return_url %q", got)
		}
		if !strings.HasPrefix(c.IdempotencyKey, "portal:") {
			t.Errorf("Idempotency-Key %q", c.IdempotencyKey)
		}
	}
	if calls[0].IdempotencyKey == calls[1].IdempotencyKey {
		t.Error("two clicks share an idempotency key")
	}
	// A team that never paid has no customer: Choose a plan instead.
	other, _ := e.signedInBrowser("other@example.test", "192.0.2.199")
	rec := other.do("POST", "/billing/portal", url.Values{"csrf": {other.csrf("/account")}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing/plans" {
		t.Errorf("no customer: %d %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestBillingFormsCSP(t *testing.T) {
	e := newBillingEnv(t)
	want := cspWith("https://checkout.stripe.com", "https://billing.stripe.com")
	if rec := e.admin().do("GET", "/billing/plans", nil); rec.Header().Get("Content-Security-Policy") != want {
		t.Errorf("Choose a plan CSP %q", rec.Header().Get("Content-Security-Policy"))
	}
	e.subscribed("standard", intervalMonth)
	for _, p := range []string{"/billing", "/billing/plans"} {
		rec := e.admin().do("GET", p, nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Security-Policy") != want {
			t.Errorf("%s: %d CSP %q", p, rec.Code, rec.Header().Get("Content-Security-Policy"))
		}
	}
}

func TestWorkspaceAPIPlanStatus(t *testing.T) {
	// The order of the checks, for every role.
	until := periodEnd.Add(dataKept)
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
		{workspaceFacts{Servers: true, Held: holdEnded, DataUntil: until}, RoleAdmin, "Stopped",
			"Your plan has ended. Your data is kept until 11 Feb 2027. Choose a plan to start your workspace again."},
		{workspaceFacts{Held: holdEnded, DataUntil: until}, RoleDeveloper, "Stopped",
			"Your team's plan has ended. Your data is kept until 11 Feb 2027. Ask a team admin to choose a plan in Billing."},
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
	check("canceled, held", subCanceled, "Standard", lineEndedAdmin(until), lineEndedMember(until), "Stopped")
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
