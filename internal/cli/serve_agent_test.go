package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

func TestBootstrapAgentOnlyLogs(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	g, err := gateway.New(st, gateway.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var errOut bytes.Buffer
	io := IO{Stdout: &bytes.Buffer{}, Stderr: &errOut}

	bootstrapAgent(ctx, g, io, "not-a-hash")
	if !strings.Contains(errOut.String(), "runs without an agent key") {
		t.Fatalf("stderr %q", errOut.String())
	}
	key, hash := gateway.NewKey()
	errOut.Reset()
	bootstrapAgent(ctx, g, io, hash)
	if errOut.Len() != 0 || !g.AgentKeyLive(hash) {
		t.Fatalf("stderr %q", errOut.String())
	}
	// No hash: the agent key is revoked.
	bootstrapAgent(ctx, g, io, "")
	if _, err := g.Authenticate(ctx, key); err == nil {
		t.Fatal("the agent key works without a hash")
	}
	// The revoked hash again: logged, not fatal.
	errOut.Reset()
	bootstrapAgent(ctx, g, io, hash)
	if !strings.Contains(errOut.String(), "--rotate-agent-key") {
		t.Fatalf("stderr %q", errOut.String())
	}
}
