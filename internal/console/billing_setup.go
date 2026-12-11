package console

// StripePrice is one price `hatchyard console billing-setup` keeps in
// Stripe: a plan of the catalogue at one interval, in US cents.
type StripePrice struct {
	PlanID, PlanName string
	Interval         string // "month" or "year"
	LookupKey        string // hatchyard_<plan>_<interval>
	Cents            int64
}

// StripePrices is every price of the catalogue, plan by plan, the month
// before the year.
func StripePrices() []StripePrice {
	out := make([]StripePrice, 0, 2*len(billingPlans))
	for _, p := range billingPlans {
		out = append(out,
			StripePrice{PlanID: p.ID, PlanName: p.Name, Interval: intervalMonth, LookupKey: lookupKey(p.ID, intervalMonth), Cents: p.MonthCents},
			StripePrice{PlanID: p.ID, PlanName: p.Name, Interval: intervalYear, LookupKey: lookupKey(p.ID, intervalYear), Cents: p.YearCents})
	}
	return out
}

// StripeWebhookPath is where Stripe sends the console's webhook events,
// under HATCHYARD_CONSOLE_PUBLIC_URL.
const StripeWebhookPath = "/api/stripe/webhook"

// StripeWebhookEvents are the events billing-setup subscribes the webhook
// endpoint to: the ones the console's webhook handler acts on.
func StripeWebhookEvents() []string {
	return []string{
		"checkout.session.completed",
		"checkout.session.async_payment_succeeded",
		"checkout.session.async_payment_failed",
		"checkout.session.expired",
		"customer.subscription.created",
		"customer.subscription.updated",
		"customer.subscription.deleted",
		"invoice.paid",
		"invoice.payment_failed",
		"charge.refunded",
	}
}
