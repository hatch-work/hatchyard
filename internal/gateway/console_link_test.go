package gateway

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

const testCheckinURL = "https://console.example.test/api/servers/checkin"

// The console link is operator-only, checked strictly, saved across a
// restart, audited, and read back with empty fields when none is set.
func TestConsoleLinkRoute(t *testing.T) {
	h := newAPIHarness(t)
	good := map[string]any{"checkin_url": testCheckinURL, "console_install": strings.Repeat("a", 32)}

	code, m, raw := h.do(t, h.operator, "GET", "/api/admin/console-link", nil)
	if code != http.StatusOK || m["checkin_url"] != "" || m["console_install"] != "" {
		t.Fatalf("GET with none: %d %s", code, raw)
	}
	for _, method := range []string{"PUT", "GET", "DELETE"} {
		if code, _, raw := h.do(t, h.reader, method, "/api/admin/console-link", good); code != http.StatusForbidden {
			t.Fatalf("reader %s: %d %s", method, code, raw)
		}
	}
	for name, body := range map[string]map[string]any{
		"http":           {"checkin_url": "http://console.example.test/api/servers/checkin", "console_install": strings.Repeat("a", 32)},
		"ip":             {"checkin_url": "https://192.0.2.10/api/servers/checkin", "console_install": strings.Repeat("a", 32)},
		"localhost tls":  {"checkin_url": "https://localhost/api/servers/checkin", "console_install": strings.Repeat("a", 32)},
		"http private":   {"checkin_url": "http://10.0.0.5/api/servers/checkin", "console_install": strings.Repeat("a", 32)},
		"user":           {"checkin_url": "https://a:b@console.example.test/x", "console_install": strings.Repeat("a", 32)},
		"query":          {"checkin_url": testCheckinURL + "?x=1", "console_install": strings.Repeat("a", 32)},
		"fragment":       {"checkin_url": testCheckinURL + "#x", "console_install": strings.Repeat("a", 32)},
		"other scheme":   {"checkin_url": "ftp://console.example.test/x", "console_install": strings.Repeat("a", 32)},
		"long":           {"checkin_url": "https://console.example.test/" + strings.Repeat("x", 600), "console_install": strings.Repeat("a", 32)},
		"no url":         {"console_install": strings.Repeat("a", 32)},
		"short install":  {"checkin_url": testCheckinURL, "console_install": "abc"},
		"upper install":  {"checkin_url": testCheckinURL, "console_install": strings.Repeat("A", 32)},
		"unknown field":  {"checkin_url": testCheckinURL, "console_install": strings.Repeat("a", 32), "extra": 1},
		"install as int": {"checkin_url": testCheckinURL, "console_install": 5},
	} {
		if code, _, raw := h.do(t, h.operator, "PUT", "/api/admin/console-link", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, raw)
		}
	}
	if l, _ := h.g.ConsoleLinkNow(); l != nil {
		t.Fatalf("a refused link was saved: %+v", l)
	}

	// Plain http to the machine itself is taken, for tests.
	loop := map[string]any{"checkin_url": "http://127.0.0.1:8080/api/servers/checkin", "console_install": strings.Repeat("b", 32)}
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/admin/console-link", loop); code != http.StatusOK {
		t.Fatalf("loopback http: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "PUT", "/api/admin/console-link", good); code != http.StatusOK {
		t.Fatalf("PUT: %d %s", code, raw)
	}
	code, m, raw = h.do(t, h.operator, "GET", "/api/admin/console-link", nil)
	if code != http.StatusOK || m["checkin_url"] != testCheckinURL || m["console_install"] != strings.Repeat("a", 32) {
		t.Fatalf("GET: %d %s", code, raw)
	}
	// Saved: a gateway opened again on the same store has it.
	g2, err := New(h.g.store, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if l, err := g2.ConsoleLinkNow(); err != nil || l == nil || l.CheckinURL != testCheckinURL {
		t.Fatalf("after a restart: %+v %v", l, err)
	}
	calls, _ := h.g.Calls(context.Background(), CallFilter{Tool: "console_link.set"})
	if len(calls) == 0 || calls[0].Status != StatusOK || !strings.Contains(calls[0].ArgsSummary, testCheckinURL) {
		t.Fatalf("the set was not audited: %+v", calls)
	}

	if code, _, raw := h.do(t, h.operator, "DELETE", "/api/admin/console-link", nil); code != http.StatusNoContent {
		t.Fatalf("DELETE: %d %s", code, raw)
	}
	if l, _ := h.g.ConsoleLinkNow(); l != nil {
		t.Fatalf("after DELETE: %+v", l)
	}
}

// A check-in's signature does not pass as a park report's, nor the other
// way round, and a changed body fails.
func TestCheckinSignature(t *testing.T) {
	body := []byte(`{"install_id":"x"}`)
	sig := SignCheckin("op-key", body)
	if !VerifyCheckin("op-key", body, sig) {
		t.Fatal("a good check-in did not verify")
	}
	if VerifyParkReport("op-key", body, sig) {
		t.Fatal("a check-in's signature passed as a park report's")
	}
	if VerifyCheckin("op-key", body, SignParkReport("op-key", body)) {
		t.Fatal("a park report's signature passed as a check-in's")
	}
	if VerifyCheckin("other", body, sig) || VerifyCheckin("", body, sig) || VerifyCheckin("op-key", []byte(`{"install_id":"y"}`), sig) {
		t.Fatal("a wrong key or body verified")
	}
	if !VerifyParkReport("op-key", body, SignParkReport("op-key", body)) {
		t.Fatal("park reports no longer verify")
	}
}
