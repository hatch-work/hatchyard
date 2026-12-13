package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
)

func harness(t *testing.T) (*client.Client, *gateway.Gateway) {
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
	operator, _, err := g.CreateKey(context.Background(), "ops", []string{gateway.OperatorGrant})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)
	return client.New(srv.URL, operator), g
}

func TestClientRoundTrip(t *testing.T) {
	c, _ := harness(t)
	ctx := context.Background()
	if err := c.Health(ctx); err != nil {
		t.Fatalf("health: %v", err)
	}
	b := gateway.Bundle{Name: "gitea", Tools: []gateway.Tool{{Name: "gitea.repo_get", Description: "Read a repository",
		InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: json.RawMessage(`{"kind":"http","method":"GET","url":"https://gitea.example/{owner}"}`)}},
		Scopes: map[string][]string{"read": {"gitea.repo_get"}}}
	if err := c.RegisterBundle(ctx, b); err != nil {
		t.Fatalf("register: %v", err)
	}
	bundles, err := c.ListBundles(ctx)
	if err != nil || len(bundles) != 1 || bundles[0].Tools[0].Name != "gitea.repo_get" {
		t.Fatalf("list bundles: %v %v", bundles, err)
	}
	if err := c.PutSecret(ctx, "gitea", "api-token", []byte("tok")); err != nil {
		t.Fatal(err)
	}
	v, err := c.GetSecret(ctx, "gitea", "api-token")
	if err != nil || string(v) != "tok" {
		t.Fatalf("get secret: %q %v", v, err)
	}
	if _, err := c.GetSecret(ctx, "gitea", "absent"); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("absent secret error = %v", err)
	}
	if err := c.DeleteSecret(ctx, "gitea", "api-token"); err != nil {
		t.Fatal(err)
	}
	plain, key, err := c.CreateKey(ctx, "claude", []string{"gitea:read"})
	if err != nil || !strings.HasPrefix(plain, "hy_") || key.Name != "claude" {
		t.Fatalf("create key: %q %+v %v", plain, key, err)
	}
	_, _, err = c.CreateKey(ctx, "claude2", []string{"gitea:fly"})
	if err == nil || !strings.Contains(err.Error(), "valid scopes for gitea: read") {
		t.Fatalf("bad grant error = %v", err)
	}
	keys, err := c.ListKeys(ctx)
	if err != nil || len(keys) != 2 {
		t.Fatalf("list keys: %v %v", keys, err)
	}
	if err := c.RevokeKey(ctx, "claude"); err != nil {
		t.Fatal(err)
	}
	if err := c.RevokeKey(ctx, "claude"); err != nil {
		t.Fatalf("revoking twice must be fine (already revoked): %v", err)
	}
	calls, err := c.Calls(ctx, gateway.CallFilter{KeyName: "ops", Since: time.Now().Add(-time.Hour), Limit: 50})
	if err != nil || len(calls) == 0 || calls[0].KeyName != "ops" {
		t.Fatalf("calls: %v %v", calls, err)
	}
	if err := c.DeleteBundle(ctx, "gitea"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteBundle(ctx, "gitea"); err == nil || !strings.Contains(err.Error(), "gitea") {
		t.Fatalf("second delete error = %v", err)
	}
}

func TestClientWithWrongKey(t *testing.T) {
	c, _ := harness(t)
	bad := client.New(c.URL(), "hy_wrong")
	err := bad.Health(context.Background())
	if err != nil {
		t.Fatalf("health is open: %v", err)
	}
	_, err = bad.ListKeys(context.Background())
	if err == nil || !strings.Contains(err.Error(), "valid key") {
		t.Fatalf("wrong key error = %v", err)
	}
	if got := client.StatusCode(err); got != 401 {
		t.Fatalf("StatusCode = %d, want 401", got)
	}
	if _, err := c.GetSecret(context.Background(), "nobundle", "nothing"); client.StatusCode(err) != 404 {
		t.Fatalf("StatusCode of a missing secret = %d", client.StatusCode(err))
	}
	if got := client.StatusCode(errors.New("not from the gateway")); got != 0 {
		t.Fatalf("StatusCode of another error = %d", got)
	}
}

func TestClientInstallQueueRoundTrip(t *testing.T) {
	c, g := harness(t)
	ctx := context.Background()
	id, err := c.InstallID(ctx)
	if err != nil || id != g.InstallID() || len(id) != 32 {
		t.Fatalf("install id: %q %v", id, err)
	}
	req, err := c.QueueInstall(ctx, gateway.InstallInput{Action: "add", Bundle: "gitea", Set: map[string]string{"domain": "x"}, RequestedBy: "ana"})
	if err != nil || req.State != "pending" || req.InstallID != id || req.ID == "" || req.Nonce == "" || req.Set["domain"] != "x" {
		t.Fatalf("queue: %+v %v", req, err)
	}
	if _, err := c.QueueInstall(ctx, gateway.InstallInput{Action: "add", Bundle: "gitea"}); !errors.Is(err, client.ErrConflict) || !strings.Contains(err.Error(), "already waiting") {
		t.Fatalf("second queue error = %v", err)
	}
	if _, err := c.QueueInstall(ctx, gateway.InstallInput{Action: "add", Bundle: "nope"}); err == nil || !strings.Contains(err.Error(), "no tool named nope") {
		t.Fatalf("unknown bundle error = %v", err)
	}
	got, ok, err := c.NextInstall(ctx, time.Second)
	if err != nil || !ok || got.ID != req.ID || got.State != "running" || got.LeaseUntil.IsZero() {
		t.Fatalf("next: %+v %v %v", got, ok, err)
	}
	if _, ok, err := c.NextInstall(ctx, 0); err != nil || ok {
		t.Fatalf("empty next: %v %v", ok, err)
	}
	hb, err := c.ReportInstall(ctx, req.ID, gateway.InstallUpdate{State: "running", Progress: "half"})
	if err != nil || hb.Progress != "half" {
		t.Fatalf("heartbeat: %+v %v", hb, err)
	}
	done, err := c.ReportInstall(ctx, req.ID, gateway.InstallUpdate{State: "done", Message: "ok"})
	if err != nil || done.State != "done" || done.Message != "ok" {
		t.Fatalf("done: %+v %v", done, err)
	}
	if _, err := c.ReportInstall(ctx, req.ID, gateway.InstallUpdate{State: "failed"}); !errors.Is(err, client.ErrConflict) {
		t.Fatalf("after done error = %v", err)
	}
	if _, err := c.ReportInstall(ctx, "nosuch", gateway.InstallUpdate{State: "done"}); !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("unknown id error = %v", err)
	}
	list, err := c.ListInstalls(ctx, 10)
	if err != nil || len(list) != 1 || list[0].ID != req.ID || list[0].State != "done" {
		t.Fatalf("list: %+v %v", list, err)
	}
}

// A call made with a trace ID in its context carries it to the gateway as a
// W3C traceparent; a call without one sends no traceparent.
func TestClientSendsTraceparent(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("traceparent"))
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op-key")

	const id = "4bf92f3577b34da6a3ce929d0e0e4736"
	if err := c.RevokeKey(obs.WithTrace(context.Background(), id), "k"); err != nil {
		t.Fatal(err)
	}
	if err := c.RevokeKey(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("requests = %d", len(got))
	}
	if trace, ok := obs.ParseTraceparent(got[0]); !ok || trace != id {
		t.Fatalf("traceparent = %q, want one for %s", got[0], id)
	}
	if got[1] != "" {
		t.Fatalf("a call without a trace ID sent traceparent %q", got[1])
	}
}

// LatestScan asks for one repository, its name encoded in the query, and
// reads its list; a repository with no scan is a 404.
func TestClientLatestRepoScan(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/scans/latest" {
			http.NotFound(w, r)
			return
		}
		queries = append(queries, r.URL.RawQuery)
		if r.URL.Query().Get("repo") != "acme/site" {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":"there is no scan for that repository yet"}`))
			return
		}
		w.Write([]byte(`{"repo":"acme/site","verdict":"findings","vulnerabilities_known":true,"summary":{"high":1,"vulnerabilities":1},
			"vulnerabilities":[{"id":"CVE-2026-1234","package":"openssl","installed":"3.0.1","fixed":"","severity":"high","url":"","target":"registry.example.com/acme/site"}],
			"vulnerabilities_truncated":false,"scans":[{"id":1,"kind":"audit","verdict":"findings","blocking":false,"summary":{}}]}`))
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op-key")
	sc, err := c.LatestRepoScan(context.Background(), "acme/site")
	if err != nil || sc.Repo != "acme/site" || !sc.VulnerabilitiesKnown || len(sc.Vulnerabilities) != 1 || sc.Vulnerabilities[0].Target != "registry.example.com/acme/site" || sc.Summary.Vulnerabilities != 1 || len(sc.Scans) != 1 {
		t.Fatalf("scan %+v, %v", sc, err)
	}
	if _, err := c.LatestRepoScan(context.Background(), "acme/a b&x=1"); client.StatusCode(err) != http.StatusNotFound {
		t.Fatalf("unknown repo: %v", err)
	}
	if len(queries) != 2 || queries[0] != "repo=acme%2Fsite" || queries[1] != "repo=acme%2Fa+b%26x%3D1" {
		t.Fatalf("queries %q", queries)
	}
}
