package console

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var hatchClient = NewClient{
	ID:             "hatch",
	Name:           "Hatch",
	RedirectURIs:   []string{"https://hatch.example.com/api/auth/callback/hatchyard"},
	LogoutURIs:     []string{"https://hatch.example.com/"},
	AfterSignupURI: "https://hatch.example.com/auth/hatchyard/start",
}

var hatchDevClient = NewClient{
	ID:             "hatch-dev",
	Name:           "Hatch (dev)",
	RedirectURIs:   []string{"http://localhost:3100/api/auth/callback/hatchyard"},
	AfterSignupURI: "http://localhost:3100/auth/hatchyard/start",
	Dev:            true,
}

// addClient registers c on e's store and returns its secret.
func (e *testEnv) addClient(c NewClient) string {
	e.t.Helper()
	secret, err := AddClient(e.store, c, e.clock.Now())
	if err != nil {
		e.t.Fatal(err)
	}
	return secret
}

// clientRequest is a token-endpoint style request from addr with HTTP Basic
// client credentials.
func clientRequest(id, secret, addr string) *http.Request {
	r := httptest.NewRequest("POST", testPublicURL+"/api/oauth/token", nil)
	r.RemoteAddr = addr
	r.SetBasicAuth(id, secret)
	return r
}

func (e *testEnv) auditRows(action string) []string {
	e.t.Helper()
	rows, err := e.store.db.Query(`SELECT detail FROM audit WHERE action = ? ORDER BY id`, action)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func TestCheckClient(t *testing.T) {
	good := hatchClient
	if err := CheckClient(good); err != nil {
		t.Fatalf("hatch: %v", err)
	}
	if err := CheckClient(hatchDevClient); err != nil {
		t.Fatalf("hatch-dev: %v", err)
	}
	bad := map[string]func(*NewClient){
		"id too short":          func(c *NewClient) { c.ID = "h" },
		"id with capitals":      func(c *NewClient) { c.ID = "Hatch" },
		"id ending in a dash":   func(c *NewClient) { c.ID = "hatch-" },
		"id too long":           func(c *NewClient) { c.ID = strings.Repeat("h", 41) },
		"no redirect":           func(c *NewClient) { c.RedirectURIs = nil },
		"http redirect":         func(c *NewClient) { c.RedirectURIs = []string{"http://hatch.example.com/cb"} },
		"localhost without dev": func(c *NewClient) { c.RedirectURIs = []string{"http://localhost:3100/cb"} },
		"wildcard logout":       func(c *NewClient) { c.LogoutURIs = []string{"https://*.example.com/"} },
		"no after sign-up":      func(c *NewClient) { c.AfterSignupURI = "" },
		"http after sign-up":    func(c *NewClient) { c.AfterSignupURI = "http://hatch.example.com/start" },
		"long name":             func(c *NewClient) { c.Name = strings.Repeat("n", 101) },
		"the console's own id":  func(c *NewClient) { c.ID = "hatchyard" },
	}
	for name, change := range bad {
		c := hatchClient
		c.RedirectURIs = append([]string(nil), c.RedirectURIs...)
		change(&c)
		if err := CheckClient(c); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAddClientStoresOnlyTheHash(t *testing.T) {
	dir := t.TempDir()
	st, err := OpenStore(filepath.Join(dir, "console.db"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	secret, err := AddClient(st, hatchClient, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(secret) != 43 {
		t.Fatalf("secret is %d characters, want 43", len(secret))
	}
	var stored string
	if err := st.db.QueryRow(`SELECT secret_hash FROM oauth_clients WHERE id = 'hatch'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != hashToken(secret) {
		t.Fatal("the stored secret_hash is not the secret's hash")
	}
	c, err := st.OAuthClient("hatch")
	if err != nil {
		t.Fatal(err)
	}
	if c.Name != "Hatch" || len(c.RedirectURIs) != 1 || c.RedirectURIs[0] != hatchClient.RedirectURIs[0] ||
		len(c.LogoutURIs) != 1 || c.AfterSignupURI != hatchClient.AfterSignupURI || c.Dev || c.Disabled || !c.CreatedAt.Equal(now) {
		t.Fatalf("read back %+v", c)
	}
	if _, err := AddClient(st, hatchClient, now); !errors.Is(err, ErrClientExists) {
		t.Fatalf("adding hatch twice: %v", err)
	}
	if _, err := st.OAuthClient("nobody"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown client: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), secret) {
			t.Fatalf("%s holds the client secret", e.Name())
		}
	}
}

func TestNewSecretKeepsOldOne24Hours(t *testing.T) {
	e := newEnv(t, "")
	old := e.addClient(hatchClient)
	e.clock.Advance(time.Hour)
	next, err := NewClientSecret(e.store, "hatch", e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if next == old || len(next) != 43 {
		t.Fatal("the new secret is not a new 43-character secret")
	}
	for _, s := range []string{old, next} {
		if _, err := e.srv.authenticateClient(clientRequest("hatch", s, "192.0.2.1:1000")); err != nil {
			t.Fatalf("within 24 hours: %v", err)
		}
	}
	e.clock.Advance(24*time.Hour + time.Second)
	if _, err := e.srv.authenticateClient(clientRequest("hatch", old, "192.0.2.1:1000")); !errors.Is(err, errClientAuth) {
		t.Fatalf("the old secret after 24 hours: %v", err)
	}
	if _, err := e.srv.authenticateClient(clientRequest("hatch", next, "192.0.2.1:1000")); err != nil {
		t.Fatalf("the new secret: %v", err)
	}
	if _, err := NewClientSecret(e.store, "nobody", e.clock.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown client: %v", err)
	}
}

func TestDevClientOnlyWithDevClientsOn(t *testing.T) {
	e := newEnv(t, "")
	secret := e.addClient(hatchDevClient)
	if _, ok := e.srv.enabledClient("hatch-dev"); ok {
		t.Fatal("a dev client is enabled on a console without dev clients")
	}
	if _, err := e.srv.authenticateClient(clientRequest("hatch-dev", secret, "192.0.2.1:1000")); !errors.Is(err, errClientAuth) {
		t.Fatalf("a dev client authenticated on a console without dev clients: %v", err)
	}
	if strings.Contains(e.log.String(), "dev sign-in clients are allowed") {
		t.Fatal("the dev-clients warning was logged with dev clients off")
	}

	d := newEnvWith(t, "", func(c *Config) { c.OIDCDevClients = true })
	secret = d.addClient(hatchDevClient)
	if c, ok := d.srv.enabledClient("hatch-dev"); !ok || c.ID != "hatch-dev" || !c.Dev {
		t.Fatalf("dev client with dev clients on: %+v %v", c, ok)
	}
	if _, err := d.srv.authenticateClient(clientRequest("hatch-dev", secret, "192.0.2.1:1000")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(d.log.String(), "dev sign-in clients are allowed (HATCHYARD_CONSOLE_OIDC_DEV_CLIENTS=1). Never set this on a console people use.") ||
		!strings.Contains(d.log.String(), "level=WARN") {
		t.Fatalf("no warning at start: %s", d.log.String())
	}
}

func TestDisabledClientNotEnabled(t *testing.T) {
	e := newEnv(t, "")
	secret := e.addClient(hatchClient)
	if _, ok := e.srv.enabledClient("hatch"); !ok {
		t.Fatal("a new client is not enabled")
	}
	if _, ok := e.srv.enabledClient("nobody"); ok {
		t.Fatal("an unknown client is enabled")
	}
	if err := e.store.SetClientDisabled("hatch", true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.srv.enabledClient("hatch"); ok {
		t.Fatal("a disabled client is enabled")
	}
	if _, err := e.srv.authenticateClient(clientRequest("hatch", secret, "192.0.2.1:1000")); !errors.Is(err, errClientAuth) {
		t.Fatalf("a disabled client authenticated: %v", err)
	}
	if err := e.store.SetClientDisabled("nobody", true, e.clock.Now()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("disabling an unknown client: %v", err)
	}
	list, err := e.store.ListOAuthClients()
	if err != nil || len(list) != 1 || !list[0].Disabled {
		t.Fatalf("list: %+v %v", list, err)
	}
	if err := e.store.SetClientDisabled("hatch", false, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.authenticateClient(clientRequest("hatch", secret, "192.0.2.1:1000")); err != nil {
		t.Fatalf("enabled again: %v", err)
	}
}

func TestClientAuthComparesBothSlotsEveryTime(t *testing.T) {
	e := newEnv(t, "")
	secret := e.addClient(hatchClient)
	compares := 0
	e.srv.onSecretCompare = func() { compares++ }
	cases := []struct {
		name, id, secret string
		ok               bool
	}{
		{"unknown client", "nobody", secret, false},
		{"wrong secret", "hatch", strings.Repeat("A", 43), false},
		{"right secret", "hatch", secret, true},
	}
	for _, tc := range cases {
		compares = 0
		_, err := e.srv.authenticateClient(clientRequest(tc.id, tc.secret, "192.0.2.1:1000"))
		if (err == nil) != tc.ok {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if compares != 2 {
			t.Fatalf("%s: %d compares, want 2", tc.name, compares)
		}
	}
	// A rotated client compares both real slots.
	next, err := NewClientSecret(e.store, "hatch", e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{secret, next} {
		compares = 0
		if _, err := e.srv.authenticateClient(clientRequest("hatch", s, "192.0.2.1:1000")); err != nil || compares != 2 {
			t.Fatalf("rotated: %v, %d compares", err, compares)
		}
	}
}

func TestClientAuthDecodesFormEncodedCredentials(t *testing.T) {
	e := newEnv(t, "")
	secret := e.addClient(hatchClient)
	// RFC 6749 §2.3.1: both parts are form-encoded before Basic encoding.
	if _, err := e.srv.authenticateClient(clientRequest("%68atch", secret, "192.0.2.1:1000")); err != nil {
		t.Fatalf("encoded id: %v", err)
	}
	if _, err := e.srv.authenticateClient(clientRequest("hatch", "%zz", "192.0.2.1:1000")); !errors.Is(err, errClientAuth) {
		t.Fatalf("broken encoding: %v", err)
	}
	r := httptest.NewRequest("POST", testPublicURL+"/api/oauth/token", nil)
	if _, err := e.srv.authenticateClient(r); !errors.Is(err, errClientAuth) {
		t.Fatalf("no credentials: %v", err)
	}
	if got := e.auditRows("oauth_client_auth_failed"); len(got) != 1 {
		t.Fatalf("audits %q, want one (the broken encoding; no credentials is not a guess)", got)
	}
}

func TestClientLockedOutAfter20Failures(t *testing.T) {
	e := newEnv(t, "")
	secret := e.addClient(hatchClient)
	compares := 0
	e.srv.onSecretCompare = func() { compares++ }
	const attacker, other = "198.51.100.7:4000", "203.0.113.5:5000"
	wrong := "wrong-" + strings.Repeat("x", 37)
	for i := 0; i < 20; i++ {
		if _, err := e.srv.authenticateClient(clientRequest("hatch", wrong, attacker)); !errors.Is(err, errClientAuth) || errors.Is(err, errClientLocked) {
			t.Fatalf("failure %d: %v", i+1, err)
		}
	}
	// The 21st try with a wrong secret is refused as locked, and is not
	// counted or audited again.
	if _, err := e.srv.authenticateClient(clientRequest("hatch", wrong, attacker)); !errors.Is(err, errClientLocked) {
		t.Fatalf("the 21st try with a wrong secret: %v", err)
	}
	// The right secret still gets in during the lockout (ruling I2: Hatch
	// may share its address with others), and does not clear the lock.
	compares = 0
	if _, err := e.srv.authenticateClient(clientRequest("hatch", secret, attacker)); err != nil {
		t.Fatalf("the right secret during the lockout: %v", err)
	}
	if compares != 2 {
		t.Fatalf("a locked-out try made %d compares, want 2", compares)
	}
	if _, err := e.srv.authenticateClient(clientRequest("hatch", wrong, attacker)); !errors.Is(err, errClientLocked) {
		t.Fatalf("the right secret cleared the lockout: %v", err)
	}
	// The lock holds only that client and address.
	if _, err := e.srv.authenticateClient(clientRequest("hatch", wrong, other)); errors.Is(err, errClientLocked) {
		t.Fatalf("another address is locked: %v", err)
	}
	audits := e.auditRows("oauth_client_auth_failed")
	if len(audits) != 21 { // 20 from the attacker, 1 from the other address
		t.Fatalf("%d audit lines, want 21", len(audits))
	}
	for _, d := range audits {
		if d != "client hatch" {
			t.Fatalf("audit detail %q", d)
		}
	}
	if got := e.auditRows("oauth_client_locked_out"); len(got) != 1 || got[0] != "client hatch locked out from 198.51.100.7" {
		t.Fatalf("lockout audit: %q", got)
	}
	if n := strings.Count(e.log.String(), "level=ERROR"); n != 1 || !strings.Contains(e.log.String(), "locked out") {
		t.Fatalf("want one Error line for the lockout, got %d: %s", n, e.log.String())
	}
	if strings.Contains(e.log.String(), secret) {
		t.Fatal("the log holds the secret")
	}

	// It holds for 15 minutes, then lifts.
	e.clock.Advance(15*time.Minute - time.Second)
	if _, err := e.srv.authenticateClient(clientRequest("hatch", wrong, attacker)); !errors.Is(err, errClientLocked) {
		t.Fatalf("a second before 15 minutes: %v", err)
	}
	e.clock.Advance(time.Second)
	if _, err := e.srv.authenticateClient(clientRequest("hatch", wrong, attacker)); !errors.Is(err, errClientAuth) || errors.Is(err, errClientLocked) {
		t.Fatalf("after 15 minutes: %v", err)
	}
	// Nineteen more failures make twenty since the lift: a new lockout,
	// logged again.
	for i := 0; i < 19; i++ {
		e.srv.authenticateClient(clientRequest("hatch", "", attacker))
	}
	if n := strings.Count(e.log.String(), "level=ERROR"); n != 2 {
		t.Fatalf("want a second Error line for the second lockout, got %d", n)
	}
}

// Spaced tries do not slide the lock: after the 20th failure the pair is
// locked for a fixed 15 minutes, and the lockout is logged once.
func TestClientLockoutHoldsAgainstSpacedTries(t *testing.T) {
	e := newEnv(t, "")
	e.addClient(hatchClient)
	const attacker = "198.51.100.7:4000"
	wrong := strings.Repeat("w", 43)
	for i := 0; i < 20; i++ {
		e.srv.authenticateClient(clientRequest("hatch", wrong, attacker))
		e.clock.Advance(45 * time.Second)
	}
	// The 20th failure was 45s ago; every try for the rest of the 15
	// minutes is refused as locked, and none logs again.
	for i := 0; i < 19; i++ {
		if _, err := e.srv.authenticateClient(clientRequest("hatch", wrong, attacker)); !errors.Is(err, errClientLocked) {
			t.Fatalf("try %d after the lockout: %v", i+1, err)
		}
		e.clock.Advance(45 * time.Second)
	}
	if n := strings.Count(e.log.String(), "level=ERROR"); n != 1 {
		t.Fatalf("%d Error lines, want 1: %s", n, e.log.String())
	}
	if got := e.auditRows("oauth_client_auth_failed"); len(got) != 20 {
		t.Fatalf("%d failure audits, want 20", len(got))
	}
	// 15 minutes after the 20th failure the lock lifts.
	if _, err := e.srv.authenticateClient(clientRequest("hatch", wrong, attacker)); errors.Is(err, errClientLocked) {
		t.Fatalf("15 minutes after the lockout: %v", err)
	}
}

func TestClientAuthStoreErrorIsNotAFailure(t *testing.T) {
	e := newEnv(t, "")
	secret := e.addClient(hatchClient)
	if _, err := e.store.db.Exec(`ALTER TABLE oauth_clients RENAME TO oauth_clients_away`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		_, err := e.srv.authenticateClient(clientRequest("hatch", secret, "192.0.2.1:1000"))
		if err == nil || errors.Is(err, errClientAuth) {
			t.Fatalf("a store error must not be a client failure: %v", err)
		}
	}
	if _, ok := e.srv.enabledClient("hatch"); ok {
		t.Fatal("enabled while the store fails")
	}
	if _, err := e.store.db.Exec(`ALTER TABLE oauth_clients_away RENAME TO oauth_clients`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.authenticateClient(clientRequest("hatch", secret, "192.0.2.1:1000")); err != nil {
		t.Fatalf("store errors locked the client out: %v", err)
	}
	if got := e.auditRows("oauth_client_auth_failed"); len(got) != 0 {
		t.Fatalf("store errors were audited as failures: %q", got)
	}
}

func TestOAuthClientAddresses(t *testing.T) {
	e := newEnv(t, "")
	e.addClient(hatchClient)
	c, err := e.store.OAuthClient("hatch")
	if err != nil {
		t.Fatal(err)
	}
	if got := c.origin(c.AfterSignupURI); got != "https://hatch.example.com" {
		t.Fatalf("origin = %q", got)
	}
	if got := c.origin("http://localhost:3100/cb"); got != "http://localhost:3100" {
		t.Fatalf("origin = %q", got)
	}
	if !c.redirectAllowed("https://hatch.example.com/api/auth/callback/hatchyard") {
		t.Fatal("the registered redirect is refused")
	}
	for _, u := range []string{
		"https://hatch.example.com/api/auth/callback/hatchyard/",
		"https://hatch.example.com/api/auth/callback/hatchyard?x=1",
		"https://HATCH.example.com/api/auth/callback/hatchyard",
		"https://hatch.example.com:443/api/auth/callback/hatchyard",
		"",
	} {
		if c.redirectAllowed(u) {
			t.Errorf("%q matched the registered redirect", u)
		}
	}
	if !c.logoutAllowed("https://hatch.example.com/") || c.logoutAllowed("https://hatch.example.com") {
		t.Fatal("logout addresses do not match exactly")
	}
}

// The response scanner learns every client secret's hash, current and old,
// so a secret in any HTTP response fails the run: a secret is shown only by
// the command line, once.
func TestScannerKnowsClientSecrets(t *testing.T) {
	e := newEnv(t, "")
	old := e.addClient(hatchClient)
	next, err := NewClientSecret(e.store, "hatch", e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	sc := newScanner()
	sc.noteStore(e.srv)
	for _, s := range []string{old, next} {
		before := len(sc.problems)
		sc.check("GET", "/", http.StatusOK, http.Header{}, []byte("<p>"+s+"</p>"))
		if len(sc.problems) != before+1 {
			t.Fatal("the scanner does not catch a client secret")
		}
	}
}

// Made-up client ids share one count per address, so rotating ids buys no
// extra guesses or audit lines; a registered client from that address is
// not held up by them.
func TestUnknownClientIDsShareOneLockout(t *testing.T) {
	e := newEnv(t, "")
	secret := e.addClient(hatchClient)
	const attacker = "198.51.100.7:4000"
	for i := 0; i < 20; i++ {
		id := "nobody-" + string(rune('a'+i))
		if _, err := e.srv.authenticateClient(clientRequest(id, secret, attacker)); !errors.Is(err, errClientAuth) || errors.Is(err, errClientLocked) {
			t.Fatalf("unknown %s: %v", id, err)
		}
	}
	if _, err := e.srv.authenticateClient(clientRequest("nobody-zz", secret, attacker)); !errors.Is(err, errClientLocked) {
		t.Fatalf("a 21st made-up id: %v", err)
	}
	if got := e.auditRows("oauth_client_auth_failed"); len(got) != 20 {
		t.Fatalf("%d audit lines, want 20", len(got))
	}
	if _, err := e.srv.authenticateClient(clientRequest("hatch", secret, attacker)); err != nil {
		t.Fatalf("hatch from the same address: %v", err)
	}
}
