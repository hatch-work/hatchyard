package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// setUp is the outputs of an open-webui app whose bootstrap was done.
func setUp(name string) map[string]string {
	return map[string]string{name + ".admin_username": "admin@" + name + ".local", name + ".admin_password": "kept-admin-password-value", name + ".api_token": "kept-api-token-value"}
}

// kinds lists the kinds in apply i.
func kinds(h harness, i int) []string {
	var out []string
	for _, d := range h.c.applies[i].docs {
		out = append(out, d["kind"].(string))
	}
	return out
}

func hasKind(list []string, k string) bool {
	for _, x := range list {
		if x == k {
			return true
		}
	}
	return false
}

func TestBootstrapRunsBeforeThePublicAddress(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	h := newHarness(t, app)
	res, err := h.e.Run(context.Background(), request("add", app))
	if err != nil {
		t.Fatalf("run: %v\nlogs:\n%s", err, h.logs)
	}
	if strings.Join(res.URLs, ",") != "https://chat.example.com" {
		t.Fatalf("urls %v", res.URLs)
	}
	// The app is applied without its Ingress; the Ingress comes alone, after
	// the requests.
	if hasKind(kinds(h, 1), "Ingress") || strings.Join(kinds(h, 2), ",") != "Ingress" {
		t.Fatalf("applies %v / %v", kinds(h, 1), kinds(h, 2))
	}
	var lastRequest, ingressApply int
	for i, c := range h.c.calls {
		if strings.HasPrefix(c, "request ") {
			lastRequest = i
		}
		if c == "apply app-chat" {
			ingressApply = i
		}
	}
	if lastRequest == 0 || ingressApply < lastRequest {
		t.Fatalf("calls %v", h.c.calls)
	}

	// The signup carries the generated login; the key request the session.
	if len(h.c.requests) != 2 {
		t.Fatalf("requests %+v", h.c.requests)
	}
	var signup map[string]string
	if err := json.Unmarshal(h.c.requests[0].Body, &signup); err != nil {
		t.Fatal(err)
	}
	pass := h.g.generated["chat.admin_password"]
	if signup["email"] != "admin@chat.local" || signup["password"] != pass || len(pass) != 24 {
		t.Fatalf("signup %v", signup)
	}
	if h.c.requests[1].Headers["Authorization"] != "Bearer "+sessionValue {
		t.Fatalf("key request %+v", h.c.requests[1])
	}
	// The outputs are in the gateway.
	o := h.g.outputs
	if o["chat.admin_username"] != "admin@chat.local" || o["chat.admin_password"] != pass || o["chat.api_token"] != apiKeyValue || len(o) != 3 {
		t.Fatalf("outputs %v", o)
	}
	// Nothing the bootstrap handled is in the logs.
	for _, v := range []string{pass, sessionValue, apiKeyValue} {
		if strings.Contains(h.logs.String(), v) {
			t.Fatalf("logs show a value:\n%s", h.logs)
		}
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "running" {
		t.Fatalf("last report %+v", last)
	}
}

func TestFailedBootstrapKeepsTheAppPrivate(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	h := newHarness(t, app)
	h.c.answers["POST /api/v1/auths/api_key"] = cluster.AppAnswer{Status: 403, Body: []byte(`{"detail":"API keys are off"}`)}
	_, err := h.e.Run(context.Background(), request("add", app))
	if err == nil || !strings.Contains(err.Error(), "stays private") || !strings.Contains(err.Error(), "status 403") {
		t.Fatalf("err %v", err)
	}
	for i := range h.c.applies {
		if hasKind(kinds(h, i), "Ingress") {
			t.Fatal("an Ingress was applied")
		}
	}
	last := h.g.reports[len(h.g.reports)-1]
	if last.State != "needs-setup" || !strings.Contains(last.Message, "API keys are off") || len(last.Hosts) != 0 {
		t.Fatalf("last report %+v", last)
	}
	if len(h.g.outputs) != 0 {
		t.Fatalf("outputs kept: %v", h.g.outputs)
	}
	// The signup's session was kept, so the retry does not sign up again.
	if h.g.generated["chat.session"] != sessionValue || h.g.generated["chat.admin_password"] == "" {
		t.Fatalf("generated %v", keys(h.g.generated))
	}

	// Retry: the gateway now has what the first try kept.
	h2 := newHarness(t, app)
	h2.g.secrets.Generated = h.g.generated
	if _, err := h2.e.Run(context.Background(), request("upgrade", app)); err != nil {
		t.Fatalf("retry: %v\n%s", err, h2.logs)
	}
	if len(h2.c.requests) != 1 || h2.c.requests[0].Path != "/api/v1/auths/api_key" {
		t.Fatalf("retry requests %+v", h2.c.requests)
	}
	if h2.g.outputs["chat.admin_password"] != h.g.generated["chat.admin_password"] {
		t.Fatal("the retry made a new password")
	}
	if last := h2.g.reports[len(h2.g.reports)-1]; last.State != "running" {
		t.Fatalf("retry report %+v", last)
	}
}

func TestBootstrapThatCannotReachTheAppStaysPrivate(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	h := newHarness(t, app)
	h.c.reqErr = errors.New("chat has no ready pod")
	_, err := h.e.Run(context.Background(), request("add", app))
	if err == nil || !strings.Contains(err.Error(), "no ready pod") {
		t.Fatalf("err %v", err)
	}
	if n := len(h.c.requests); n != bootTries {
		t.Fatalf("%d tries", n)
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "needs-setup" {
		t.Fatalf("last report %+v", last)
	}
}

func TestBootstrapDoneIsNotRunAgain(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	h := newHarness(t, app)
	h.g.secrets.Outputs = setUp("chat")
	if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil {
		t.Fatal(err)
	}
	if len(h.c.requests) != 0 || len(h.g.outputs) != 0 {
		t.Fatalf("requests %v outputs %v", h.c.requests, h.g.outputs)
	}
	// The Ingress goes with the app, in one apply.
	if !hasKind(kinds(h, 1), "Ingress") || len(h.c.applies) != 2 {
		t.Fatalf("applies %d", len(h.c.applies))
	}
}

func TestManualSetupStaysPrivateUntilPublished(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	h := newHarness(t, app)
	res, err := h.e.Run(context.Background(), request("add", app))
	if err != nil {
		t.Fatalf("a manual setup is not a failure: %v", err)
	}
	if len(res.URLs) != 0 || len(h.c.applies) != 1 || hasKind(kinds(h, 0), "Ingress") || len(h.c.requests) != 0 {
		t.Fatalf("urls %v applies %d", res.URLs, len(h.c.applies))
	}
	last := h.g.reports[len(h.g.reports)-1]
	if last.State != "needs-setup" || !strings.Contains(last.Message, "port-forward svc/status 3001:3001") || !strings.Contains(last.Message, "Publish") {
		t.Fatalf("last report %+v", last)
	}
	// An upgrade keeps it private.
	h.c.applies = nil
	if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil || hasKind(kinds(h, 0), "Ingress") {
		t.Fatalf("upgrade: %v", err)
	}
	// Publish: the confirmation is kept and the Ingress applied.
	h.c.applies = nil
	res, err = h.e.Run(context.Background(), request("publish", app))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.URLs, ",") != "https://status.example.com" || !hasKind(kinds(h, 0), "Ingress") {
		t.Fatalf("publish urls %v", res.URLs)
	}
	if h.g.generated["status."+recipes.SetupConfirmed] == "" {
		t.Fatal("the confirmation was not kept")
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "running" {
		t.Fatalf("publish report %+v", last)
	}
	// Publish is only for manual setups.
	chat := testApp(t, "chat", "open-webui")
	hc := newHarness(t, chat)
	if _, err := hc.e.Run(context.Background(), request("publish", chat)); err == nil || !strings.Contains(err.Error(), "sets itself up") {
		t.Fatalf("publish of open-webui: %v", err)
	}
}

func TestPublishedManualAppStaysPublic(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	h := newHarness(t, app)
	h.g.secrets.Generated = map[string]string{"status." + recipes.SetupConfirmed: "2026-12-04T00:00:00Z"}
	res, err := h.e.Run(context.Background(), request("upgrade", app))
	if err != nil || len(res.URLs) != 1 || !hasKind(kinds(h, 0), "Ingress") {
		t.Fatalf("upgrade %v %v", res.URLs, err)
	}
}
