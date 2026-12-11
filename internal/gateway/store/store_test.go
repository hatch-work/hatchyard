package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "model.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestOpenCreatesSchemaAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "model.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s1.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	defer s2.Close()
	v, err := s2.SchemaVersion()
	if err != nil || v != len(migrations) || v != 26 {
		t.Fatalf("schema version = %d, %v; want 26", v, err)
	}
}

func TestKeysRoundTrip(t *testing.T) {
	s := open(t)
	k, err := s.InsertKey("claude", "hash-1", []string{"gitea:read", "gitea:write"})
	if err != nil {
		t.Fatal(err)
	}
	if k.ID == 0 || k.Name != "claude" || k.CreatedAt.IsZero() {
		t.Fatalf("inserted key = %+v", k)
	}
	got, err := s.KeyByHash("hash-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "claude" || len(got.Grants) != 2 || got.Grants[0] != "gitea:read" || got.Grants[1] != "gitea:write" || got.Revoked {
		t.Fatalf("by hash = %+v", got)
	}
	if _, err := s.KeyByHash("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown hash error = %v, want ErrNotFound", err)
	}
	if _, err := s.InsertKey("claude", "hash-2", nil); !errors.Is(err, ErrNameTaken) {
		t.Fatalf("duplicate active name error = %v, want ErrNameTaken", err)
	}
	list, err := s.ListKeys()
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if err := s.TouchKey(k.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeKey("claude"); err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeKey("ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoking a missing key = %v, want ErrNotFound", err)
	}
	got, err = s.KeyByHash("hash-1")
	if err != nil || !got.Revoked || got.LastUsedAt.IsZero() {
		t.Fatalf("after revoke = %+v, %v", got, err)
	}
}

func fakeBundle(tools ...string) model.Bundle {
	b := model.Bundle{Name: "fake", Scopes: map[string][]string{"read": {}}}
	for _, name := range tools {
		b.Tools = append(b.Tools, model.Tool{
			Name:        "fake." + name,
			Description: "the " + name + " tool",
			InputSchema: json.RawMessage(`{"type":"object"}`),
			Upstream:    json.RawMessage(`{"kind":"http","method":"GET","url":"https://fake.example/` + name + `"}`),
		})
		b.Scopes["read"] = append(b.Scopes["read"], "fake."+name)
	}
	return b
}

func TestPutBundleReplacesToolsAndScopes(t *testing.T) {
	s := open(t)
	if err := s.PutBundle(fakeBundle("echo", "upper")); err != nil {
		t.Fatal(err)
	}
	if err := s.PutBundle(fakeBundle("echo")); err != nil {
		t.Fatal(err)
	}
	bundles, err := s.ListBundles()
	if err != nil || len(bundles) != 1 {
		t.Fatalf("bundles = %v, %v", bundles, err)
	}
	b := bundles[0]
	if len(b.Tools) != 1 || b.Tools[0].Name != "fake.echo" || !strings.Contains(string(b.Tools[0].Upstream), `"url":"https://fake.example/echo"`) {
		t.Fatalf("tools = %+v", b.Tools)
	}
	if len(b.Scopes["read"]) != 1 || b.Scopes["read"][0] != "fake.echo" {
		t.Fatalf("scopes = %v", b.Scopes)
	}
	if err := s.DeleteBundle("fake"); err != nil {
		t.Fatal(err)
	}
	bundles, _ = s.ListBundles()
	if len(bundles) != 0 {
		t.Fatalf("after delete = %v", bundles)
	}
}

// A grant-only scope has no tool rows; it must survive a reload (a
// gateway restart), or keys with that grant can no longer be made.
func TestPutBundleKeepsGrantOnlyScopes(t *testing.T) {
	s := open(t)
	b := model.Bundle{Name: "registry", Revision: 5, Scopes: map[string][]string{"push": {}}, GrantOnly: []string{"push"}}
	if err := s.PutBundle(b); err != nil {
		t.Fatal(err)
	}
	bundles, err := s.ListBundles()
	if err != nil || len(bundles) != 1 {
		t.Fatalf("bundles = %v, %v", bundles, err)
	}
	got := bundles[0]
	if !slices.Equal(got.GrantOnly, []string{"push"}) {
		t.Fatalf("grant only = %v", got.GrantOnly)
	}
	if tools, ok := got.Scopes["push"]; !ok || len(tools) != 0 {
		t.Fatalf("scopes = %v", got.Scopes)
	}
	// Registered again without it: gone.
	if err := s.PutBundle(model.Bundle{Name: "registry", Revision: 6}); err != nil {
		t.Fatal(err)
	}
	if bundles, _ := s.ListBundles(); len(bundles[0].GrantOnly) != 0 || len(bundles[0].Scopes) != 0 {
		t.Fatalf("after re-register = %+v", bundles[0])
	}
}

func TestSecretsRoundTripAndDelete(t *testing.T) {
	s := open(t)
	if err := s.PutSecret("gitea", "api-token", []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSecret("gitea", "api-token", []byte{4, 5}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSecret("gitea", "api-token")
	if err != nil || string(got) != string([]byte{4, 5}) {
		t.Fatalf("get = %v, %v", got, err)
	}
	if _, err := s.GetSecret("gitea", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing secret error = %v", err)
	}
	if err := s.DeleteSecret("gitea", "api-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSecret("gitea", "api-token"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete error = %v", err)
	}
}

func TestCallsInsertListFilterAndPrune(t *testing.T) {
	s := open(t)
	now := time.Now().UTC().Truncate(time.Second)
	calls := []model.Call{
		{At: now.Add(-2 * time.Hour), KeyName: "claude", Tool: "fake.echo", ArgsSummary: `{"a":1}`, Status: model.StatusOK, DurationMS: 12},
		{At: now.Add(-1 * time.Hour), KeyName: "claude", Tool: "fake.upper", Status: model.StatusRefused},
		{At: now, KeyName: "ci", Tool: "fake.echo", Status: model.StatusUpstreamError, Error: "status 500"},
	}
	for _, c := range calls {
		if err := s.InsertCall(c); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.ListCalls(model.CallFilter{KeyName: "claude"})
	if err != nil || len(got) != 2 {
		t.Fatalf("by client = %v, %v", got, err)
	}
	if got[0].Tool != "fake.upper" {
		t.Fatalf("newest first expected, got %v", got[0])
	}
	got, _ = s.ListCalls(model.CallFilter{Since: now.Add(-90 * time.Minute)})
	if len(got) != 2 {
		t.Fatalf("since = %d rows, want 2", len(got))
	}
	got, _ = s.ListCalls(model.CallFilter{Limit: 1})
	if len(got) != 1 || got[0].KeyName != "ci" || got[0].Error != "status 500" {
		t.Fatalf("limit 1 = %v", got)
	}
	n, err := s.DeleteCallsBefore(now.Add(-30 * time.Minute))
	if err != nil || n != 2 {
		t.Fatalf("pruned %d, %v; want 2", n, err)
	}
}

func TestInstallRequestTraceIDAndOldRows(t *testing.T) {
	s := open(t)
	at := time.Now().UTC()
	if err := s.InsertInstallRequest(model.InstallRequest{ID: "new", Nonce: "n", Kind: "bundle", Action: "add", Bundle: "a",
		State: "pending", CreatedAt: at, TraceID: "4bf92f3577b34da6a3ce929d0e0e4736"}); err != nil {
		t.Fatal(err)
	}
	// A row from before the trace_id column was added.
	if _, err := s.db.Exec(`INSERT INTO install_requests (id, nonce, action, bundle, set_json, purge, requested_by, key_name, state, created_at, updated_at, kind, app_id, recipe, target, payload_json)
		VALUES ('old', 'n2', 'add', 'b', '{}', 0, '', '', 'pending', ?, ?, 'bundle', '', '', 'b', '')`, fmtTime(at), fmtTime(at)); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListInstallRequests(10)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %d, %v", len(list), err)
	}
	got := map[string]string{}
	for _, r := range list {
		got[r.ID] = r.TraceID
	}
	if got["new"] != "4bf92f3577b34da6a3ce929d0e0e4736" || got["old"] != "" {
		t.Fatalf("trace ids = %v", got)
	}
}
