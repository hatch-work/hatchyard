package console

import (
	"errors"

	"github.com/hatch-work/hatchyard/internal/registrar"
)

// DomainsConfig turns on domain buying: team admins buy a domain through
// Stripe Checkout, and the console registers it with the registrar. nil
// means domain buying is off: no domain route is registered and there is no
// Domains link. It needs billing, because every domain is paid for through
// Stripe.
type DomainsConfig struct {
	// Registrar calls the registrar with the user
	// HATCHYARD_CONSOLE_REGISTRAR_USER and the token in the file
	// HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE names. It uses the registrar's
	// sandbox unless HATCHYARD_CONSOLE_REGISTRAR_SANDBOX=false.
	Registrar *registrar.Client
}

// checkDomains refuses a domain buying setup the console cannot serve.
// Domains are paid for through Stripe, so they need billing, and the two
// must agree on real money: a live Stripe key with the registrar's sandbox
// would take real payments for domains that are never registered, and a
// test key with the live registrar would register real domains nobody paid
// for.
func checkDomains(d *DomainsConfig, b *BillingConfig) error {
	if d.Registrar == nil {
		return errors.New("domain buying needs HATCHYARD_CONSOLE_REGISTRAR_USER and HATCHYARD_CONSOLE_REGISTRAR_TOKEN_FILE")
	}
	if b == nil {
		return errors.New("domain buying takes payment through Stripe, so it needs billing: set HATCHYARD_CONSOLE_STRIPE_KEY_FILE and HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE, or turn domain buying off")
	}
	live := b.Stripe != nil && b.Stripe.Live()
	switch {
	case live && d.Registrar.Sandbox():
		return errors.New("billing takes real payments (a live Stripe key) but the registrar is its sandbox, so paid domains would never be registered: set HATCHYARD_CONSOLE_REGISTRAR_SANDBOX=false, or use a Stripe test key")
	case !live && !d.Registrar.Sandbox():
		return errors.New("the registrar is live (HATCHYARD_CONSOLE_REGISTRAR_SANDBOX=false) but billing uses a Stripe test key, so real domains would be registered without real payment: use a live Stripe key with HATCHYARD_CONSOLE_STRIPE_LIVE=1, or set HATCHYARD_CONSOLE_REGISTRAR_SANDBOX=true")
	}
	return nil
}

// domainsOn reports whether domain buying is on.
func (s *Server) domainsOn() bool { return s.domains != nil }

// domainPriceCents is what a customer pays for a domain the registrar
// charges costCents for: the cost plus 20% or $5, whichever is more, then
// rounded up to the next whole dollar less one cent ($15.99, $31.99). It is
// Hatch's formula, in whole cents so no rounding drifts.
func domainPriceCents(costCents int64) int64 {
	withMarkup := costCents + max(500, ceilDiv(costCents*20, 100))
	return ceilDiv(withMarkup, 100)*100 - 1
}

// ceilDiv is a/b rounded up, for a >= 0 and b > 0.
func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }
