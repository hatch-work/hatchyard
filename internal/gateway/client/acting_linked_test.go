package client_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// A gateway linked to a console refuses an operator-key call to every
// route that takes acting when the call doesn't say for whom (428
// acting_required), and takes the same call from a client made with
// AsOperator, which says it is the operator's own.
func TestLinkedGatewayRefusesCallsWithoutActing(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	sec, err := gateway.NewSecrets(s, []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(s, gateway.Options{Secrets: sec})
	if err != nil {
		t.Fatal(err)
	}
	operator, _, err := g.CreateKey(context.Background(), "ops", []string{gateway.OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	if err := g.SetConsoleLink(&gateway.ConsoleLink{CheckinURL: "https://console.example.com/api/servers/checkin", ConsoleInstall: strings.Repeat("a", 32)}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	calls := map[string]func(c *client.Client) error{
		"install": func(c *client.Client) error {
			_, err := c.QueueInstall(ctx, gateway.InstallInput{Kind: "recipe", Action: "add", App: "nope"})
			return err
		},
		"upgrade": func(c *client.Client) error {
			_, err := c.UpgradeApp(ctx, "nope", gateway.AppUpgradeInput{})
			return err
		},
		"remove": func(c *client.Client) error { return c.DeleteApp(ctx, "nope") },
		"patch": func(c *client.Client) error {
			_, err := c.SetAppAllow(ctx, "nope", gateway.AllowAnyone, nil)
			return err
		},
		"secret":        func(c *client.Client) error { return c.PutAppCredential(ctx, "nope", "settings.x", []byte("v")) },
		"secret-delete": func(c *client.Client) error { return c.DeleteAppCredential(ctx, "nope", "settings.x") },
		"hosts":         func(c *client.Client) error { _, err := c.SetAppExtraHosts(ctx, "nope", nil); return err },
		"env": func(c *client.Client) error {
			_, err := c.PatchAppEnv(ctx, "nope", "", model.EnvPatch{})
			return err
		},
		"env-use":             func(c *client.Client) error { _, err := c.UseAppEnvVersion(ctx, "nope", "", 1, "x"); return err },
		"env-wire":            func(c *client.Client) error { return c.WireAppEnv(ctx, "nope", "", "x") },
		"block-secret":        func(c *client.Client) error { return c.PutSecret(ctx, "nope", "x", []byte("v")) },
		"block-secret-delete": func(c *client.Client) error { return c.DeleteSecret(ctx, "nope", "x") },
		"block-roles": func(c *client.Client) error {
			_, err := c.SetBundleRoles(ctx, "nope", map[string]string{"ana@example.com": "admin"})
			return err
		},
		"template": func(c *client.Client) error {
			_, err := c.StartTemplateInstall(ctx, gateway.TemplateInstallStart{Template: "website", Name: "nope"})
			return err
		},
	}
	// stripped is the gateway behind a server's HTTPS entry point, whose
	// door strip removes every X-Hatchyard- header a request brings: acting
	// must reach the gateway another way.
	stripped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for h := range r.Header {
			if strings.HasPrefix(strings.ToLower(h), "x-hatchyard-") {
				r.Header.Del(h)
			}
		}
		g.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(stripped.Close)
	plain, own := client.New(srv.URL, operator), client.New(srv.URL, operator, client.AsOperator())
	ownStripped := client.New(stripped.URL, operator, client.AsOperator())
	for name, call := range calls {
		if err := call(plain); client.StatusCode(err) != http.StatusPreconditionRequired || !strings.Contains(err.Error(), gateway.ActingRequired) {
			t.Errorf("%s without acting: %v", name, err)
		}
		if err := call(own); client.StatusCode(err) == http.StatusPreconditionRequired {
			t.Errorf("%s as the operator: %v", name, err)
		}
		if err := call(ownStripped); client.StatusCode(err) == http.StatusPreconditionRequired {
			t.Errorf("%s as the operator, its headers stripped on the way: %v", name, err)
		}
	}
}
