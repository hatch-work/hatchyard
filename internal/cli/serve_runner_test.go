package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// The runner has an operator key of its own, named runner: revoking the
// first operator key leaves it working, a new runner.key replaces it, and a
// runner key a person revoked stays revoked, with words that say what to do.
func TestBootstrapRunner(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := bootstrapRunner(st, ""); err != nil {
		t.Fatal(err)
	}
	_, firstHash := gateway.NewKey()
	if _, err := st.InsertKey("operator", firstHash, []string{gateway.OperatorGrant}); err != nil {
		t.Fatal(err)
	}
	_, h1 := gateway.NewKey()
	if err := bootstrapRunner(st, h1); err != nil {
		t.Fatal(err)
	}
	k, err := st.KeyByHash(h1)
	if err != nil || k.Name != "runner" || k.Revoked || len(k.Grants) != 1 || k.Grants[0] != gateway.OperatorGrant {
		t.Fatalf("runner key %+v %v", k, err)
	}
	// Each start of standalone: the same hash, nothing changes.
	if err := bootstrapRunner(st, h1); err != nil {
		t.Fatal(err)
	}
	// Rotating the first operator key leaves the runner's.
	if err := st.RevokeKey("operator"); err != nil {
		t.Fatal(err)
	}
	if k, _ := st.KeyByHash(h1); k.Revoked {
		t.Error("revoking the first key revoked the runner's")
	}
	// runner.key made again: the new key replaces the old.
	_, h2 := gateway.NewKey()
	if err := bootstrapRunner(st, h2); err != nil {
		t.Fatal(err)
	}
	if k, _ := st.KeyByHash(h1); !k.Revoked {
		t.Error("the old runner key is still active")
	}
	if k, _ := st.KeyByHash(h2); k.Revoked || k.Name != "runner" {
		t.Errorf("new runner key %+v", k)
	}
	// A person revoked it: it stays revoked, and the words say what to do.
	if err := st.RevokeKey("runner"); err != nil {
		t.Fatal(err)
	}
	err = bootstrapRunner(st, h2)
	if err == nil || !strings.Contains(err.Error(), "revoked") || !strings.Contains(err.Error(), "rm /data/runner.key") {
		t.Errorf("revoked: %v", err)
	}
	if k, _ := st.KeyByHash(h2); !k.Revoked {
		t.Error("a revoked runner key came back")
	}
	if err := bootstrapRunner(st, "not-a-hash"); err == nil {
		t.Error("a bad hash was taken")
	}
}

func TestGatewayTrouble(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "a valid key is required", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	_, refused := client.New(srv.URL, "hy_wrong").Install(context.Background())
	if s := gatewayTrouble("Could not reach the gateway", refused); !strings.Contains(s, "refused the runner's key") || !strings.Contains(s, "runner.key") {
		t.Errorf("refused (%v): %s", refused, s)
	}
	if s := gatewayTrouble("Could not reach the gateway", fmt.Errorf("dial: %w", errors.New("no socket"))); !strings.Contains(s, "trying again") {
		t.Errorf("other: %s", s)
	}
}
