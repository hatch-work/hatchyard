package console

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSealRoundTripAndWrongAADFails(t *testing.T) {
	s, err := NewSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("operator-key-for-the-test")
	sealed, err := s.Seal("install-1", plain)
	if err != nil {
		t.Fatal(err)
	}
	if len(sealed) != 12+len(plain)+16 {
		t.Fatalf("sealed length %d, want a 12-byte nonce, the ciphertext and a 16-byte tag", len(sealed))
	}
	if bytes.Contains(sealed, plain) {
		t.Fatal("the sealed value contains the plaintext")
	}
	again, _ := s.Seal("install-1", plain)
	if bytes.Equal(sealed, again) {
		t.Fatal("two seals of the same value are equal (nonce reuse)")
	}
	got, err := s.Open("install-1", sealed)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("open = %q, %v", got, err)
	}
	if _, err := s.Open("install-2", sealed); !errors.Is(err, ErrUnseal) {
		t.Fatalf("open under another install id: %v, want ErrUnseal", err)
	}
	other, _ := NewSealer(bytes.Repeat([]byte{8}, 32))
	if _, err := other.Open("install-1", sealed); !errors.Is(err, ErrUnseal) {
		t.Fatalf("open with another master key: %v, want ErrUnseal", err)
	}
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 1
	if _, err := s.Open("install-1", tampered); !errors.Is(err, ErrUnseal) {
		t.Fatalf("open tampered: %v, want ErrUnseal", err)
	}
}

func TestMasterKeyCreatedWith0600(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("file modes are only meaningful on Linux, where the console runs")
	}
	path := filepath.Join(t.TempDir(), "console-master.key")
	key, err := LoadMasterKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(key) != 32 {
		t.Fatalf("key is %d bytes, want 32", len(key))
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v, want 0600", fi.Mode().Perm())
	}
	again, err := LoadMasterKey(path)
	if err != nil || !bytes.Equal(key, again) {
		t.Fatalf("second load gave another key or failed: %v", err)
	}
}

func TestMasterKeyCreatedOnceAndKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console-master.key")
	key, err := LoadMasterKey(path)
	if err != nil || len(key) != 32 {
		t.Fatalf("create: %d bytes, %v", len(key), err)
	}
	again, err := LoadMasterKey(path)
	if err != nil || !bytes.Equal(key, again) {
		t.Fatalf("second load gave another key or failed: %v", err)
	}
}

var setupLine = regexp.MustCompile(`Console setup token \(shown once\): ([A-Za-z0-9_-]+)`)

func TestSetupTokenOnceThenBurned(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	if err := e.srv.PrepareSetup(); err != nil {
		t.Fatal(err)
	}
	m := setupLine.FindStringSubmatch(e.log.String())
	if m == nil {
		t.Fatalf("no setup token line in the log: %q", e.log.String())
	}
	token := m[1]
	if raw, err := base64.RawURLEncoding.DecodeString(token); err != nil || len(raw) != 32 {
		t.Fatalf("token is not 32 bytes of base64url: %v", err)
	}
	if !strings.Contains(e.log.String(), testPublicURL+"/setup") {
		t.Fatalf("the log does not name the setup page: %q", e.log.String())
	}
	if strings.Count(e.log.String(), token) != 1 {
		t.Fatal("the token was printed more than once")
	}
	stored, err := e.store.SetupTokenHash()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(token))
	if stored != hex.EncodeToString(sum[:]) {
		t.Fatal("the store does not hold the token's SHA-256")
	}

	b := e.browser("192.0.2.10")
	csrf := b.csrf("/setup")
	// A wrong token is refused and changes nothing.
	rec := b.do("POST", "/setup", url.Values{"csrf": {csrf}, "token": {"wrong"}, "password": {"a long enough password"}})
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "setup token") {
		t.Fatalf("wrong token: %d %s", rec.Code, rec.Body.String())
	}
	// A short password is refused and does not burn the token.
	rec = b.do("POST", "/setup", url.Values{"csrf": {csrf}, "token": {token}, "password": {"short"}})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at least 12 characters") {
		t.Fatalf("short password: %d %s", rec.Code, rec.Body.String())
	}
	if has, _ := e.store.HasAdmin(); has {
		t.Fatal("an admin was created with a short password")
	}
	rec = b.do("POST", "/setup", url.Values{"csrf": {csrf}, "token": {token}, "password": {"a long enough password"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("setup: %d %s", rec.Code, rec.Body.String())
	}
	if !b.signedIn() {
		t.Fatal("setup did not sign the admin in")
	}
	acct, err := e.store.AccountByEmail("admin@example.test")
	if err != nil || !acct.Admin {
		t.Fatalf("admin account: %+v, %v", acct, err)
	}
	if _, err := e.store.SetupTokenHash(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the token was not burned: %v", err)
	}
	// The same token again, from a fresh browser: setup is over.
	b2 := e.browser("192.0.2.11")
	rec = b2.do("GET", "/setup", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /setup after setup: %d", rec.Code)
	}
	csrf2 := b2.csrf("/signin")
	rec = b2.do("POST", "/setup", url.Values{"csrf": {csrf2}, "token": {token}, "password": {"another long password"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second setup: %d %s", rec.Code, rec.Body.String())
	}
	// A restart with an admin prints no new token.
	e.log.Reset()
	if err := e.srv.PrepareSetup(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(e.log.String(), "setup token") {
		t.Fatalf("a token was printed although an admin exists: %q", e.log.String())
	}
}

func TestSetupNeedsAdminEmail(t *testing.T) {
	e := newEnv(t, "")
	if err := e.srv.PrepareSetup(); err != nil {
		t.Fatal(err)
	}
	if setupLine.MatchString(e.log.String()) {
		t.Fatal("a token was printed without HATCHYARD_CONSOLE_ADMIN_EMAIL")
	}
	if !strings.Contains(e.log.String(), "HATCHYARD_CONSOLE_ADMIN_EMAIL") {
		t.Fatalf("the log does not say what to set: %q", e.log.String())
	}
}

func TestPasswordHashArgon2idParams(t *testing.T) {
	h, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	const prefix = "$argon2id$v=19$m=65536,t=3,p=2$"
	if !strings.HasPrefix(h, prefix) {
		t.Fatalf("hash %q does not start with %q", h, prefix)
	}
	parts := strings.Split(strings.TrimPrefix(h, prefix), "$")
	if len(parts) != 2 {
		t.Fatalf("hash %q is not a PHC string", h)
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[0])
	if err != nil || len(salt) != 16 {
		t.Fatalf("salt: %d bytes, %v", len(salt), err)
	}
	key, err := base64.RawStdEncoding.DecodeString(parts[1])
	if err != nil || len(key) != 32 {
		t.Fatalf("key: %d bytes, %v", len(key), err)
	}
	if !VerifyPassword(h, "correct horse battery staple") {
		t.Fatal("the right password did not verify")
	}
	if VerifyPassword(h, "correct horse battery stapler") {
		t.Fatal("a wrong password verified")
	}
	h2, _ := HashPassword("correct horse battery staple")
	if h == h2 {
		t.Fatal("two hashes of one password are equal (no salt)")
	}
	for _, bad := range []string{"", "$argon2i$v=19$m=65536,t=3,p=2$AAAA$AAAA", "plain", "$argon2id$v=19$m=999999999,t=3,p=2$AAAAAAAAAAAAAAAAAAAAAA$AAAA"} {
		if VerifyPassword(bad, "x") {
			t.Fatalf("malformed hash %q verified", bad)
		}
	}
}

func TestSessionIdleAndAbsoluteExpiry(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("a@example.test", "password-for-a-1", false)

	// Idle: activity within 12 hours keeps the session; 12 hours of nothing ends it.
	b := e.browser("192.0.2.20")
	b.mustSignIn("a@example.test", "password-for-a-1")
	e.clock.Advance(11*time.Hour + 59*time.Minute)
	if !b.signedIn() {
		t.Fatal("signed out before 12 idle hours")
	}
	e.clock.Advance(11*time.Hour + 59*time.Minute)
	if !b.signedIn() {
		t.Fatal("activity did not extend the idle timeout")
	}
	e.clock.Advance(12*time.Hour + time.Second)
	if b.signedIn() {
		t.Fatal("still signed in after 12 idle hours")
	}

	// Absolute: even with activity every few hours, 7 days is the end.
	b = e.browser("192.0.2.21")
	b.mustSignIn("a@example.test", "password-for-a-1")
	start := e.clock.Now()
	for e.clock.Now().Sub(start) < 7*24*time.Hour-6*time.Hour {
		e.clock.Advance(6 * time.Hour)
		if !b.signedIn() {
			t.Fatalf("signed out after %v of activity", e.clock.Now().Sub(start))
		}
	}
	e.clock.Advance(7*24*time.Hour - e.clock.Now().Sub(start) + time.Second)
	if b.signedIn() {
		t.Fatal("still signed in after 7 days")
	}
}

func TestSignOutAndSignOutEverywhere(t *testing.T) {
	e := newEnv(t, "")
	id := e.addAccount("a@example.test", "password-for-a-1", false)
	other := e.addAccount("b@example.test", "password-for-b-1", false)
	one, two, three := e.browser("192.0.2.30"), e.browser("192.0.2.31"), e.browser("192.0.2.32")
	one.mustSignIn("a@example.test", "password-for-a-1")
	two.mustSignIn("a@example.test", "password-for-a-1")
	three.mustSignIn("a@example.test", "password-for-a-1")
	bob := e.browser("192.0.2.33")
	bob.mustSignIn("b@example.test", "password-for-b-1")

	rec := one.do("POST", "/signout", url.Values{"csrf": {one.csrf("/workspaces")}})
	if rec.Code != http.StatusSeeOther || one.signedIn() {
		t.Fatalf("sign out: %d, still signed in", rec.Code)
	}
	if n, _ := e.store.CountSessions(id); n != 2 {
		t.Fatalf("after sign out %d sessions remain, want 2", n)
	}
	rec = two.do("POST", "/signout-everywhere", url.Values{"csrf": {two.csrf("/workspaces")}})
	if rec.Code != http.StatusSeeOther || two.signedIn() || three.signedIn() {
		t.Fatalf("sign out everywhere: %d, a session survived", rec.Code)
	}
	if n, _ := e.store.CountSessions(id); n != 0 {
		t.Fatalf("after sign out everywhere %d sessions remain", n)
	}
	if !bob.signedIn() {
		t.Fatal("signing out everywhere ended another account's session")
	}
	if n, _ := e.store.CountSessions(other); n != 1 {
		t.Fatalf("the other account has %d sessions, want 1", n)
	}
}

func TestCSRFRequiredOnPost(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("a@example.test", "password-for-a-1", false)

	// Before sign-in: the sign-in form needs its token too.
	anon := e.browser("192.0.2.40")
	rec := anon.do("POST", "/signin", url.Values{"email": {"a@example.test"}, "password": {"password-for-a-1"}})
	if rec.Code != http.StatusForbidden || anon.cookies[sessionCookie] != nil {
		t.Fatalf("sign in without a token: %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "page was out of date") {
		t.Fatalf("the 403 page does not explain itself: %s", rec.Body.String())
	}

	b := e.browser("192.0.2.41")
	b.mustSignIn("a@example.test", "password-for-a-1")
	good := b.csrf("/workspaces")
	for _, tc := range []struct {
		method string
		form   url.Values
	}{
		{"POST", url.Values{}},
		{"POST", url.Values{"csrf": {"not-the-token"}}},
		{"POST", url.Values{"csrf": {""}}},
		{"PUT", url.Values{"csrf": {"not-the-token"}}},
		{"DELETE", url.Values{}},
		{"PATCH", url.Values{}},
	} {
		rec := b.do(tc.method, "/signout", tc.form)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s /signout with %v: %d, want 403", tc.method, tc.form, rec.Code)
		}
		if !b.signedIn() {
			t.Fatalf("%s without a good token signed the browser out", tc.method)
		}
	}
	// A token from another session does not work either.
	c := e.browser("192.0.2.42")
	c.mustSignIn("a@example.test", "password-for-a-1")
	if rec := b.do("POST", "/signout", url.Values{"csrf": {c.csrf("/workspaces")}}); rec.Code != http.StatusForbidden {
		t.Fatalf("another session's token: %d", rec.Code)
	}
	// A cross-site Origin is refused even with the right token.
	b.header.Set("Origin", "https://evil.example.test")
	if rec := b.do("POST", "/signout", url.Values{"csrf": {good}}); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign origin: %d", rec.Code)
	}
	b.header.Set("Origin", testPublicURL)
	if rec := b.do("POST", "/signout", url.Values{"csrf": {good}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("right token and origin: %d %s", rec.Code, rec.Body.String())
	}
}

const wantCSP = "default-src 'self'; script-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'"

func checkHeaders(t *testing.T, name string, h http.Header, static bool) {
	t.Helper()
	want := map[string]string{
		"Content-Security-Policy":   wantCSP,
		"X-Content-Type-Options":    "nosniff",
		"Referrer-Policy":           "same-origin",
		"Strict-Transport-Security": "max-age=31536000",
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Errorf("%s: %s = %q, want %q", name, k, got, v)
		}
	}
	cc := h.Get("Cache-Control")
	if static && cc == "no-store" {
		t.Errorf("%s: static file is no-store", name)
	}
	if !static && cc != "no-store" {
		t.Errorf("%s: Cache-Control = %q, want no-store", name, cc)
	}
}

func TestSecurityHeadersOnEveryRoute(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	if err := e.srv.PrepareSetup(); err != nil {
		t.Fatal(err)
	}
	e.addAccount("a@example.test", "password-for-a-1", false)
	anon := e.browser("192.0.2.50")
	signed := e.browser("192.0.2.51")
	signed.mustSignIn("a@example.test", "password-for-a-1")
	tok := signed.csrf("/workspaces")

	cases := []struct {
		b      *browser
		method string
		path   string
		form   url.Values
		code   int
		static bool
	}{
		{anon, "GET", "/healthz", nil, 200, false},
		{anon, "GET", "/static/app.css", nil, 200, true},
		{anon, "GET", "/static/geist.woff2", nil, 200, true},
		{anon, "GET", "/static/missing.css", nil, 404, true},
		{anon, "GET", "/signin", nil, 200, false},
		{anon, "GET", "/setup", nil, 200, false},
		{anon, "GET", "/", nil, 200, false},
		{anon, "GET", "/no-such-page", nil, 404, false},
		{anon, "POST", "/signin", url.Values{}, 403, false},
		{anon, "POST", "/signout", url.Values{}, 403, false},
		{anon, "POST", "/healthz", url.Values{}, 403, false},
		{signed, "GET", "/", nil, 200, false},
		{signed, "GET", "/signin", nil, 303, false},
		{signed, "POST", "/signout", url.Values{"csrf": {"bad"}}, 403, false},
		{signed, "POST", "/signout-everywhere", url.Values{"csrf": {tok}}, 303, false},
	}
	for _, c := range cases {
		name := c.method + " " + c.path
		rec := c.b.do(c.method, c.path, c.form)
		if rec.Code != c.code {
			t.Errorf("%s: status %d, want %d", name, rec.Code, c.code)
		}
		checkHeaders(t, name, rec.Header(), c.static)
		if !allowedScriptTag(rec.Body.String()) {
			t.Errorf("%s: the page has a script tag other than the first-party scripts", name)
		}
		if strings.Contains(rec.Body.String(), " style=") {
			t.Errorf("%s: the page has an inline style", name)
		}
	}
	if body := anon.do("GET", "/healthz", nil).Body.String(); strings.TrimSpace(body) != "ok" {
		t.Errorf("healthz body %q", body)
	}
	if ct := anon.do("GET", "/static/app.css", nil).Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Errorf("app.css content type %q", ct)
	}
}

func TestRecoveryAnswersAPlainPageWithHeaders(t *testing.T) {
	e := newEnv(t, "")
	h := e.srv.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { panic("boom") }))
	b := e.browser("192.0.2.60")
	b.e = &testEnv{t: t, srv: e.srv, store: e.store, clock: e.clock, log: e.log, h: h}
	rec := b.do("GET", "/", nil)
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "went wrong") {
		t.Fatalf("panic: %d %s", rec.Code, rec.Body.String())
	}
	checkHeaders(t, "panic", rec.Header(), false)
}

func TestSignInRateLimits(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("a@example.test", "password-for-a-1", false)
	e.addAccount("b@example.test", "password-for-b-1", false)

	// Per account: five failures, then the sixth attempt is refused even with
	// the right password, from any IP.
	x := e.browser("192.0.2.70")
	for i := 1; i <= 5; i++ {
		rec := x.signIn("a@example.test", "wrong password")
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "That email or password is wrong.") {
			t.Fatalf("failure %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	y := e.browser("192.0.2.71")
	rec := y.signIn("A@Example.test", "password-for-a-1")
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "try again later") {
		t.Fatalf("6th attempt for the account: %d %s", rec.Code, rec.Body.String())
	}
	if y.cookies[sessionCookie] != nil {
		t.Fatal("a refused attempt set a session")
	}
	// Other accounts on another IP are unaffected.
	e.browser("192.0.2.72").mustSignIn("b@example.test", "password-for-b-1")
	// After the 15-minute window the account can sign in again.
	e.clock.Advance(15*time.Minute + time.Second)
	y.mustSignIn("a@example.test", "password-for-a-1")

	// Per IP: twenty failures (spread over accounts so no account hits its own
	// limit), then the 21st attempt from that IP is refused even when correct.
	e.clock.Advance(16 * time.Minute)
	z := e.browser("198.51.100.7")
	for i := 0; i < 20; i++ {
		email := "nobody" + string(rune('a'+i/4)) + "@example.test"
		if rec := z.signIn(email, "wrong password"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("IP failure %d: %d", i+1, rec.Code)
		}
	}
	rec = z.signIn("b@example.test", "password-for-b-1")
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "try again later") {
		t.Fatalf("21st attempt from the IP: %d %s", rec.Code, rec.Body.String())
	}
	// The account itself is fine from elsewhere.
	e.browser("198.51.100.8").mustSignIn("b@example.test", "password-for-b-1")

	// A correct password does not reset the IP's count early.
	e.clock.Advance(16 * time.Minute)
	w := e.browser("203.0.113.9")
	for i := 0; i < 19; i++ {
		email := "someone" + string(rune('a'+i/4)) + "@example.test"
		if rec := w.signIn(email, "wrong password"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("IP failure %d: %d", i+1, rec.Code)
		}
	}
	w.mustSignIn("b@example.test", "password-for-b-1")
	delete(w.cookies, sessionCookie) // a new attempt from the same address
	if rec := w.signIn("someonez@example.test", "wrong password"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("20th failure: %d", rec.Code)
	}
	if rec := w.signIn("b@example.test", "password-for-b-1"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after 20 failures and one success the IP was not limited: %d", rec.Code)
	}
	// The window slides: once the oldest failures are 15 minutes old, the IP
	// may try again.
	e.clock.Advance(15*time.Minute + time.Second)
	w.mustSignIn("b@example.test", "password-for-b-1")
}

func TestClientIPTrustsOnlyTheProxysOwnHop(t *testing.T) {
	r, _ := http.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.0.0.5:5555"
	// The client sent the first two entries; the one trusted proxy appended
	// the address it saw.
	r.Header.Set("X-Forwarded-For", "203.0.113.4, 198.51.100.77, 192.0.2.200")
	if got := clientIP(r, 0); got != "10.0.0.5" {
		t.Fatalf("no trusted proxy: %q", got)
	}
	if got := clientIP(r, 1); got != "192.0.2.200" {
		t.Fatalf("one proxy: %q, want the rightmost entry", got)
	}
	if got := clientIP(r, 2); got != "198.51.100.77" {
		t.Fatalf("two proxies: %q", got)
	}
	// Several header lines form one list.
	r.Header.Del("X-Forwarded-For")
	r.Header.Add("X-Forwarded-For", "203.0.113.4")
	r.Header.Add("X-Forwarded-For", "192.0.2.201")
	if got := clientIP(r, 1); got != "192.0.2.201" {
		t.Fatalf("two header lines: %q", got)
	}
	// A chain shorter than the hop count, or junk, falls back to the peer.
	if got := clientIP(r, 3); got != "10.0.0.5" {
		t.Fatalf("short chain: %q", got)
	}
	r.Header.Set("X-Forwarded-For", "203.0.113.4, not-an-ip")
	if got := clientIP(r, 1); got != "10.0.0.5" {
		t.Fatalf("junk entry: %q", got)
	}
}

func TestSpoofedForwardedForDoesNotDodgeTheIPLimit(t *testing.T) {
	e := newEnv(t, "")
	e.srv.proxyHops = 1
	e.addAccount("b@example.test", "password-for-b-1", false)
	b := e.browser("10.0.0.5")
	for i := 0; i < 20; i++ {
		// A fresh made-up address on the left every time; the proxy appends
		// the real one.
		b.header.Set("X-Forwarded-For", fmt.Sprintf("203.0.113.%d, 198.51.100.9", i+1))
		email := fmt.Sprintf("nobody%d@example.test", i/4)
		if rec := b.signIn(email, "wrong password"); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d", i+1, rec.Code)
		}
	}
	b.header.Set("X-Forwarded-For", "203.0.113.250, 198.51.100.9")
	if rec := b.signIn("b@example.test", "password-for-b-1"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("spoofed left entries got past the IP limit: %d", rec.Code)
	}
	// Another real client behind the same proxy is not affected.
	b.header.Set("X-Forwarded-For", "203.0.113.250, 198.51.100.10")
	b.mustSignIn("b@example.test", "password-for-b-1")
}

func TestSignInLimitsHoldUnderConcurrency(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("a@example.test", "password-for-a-1", false)
	var verified atomic.Int32
	e.srv.onVerify = func() {
		verified.Add(1)
		time.Sleep(20 * time.Millisecond) // widen the window a racy check would lose
	}
	b := e.browser("192.0.2.99")
	tok := b.csrf("/signin")
	cookie := b.cookies[csrfCookie]
	form := url.Values{"csrf": {tok}, "email": {"a@example.test"}, "password": {"wrong password"}}.Encode()
	const n = 30
	codes := make(chan int, n)
	bodies := make(chan string, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("POST", testPublicURL+"/signin", strings.NewReader(form))
			req.RemoteAddr = "192.0.2.99:40000"
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
			<-start
			rec := httptest.NewRecorder()
			e.h.ServeHTTP(rec, req)
			codes <- rec.Code
			bodies <- rec.Body.String()
		}()
	}
	close(start)
	wg.Wait()
	close(codes)
	close(bodies)
	count := map[int]int{}
	for c := range codes {
		count[c]++
	}
	limited := 0
	for b := range bodies {
		if strings.Contains(b, "try again later") {
			limited++
		}
	}
	if got := verified.Load(); got > 5 {
		t.Fatalf("%d attempts reached the password check, want at most 5", got)
	}
	if count[http.StatusUnauthorized] > 5 || count[http.StatusTooManyRequests] != n-count[http.StatusUnauthorized] || limited != count[http.StatusTooManyRequests] {
		t.Fatalf("status counts %v, %d try-again-later pages", count, limited)
	}
}

func TestPasswordCheckGivesUpWhenBusy(t *testing.T) {
	old := hashWait
	hashWait = 50 * time.Millisecond
	t.Cleanup(func() { hashWait = old })
	for i := 0; i < cap(hashSlots); i++ {
		hashSlots <- struct{}{}
	}
	t.Cleanup(func() {
		for i := 0; i < cap(hashSlots); i++ {
			<-hashSlots
		}
	})
	h := "$argon2id$v=19$m=8192,t=1,p=1$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	if _, err := verifyPassword(context.Background(), h, "x"); !errors.Is(err, ErrBusy) {
		t.Fatalf("full slots: %v, want ErrBusy", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	hashWait = time.Hour
	if _, err := hashPasswordWith(ctx, cheapParams, "x"); !errors.Is(err, ErrBusy) {
		t.Fatalf("ended request: %v, want ErrBusy", err)
	}

	// Through the sign-in page: a plain "busy" page, and the attempt is not
	// counted against the account.
	for i := 0; i < cap(hashSlots); i++ {
		<-hashSlots
	}
	e := newEnv(t, "")
	e.addAccount("a@example.test", "password-for-a-1", false)
	for i := 0; i < cap(hashSlots); i++ {
		hashSlots <- struct{}{}
	}
	hashWait = 50 * time.Millisecond
	b := e.browser("192.0.2.98")
	for i := 0; i < 6; i++ {
		rec := b.signIn("a@example.test", "password-for-a-1")
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "try again in a moment") {
			t.Fatalf("busy sign-in %d: %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	for i := 0; i < cap(hashSlots); i++ {
		<-hashSlots
	}
	b.mustSignIn("a@example.test", "password-for-a-1")
	for i := 0; i < cap(hashSlots); i++ {
		hashSlots <- struct{}{}
	}
}

func TestLimiterMapsStayBounded(t *testing.T) {
	l := newLimits()
	start := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	for i := 0; i < maxTrackedKeys+10; i++ {
		l.ip.add(fmt.Sprintf("ip-%d", i), start.Add(time.Duration(i)*time.Millisecond))
	}
	if n := len(l.ip.events); n > maxTrackedKeys {
		t.Fatalf("%d keys tracked, cap %d", n, maxTrackedKeys)
	}
	if _, ok := l.ip.events["ip-0"]; ok {
		t.Fatal("the oldest key was kept")
	}
	if _, ok := l.ip.events[fmt.Sprintf("ip-%d", maxTrackedKeys+9)]; !ok {
		t.Fatal("the newest key was dropped")
	}
	long := strings.Repeat("x", 5000) + "@example.test"
	if _, ok, _ := l.reserve(long, "192.0.2.1", start); !ok {
		t.Fatal("first attempt refused")
	}
	for k := range l.account.events {
		if len(k) > maxEmailKeyLen {
			t.Fatalf("an account key of %d bytes was stored", len(k))
		}
	}
}

func TestBlockedSignInsAuditedOncePerMinute(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("a@example.test", "password-for-a-1", false)
	b := e.browser("192.0.2.97")
	for i := 0; i < 5; i++ {
		b.signIn("a@example.test", "wrong password")
	}
	limitedRows := func() int {
		var n int
		if err := e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = 'signin_limited'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for i := 0; i < 10; i++ {
		if rec := b.signIn("a@example.test", "wrong password"); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("attempt %d: %d", i+6, rec.Code)
		}
	}
	if n := limitedRows(); n != 1 {
		t.Fatalf("%d audit rows for refused sign-ins within a minute, want 1", n)
	}
	e.clock.Advance(time.Minute)
	b.signIn("a@example.test", "wrong password")
	b.signIn("a@example.test", "wrong password")
	if n := limitedRows(); n != 2 {
		t.Fatalf("%d audit rows after a minute, want 2", n)
	}
}

func TestSetupWithAnEmailThatHasAnAccount(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	e.addAccount("admin@example.test", "password-for-a-1", false)
	if err := e.srv.PrepareSetup(); err != nil {
		t.Fatal(err)
	}
	token := setupLine.FindStringSubmatch(e.log.String())[1]
	b := e.browser("192.0.2.96")
	csrf := b.csrf("/setup")
	rec := b.do("POST", "/setup", url.Values{"csrf": {csrf}, "token": {token}, "password": {"a long enough password"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already exists") {
		t.Fatalf("setup with a taken email: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := e.store.SetupTokenHash(); err != nil {
		t.Fatal("the token was burned although setup did not happen")
	}
}

func TestCookieFlags(t *testing.T) {
	e := newEnv(t, "")
	e.addAccount("a@example.test", "password-for-a-1", false)
	b := e.browser("192.0.2.80")
	pre := b.do("GET", "/signin", nil)
	check := func(stage string, c *http.Cookie) {
		t.Helper()
		if !strings.HasPrefix(c.Name, "__Host-") || c.Domain != "" {
			t.Errorf("%s: cookie %s must use the __Host- prefix with no Domain", stage, c.Name)
		}
		// Every cookie is Strict but the sign-in cookie, the one Lax
		// cookie (oauth_sso.go).
		want := http.SameSiteStrictMode
		if c.Name == ssoCookie {
			want = http.SameSiteLaxMode
		}
		if !c.HttpOnly || !c.Secure || c.SameSite != want || c.Path != "/" {
			t.Errorf("%s: cookie %s has HttpOnly=%v Secure=%v SameSite=%v Path=%q", stage, c.Name, c.HttpOnly, c.Secure, c.SameSite, c.Path)
		}
	}
	found := 0
	for _, c := range pre.Result().Cookies() {
		check("before sign-in", c)
		found++
	}
	if found == 0 {
		t.Fatal("the sign-in page set no CSRF cookie")
	}
	rec := b.signIn("a@example.test", "password-for-a-1")
	var session *http.Cookie
	for _, c := range rec.Result().Cookies() {
		check("sign-in", c)
		if c.Name == "__Host-hy_session" {
			session = c
		}
	}
	if session == nil {
		t.Fatal("no __Host-hy_session cookie")
	}
	if raw, err := base64.RawURLEncoding.DecodeString(session.Value); err != nil || len(raw) != 32 {
		t.Fatalf("session id is not 32 random bytes: %v", err)
	}
	if session.MaxAge <= 0 || session.MaxAge > 7*24*3600 {
		t.Fatalf("session Max-Age %d", session.MaxAge)
	}
	// Only the SHA-256 of the session id is stored.
	sum := sha256.Sum256([]byte(session.Value))
	if _, err := e.store.SessionByHash(hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("no session row under the id's hash: %v", err)
	}
	if _, err := e.store.SessionByHash(session.Value); err == nil {
		t.Fatal("the plain session id is stored")
	}
	rec = b.do("POST", "/signout", url.Values{"csrf": {b.csrf("/workspaces")}})
	cleared := false
	for _, c := range rec.Result().Cookies() {
		check("sign-out", c)
		if c.Name == "__Host-hy_session" && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("sign-out did not clear the session cookie")
	}
}

// No response or log line carries a password, session id or setup token.
func TestNoSecretsInResponsesOrLog(t *testing.T) {
	e := newEnv(t, "admin@example.test")
	if err := e.srv.PrepareSetup(); err != nil {
		t.Fatal(err)
	}
	token := setupLine.FindStringSubmatch(e.log.String())[1]
	logBefore := e.log.Len()
	b := e.browser("192.0.2.90")
	var bodies []string
	csrf := b.csrf("/setup")
	bodies = append(bodies, b.do("POST", "/setup", url.Values{"csrf": {csrf}, "token": {token}, "password": {"the admin password 1"}}).Body.String())
	sid := b.cookies[sessionCookie].Value
	for _, p := range []string{"/", "/signin", "/setup", "/healthz"} {
		bodies = append(bodies, b.do("GET", p, nil).Body.String())
	}
	x := e.browser("192.0.2.91")
	bodies = append(bodies, x.signIn("admin@example.test", "a wrong password 1").Body.String())
	for i, body := range bodies {
		for _, secret := range []string{token, sid, "the admin password 1", "a wrong password 1"} {
			if strings.Contains(body, secret) {
				t.Fatalf("response %d contains a secret", i)
			}
		}
	}
	after := e.log.String()[logBefore:]
	for _, secret := range []string{token, sid, "the admin password 1", "a wrong password 1"} {
		if strings.Contains(after, secret) {
			t.Fatal("the log contains a secret")
		}
	}
}
