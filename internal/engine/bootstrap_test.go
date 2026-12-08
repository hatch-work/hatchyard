package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// setUp is the outputs of an open-webui app whose bootstrap was done.
func setUp(name string) map[string]string {
	return map[string]string{name + ".admin_username": "admin@" + name + ".local", name + ".admin_password": "kept-admin-password-value"}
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

	// The signup carries the generated login. open-webui gives the AI no
	// tools, so no API key is made.
	if len(h.c.requests) != 1 {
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
	// The outputs are in the gateway.
	o := h.g.outputs
	if o["chat.admin_username"] != "admin@chat.local" || o["chat.admin_password"] != pass || len(o) != 2 {
		t.Fatalf("outputs %v", o)
	}
	// Nothing the bootstrap handled is in the logs.
	for _, v := range []string{pass, sessionValue} {
		if strings.Contains(h.logs.String(), v) {
			t.Fatalf("logs show a value:\n%s", h.logs)
		}
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "running" {
		t.Fatalf("last report %+v", last)
	}
}

// webUI is a fake Open WebUI: one admin may sign up, once, unless sign-up
// is off; signing in needs that admin's password; an API key needs a live
// session, and keys can be turned off.
type webUI struct {
	email, password string
	sessions        int
	keysOff         bool
	signupOff       bool // sign-up answers 403, as Open WebUI does when it is off
	expired         bool // every session made so far has expired
}

func (w *webUI) serve(call cluster.HTTPCall) cluster.AppAnswer {
	var in map[string]string
	_ = json.Unmarshal(call.Body, &in)
	session := func() cluster.AppAnswer {
		w.sessions++
		w.expired = false
		return cluster.AppAnswer{Status: 200, Body: []byte(`{"token":"` + sessionValue + `"}`)}
	}
	switch call.Method + " " + call.Path {
	case "POST /api/v1/auths/signup":
		if w.signupOff {
			return cluster.AppAnswer{Status: 403, Body: []byte(`{"detail":"You do not have permission to access this resource."}`)}
		}
		if w.email != "" {
			return cluster.AppAnswer{Status: 400, Body: []byte(`{"detail":"Uh-oh! This email is already registered."}`)}
		}
		w.email, w.password = in["email"], in["password"]
		return session()
	case "POST /api/v1/auths/signin":
		if in["email"] != w.email || in["password"] != w.password {
			return cluster.AppAnswer{Status: 400, Body: []byte(`{"detail":"wrong password"}`)}
		}
		return session()
	case "POST /api/v1/auths/api_key":
		if w.expired || call.Headers["Authorization"] != "Bearer "+sessionValue {
			return cluster.AppAnswer{Status: 401, Body: []byte(`{"detail":"Your session has expired"}`)}
		}
		if w.keysOff {
			return cluster.AppAnswer{Status: 403, Body: []byte(`{"detail":"API keys are off"}`)}
		}
		return cluster.AppAnswer{Status: 200, Body: []byte(`{"api_key":"` + apiKeyValue + `"}`)}
	}
	return cluster.AppAnswer{Status: 404, Body: []byte(`{"detail":"not found"}`)}
}

func TestFailedBootstrapKeepsTheAppPrivate(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	h := newHarness(t, app)
	// Sign-up is off and no admin exists: the signup and the recovery's
	// sign-in both fail.
	ui := &webUI{signupOff: true}
	h.c.app = ui.serve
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
	if last.State != "needs-setup" || !strings.Contains(last.Message, "permission") || len(last.Hosts) != 0 {
		t.Fatalf("last report %+v", last)
	}
	if len(h.g.outputs) != 0 {
		t.Fatalf("outputs kept: %v", h.g.outputs)
	}
	// The password was kept before the first request; the session never is.
	if h.g.generated["chat.admin_password"] == "" || h.g.generated["chat.session"] != "" {
		t.Fatalf("generated %v", keys(h.g.generated))
	}

	// Retry after an earlier try made our admin (as an older revision of the
	// recipe did before its API key step failed) and sign-up was then turned
	// off: the signup answers 403, so the recovery signs in with the kept
	// password. Same end state as a first try.
	ui.email, ui.password, ui.expired = "admin@chat.local", h.g.generated["chat.admin_password"], true
	h2 := newHarness(t, app)
	h2.c.app = ui.serve
	h2.g.secrets.Generated = h.g.generated
	if _, err := h2.e.Run(context.Background(), request("upgrade", app)); err != nil {
		t.Fatalf("retry: %v\n%s", err, h2.logs)
	}
	var paths []string
	for _, r := range h2.c.requests {
		paths = append(paths, r.Path)
	}
	if strings.Join(paths, ",") != "/api/v1/auths/signup,/api/v1/auths/signin" {
		t.Fatalf("retry requests %v", paths)
	}
	o := h2.g.outputs
	if o["chat.admin_password"] != ui.password || o["chat.admin_username"] != ui.email || len(o) != 2 {
		t.Fatalf("retry outputs %v", o)
	}
	if last := h2.g.reports[len(h2.g.reports)-1]; last.State != "running" {
		t.Fatalf("retry report %+v", last)
	}
	// A third try after a lost answer (the outputs never reached the
	// gateway) gets there the same way.
	h3 := newHarness(t, app)
	h3.c.app = ui.serve
	h3.g.secrets.Generated = h.g.generated
	if _, err := h3.e.Run(context.Background(), request("upgrade", app)); err != nil || h3.g.outputs["chat.admin_password"] != ui.password {
		t.Fatalf("third try: %v %v", err, h3.g.outputs)
	}
}

func TestRecoveryThatFailsStaysPrivate(t *testing.T) {
	app := testApp(t, "chat", "open-webui")
	h := newHarness(t, app)
	// Someone else's admin is there already: the generated password does
	// not sign in.
	ui := &webUI{email: "admin@chat.local", password: "not-ours"}
	h.c.app = ui.serve
	_, err := h.e.Run(context.Background(), request("add", app))
	if err == nil || !strings.Contains(err.Error(), "recovering failed too") {
		t.Fatalf("err %v", err)
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "needs-setup" {
		t.Fatalf("last report %+v", last)
	}
}

func TestPendingSetupDeletesAnIngressFromBefore(t *testing.T) {
	for _, recipe := range []string{"open-webui", "uptime-kuma"} {
		app := testApp(t, "x", recipe)
		h := newHarness(t, app)
		h.c.reqErr = errors.New("unreachable")
		h.e.Run(context.Background(), request("upgrade", app))
		if h.c.kept == nil {
			t.Fatalf("%s: nothing was pruned", recipe)
		}
		for k := range h.c.kept {
			if strings.HasPrefix(k, "Ingress/") {
				t.Fatalf("%s: the prune keeps %s while the app is private", recipe, k)
			}
		}
		if last := h.g.reports[len(h.g.reports)-1]; last.State != "needs-setup" || len(last.Hosts) != 0 {
			t.Fatalf("%s: last report %+v", recipe, last)
		}
	}
}

func TestLegacyAppIsNotSetUpAgain(t *testing.T) {
	for _, tc := range []struct{ name, recipe, host string }{{"chat", "open-webui", "chat.example.com"}, {"status", "uptime-kuma", "status.example.com"}} {
		app := testApp(t, tc.name, tc.recipe)
		app.State, app.Hosts, app.Placed = "running", []string{tc.host}, true
		h := newHarness(t, app)
		res, err := h.e.Run(context.Background(), request("upgrade", app))
		if err != nil {
			t.Fatalf("%s: %v", tc.recipe, err)
		}
		if len(h.c.requests) != 0 || len(h.g.outputs) != 0 {
			t.Fatalf("%s: set up again: %v", tc.recipe, h.c.requests)
		}
		if h.g.generated[tc.name+"."+recipes.SetupLegacy] == "" {
			t.Fatalf("%s: not marked legacy: %v", tc.recipe, keys(h.g.generated))
		}
		// The address stays, in the record and on the cluster.
		if strings.Join(res.URLs, ",") != "https://"+tc.host || !hasKind(kinds(h, len(h.c.applies)-1), "Ingress") || !h.c.kept["Ingress/"+tc.name+"-h-http"] {
			t.Fatalf("%s: urls %v kept %v", tc.recipe, res.URLs, h.c.kept)
		}
		if last := h.g.reports[len(h.g.reports)-1]; last.State != "running" || len(last.Hosts) != 1 {
			t.Fatalf("%s: last report %+v", tc.recipe, last)
		}
		// Marked once, the next upgrade needs no guess.
		h2 := newHarness(t, app)
		h2.g.secrets.Generated = h.g.generated
		h2.g.apps[app.ID] = func() gateway.App { a := app; a.State, a.Hosts = "failed", nil; return a }()
		if _, err := h2.e.Run(context.Background(), request("upgrade", app)); err != nil || len(h2.c.requests) != 0 {
			t.Fatalf("%s: second upgrade: %v", tc.recipe, err)
		}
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
	if last.State != "needs-setup" || !strings.Contains(last.Message, "Finish setup") || !strings.Contains(last.Message, "publish") || strings.Contains(last.Message, "ssh") {
		t.Fatalf("last report %+v", last)
	}
	// While it waits, the gateway's pod may reach its setup port.
	if !policyOpensGateway(t, h, 0) {
		t.Fatal("the NetworkPolicy does not let the gateway reach the setup page")
	}
	// An upgrade keeps it private.
	h.c.applies = nil
	if _, err := h.e.Run(context.Background(), request("upgrade", app)); err != nil || hasKind(kinds(h, 0), "Ingress") {
		t.Fatalf("upgrade: %v", err)
	}
	// Publish while no admin exists is refused, in each of Uptime Kuma
	// 2's states before its setup is done, as it answers them: no
	// database chosen yet, then no admin yet. Its /api/entry-page answers
	// the same before and after, so an answer there must not publish it.
	stage := kumaNoDatabase
	h.c.app = func(call cluster.HTTPCall) cluster.AppAnswer { return kumaAnswer(stage, call) }
	for _, stage = range []int{kumaNoDatabase, kumaNoAdmin} {
		h.c.applies = nil
		_, err = h.e.Run(context.Background(), request("publish", app))
		if err == nil || !strings.Contains(err.Error(), "stays private") {
			t.Fatalf("publish at stage %d: %v", stage, err)
		}
		if stage == kumaNoAdmin && !strings.Contains(err.Error(), "no admin was made") {
			t.Fatalf("publish with no admin: %v", err)
		}
		for i := range h.c.applies {
			if hasKind(kinds(h, i), "Ingress") {
				t.Fatalf("published at stage %d", stage)
			}
		}
		if h.g.generated["status."+recipes.SetupConfirmed] != "" {
			t.Fatalf("confirmed at stage %d", stage)
		}
	}
	// It asked over socket.io, never the entry page.
	for _, call := range h.c.requests {
		if strings.HasPrefix(call.Path, "/api/") {
			t.Fatalf("asked %s", call.Path)
		}
	}
	// Publish: the check passes, the confirmation is kept and the Ingress applied.
	stage = kumaAdminMade
	h.c.applies = nil
	res, err = h.e.Run(context.Background(), request("publish", app))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.URLs, ",") != "https://status.example.com" || !hasKind(kinds(h, len(h.c.applies)-1), "Ingress") {
		t.Fatalf("publish urls %v", res.URLs)
	}
	// Published, the setup page is closed to the gateway again, in the
	// same apply that gives the address.
	if last := len(h.c.applies) - 1; !hasKind(kinds(h, last), "NetworkPolicy") || policyOpensGateway(t, h, last) {
		t.Fatal("the published app's NetworkPolicy still lets the gateway in")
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

// policyOpensGateway says the NetworkPolicy in apply i lets the gateway's
// pod in.
func policyOpensGateway(t *testing.T, h harness, i int) bool {
	t.Helper()
	for _, d := range h.c.applies[i].docs {
		if d["kind"] == "NetworkPolicy" {
			return strings.Contains(toString(d), "hatchyard-gateway")
		}
	}
	t.Fatalf("apply %d has no NetworkPolicy", i)
	return false
}

// A run that leaves a manual app failed rather than waiting for its setup
// closes the gateway's way to the setup port again; here the publish
// passed its check but the apply that gives the address failed.
func TestFailedRunClosesTheSetupPort(t *testing.T) {
	app := testApp(t, "status", "uptime-kuma")
	h := newHarness(t, app)
	if _, err := h.e.Run(context.Background(), request("add", app)); err != nil {
		t.Fatal(err)
	}
	if !policyOpensGateway(t, h, len(h.c.applies)-1) {
		t.Fatal("the waiting app is closed to the gateway")
	}
	h.c.app = func(call cluster.HTTPCall) cluster.AppAnswer { return kumaAnswer(kumaAdminMade, call) }
	h.c.failKind = "Ingress"
	if _, err := h.e.Run(context.Background(), request("publish", app)); err == nil {
		t.Fatal("the publish did not fail")
	}
	if last := h.g.reports[len(h.g.reports)-1]; last.State != "failed" {
		t.Fatalf("last report %+v", last)
	}
	last := len(h.c.applies) - 1
	if k := kinds(h, last); len(k) != 1 || k[0] != "NetworkPolicy" || policyOpensGateway(t, h, last) {
		t.Fatalf("last apply %v is not the closed policy", k)
	}
}

// Stages of Uptime Kuma 2.5.13's setup.
const (
	kumaNoDatabase = iota
	kumaNoAdmin
	kumaAdminMade
)

// kumaAnswer answers as Uptime Kuma 2.5.13 does at a stage of its setup
// (recorded from its pinned image in Docker): every plain HTTP answer is
// the same once a database is chosen, whether or not the admin exists;
// only socket.io's answer to needSetup differs.
func kumaAnswer(stage int, call cluster.HTTPCall) cluster.AppAnswer {
	const sio = "/socket.io/?EIO=4&transport=polling"
	switch {
	case stage == kumaNoDatabase && call.Path == "/api/entry-page":
		return cluster.AppAnswer{Status: 200, Body: []byte(`{"type":"setup-database"}`)}
	case stage == kumaNoDatabase:
		return cluster.AppAnswer{Status: 200, Body: []byte("<!DOCTYPE html>\n<html lang=\"en\">")}
	case call.Path == "/api/entry-page":
		return cluster.AppAnswer{Status: 200, Body: []byte(`{"type":"entryPage","entryPage":null}`)}
	case call.Path == sio:
		return cluster.AppAnswer{Status: 200, Body: []byte(`0{"sid":"hKFn3DEorhzhOIZeAAAA","upgrades":["websocket"],"pingInterval":25000,"pingTimeout":20000,"maxPayload":1000000}`)}
	case call.Path != sio+"&sid=hKFn3DEorhzhOIZeAAAA":
		return cluster.AppAnswer{Status: 404}
	case call.Method == "POST":
		return cluster.AppAnswer{Status: 200, Body: []byte("ok")}
	}
	// A poll. The fake keeps no session, so every poll gets the hello
	// and the answer: the check reads up to info, asks, then finds the
	// answer in the next poll.
	hello := "40{\"sid\":\"EHgodHw_TgixlaXGAAAA\"}\x1e42[\"info\",{\"primaryBaseURL\":null}]\x1e"
	if stage == kumaNoAdmin {
		return cluster.AppAnswer{Status: 200, Body: []byte(hello + "42[\"setup\"]\x1e42[\"loginRequired\"]\x1e431[true]")}
	}
	return cluster.AppAnswer{Status: 200, Body: []byte(hello + "42[\"loginRequired\"]\x1e431[false]")}
}
