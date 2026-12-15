package console

import (
	"html"
	"net/http"
	"strings"
	"testing"
)

// Coming back from Stripe (another site), a browser may send neither
// session cookie. Each address Stripe sends it back to then answers with
// a page that opens the same address again from this site, so the Strict
// cookie goes with the second request; that one is never bounced again.
// A request that does find its session is served at once.
func TestStripeReturnsHopToSameSite(t *testing.T) {
	e := newDomainsEnv(t)
	returns := []string{
		"/billing/return?c=abc",
		"/billing/plans?cancelled=1",
		billingCardReturnPath + "?s=cs_test_abc",
		"/billing?done=" + doneCardKept,
		"/domains/return?o=abc",
		"/domains?cancelled=1",
	}
	fromStripe := func(b *browser) *browser {
		b.header = http.Header{"Sec-Fetch-Site": {"cross-site"}}
		return b
	}
	anon := fromStripe(e.browser("192.0.2.191"))
	signedIn, _ := e.signedInBrowser("payer@example.test", "192.0.2.192")
	fromStripe(signedIn)
	for _, p := range returns {
		rec := anon.do("GET", p, nil)
		body := rec.Body.String()
		path, _, _ := strings.Cut(p, "?")
		if rec.Code != http.StatusOK || !strings.Contains(body, `http-equiv="refresh"`) || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s with no cookies from another site: %d %q, want the hop page", p, rec.Code, plainText(body))
			continue
		}
		_, after, _ := strings.Cut(body, `content="0;url=`)
		target, _, _ := strings.Cut(after, `"`)
		target = html.UnescapeString(target)
		if !strings.HasPrefix(target, path+"?") || !strings.Contains(target, hopParam+"=1") {
			t.Errorf("%s hops to %q", p, target)
		}
		if rec := anon.do("GET", target, nil); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/signin") {
			t.Errorf("%s after the hop, still signed out: %d %q, want sign-in", target, rec.Code, rec.Header().Get("Location"))
		}
		if rec := signedIn.do("GET", p, nil); strings.Contains(rec.Body.String(), "Returning to Hatchyard") {
			t.Errorf("%s with the session cookie got the hop page", p)
		}
	}
	// A page of this site that finds no session goes to sign-in at once.
	same := e.browser("192.0.2.193")
	if rec := same.do("GET", "/billing", nil); rec.Code != http.StatusSeeOther {
		t.Errorf("same-site signed out /billing: %d, want sign-in", rec.Code)
	}
}
