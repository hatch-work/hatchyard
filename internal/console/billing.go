package console

import (
	"errors"
	"net/http"

	"github.com/hatch-work/hatchyard/internal/stripe"
)

// BillingConfig turns billing on: team admins pay for hosting through
// Stripe Checkout. nil means billing is off: no billing route is registered,
// there is no Billing link, plan in /api/workspace is null, and ordering
// works as before.
type BillingConfig struct {
	// Stripe calls Stripe with the key HATCHYARD_CONSOLE_STRIPE_KEY_FILE
	// names.
	Stripe *stripe.Client
	// Webhook checks the signatures of Stripe's webhook calls with the
	// secret HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE names. New sets
	// its clock to the console's.
	Webhook *stripe.Webhook
}

// checkBilling refuses a billing setup the console cannot serve (R6). A
// payment makes a server, so billing needs ordering, and every ordered
// server gets its own name, so it needs workspace names too.
func checkBilling(b *BillingConfig, p *ProvisionConfig) error {
	if b.Stripe == nil || b.Webhook == nil {
		return errors.New("billing needs both HATCHYARD_CONSOLE_STRIPE_KEY_FILE and HATCHYARD_CONSOLE_STRIPE_WEBHOOK_SECRET_FILE")
	}
	if p == nil {
		return errors.New("billing makes a server for each payment, so it needs ordering servers: set HATCHYARD_CONSOLE_DO_TOKEN_FILE, or turn billing off")
	}
	if p.Names == nil {
		return errors.New("billing makes a server for each payment, and each one needs its own name: set HATCHYARD_WORKSPACE_DOMAIN and HATCHYARD_CONSOLE_DO_DNS_TOKEN_FILE, or turn billing off")
	}
	return nil
}

// requireBillingAdmin serves h to a team admin. requireSession runs first,
// so a browser that is not signed in goes to the sign-in page. Any other
// member gets the console's plain "Page not found", never a 403, so the
// billing pages are not shown to exist.
func (s *Server) requireBillingAdmin(h http.HandlerFunc) http.HandlerFunc {
	return s.requireSession(func(w http.ResponseWriter, r *http.Request) {
		if m := stateOf(r).member; m == nil || m.Role != RoleAdmin {
			s.message(w, http.StatusNotFound, "Page not found", "There is no page at this address. Go to the start page.")
			return
		}
		h(w, r)
	})
}
