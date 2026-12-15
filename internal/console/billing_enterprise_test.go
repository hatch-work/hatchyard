package console

import (
	"net/http"
	"strings"
	"testing"
)

// The Enterprise card on Choose a plan and Change plan: shown with a
// contact address, hidden without one, hidden for an Enterprise team, and
// its mail's subject encoded.
func TestEnterpriseCardOnPlans(t *testing.T) {
	const card = `<h2 id="plan-enterprise">Enterprise</h2>`
	page := func(e *billingEnv, path string) string {
		t.Helper()
		rec := e.admin().do("GET", path, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, plainText(rec.Body.String()))
		}
		return rec.Body.String()
	}

	// Without a contact address there is no card, so no dead button.
	e := newBillingEnv(t)
	_, team := e.adminTeam()
	if raw := page(e, "/billing/plans"); strings.Contains(raw, card) || strings.Contains(raw, enterpriseAction) {
		t.Errorf("Choose a plan shows the Enterprise card without a contact address:\n%s", plainText(raw))
	}

	// With one: on Choose a plan, beside the plans, with no price.
	e.srv.contactEmail = "sales@example.com"
	if _, err := e.store.db.Exec(`UPDATE teams SET name = ? WHERE id = ?`, "Acme & Co #1?", team); err != nil {
		t.Fatal(err)
	}
	raw := page(e, "/billing/plans")
	want := `href="mailto:sales@example.com?subject=Enterprise%20for%20Acme%20%26%20Co%20%231%3F">Contact us</a>`
	if !strings.Contains(raw, card) || !strings.Contains(raw, enterpriseCardLine) || !strings.Contains(raw, want) {
		t.Errorf("Choose a plan lacks the Enterprise card %s:\n%s", want, raw)
	}
	if i := strings.Index(raw, card); i >= 0 && strings.Contains(raw[i:strings.Index(raw[i:], "</section>")+i], "$") {
		t.Error("the Enterprise card shows a price")
	}

	// On Change plan too.
	e2 := newBillingEnv(t)
	e2.srv.contactEmail = "sales@example.com"
	e2.subscribed("standard", intervalMonth)
	if raw := page(e2, "/billing/plans"); !strings.Contains(raw, card) || !strings.Contains(raw, changeIntro) {
		t.Errorf("Change plan lacks the Enterprise card:\n%s", plainText(raw))
	}

	// An Enterprise team never sees it.
	if _, err := e.store.db.Exec(`UPDATE teams SET plan = 'enterprise' WHERE id = ?`, team); err != nil {
		t.Fatal(err)
	}
	if c := e.srv.enterpriseContact(team); c != nil {
		t.Errorf("an Enterprise team gets the card: %+v", c)
	}
}

func TestEnterpriseMail(t *testing.T) {
	for team, want := range map[string]string{
		"Acme":            "mailto:sales@example.com?subject=Enterprise%20for%20Acme",
		"A&B?c=d#e":       "mailto:sales@example.com?subject=Enterprise%20for%20A%26B%3Fc%3Dd%23e",
		"Ünïcode Co":      "mailto:sales@example.com?subject=Enterprise%20for%20%C3%9Cn%C3%AFcode%20Co",
		"line\nbreak":     "mailto:sales@example.com?subject=Enterprise%20for%20line%0Abreak",
		"50% off / today": "mailto:sales@example.com?subject=Enterprise%20for%2050%25%20off%20%2F%20today",
	} {
		if got := enterpriseMail("sales@example.com", team); got != want {
			t.Errorf("%q: %s, want %s", team, got, want)
		}
	}
}
