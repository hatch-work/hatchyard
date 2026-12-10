package console

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/oidc"
	"github.com/hatch-work/hatchyard/internal/oidckeys"
	"github.com/hatch-work/hatchyard/internal/oidckeys/oidckeystest"
)

func openKeyStore(t *testing.T, path string) *Store {
	t.Helper()
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestKeyTableConformance(t *testing.T) {
	oidckeystest.StoreConformance(t, func(t *testing.T) oidckeys.KeyStore {
		return keyTable{st: openKeyStore(t, filepath.Join(t.TempDir(), "console.db"))}
	})
}

// Two processes on one database (the console and `console oidc rotate
// --now`): while b holds the write lock and writes a conflicting row, a's
// SaveAll waits for the lock instead of failing or reading a stale row, and
// once b commits it is refused as stale.
func TestKeyTableWritesWaitForTheLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "console.db")
	a, b := openKeyStore(t, path), openKeyStore(t, path)
	now := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	mine := oidckeys.Sealed{KID: "k", PublicJWK: []byte(`{"kid":"k"}`), Sealed: []byte("mine"), CreatedAt: now}
	theirs := mine
	theirs.Sealed = []byte("theirs")

	bc, err := b.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer bc.Close()
	if _, err := bc.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	if _, err := bc.ExecContext(ctx, `INSERT INTO oauth_keys (kid, sealed_private, public_jwk, created_at) VALUES (?, ?, ?, ?)`,
		theirs.KID, theirs.Sealed, string(theirs.PublicJWK), keyTimeText(theirs.CreatedAt)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- keyTable{st: a}.SaveAll(ctx, mine) }()
	select {
	case err := <-done:
		bc.ExecContext(ctx, "ROLLBACK")
		t.Fatalf("SaveAll did not wait for the other writer: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := bc.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, oidckeys.ErrStaleUpdate) {
			t.Fatalf("SaveAll after the other writer committed: %v, want ErrStaleUpdate", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("SaveAll still blocked after the other writer committed")
	}
	rows, err := keyTable{st: a}.Load(ctx)
	if err != nil || len(rows) != 1 || string(rows[0].Sealed) != "theirs" {
		t.Fatalf("the stored row: %+v %v", rows, err)
	}
}

// Times are stored as fixed-width UTC text to the microsecond, so text
// order is time order (Prune compares them in SQL).
func TestKeyTableTimesAreFixedWidthUTCMicroseconds(t *testing.T) {
	ctx := context.Background()
	st := openKeyStore(t, filepath.Join(t.TempDir(), "console.db"))
	zone := time.FixedZone("example", 5*3600+1800)
	r := oidckeys.Sealed{KID: "k", PublicJWK: []byte(`{}`), Sealed: []byte("s"),
		CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, zone), ActivatedAt: time.Date(2026, 1, 2, 3, 4, 5, 123456000, zone)}
	if err := (keyTable{st: st}).Save(ctx, r); err != nil {
		t.Fatal(err)
	}
	var created, activated string
	var retired, unpublish *string
	if err := st.db.QueryRow(`SELECT created_at, activated_at, retired_at, unpublish_at FROM oauth_keys`).Scan(&created, &activated, &retired, &unpublish); err != nil {
		t.Fatal(err)
	}
	if created != "2026-01-01T21:34:05.000000Z" || activated != "2026-01-01T21:34:05.123456Z" || retired != nil || unpublish != nil {
		t.Fatalf("stored times: %q %q %v %v", created, activated, retired, unpublish)
	}
}

// Prune never deletes a row: it leaves a tombstone with the kid and times.
func TestKeyTablePruneLeavesTombstones(t *testing.T) {
	ctx := context.Background()
	st := openKeyStore(t, filepath.Join(t.TempDir(), "console.db"))
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old := oidckeys.Sealed{KID: "old", PublicJWK: []byte(`{}`), Sealed: []byte("s"), CreatedAt: t0, ActivatedAt: t0, RetiredAt: t0.Add(time.Hour), UnpublishAt: t0.Add(2 * time.Hour)}
	if err := (keyTable{st: st}).Save(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := (keyTable{st: st}).Prune(ctx, t0.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var n int
	var sealed []byte
	var pub string
	if err := st.db.QueryRow(`SELECT count(*), sealed_private, public_jwk FROM oauth_keys`).Scan(&n, &sealed, &pub); err != nil {
		t.Fatal(err)
	}
	if n != 1 || len(sealed) != 0 || pub != "" {
		t.Fatalf("after Prune: %d rows, sealed %d bytes, public %q", n, len(sealed), pub)
	}
}

func jwksKids(t *testing.T, body []byte) []string {
	t.Helper()
	var set struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil {
		t.Fatalf("JWKS: %v: %s", err, body)
	}
	var kids []string
	for _, k := range set.Keys {
		kid, _ := k["kid"].(string)
		kids = append(kids, kid)
	}
	return kids
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// signedKid signs a token with the server's keys and returns it and its kid.
func signedKid(t *testing.T, s *Server) (string, string) {
	t.Helper()
	tok, err := s.keys.Sign(oidc.IDClaims{Issuer: s.publicURL, Subject: "1", Audience: "hatch", AuthorizedParty: "hatch", Expiry: 2, IssuedAt: 1, AuthTime: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oidc.VerifyIDToken(tok, s.keys.JWKS()); err != nil {
		t.Fatalf("a fresh token does not verify against the server's own JWKS: %v", err)
	}
	return tok, s.keys.Current().KID
}

func TestJWKSAndDiscoveryServed(t *testing.T) {
	e := newEnv(t, "")
	b := e.browser("192.0.2.80")
	rec := b.do("GET", "/api/oauth/jwks", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "public, max-age=3600" {
		t.Fatalf("JWKS: %d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"))
	}
	var set struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &set); err != nil {
		t.Fatal(err)
	}
	if len(set.Keys) != 1 {
		t.Fatalf("JWKS has %d keys, want 1", len(set.Keys))
	}
	k := set.Keys[0]
	if k["kty"] != "EC" || k["crv"] != "P-256" || k["alg"] != "ES256" || k["use"] != "sig" || k["kid"] == "" || k["kid"] != e.srv.keys.Current().KID {
		t.Fatalf("JWKS key: %v", k)
	}
	for name := range k {
		switch name {
		case "kty", "crv", "alg", "use", "kid", "x", "y":
		default:
			t.Errorf("JWKS key has member %q", name)
		}
	}
	if regexp.MustCompile(`"d"\s*:`).Match(rec.Body.Bytes()) {
		t.Fatal(`the JWKS has a "d" member`)
	}
	// The response scanner knows the sealed key, so no page may show it.
	var sealed []byte
	if err := e.store.db.QueryRow(`SELECT sealed_private FROM oauth_keys`).Scan(&sealed); err != nil {
		t.Fatal(err)
	}
	theScanner.mu.Lock()
	learned := theScanner.sealed[base64.RawURLEncoding.EncodeToString(sealed)]
	theScanner.mu.Unlock()
	if !learned {
		t.Fatal("the response scanner did not learn the sealed signing key")
	}

	rec = b.do("GET", "/.well-known/openid-configuration", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "public, max-age=3600" {
		t.Fatalf("discovery: %d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"))
	}
	var d map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d["issuer"] != testPublicURL || d["jwks_uri"] != testPublicURL+"/api/oauth/jwks" {
		t.Fatalf("discovery: %v", d)
	}
	if d["end_session_endpoint"] != testPublicURL+"/oauth/logout" {
		t.Fatalf("end_session_endpoint = %v", d["end_session_endpoint"])
	}
	// Other pages stay no-store.
	if rec := b.do("GET", "/signin", nil); rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("sign-in page Cache-Control %q", rec.Header().Get("Cache-Control"))
	}
}

// Spec §4.4: a new key is published a day before it signs, and the old one
// stays published a day after it stops.
func TestRotationKeepsThePreviousKeyPublished(t *testing.T) {
	e := newEnv(t, "")
	ctx := context.Background()
	oldTok, k0 := signedKid(t, e.srv)

	e.clock.Advance(29 * 24 * time.Hour)
	if err := e.srv.RotateSigningKeys(ctx); err != nil {
		t.Fatal(err)
	}
	kids := jwksKids(t, e.srv.keys.JWKS())
	if len(kids) != 2 || kids[0] != k0 {
		t.Fatalf("29 days on: JWKS %v, want the current key %s and a pending one", kids, k0)
	}
	if _, kid := signedKid(t, e.srv); kid != k0 {
		t.Fatal("the pending key signs before it has been published for a day")
	}
	pending := kids[1]

	e.clock.Advance(24 * time.Hour)
	if err := e.srv.RotateSigningKeys(ctx); err != nil {
		t.Fatal(err)
	}
	_, k1 := signedKid(t, e.srv)
	if k1 == k0 || k1 != pending {
		t.Fatalf("30 days on: signing kid %s, want the pending %s", k1, pending)
	}
	jwks := e.srv.keys.JWKS()
	if kids := jwksKids(t, jwks); len(kids) != 2 || !contains(kids, k0) || !contains(kids, k1) {
		t.Fatalf("after the rotation: JWKS %v, want both keys", kids)
	}
	if c, err := oidc.VerifyIDToken(oldTok, jwks); err != nil || c.Subject != "1" {
		t.Fatalf("a token signed before the rotation: %v", err)
	}

	e.clock.Advance(24*time.Hour + time.Second)
	if err := e.srv.RotateSigningKeys(ctx); err != nil {
		t.Fatal(err)
	}
	if kids := jwksKids(t, e.srv.keys.JWKS()); len(kids) != 1 || kids[0] != k1 {
		t.Fatalf("a day after the rotation: JWKS %v, want only %s", kids, k1)
	}
	if _, err := oidc.VerifyIDToken(oldTok, e.srv.keys.JWKS()); err == nil {
		t.Fatal("a token of the old key still verifies a day after the rotation")
	}

	// Two more days and the sweep prunes the old key: a tombstone stays.
	e.clock.Advance(48 * time.Hour)
	if err := e.srv.RotateSigningKeys(ctx); err != nil {
		t.Fatal(err)
	}
	var sealed []byte
	var pub string
	if err := e.store.db.QueryRow(`SELECT sealed_private, public_jwk FROM oauth_keys WHERE kid = ?`, k0).Scan(&sealed, &pub); err != nil {
		t.Fatal(err)
	}
	if len(sealed) != 0 || pub != "" {
		t.Fatal("the old key was not pruned to a tombstone")
	}
}

// The table, not memory, holds the keys: a restart signs with the same key.
func TestRotateSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.db")
	st := openKeyStore(t, path)
	e := newEnvWith(t, "", func(c *Config) { c.Store = st })
	_, k0 := signedKid(t, e.srv)
	st.Close()

	st2 := openKeyStore(t, path)
	e2 := newEnvWith(t, "", func(c *Config) { c.Store = st2 })
	if _, k := signedKid(t, e2.srv); k != k0 {
		t.Fatalf("after a restart the console signs with %s, want %s", k, k0)
	}
	var n int
	if err := st2.db.QueryRow(`SELECT count(*) FROM oauth_keys`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d key rows after a restart (%v), want 1", n, err)
	}
}

func TestKeysAreSealedAtRest(t *testing.T) {
	e := newEnv(t, "")
	kid := e.srv.keys.Current().KID
	var sealed []byte
	var pub string
	if err := e.store.db.QueryRow(`SELECT sealed_private, public_jwk FROM oauth_keys WHERE kid = ?`, kid).Scan(&sealed, &pub); err != nil {
		t.Fatal(err)
	}
	der, err := e.srv.sealer.raw().Open(sealed, []byte("oidc-key:"+kid))
	if err != nil {
		t.Fatalf("the stored key does not open with its own kid: %v", err)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(der)
	if err != nil {
		t.Fatal(err)
	}
	priv := parsed.(*ecdsa.PrivateKey)
	scalar, err := priv.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, scalar) || bytes.Contains(sealed, der) {
		t.Fatal("the stored row holds the private key in the clear")
	}
	if strings.Contains(pub, `"d"`) {
		t.Fatal("the stored public key holds the private scalar")
	}
	if _, err := e.srv.sealer.raw().Open(sealed, []byte("oidc-key:another-kid")); err == nil {
		t.Fatal("the sealed key opens with another kid's additional data")
	}
	if _, err := (keySealer{s: e.srv.sealer}).Open(sealed, []byte("oidc-key:another-kid")); !errors.Is(err, ErrUnseal) {
		t.Fatalf("keySealer.Open with the wrong additional data: %v, want ErrUnseal", err)
	}
}

func errorLines(log string) []string {
	var out []string
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, "level=ERROR") {
			out = append(out, l)
		}
	}
	return out
}

func TestUnopenableKeyIsReplacedWithALogLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.db")
	st := openKeyStore(t, path)
	e := newEnvWith(t, "", func(c *Config) { c.Store = st })
	_, k0 := signedKid(t, e.srv)

	other, err := NewSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	e2 := newEnvWith(t, "", func(c *Config) { c.Store = st; c.Sealer = other })
	lines := errorLines(e2.log.String())
	if len(lines) != 1 || !strings.Contains(lines[0], "could not be opened with this master key") || !strings.Contains(lines[0], "sign in again") {
		t.Fatalf("the log after a master key change:\n%s", e2.log.String())
	}
	_, k1 := signedKid(t, e2.srv)
	if k1 == k0 {
		t.Fatal("the console signs with a key it cannot open")
	}
	// The old key is retired the normal way, not as compromised: its
	// public half stays published, so tokens it signed keep verifying for
	// a day.
	if kids := jwksKids(t, e2.srv.keys.JWKS()); len(kids) != 2 || kids[0] != k1 || !contains(kids, k0) {
		t.Fatalf("JWKS after the repair: %v", kids)
	}
}

// keysEnv is a console on a database the test can open a second time, as
// `console oidc rotate --now` does.
func keysEnv(t *testing.T) (*testEnv, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "console.db")
	st := openKeyStore(t, path)
	return newEnvWith(t, "", func(c *Config) { c.Store = st }), path
}

// A rotate --now from the command line reaches the running console within
// one Reload: the old key stops signing and leaves the JWKS.
func TestReloadPicksUpARotateNow(t *testing.T) {
	ctx := context.Background()
	e, path := keysEnv(t)
	_, k0 := signedKid(t, e.srv)
	repaired, err := rotateSigningKeysNow(ctx, openKeyStore(t, path), e.srv.sealer, e.clock.Now)
	if err != nil || repaired {
		t.Fatalf("RotateSigningKeysNow: %v (repaired %v)", err, repaired)
	}
	e.srv.ReloadSigningKeys(ctx)
	_, k1 := signedKid(t, e.srv)
	if k1 == k0 {
		t.Fatal("the console still signs with the retired key after a reload")
	}
	if kids := jwksKids(t, e.srv.keys.JWKS()); len(kids) != 1 || kids[0] != k1 {
		t.Fatalf("JWKS after rotate --now: %v, want only %s", kids, k1)
	}
	if lines := errorLines(e.log.String()); len(lines) != 0 {
		t.Fatalf("a clean reload logged errors: %v", lines)
	}
}

// A rotate --now made with another master key leaves the console with a
// key it cannot open: Sign stops, the error is logged once, not every
// minute, and once more when it changes back.
func TestReloadErrorIsLoggedOncePerChange(t *testing.T) {
	ctx := context.Background()
	e, path := keysEnv(t)
	other, err := NewSealer(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	repaired, err := rotateSigningKeysNow(ctx, openKeyStore(t, path), other, e.clock.Now)
	if err != nil || !repaired {
		t.Fatalf("RotateSigningKeysNow with another master key: %v (repaired %v)", err, repaired)
	}
	for i := 0; i < 3; i++ {
		e.srv.ReloadSigningKeys(ctx)
	}
	lines := errorLines(e.log.String())
	if len(lines) != 1 || !strings.Contains(lines[0], "master key") {
		t.Fatalf("three failed reloads logged:\n%s", e.log.String())
	}
	if _, err := e.srv.keys.Sign(oidc.IDClaims{}); !errors.Is(err, oidckeys.ErrCompromised) {
		t.Fatalf("Sign with a retired key the console cannot replace: %v", err)
	}
	// The console is restarted with the current master key: fine again.
	e2 := newEnvWith(t, "", func(c *Config) { c.Store = openKeyStore(t, path); c.Sealer = other })
	e2.srv.ReloadSigningKeys(ctx)
	if lines := errorLines(e2.log.String()); len(lines) != 0 {
		t.Fatalf("a restart with the right master key logged errors: %v", lines)
	}
	signedKid(t, e2.srv)
}

// The hourly sweep that loses a race with rotate --now reloads and tries
// again without an alert.
func TestRotateSigningKeysRetriesAfterAStaleUpdate(t *testing.T) {
	ctx := context.Background()
	e, path := keysEnv(t)
	e.clock.Advance(29 * 24 * time.Hour)
	if err := e.srv.RotateSigningKeys(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.srv.keys.Pending(); !ok {
		t.Fatal("no pending key 29 days on")
	}
	e.clock.Advance(25 * time.Hour)
	// The command line retires every key behind the console's back.
	cli, err := oidckeys.New(ctx, keyTable{st: openKeyStore(t, path)}, keySealer{s: e.srv.sealer}, oidckeys.Options{Now: e.clock.Now, ReplaceUnopenable: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.RetireNow(ctx); err != nil {
		t.Fatal(err)
	}
	// The console's sweep would now activate its pending key, which the
	// store has retired: refused as stale, reloaded, and fine.
	if err := e.srv.RotateSigningKeys(ctx); err != nil {
		t.Fatalf("the sweep after a rotate --now: %v", err)
	}
	if _, kid := signedKid(t, e.srv); kid != cli.Current().KID {
		t.Fatalf("the console signs with %s, want the command line's new key %s", kid, cli.Current().KID)
	}
	if lines := errorLines(e.log.String()); len(lines) != 0 {
		t.Fatalf("a lost race was logged as an error: %v", lines)
	}
}
