package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// acmeTestPass looks like a console ACME password and is not one.
const acmeTestPass = "gAtEwAyAcMePaSs0000000000000000000000000000"

// acmeTestZone is the test server's domain, its workspace address.
const acmeTestZone = "ws.example.com"

// acmeConsole is a console's credential route: it checks the door
// client and answers with answer, or refuses with status and msg.
type acmeConsole struct {
	srv    *httptest.Server
	secret string
	mu     sync.Mutex
	calls  int
	query  string
	status int
	msg    string
	answer func(base string) map[string]string
}

func newACMEConsole(t *testing.T) *acmeConsole {
	t.Helper()
	c := &acmeConsole{secret: strings.Repeat("d", 40)}
	c.answer = func(base string) map[string]string {
		return map[string]string{"username": "acme-" + strings.Repeat("1a", 16), "password": acmeTestPass, "endpoint": base + "/api/acme", "zone": acmeTestZone}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/acme/credential", func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.calls++
		c.query = r.URL.RawQuery
		if id, secret, ok := r.BasicAuth(); !ok || id != "gw-7" || secret != c.secret {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
		if c.status != 0 {
			w.WriteHeader(c.status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": c.msg})
			return
		}
		_ = json.NewEncoder(w).Encode(c.answer(c.srv.URL))
	})
	c.srv = httptest.NewTLSServer(mux)
	t.Cleanup(c.srv.Close)
	return c
}

// The gateway asks its console with the door client and hands the
// credential to the operator, with no-store; the password is in no log
// line and no call record.
func TestACMECredentialFromTheConsole(t *testing.T) {
	logs := captureLogs(t)
	h := newSleepHarness(t)
	c := newACMEConsole(t)
	h.g.tokenHTTP = c.srv.Client()
	h.g.opts.Domain = acmeTestZone

	// No door client: not linked, and the console is not asked.
	code, _, raw := h.do(t, h.operator, "POST", "/api/admin/acme-credential", nil)
	if code != http.StatusConflict || !strings.Contains(raw, "not linked to a console") || c.calls != 0 {
		t.Fatalf("unlinked: %d %s (console calls %d)", code, raw, c.calls)
	}

	if code, _, raw := h.do(t, h.operator, "PUT", "/api/admin/door-client", map[string]any{
		"client_id": "gw-7", "client_secret": c.secret, "issuer": c.srv.URL, "team_id": "41", "install_id": 7}); code != http.StatusOK {
		t.Fatalf("door client: %d %s", code, raw)
	}
	code, m, raw := h.do(t, h.operator, "POST", "/api/admin/acme-credential", nil)
	if code != http.StatusOK || m["password"] != acmeTestPass || m["endpoint"] != c.srv.URL+"/api/acme" || c.query != "install=7" {
		t.Fatalf("credential: %d %s (query %q)", code, raw, c.query)
	}
	// Only an operator may ask.
	if code, _, _ := h.do(t, h.reader, "POST", "/api/admin/acme-credential", nil); code != http.StatusForbidden {
		t.Fatalf("a reader key: %d", code)
	}

	// Refusals carry the console's sentence; a bad answer is never passed on.
	c.status, c.msg = http.StatusNotFound, "this server's address is not under example.com"
	code, _, raw = h.do(t, h.operator, "POST", "/api/admin/acme-credential", nil)
	if code != http.StatusBadGateway || !strings.Contains(raw, "not under example.com") {
		t.Fatalf("refused: %d %s", code, raw)
	}
	c.status = 0
	c.answer = func(string) map[string]string {
		return map[string]string{"username": "acme-" + strings.Repeat("1a", 16), "password": acmeTestPass, "endpoint": "https://elsewhere.example.test/api/acme"}
	}
	code, _, raw = h.do(t, h.operator, "POST", "/api/admin/acme-credential", nil)
	if code != http.StatusBadGateway || strings.Contains(raw, acmeTestPass) {
		t.Fatalf("another endpoint: %d %s", code, raw)
	}
	// I2: a credential for another zone than this server's domain, or for
	// none, is refused in plain words.
	for zone, want := range map[string]string{
		"other.example.com": "only for this server's workspace address other.example.com, but the server's domain is ws.example.com",
		"":                  "did not say which address",
	} {
		c.answer = func(base string) map[string]string {
			return map[string]string{"username": "acme-" + strings.Repeat("1a", 16), "password": acmeTestPass, "endpoint": base + "/api/acme", "zone": zone}
		}
		code, _, raw = h.do(t, h.operator, "POST", "/api/admin/acme-credential", nil)
		if code/100 == 2 || !strings.Contains(raw, want) || strings.Contains(raw, acmeTestPass) {
			t.Fatalf("zone %q: %d %s", zone, code, raw)
		}
	}
	c.answer = func(base string) map[string]string {
		return map[string]string{"username": "someone", "password": "short", "endpoint": base + "/api/acme", "zone": acmeTestZone}
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/admin/acme-credential", nil); code != http.StatusBadGateway {
		t.Fatalf("a bad shape: %d %s", code, raw)
	}

	_, _, calls := h.do(t, h.operator, "GET", "/api/calls", nil)
	if !strings.Contains(calls, "console.acme_credential") {
		t.Fatalf("no call record: %s", calls)
	}
	for _, s := range []string{logs.String(), calls} {
		if strings.Contains(s, acmeTestPass) || strings.Contains(s, c.secret) {
			t.Fatal("a secret was logged or recorded")
		}
	}
}
