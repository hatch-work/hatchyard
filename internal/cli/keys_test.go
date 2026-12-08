package cli

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// cliHarness runs a gateway in-process and points the CLI at it through the
// environment, the way an operator on the box would have it set.
func cliHarness(t *testing.T) *gateway.Gateway {
	t.Helper()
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
	ctx := context.Background()
	fake := gateway.Bundle{Name: "fake", Tools: []gateway.Tool{{Name: "fake.echo", Description: "echo", InputSchema: json.RawMessage(`{"type":"object"}`),
		Handler: func(_ gateway.HandlerContext, a json.RawMessage) (json.RawMessage, error) { return a, nil }}},
		Scopes: map[string][]string{"read": {"fake.echo"}}}
	if err := g.RegisterBundle(ctx, fake); err != nil {
		t.Fatal(err)
	}
	operator, _, err := g.CreateKey(ctx, "operator", []string{gateway.OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	keyFile := filepath.Join(t.TempDir(), "operator.key")
	os.WriteFile(keyFile, []byte(operator+"\n"), 0o600)
	t.Setenv("HATCHYARD_GATEWAY", srv.URL)
	t.Setenv("HATCHYARD_OPERATOR_KEY_FILE", keyFile)
	t.Setenv("HATCHYARD_KEY", "")
	return g
}

func TestKeysCreateListRevoke(t *testing.T) {
	cliHarness(t)
	code, out, errOut := run(t, "keys", "create", "--name", "claude", "--grant", "fake:read")
	if code != 0 {
		t.Fatalf("create: exit %d, %s", code, errOut)
	}
	if !strings.Contains(out, "Your new key for claude (shown once, store it safely): hy_") {
		t.Fatalf("create output = %q", out)
	}
	code, out, _ = run(t, "keys", "list")
	if code != 0 || !strings.Contains(out, "claude") || !strings.Contains(out, "fake:read") || strings.Contains(out, "hy_") {
		t.Fatalf("list output = %q", out)
	}
	code, _, errOut = run(t, "keys", "create", "--name", "claude", "--grant", "fake:fly")
	if code != 1 || !strings.Contains(errOut, "valid scopes for fake: read") {
		t.Fatalf("bad grant: exit %d, %q", code, errOut)
	}
	code, out, _ = run(t, "keys", "revoke", "claude")
	if code != 0 || !strings.Contains(out, "revoked") {
		t.Fatalf("revoke: exit %d, %q", code, out)
	}
	code, out, _ = run(t, "keys", "list")
	if code != 0 || !strings.Contains(out, "revoked") {
		t.Fatalf("list after revoke = %q", out)
	}
	code, _, errOut = run(t, "keys", "frob")
	if code != 2 || !strings.Contains(errOut, "create, list or revoke") {
		t.Fatalf("unknown subcommand: exit %d, %q", code, errOut)
	}
}

func TestKeysNeedsAGatewayAndAKey(t *testing.T) {
	t.Setenv("HATCHYARD_GATEWAY", "")
	t.Setenv("HATCHYARD_OPERATOR_KEY_FILE", "")
	t.Setenv("HATCHYARD_KEY", "")
	code, _, errOut := run(t, "keys", "list")
	if code != 1 || !strings.Contains(errOut, "--gateway") {
		t.Fatalf("exit=%d stderr=%q", code, errOut)
	}
}

func TestLogsShowsTheAuditTable(t *testing.T) {
	cliHarness(t)
	run(t, "keys", "create", "--name", "claude", "--grant", "fake:read")
	code, out, errOut := run(t, "logs", "--client", "operator", "--limit", "5")
	if code != 0 {
		t.Fatalf("logs: exit %d, %s", code, errOut)
	}
	// The operator's own API calls are not audited unless they touch a secret,
	// so the table may be empty; the header must still be there.
	if !strings.Contains(out, "WHEN") || !strings.Contains(out, "CLIENT") || !strings.Contains(out, "TOOL") || !strings.Contains(out, "STATUS") {
		t.Fatalf("logs output = %q", out)
	}
	code, _, errOut = run(t, "logs", "--since", "yesterday")
	if code != 1 || !strings.Contains(errOut, "--since") {
		t.Fatalf("bad since: exit %d, %q", code, errOut)
	}
}
