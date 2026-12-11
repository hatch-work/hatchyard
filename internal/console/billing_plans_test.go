package console

import (
	"slices"
	"strings"
	"testing"
)

func TestCataloguePrices(t *testing.T) {
	want := []struct {
		id, name    string
		month, year int64
		lines       []string
		memoryMB    int
		builds      bool
	}{
		{"standard", "Standard", 1900, 19000, []string{"Room for a handful of apps", "Your apps, ready to use"}, 1024, false},
		{"plus", "Plus", 4900, 49000, []string{"Room for more apps", "Builds from your repositories"}, 3072, true},
	}
	if len(billingPlans) != len(want) {
		t.Fatalf("%d plans, want %d", len(billingPlans), len(want))
	}
	for i, w := range want {
		p := billingPlans[i]
		if p.ID != w.id || p.Name != w.name || p.MonthCents != w.month || p.YearCents != w.year {
			t.Errorf("plan %d = %s %q %d/%d, want %s %q %d/%d", i, p.ID, p.Name, p.MonthCents, p.YearCents, w.id, w.name, w.month, w.year)
		}
		if p.YearCents != 10*p.MonthCents {
			t.Errorf("%s: a year costs %d, want ten months (%d)", p.ID, p.YearCents, 10*p.MonthCents)
		}
		if p.Tier != planStandard {
			t.Errorf("%s: tier %q, want %q", p.ID, p.Tier, planStandard)
		}
		if !slices.Equal(p.Lines, w.lines) {
			t.Errorf("%s: lines %q, want %q", p.ID, p.Lines, w.lines)
		}
		// R2: recorded for shared-server placement, not a paid order's size.
		if p.Size != "" || p.MemoryMB != w.memoryMB || p.Builds != w.builds {
			t.Errorf("%s: size %q memory %d builds %t, want \"\" %d %t", p.ID, p.Size, p.MemoryMB, p.Builds, w.memoryMB, w.builds)
		}
		// Customer words only: a card never names a size.
		for _, l := range p.Lines {
			low := strings.ToLower(l)
			for _, bad := range []string{"gb", "mb", "cpu", "memory", "droplet", "bundle"} {
				if strings.Contains(low, bad) {
					t.Errorf("%s: line %q names %q", p.ID, l, bad)
				}
			}
		}
		if got, ok := planByID(w.id); !ok || got.ID != w.id {
			t.Errorf("planByID(%q) = %v, %t", w.id, got.ID, ok)
		}
	}
	if _, ok := planByID("enterprise"); ok {
		t.Error("Enterprise is in the catalogue; it never goes through Checkout")
	}
}

func TestLookupKeysRoundTrip(t *testing.T) {
	if got := lookupKey("plus", "year"); got != "hatchyard_plus_year" {
		t.Errorf("lookupKey(plus, year) = %q", got)
	}
	for _, p := range billingPlans {
		for _, iv := range []string{intervalMonth, intervalYear} {
			id, got, ok := parseLookupKey(lookupKey(p.ID, iv))
			if !ok || id != p.ID || got != iv {
				t.Errorf("parseLookupKey(lookupKey(%s, %s)) = %q, %q, %t", p.ID, iv, id, got, ok)
			}
		}
	}
	for _, k := range []string{
		"", "hatchyard_", "hatchyard_plus", "hatchyard_plus_", "hatchyard__month", "hatchyard_gold_month",
		"hatchyard_plus_week", "hatchyard_plus_month_x", "other_plus_month", "HATCHYARD_plus_month",
		"hatchyard_enterprise_month", "hatchyard_plus_Month", " hatchyard_plus_month",
	} {
		if id, iv, ok := parseLookupKey(k); ok || id != "" || iv != "" {
			t.Errorf("parseLookupKey(%q) = %q, %q, %t; want not ok", k, id, iv, ok)
		}
	}
}

func TestStripeStatusMapping(t *testing.T) {
	for raw, want := range map[string]string{
		"active":             subActive,
		"trialing":           subActive,
		"past_due":           subPastDue,
		"incomplete":         subPastDue,
		"unpaid":             subUnpaid,
		"paused":             subUnpaid,
		"canceled":           subCanceled,
		"incomplete_expired": subCanceled,
		// A status Stripe adds later: never active, never canceled.
		"":             subPastDue,
		"some_new_one": subPastDue,
	} {
		if got := stripeStatus(raw); got != want {
			t.Errorf("stripeStatus(%q) = %q, want %q", raw, got, want)
		}
	}
}
