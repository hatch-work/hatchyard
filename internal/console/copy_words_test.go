package console

import (
	"context"
	"html"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The key to-do on a self-run workspace is in customer words: no gateway,
// operator key, box or install.
func TestKeyRefusedCustomerWords(t *testing.T) {
	if m := regexp.MustCompile(`(?i)gateway|operator|\bbox\b|\binstall\b`).FindString(keyRefused); m != "" {
		t.Errorf("keyRefused says %q: %s", m, keyRefused)
	}
	if !strings.Contains(keyRefused, "team admin") || !strings.Contains(keyRefused, "settings") {
		t.Errorf("keyRefused does not say who fixes it and where: %s", keyRefused)
	}
}

// The API keys page and the MCP address wait use the professional words.
func TestKeysPageWords(t *testing.T) {
	f := newAppTeam(t)
	body := f.admin.do("GET", "/installs/"+f.adminIn+"/keys", nil).Body.String()
	text := html.UnescapeString(visibleText(body))
	for _, want := range []string{"An MCP client gets one address and one key", "Create API key"} {
		if !strings.Contains(text, want) {
			t.Errorf("the keys page lacks %q", want)
		}
	}
	if m := regexp.MustCompile(`Your AI gets|Make the key|\bMade\b`).FindString(text); m != "" {
		t.Errorf("the keys page still says %q", m)
	}
	if k, _ := templateFS.ReadFile("templates/keys.html"); !strings.Contains(string(k), "<th>Created</th>") || strings.Contains(string(k), "<th>Made</th>") {
		t.Error("the keys table's column is not Created")
	}
	b, _ := templateFS.ReadFile("templates/base.html")
	if strings.Contains(string(b), "Your AI address") || !strings.Contains(string(b), "The MCP address is being set up.") {
		t.Error("the MCP address wait still says Your AI address")
	}
}

// notCustomerWords are words a customer never reads on billing's pages and
// emails: failure words, server words and sizes.
var (
	notCustomerWords = regexp.MustCompile(`(?i)failed|down|sleeping|droplet|bundle|memory|cpu`)
	gbWords          = regexp.MustCompile(`\bGB\b`)
	pageLink         = regexp.MustCompile(`(?:href|action|src)="([^"]*)"`)
	mailLink         = regexp.MustCompile(`https?://[^\s"<>]+`)
)

// customerWordsIn reports the words of text a customer must not read.
func customerWordsIn(text string) []string {
	out := notCustomerWords.FindAllString(text, -1)
	out = append(out, gbWords.FindAllString(text, -1)...)
	return append(out, ipLiterals(text)...)
}

// Every Billing page state that exists today (Task 8's ruling: a canceled
// plan is Needs your input until stopping is built), Choose a plan, Change
// plan, the payment being confirmed, and every billing email are in customer
// words, with no address and no size, and link only to this console.
func TestBillingPagesAndMailsUseCustomerWords(t *testing.T) {
	type page struct{ name, raw string }
	var pages []page
	get := func(name string, b *browser, path string) {
		t.Helper()
		rec := b.do("GET", path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: GET %s: %d %q", name, path, rec.Code, rec.Header().Get("Location"))
		}
		pages = append(pages, page{name + " " + path, rec.Body.String()})
	}

	// No plan yet: Choose a plan, also after cancelling at Stripe.
	e := newBillingEnv(t)
	get("no plan", e.admin(), "/billing/plans")
	get("no plan", e.admin(), "/billing/plans?cancelled=1")

	// The payment being confirmed.
	pe := newBillingEnv(t)
	row, sess := pe.checkout(pe.admin(), "standard", intervalMonth)
	pe.completed(sess)
	if err := pe.stripe.SetPaymentStatus(sess, "unpaid"); err != nil {
		t.Fatal(err)
	}
	get("confirming", pe.admin(), "/billing/return?c="+row)
	get("confirming", pe.admin(), "/billing/plans")
	get("confirming", pe.admin(), "/workspaces")

	// Each state of a plan.
	for _, st := range []struct {
		name, shown, line string
		set               func(*billingSub)
	}{
		// Billing shows no status word: a line only when the admin must act
		// or the plan is ending.
		{"active", "Plus plan", "$490 a year. Renews on 12 Jan 2027.", func(s *billingSub) {}},
		// Nothing stops the workspace at the period end until Task 9, so
		// the line never says it stops.
		{"cancel at period end", "Plus plan", "Your plan ends on 12 Jan 2027.",
			func(s *billingSub) { s.CancelAtPeriodEnd = true }},
		{"past due", "Plus plan", linePastDueAdmin, func(s *billingSub) { s.Status = subPastDue }},
		{"unpaid", "Plus plan", linePastDueAdmin, func(s *billingSub) { s.Status = subUnpaid }},
		{"canceled", "Plus plan", lineCanceledAdmin, func(s *billingSub) { s.Status = subCanceled }},
	} {
		se := newBillingEnv(t)
		team, _ := se.subscribed("plus", intervalYear)
		se.setSub(team, func(s *billingSub) { s.PeriodEnd = periodEnd; st.set(s) })
		get(st.name, se.admin(), "/billing")
		if text := plainText(pages[len(pages)-1].raw); !strings.Contains(text, st.shown) || !strings.Contains(text, st.line) ||
			strings.Contains(text, "Stopped") || regexp.MustCompile(`(?i)\bstops?\b|\bstopped\b`).MatchString(text) {
			t.Errorf("%s: Billing does not show %s and %q alone, or says the workspace stops:\n%s", st.name, st.shown, st.line, text)
		}
		get(st.name, se.admin(), "/workspaces")
		if text := plainText(pages[len(pages)-1].raw); regexp.MustCompile(`(?i)\bstops\b`).MatchString(text) {
			t.Errorf("%s: the workspaces page says the workspace stops:\n%s", st.name, text)
		}
		// Change plan; while a payment did not go through, Billing says
		// what to do instead.
		if rec := se.admin().do("GET", "/billing/plans", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/billing" {
			get(st.name, se.admin(), "/billing/plans")
		}
	}
	// Enterprise.
	ee := newBillingEnv(t)
	_, team := ee.adminTeam()
	if _, err := ee.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	get("enterprise", ee.admin(), "/billing")

	for _, p := range pages {
		if bad := customerWordsIn(plainText(p.raw)); len(bad) > 0 {
			t.Errorf("%s says %q:\n%s", p.name, bad, plainText(p.raw))
		}
		for _, m := range pageLink.FindAllStringSubmatch(p.raw, -1) {
			link := m[1]
			if `href="`+link+`"` == docsLink {
				continue // the layout's Docs link
			}
			if !strings.HasPrefix(link, testPublicURL+"/") && (!strings.HasPrefix(link, "/") || strings.HasPrefix(link, "//")) && !strings.HasPrefix(link, "#") {
				t.Errorf("%s links to %q", p.name, link)
			}
		}
	}

	// Every billing email: a declined payment on a monthly and a yearly
	// plan, and the admin's email about a paid server still being set up.
	me := newBillingEnv(t)
	me.srv.adminEmail = "root@example.test"
	_, sub := me.subscribed("standard", intervalMonth)
	me.setStatus(sub, "past_due")
	me.invoiceEvent("evt_words_month", evInvoiceFailed, sub, me.clock.Now().Add(time.Minute))
	ye := newBillingEnv(t)
	_, ysub := ye.subscribed("plus", intervalYear)
	ye.setStatus(ysub, "past_due")
	ye.invoiceEvent("evt_words_year", evInvoiceFailed, ysub, ye.clock.Now().Add(time.Minute))
	acct, mteam := me.adminTeam()
	me.srv.paidTryFailed(context.Background(), &Order{ID: strings.Repeat("a", 32), AccountID: acct, TeamID: mteam, CreateAttempts: paidAlertAttempts}, "no room in the region")

	mails := 0
	for _, env := range []*billingEnv{me, ye} {
		rows, err := env.store.db.Query(`SELECT key, subject, body FROM mail_outbox ORDER BY id`)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var key, subject, body string
			if err := rows.Scan(&key, &subject, &body); err != nil {
				t.Fatal(err)
			}
			mails++
			for what, text := range map[string]string{"subject": subject, "body": body} {
				if bad := customerWordsIn(text); len(bad) > 0 {
					t.Errorf("email %s: its %s says %q: %q", key, what, bad, text)
				}
			}
			links := mailLink.FindAllString(body, -1)
			if len(links) == 0 {
				t.Errorf("email %s has no link: %q", key, body)
			}
			for _, l := range links {
				if !strings.HasPrefix(l, testPublicURL+"/") {
					t.Errorf("email %s links to %q", key, l)
				}
			}
		}
		rows.Close()
	}
	if mails != 3 {
		t.Errorf("%d emails queued, want 3 (declined monthly, declined yearly, the admin's)", mails)
	}
}
