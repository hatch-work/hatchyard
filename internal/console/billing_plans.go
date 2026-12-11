package console

import "strings"

// billingPlan is a hosting plan a team admin can pay for through Stripe
// Checkout. ID is baked into the Stripe lookup keys (lookupKey), so renaming
// one means new prices through billing-setup. Tier is the teams.plan the
// plan gives. Lines are the plan card's words: never a size.
//
// Size is the droplet size a paid order asks for; "" means
// ProvisionConfig.Size, until shared-server placement takes over. MemoryMB
// and Builds are the owner's internal limits for that placement (R2). They
// are data only: never shown on a card or a page, and not enforced here.
type billingPlan struct {
	ID, Name, Tier        string
	MonthCents, YearCents int64
	Lines                 []string
	Size                  string
	MemoryMB              int
	Builds                bool
}

// billingPlans is the catalogue, in the order the plans are shown. A year
// costs ten months.
var billingPlans = []billingPlan{
	{
		ID: "standard", Name: "Standard", Tier: planStandard,
		MonthCents: 1900, YearCents: 19000,
		Lines:    []string{"Room for a handful of apps", "Your apps, ready to use"},
		MemoryMB: 1024, Builds: false,
	},
	{
		ID: "plus", Name: "Plus", Tier: planStandard,
		MonthCents: 4900, YearCents: 49000,
		Lines:    []string{"Room for more apps", "Builds from your repositories"},
		MemoryMB: 3072, Builds: true,
	},
}

// planByID is the catalogue's plan with id.
func planByID(id string) (billingPlan, bool) {
	for _, p := range billingPlans {
		if p.ID == id {
			return p, true
		}
	}
	return billingPlan{}, false
}

// Billing intervals, the CHECK values of billing_checkouts.interval and
// Stripe's recurring.interval.
const (
	intervalMonth = "month"
	intervalYear  = "year"
)

// lookupKeyPrefix starts every Stripe price lookup key the console uses.
const lookupKeyPrefix = "hatchyard_"

// lookupKey is the Stripe price lookup key of a plan and interval, such as
// "hatchyard_plus_year".
func lookupKey(planID, interval string) string {
	return lookupKeyPrefix + planID + "_" + interval
}

// parseLookupKey is the plan and interval of a lookup key. ok is false for
// a key that is not one of the catalogue's: another prefix, a plan the
// catalogue does not have, or an interval other than month and year.
func parseLookupKey(k string) (planID, interval string, ok bool) {
	rest, found := strings.CutPrefix(k, lookupKeyPrefix)
	if !found {
		return "", "", false
	}
	i := strings.LastIndexByte(rest, '_')
	if i < 0 {
		return "", "", false
	}
	planID, interval = rest[:i], rest[i+1:]
	if _, known := planByID(planID); !known || (interval != intervalMonth && interval != intervalYear) {
		return "", "", false
	}
	return planID, interval, true
}

// Subscription statuses as the console stores them (the CHECK values of
// billing_subscriptions.status).
const (
	subActive   = "active"
	subPastDue  = "past_due"
	subUnpaid   = "unpaid"
	subCanceled = "canceled"
)

// stripeStatus maps a Stripe subscription status to the console's four
// (R12): trialing counts as active, incomplete as past_due, paused as
// unpaid and incomplete_expired as canceled. A status Stripe adds later is
// past_due: never active, so it gives nothing for free, and never canceled,
// so it never starts the clock towards deleting data.
func stripeStatus(raw string) string {
	switch raw {
	case "active", "trialing":
		return subActive
	case "past_due", "incomplete":
		return subPastDue
	case "unpaid", "paused":
		return subUnpaid
	case "canceled", "incomplete_expired":
		return subCanceled
	}
	return subPastDue
}
