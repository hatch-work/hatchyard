package console

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hatch-work/hatchyard/internal/registrar"
	"github.com/hatch-work/hatchyard/internal/registrar/registrartest"
)

// domainsEnv is a billingEnv with domain buying on against a fake
// registrar (sandbox mode, matching billing's Stripe test key).
type domainsEnv struct {
	*billingEnv
	reg *registrartest.Server
	// tokenFile holds registrartest.DefaultToken.
	tokenFile string
	registrar *registrar.Client
}

// newDomainsEnv starts a fake registrar and a billing console whose
// Config.Domains talks to it.
func newDomainsEnv(t *testing.T) *domainsEnv {
	t.Helper()
	reg := registrartest.New(t)
	tokenFile := filepath.Join(t.TempDir(), "registrar.token")
	if err := os.WriteFile(tokenFile, []byte(registrartest.DefaultToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := registrar.New(registrar.Config{User: registrartest.DefaultUser, TokenFile: tokenFile, BaseURL: reg.URL()})
	if err != nil {
		t.Fatal(err)
	}
	b := newBillingEnv(t, func(c *Config) { c.Domains = &DomainsConfig{Registrar: client} })
	return &domainsEnv{billingEnv: b, reg: reg, tokenFile: tokenFile, registrar: client}
}
