package console

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// acmeFix is a team whose server was ordered as workspace acme under
// example.com, with names on and an ACME credential taken.
type acmeFix struct {
	*doorFix
	dns        *recordingDNS
	order      string
	user, pass string
}

const acmeOrderID = "acacacacacacacacacacacacacacacac"

// addACMEOrder records a ready order on f's server holding slug, named.
func addACMEOrder(t *testing.T, f *doorFix, orderID, slug string) {
	t.Helper()
	now := ts(f.e.clock.Now())
	if _, err := f.e.store.db.Exec(`INSERT INTO orders (id, account_id, team_id, name, state, token_expires_at, region, size, image, install_row, created_at, updated_at, slug)
		VALUES (?, ?, ?, ?, 'ready', ?, 'nyc3', 's-2vcpu-4gb', 'ubuntu-24-04-x64', ?, ?, ?, ?)`,
		orderID, f.adminID, f.team, slug, now, f.row, now, now, slug); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.store.db.Exec(`INSERT INTO workspace_slugs (slug, order_id, named_at) VALUES (?, ?, ?)`, slug, orderID, f.e.clock.Now().Unix()); err != nil {
		t.Fatal(err)
	}
}

func newACMEFix(t *testing.T) *acmeFix {
	t.Helper()
	f := newDoorFix(t)
	dns := newRecordingDNS()
	f.e.srv.names.Store(&WorkspaceNames{DNS: dns, Domain: "example.com"})
	a := &acmeFix{doorFix: f, dns: dns, order: acmeOrderID}
	addACMEOrder(t, f, a.order, "acme")
	a.user, a.pass = acmeCredentialOf(t, f)
	return a
}

// acmeCredentialOf asks for f's server's ACME credential with its door
// client.
func acmeCredentialOf(t *testing.T, f *doorFix) (string, string) {
	t.Helper()
	rec := credentialCall(f)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("credential: %d %q %s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}
	var out struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Endpoint string `json:"endpoint"`
		Zone     string `json:"zone"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Username == "" || len(out.Password) != 43 || out.Endpoint != testPublicURL+"/api/acme" || !strings.HasSuffix(out.Zone, ".example.com") {
		t.Fatalf("credential answer %+v", out)
	}
	if strings.Contains(out.Username, acmeOrderID) || out.Username == f.client || !regexp.MustCompile(`^acme-[0-9a-f]{32}$`).MatchString(out.Username) {
		t.Fatalf("the username %q names the order or server", out.Username)
	}
	return out.Username, out.Password
}

// credentialCall asks for f's server's ACME credential.
func credentialCall(f *doorFix) *httptest.ResponseRecorder {
	return f.doorCall("POST", "/api/acme/credential?install="+gwNum(f.gw), f.client, f.secret, "")
}

// credentialZone is the zone the credential answer names.
func credentialZone(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var out struct {
		Zone string `json:"zone"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Zone
}

// call is lego's httpreq call: POST <endpoint>/<op> with Basic auth.
func (a *acmeFix) call(op, user, pass, body string) *httptest.ResponseRecorder {
	a.e.t.Helper()
	req := httptest.NewRequest("POST", testPublicURL+"/api/acme/"+op, strings.NewReader(body))
	req.RemoteAddr = "198.51.100.61:40000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if user != "" || pass != "" {
		req.SetBasicAuth(user, pass)
	}
	rec := httptest.NewRecorder()
	a.e.h.ServeHTTP(rec, req)
	return rec
}

func (a *acmeFix) present(fqdn, value string) *httptest.ResponseRecorder {
	return a.call("present", a.user, a.pass, acmeBody(fqdn, value))
}

func (a *acmeFix) cleanup(fqdn, value string) *httptest.ResponseRecorder {
	return a.call("cleanup", a.user, a.pass, acmeBody(fqdn, value))
}

func acmeBody(fqdn, value string) string {
	b, _ := json.Marshal(map[string]string{"fqdn": fqdn, "value": value})
	return string(b)
}

// acmeValue is a challenge value as lego makes it: the unpadded base64url
// SHA-256 of a key authorization.
func acmeValue(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

const acmeName = "_acme-challenge.acme.example.com."

// A present makes one TXT record with a TTL of 60; the same value again is
// a no-op; a second value is kept; a third is refused. Cleanup deletes only
// the matching record, and an unknown pair is a success that deletes
// nothing.
func TestACMEPresentAndCleanup(t *testing.T) {
	a := newACMEFix(t)
	v1, v2, v3 := acmeValue("one"), acmeValue("two"), acmeValue("three")
	if rec := a.present(acmeName, v1); rec.Code != http.StatusOK {
		t.Fatalf("present: %d %s", rec.Code, rec.Body.String())
	}
	want := []DNSRecord{{Type: "TXT", Name: "_acme-challenge.acme", Data: v1, TTL: 60}}
	if got := a.dns.held(); !slices.Equal(got, want) {
		t.Fatalf("records %+v, want %+v", got, want)
	}
	if rec := a.present(acmeName, v1); rec.Code != http.StatusOK || a.dns.createCount() != 1 {
		t.Fatalf("a repeated present: %d, %d creates", rec.Code, a.dns.createCount())
	}
	if rec := a.present(acmeName, v2); rec.Code != http.StatusOK || a.dns.createCount() != 2 {
		t.Fatalf("a second value: %d, %d creates", rec.Code, a.dns.createCount())
	}
	if rec := a.present(acmeName, v3); rec.Code != http.StatusConflict || a.dns.createCount() != 2 {
		t.Fatalf("a third value: %d %s, %d creates", rec.Code, rec.Body.String(), a.dns.createCount())
	}
	if rec := a.cleanup(acmeName, v1); rec.Code != http.StatusOK {
		t.Fatalf("cleanup: %d %s", rec.Code, rec.Body.String())
	}
	if got := a.dns.held(); len(got) != 1 || got[0].Data != v2 {
		t.Fatalf("after cleanup the zone holds %+v", got)
	}
	if got := a.dns.deleted(); len(got) != 1 {
		t.Fatalf("deleted %v", got)
	}
	for _, v := range []string{v1, v3} {
		if rec := a.cleanup(acmeName, v); rec.Code != http.StatusOK {
			t.Fatalf("cleanup of an unknown pair: %d %s", rec.Code, rec.Body.String())
		}
	}
	if got := a.dns.deleted(); len(got) != 1 {
		t.Fatalf("an unknown pair deleted records: %v", got)
	}
	// With one value left a new one fits again.
	if rec := a.present(acmeName, v3); rec.Code != http.StatusOK {
		t.Fatalf("present after cleanup: %d %s", rec.Code, rec.Body.String())
	}
}

// Every bad credential gets the same 401, and each is compared in constant
// time, an unknown user too.
func TestACMEAuth(t *testing.T) {
	a := newACMEFix(t)
	compares := 0
	a.e.srv.onSecretCompare = func() { compares++ }
	body := acmeBody(acmeName, acmeValue("x"))
	var first string
	tries := []struct{ name, user, pass string }{
		{"wrong password", a.user, "not-the-password-" + strings.Repeat("x", 26)},
		{"unknown user", "acme-0000000000000000000000000000000", a.pass},
		{"empty password", a.user, ""},
		{"the door client", a.client, a.secret},
	}
	for _, c := range tries {
		rec := a.call("present", c.user, c.pass, body)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d", c.name, rec.Code)
		}
		if first == "" {
			first = rec.Body.String()
		} else if rec.Body.String() != first {
			t.Errorf("%s: answer %q differs from %q", c.name, rec.Body.String(), first)
		}
	}
	if compares != len(tries) {
		t.Errorf("%d constant-time compares for %d tries", compares, len(tries))
	}
	if rec := a.call("present", "", "", body); rec.Code != http.StatusUnauthorized || rec.Body.String() != first {
		t.Errorf("no credentials: %d %s", rec.Code, rec.Body.String())
	}
	if a.dns.createCount() != 0 {
		t.Fatal("a refused call made a record")
	}
	if rec := a.present(acmeName, acmeValue("x")); rec.Code != http.StatusOK {
		t.Fatalf("the right credential: %d %s", rec.Code, rec.Body.String())
	}
}

// Only _acme-challenge.<slug>.<domain>. for a slug this server holds is
// accepted.
func TestACMERefusesOtherNames(t *testing.T) {
	a := newACMEFix(t)
	other := newDoorFixIn(t, a.e, "out@example.test", "192.0.2.160", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "https://yard.other.example.test")
	addACMEOrder(t, other, "bcbcbcbcbcbcbcbcbcbcbcbcbcbcbcbc", "other")
	v := acmeValue("v")
	for _, c := range []struct {
		fqdn string
		want int
	}{
		{"_acme-challenge.other.example.com.", http.StatusForbidden},
		{"_acme-challenge.nobody.example.com.", http.StatusForbidden},
		{"_acme-challenge.console.example.com.", http.StatusForbidden},
		{"_acme-challenge.example.com.", http.StatusBadRequest},
		{"example.com.", http.StatusBadRequest},
		{"*.example.com.", http.StatusBadRequest},
		{"_acme-challenge.*.example.com.", http.StatusBadRequest},
		{"*.acme.example.com.", http.StatusBadRequest},
		{"acme.example.com.", http.StatusBadRequest},
		{"_acme-challenge.yard.acme.example.com.", http.StatusBadRequest},
		{"_acme-challenge.acme.acme.example.com.", http.StatusBadRequest},
		{"x._acme-challenge.acme.example.com.", http.StatusBadRequest},
		{"_acme-challenge.acme.example.com", http.StatusBadRequest},
		{"_acme-challenge.acme.example.com..", http.StatusBadRequest},
		{"_acme-challenge.acme.example.com.x", http.StatusBadRequest},
		{"_acme-challenge.acme.example.com. ", http.StatusBadRequest},
		{"_ACME-CHALLENGE.acme.example.com.", http.StatusBadRequest},
		{"_acme-challenge.Acme.example.com.", http.StatusBadRequest},
		{"_acme-challenge.acme.EXAMPLE.com.", http.StatusBadRequest},
		{"_acme-challenge.acme.example.org.", http.StatusBadRequest},
		{"_acme-challenge.acme.notexample.com.", http.StatusBadRequest},
		{"_acme-challenge.acme-.example.com.", http.StatusBadRequest},
		{"_acme-challenge.acme\x00.example.com.", http.StatusBadRequest},
		{"", http.StatusBadRequest},
	} {
		if rec := a.present(c.fqdn, v); rec.Code != c.want {
			t.Errorf("%q: %d %s, want %d", c.fqdn, rec.Code, rec.Body.String(), c.want)
		}
	}
	// The other server's own credential may set its own name, not ours.
	ou, op := acmeCredentialOf(t, other)
	if rec := a.call("present", ou, op, acmeBody(acmeName, v)); rec.Code != http.StatusForbidden {
		t.Errorf("another server on our name: %d", rec.Code)
	}
	if a.dns.createCount() != 0 {
		t.Fatalf("refused names made %d records", a.dns.createCount())
	}
	if rec := a.call("present", ou, op, acmeBody("_acme-challenge.other.example.com.", v)); rec.Code != http.StatusOK {
		t.Errorf("the other server on its own name: %d %s", rec.Code, rec.Body.String())
	}
}

// A released address is no longer the server's.
func TestACMERefusesAReleasedSlug(t *testing.T) {
	a := newACMEFix(t)
	if err := a.e.store.ReleaseSlug(a.order, a.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if rec := a.present(acmeName, acmeValue("v")); rec.Code != http.StatusForbidden {
		t.Fatalf("released: %d %s", rec.Code, rec.Body.String())
	}
	if a.dns.createCount() != 0 {
		t.Fatal("a released address got a record")
	}
}

// Values are exactly 43 base64url characters; the body is small JSON with
// only fqdn and value.
func TestACMERefusesBadBodies(t *testing.T) {
	a := newACMEFix(t)
	good := acmeValue("v")
	for _, v := range []string{"", good[:42], good + "A", good[:42] + "=", good[:42] + "+", good[:42] + "/", good[:42] + " ", good[:42] + "é", strings.Repeat("A", 500)} {
		if rec := a.present(acmeName, v); rec.Code != http.StatusBadRequest {
			t.Errorf("value %q: %d", v, rec.Code)
		}
	}
	for _, b := range []string{
		"",
		"not json",
		`{"fqdn":"` + acmeName + `","value":"` + good + `","extra":1}`,
		`{"fqdn":"` + acmeName + `","value":"` + good + `"}{}`,
		`{"fqdn":"` + acmeName + `","value":"` + good + `","pad":"` + strings.Repeat("p", 2000) + `"}`,
		`{"domain":"acme.example.com","token":"t","keyAuth":"k"}`,
	} {
		if rec := a.call("present", a.user, a.pass, b); rec.Code != http.StatusBadRequest && rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("body %.40q: %d", b, rec.Code)
		}
	}
	if a.dns.createCount() != 0 {
		t.Fatal("a bad body made a record")
	}
}

// The sweep deletes the challenge records it stored more than an hour ago.
func TestACMESweepRemovesStaleRecords(t *testing.T) {
	a := newACMEFix(t)
	old, fresh := acmeValue("old"), acmeValue("fresh")
	if rec := a.present(acmeName, old); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	a.e.clock.Advance(acmeRecordMaxAge - time.Minute)
	if rec := a.present(acmeName, fresh); rec.Code != http.StatusOK {
		t.Fatal(rec.Body.String())
	}
	a.e.clock.Advance(2 * time.Minute)
	a.e.srv.sweepACMEChallenges(context.Background())
	if got := a.dns.held(); len(got) != 1 || got[0].Data != fresh {
		t.Fatalf("after the sweep the zone holds %+v", got)
	}
	// The stale one is forgotten: cleanup of it deletes nothing more.
	if rec := a.cleanup(acmeName, old); rec.Code != http.StatusOK || len(a.dns.deleted()) != 1 {
		t.Fatalf("cleanup after sweep: %d, deleted %v", rec.Code, a.dns.deleted())
	}
	// A record whose delete fails stays stored and is tried again.
	a.dns.deleteErr = &doError{op: "delete record", status: http.StatusInternalServerError}
	a.e.clock.Advance(acmeRecordMaxAge + time.Minute)
	a.e.srv.sweepACMEChallenges(context.Background())
	a.dns.deleteErr = nil
	a.e.srv.sweepACMEChallenges(context.Background())
	if got := a.dns.held(); len(got) != 0 {
		t.Fatalf("the sweep left %+v", got)
	}
	// Names off: the sweep does nothing and does not fail.
	a.e.srv.names.Store(nil)
	a.e.srv.sweepACMEChallenges(context.Background())
}

// Each credential has acmeCallsPerHour calls an hour; then 429 with
// Retry-After.
func TestACMERateLimit(t *testing.T) {
	a := newACMEFix(t)
	v := acmeValue("v")
	for i := 0; i < acmeCallsPerHour; i++ {
		var rec *httptest.ResponseRecorder
		if i%2 == 0 {
			rec = a.present(acmeName, v)
		} else {
			rec = a.cleanup(acmeName, v)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("call %d: %d %s", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := a.present(acmeName, v)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("over the limit: %d %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	a.e.clock.Advance(time.Hour)
	if rec := a.present(acmeName, v); rec.Code != http.StatusOK {
		t.Fatalf("an hour later: %d", rec.Code)
	}
}

// A new credential replaces the old one at once.
func TestACMECredentialRotation(t *testing.T) {
	a := newACMEFix(t)
	u2, p2 := acmeCredentialOf(t, a.doorFix)
	if u2 == a.user || p2 == a.pass {
		t.Fatal("the new credential repeats the old one")
	}
	if rec := a.present(acmeName, acmeValue("v")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("the old credential: %d", rec.Code)
	}
	if rec := a.call("present", a.user, p2, acmeBody(acmeName, acmeValue("v"))); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old user, new password: %d", rec.Code)
	}
	if rec := a.call("present", u2, p2, acmeBody(acmeName, acmeValue("v"))); rec.Code != http.StatusOK {
		t.Fatalf("the new credential: %d %s", rec.Code, rec.Body.String())
	}
	var n int
	if err := a.e.store.db.QueryRow(`SELECT count(*) FROM acme_credentials`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d credentials stored (%v)", n, err)
	}
}

// Only the server's own door client gets its credential, and only a server
// with a workspace address has one.
func TestACMECredentialNeedsTheServersOwnClient(t *testing.T) {
	a := newACMEFix(t)
	other := newDoorFixIn(t, a.e, "out@example.test", "192.0.2.160", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "https://yard.other.example.test")
	path := func(gw int64) string { return "/api/acme/credential?install=" + gwNum(gw) }
	if rec := a.doorCall("POST", path(a.gw), other.client, other.secret, ""); rec.Code != http.StatusForbidden {
		t.Errorf("another server's client: %d", rec.Code)
	}
	if rec := a.doorCall("POST", path(other.gw), a.client, a.secret, ""); rec.Code != http.StatusForbidden {
		t.Errorf("our client for another server: %d", rec.Code)
	}
	if rec := a.doorCall("POST", path(a.gw), a.client, "wrong-"+strings.Repeat("w", 40), ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("a wrong secret: %d", rec.Code)
	}
	// The other server is not under the workspace domain: no credential.
	if rec := other.doorCall("POST", path(other.gw), other.client, other.secret, ""); rec.Code != http.StatusNotFound {
		t.Errorf("a server that was not ordered: %d %s", rec.Code, rec.Body.String())
	}
	if rec := a.doorCall("GET", path(a.gw), a.client, a.secret, ""); rec.Code == http.StatusOK {
		t.Errorf("GET: %d", rec.Code)
	}
	// The refusals left the first credential in place.
	if rec := a.present(acmeName, acmeValue("v")); rec.Code != http.StatusOK {
		t.Fatalf("present: %d", rec.Code)
	}
}

// A server added by hand with sign-in on, whose gateway is at
// yard.<slug>.<domain>, holds that workspace address: it gets a
// credential and may answer for <slug>, and only for it. The other
// servers may not answer for it.
func TestACMEHandLinkedServer(t *testing.T) {
	a := newACMEFix(t)
	linked := newDoorFixIn(t, a.e, "hand@example.test", "192.0.2.170", "ffffffffffffffffffffffffffffffff", "https://yard.byhand.example.com")
	lu, lp := acmeCredentialOf(t, linked)
	name, v := "_acme-challenge.byhand.example.com.", acmeValue("linked")
	if rec := a.call("present", lu, lp, acmeBody(name, v)); rec.Code != http.StatusOK {
		t.Fatalf("its own address: %d %s", rec.Code, rec.Body.String())
	}
	if got := a.dns.held(); len(got) != 1 || got[0].Name != "_acme-challenge.byhand" || got[0].Data != v {
		t.Fatalf("records %+v", got)
	}
	for _, other := range []string{acmeName, "_acme-challenge.other.example.com.", "_acme-challenge.console.example.com."} {
		if rec := a.call("present", lu, lp, acmeBody(other, v)); rec.Code != http.StatusForbidden {
			t.Errorf("the linked server on %s: %d", other, rec.Code)
		}
	}
	// The ordered server may not answer for the linked one's address, and
	// its cleanup of the same pair deletes nothing.
	if rec := a.present(name, acmeValue("o")); rec.Code != http.StatusForbidden {
		t.Errorf("the ordered server on the linked address: %d", rec.Code)
	}
	if rec := a.call("cleanup", lu, lp, acmeBody(name, v)); rec.Code != http.StatusOK || len(a.dns.held()) != 0 {
		t.Fatalf("cleanup: %d, held %+v", rec.Code, a.dns.held())
	}

	// Sign-in turned off: the credential stops working.
	if err := a.e.store.setInstallSignIn(linked.team, linked.row, false); err != nil {
		t.Fatal(err)
	}
	if rec := a.call("present", lu, lp, acmeBody(name, v)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("sign-in off: %d", rec.Code)
	}
}

// I2: the credential names the zone it serves, and a server that does not
// hold its own address now gets none.
func TestACMECredentialNamesItsZone(t *testing.T) {
	a := newACMEFix(t)
	rec := credentialCall(a.doorFix)
	if rec.Code != http.StatusOK || credentialZone(t, rec) != "acme.example.com" {
		t.Fatalf("ordered: %d %s", rec.Code, rec.Body.String())
	}
	linked := newDoorFixIn(t, a.e, "hand@example.test", "192.0.2.170", "ffffffffffffffffffffffffffffffff", "https://yard.byhand.example.com")
	if rec := credentialCall(linked); rec.Code != http.StatusOK || credentialZone(t, rec) != "byhand.example.com" {
		t.Fatalf("by hand: %d %s", rec.Code, rec.Body.String())
	}
	// The order's address was released: no credential, in plain words.
	if _, err := a.e.store.db.Exec(`UPDATE workspace_slugs SET released_at = ? WHERE slug = 'acme'`, a.e.clock.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	rec = credentialCall(a.doorFix)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "does not hold a workspace address under example.com") {
		t.Fatalf("released: %d %s", rec.Code, rec.Body.String())
	}
}

// M1: a server added by hand that took its credential holds its address:
// no order and no other install can take it then; removing the server
// frees it.
func TestACMELinkedSlugIsClaimed(t *testing.T) {
	a := newACMEFix(t)
	linked := newDoorFixIn(t, a.e, "hand@example.test", "192.0.2.170", "ffffffffffffffffffffffffffffffff", "https://yard.byhand.example.com")
	acmeCredentialOf(t, linked)
	o := Order{ID: "efefefefefefefefefefefefefefefef", TeamID: a.team, AccountID: a.adminID, Name: "x", State: "pending", TokenHash: "h",
		TokenExpiresAt: a.e.clock.Now().Add(time.Hour), Region: "nyc3", Size: "s-2vcpu-4gb", Image: "ubuntu-24-04-x64", CreatedAt: a.e.clock.Now(), Slug: "byhand"}
	if err := a.e.store.CreateOrder(o, orderLimits{99, 99, 99, 99}); !errors.Is(err, errSlugTaken) {
		t.Fatalf("an order took a claimed address: %v", err)
	}
	other := newDoorFixIn(t, a.e, "other@example.test", "192.0.2.173", "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "https://yard.byhand.example.com")
	if rec := credentialCall(other); rec.Code != http.StatusConflict {
		t.Fatalf("another install took a claimed address: %d %s", rec.Code, rec.Body.String())
	}
	if err := a.e.store.DeleteInstall(linked.team, linked.row); err != nil {
		t.Fatal(err)
	}
	if err := a.e.store.CreateOrder(o, orderLimits{99, 99, 99, 99}); err != nil {
		t.Fatalf("after the server went: %v", err)
	}
}

// A server added by hand that moves no longer holds its old address: the
// move drops its claim, and the old address is free.
func TestACMELinkedSlugDroppedOnMove(t *testing.T) {
	a := newACMEFix(t)
	linked := newDoorFixIn(t, a.e, "hand@example.test", "192.0.2.170", "ffffffffffffffffffffffffffffffff", "https://yard.byhand.example.com")
	acmeCredentialOf(t, linked)
	in, err := a.e.store.installByRow(linked.row)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.e.store.MoveInstall(linked.adminID, linked.team, linked.row, in.InstallID, in.URL, "https://yard.moved.example.com",
		"byhand.example.com", "moved.example.com", false, a.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if holder, err := a.e.store.linkedSlugHolder("byhand"); err != nil || holder != "" {
		t.Fatalf("the old address is still claimed by %q (%v)", holder, err)
	}
	o := Order{ID: "efefefefefefefefefefefefefefefef", TeamID: a.team, AccountID: a.adminID, Name: "x", State: "pending", TokenHash: "h",
		TokenExpiresAt: a.e.clock.Now().Add(time.Hour), Region: "nyc3", Size: "s-2vcpu-4gb", Image: "ubuntu-24-04-x64", CreatedAt: a.e.clock.Now(), Slug: "byhand"}
	if err := a.e.store.CreateOrder(o, orderLimits{99, 99, 99, 99}); err != nil {
		t.Fatalf("the old address after the move: %v", err)
	}
}

// M2: turning sign-in off, or removing the server or its order, deletes
// its credential.
func TestACMECredentialDeleted(t *testing.T) {
	count := func(t *testing.T, a *acmeFix, row string) int {
		t.Helper()
		var n int
		if err := a.e.store.db.QueryRow(`SELECT count(*) FROM acme_credentials WHERE install_row = ?`, row).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	t.Run("sign-in off", func(t *testing.T) {
		a := newACMEFix(t)
		linked := newDoorFixIn(t, a.e, "hand@example.test", "192.0.2.170", "ffffffffffffffffffffffffffffffff", "https://yard.byhand.example.com")
		acmeCredentialOf(t, linked)
		if err := a.e.store.setInstallSignIn(linked.team, linked.row, false); err != nil {
			t.Fatal(err)
		}
		if count(t, a, linked.row) != 0 {
			t.Fatal("the credential outlived sign-in")
		}
	})
	t.Run("install removed", func(t *testing.T) {
		a := newACMEFix(t)
		linked := newDoorFixIn(t, a.e, "hand@example.test", "192.0.2.170", "ffffffffffffffffffffffffffffffff", "https://yard.byhand.example.com")
		acmeCredentialOf(t, linked)
		if err := a.e.store.DeleteInstall(linked.team, linked.row); err != nil {
			t.Fatal(err)
		}
		if count(t, a, linked.row) != 0 {
			t.Fatal("the credential outlived its install")
		}
	})
	t.Run("order removed", func(t *testing.T) {
		a := newACMEFix(t)
		if count(t, a, a.row) != 1 {
			t.Fatal("no credential to start with")
		}
		if err := a.e.store.DeleteOrder(a.adminID, a.order, "", a.e.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if count(t, a, a.row) != 0 {
			t.Fatal("the credential outlived its order")
		}
	})
}

// An address an order holds, or held and still keeps from reuse, is never
// a hand-linked server's, whatever its gateway address says; nor is an
// address under another domain, which gets no credential at all.
func TestACMEHandLinkedServerRefused(t *testing.T) {
	a := newACMEFix(t)
	// Another team's hand-added copy of the ordered server's address.
	copied := newDoorFixIn(t, a.e, "copy@example.test", "192.0.2.171", "abababababababababababababababab", "https://yard.acme.example.com")
	if rec := credentialCall(copied); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "acme.example.com already belongs to another server") {
		t.Fatalf("an order's address: %d %s", rec.Code, rec.Body.String())
	}
	// Released, and still kept from reuse.
	if _, err := a.e.store.db.Exec(`INSERT INTO workspace_slugs (slug, order_id, released_at, named_at) VALUES ('gone', 'cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd', ?, ?)`,
		a.e.clock.Now().Unix(), a.e.clock.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	gone := newDoorFixIn(t, a.e, "gone@example.test", "192.0.2.172", "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd", "https://yard.gone.example.com")
	if rec := credentialCall(gone); rec.Code != http.StatusConflict {
		t.Fatalf("a released order's address: %d %s", rec.Code, rec.Body.String())
	}
	var claims int
	if err := a.e.store.db.QueryRow(`SELECT count(*) FROM acme_linked_slugs`).Scan(&claims); err != nil || claims != 0 {
		t.Fatalf("refused servers claimed %d addresses (%v)", claims, err)
	}
	// Not under the workspace domain, or not a gateway address: no credential.
	for i, u := range []string{"https://yard.byhand.example.org", "https://yard.a.b.example.com", "https://byhand.example.com"} {
		f := newDoorFixIn(t, a.e, "n"+strconv.Itoa(i)+"@example.test", "192.0.2.18"+strconv.Itoa(i), strings.Repeat(strconv.Itoa(i+1), 32), u)
		rec := f.doorCall("POST", "/api/acme/credential?install="+gwNum(f.gw), f.client, f.secret, "")
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "not a workspace address under example.com") {
			t.Errorf("%s: %d %s", u, rec.Code, rec.Body.String())
		}
	}
	if a.dns.createCount() != 0 {
		t.Fatalf("refused names made %d records", a.dns.createCount())
	}
}

func TestACMELinkedSlug(t *testing.T) {
	for u, want := range map[string]string{
		"https://yard.byhand.example.com":      "byhand",
		"https://yard.byhand.example.com:443/": "byhand",
		"http://yard.byhand.example.com":       "",
		"https://yard.example.com":             "",
		"https://yard.a.b.example.com":         "",
		"https://byhand.example.com":           "",
		"https://yard.byhand.example.com.evil": "",
		"https://yard.by_hand.example.com":     "",
		"https://198.51.100.7":                 "",
	} {
		if got := acmeLinkedSlug(&Install{URL: u}, "example.com"); got != want {
			t.Errorf("%s: %q, want %q", u, got, want)
		}
	}
}

// With names off the endpoints say so.
func TestACMENamesOff(t *testing.T) {
	a := newACMEFix(t)
	a.e.srv.names.Store(nil)
	for _, rec := range []*httptest.ResponseRecorder{
		a.present(acmeName, acmeValue("v")),
		a.cleanup(acmeName, acmeValue("v")),
		a.doorCall("POST", "/api/acme/credential?install="+gwNum(a.gw), a.client, a.secret, ""),
	} {
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "workspace names are off on this console") {
			t.Errorf("names off: %d %s", rec.Code, rec.Body.String())
		}
	}
}

// Neither the password nor a value is ever in a log line, an audit line
// or an answer other than the credential's own.
func TestACMEKeepsSecretsOutOfLogsAndAnswers(t *testing.T) {
	a := newACMEFix(t)
	v1, v2, v3 := acmeValue("one"), acmeValue("two"), acmeValue("three")
	var answers []string
	keep := func(rec *httptest.ResponseRecorder) {
		b, _ := io.ReadAll(rec.Result().Body)
		answers = append(answers, string(b))
		for k, vs := range rec.Header() {
			answers = append(answers, k+": "+strings.Join(vs, ","))
		}
	}
	keep(a.present(acmeName, v1))
	keep(a.present(acmeName, v2))
	keep(a.present(acmeName, v3))
	keep(a.present("_acme-challenge.nobody.example.com.", v1))
	keep(a.call("present", a.user, a.pass+"x", acmeBody(acmeName, v1)))
	keep(a.cleanup(acmeName, v1))
	a.dns.deleteErr = &doError{op: "delete record", status: http.StatusInternalServerError}
	keep(a.cleanup(acmeName, v2))
	a.dns.deleteErr = nil
	a.e.clock.Advance(2 * acmeRecordMaxAge)
	a.e.srv.sweepACMEChallenges(context.Background())

	var audit []string
	rows, err := a.e.store.db.Query(`SELECT action || ' ' || detail FROM audit`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		rows.Scan(&s)
		audit = append(audit, s)
	}
	rows.Close()
	all := a.e.log.String() + "\n" + strings.Join(answers, "\n") + "\n" + strings.Join(audit, "\n")
	for _, secret := range []string{a.pass, v1, v2, v3} {
		if strings.Contains(all, secret) {
			t.Errorf("%q leaked:\n%s", secret, all)
		}
	}
	if !strings.Contains(strings.Join(audit, "\n"), "acme_present") || !strings.Contains(strings.Join(audit, "\n"), "acme_cleanup") {
		t.Errorf("present and cleanup are not audited:\n%s", strings.Join(audit, "\n"))
	}
	// The credential is stored as a hash only.
	var hash string
	if err := a.e.store.db.QueryRow(`SELECT secret_hash FROM acme_credentials`).Scan(&hash); err != nil || hash == a.pass || hash != hashToken(a.pass) {
		t.Fatalf("stored %q (%v)", hash, err)
	}
}

// The general record rule stays as it was; the challenge name has its own
// tight rule, for TXT records only.
func TestACMEChallengeRecordName(t *testing.T) {
	if dnsRecordName.MatchString("_acme-challenge.acme") {
		t.Fatal("the general record rule takes challenge names")
	}
	for _, n := range []string{"_acme-challenge.acme", "_acme-challenge.a2-b"} {
		if !acmeChallengeName.MatchString(n) {
			t.Errorf("%q refused", n)
		}
	}
	for _, n := range []string{"_acme-challenge", "_acme-challenge.", "_acme-challenge.a", "_acme-challenge.*", "_acme-challenge.acme.x", "_acme-challenge.Acme",
		"x._acme-challenge.acme", "_acme-challenge.acme-", "_acme-challenge.1acme", "acme", "_acme-challenge.acme\n"} {
		if acmeChallengeName.MatchString(n) {
			t.Errorf("%q taken", n)
		}
	}
	d, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"domain_record":{"id":9}}`)
	})
	ctx := context.Background()
	if _, err := c.CreateRecord(ctx, "example.com", DNSRecord{Type: "A", Name: "_acme-challenge.acme", Data: "203.0.113.7", TTL: 60}); err == nil {
		t.Fatal("an A record took a challenge name")
	}
	if len(d.reqs) != 0 {
		t.Fatal("a refused record reached DigitalOcean")
	}
	v := acmeValue("v")
	if _, err := c.CreateRecord(ctx, "example.com", DNSRecord{Type: "TXT", Name: "_acme-challenge.acme", Data: v, TTL: 60}); err != nil {
		t.Fatalf("challenge record: %v", err)
	}
	if b := d.body[0]; b["type"] != "TXT" || b["name"] != "_acme-challenge.acme" || b["data"] != v || b["ttl"] != float64(60) {
		t.Fatalf("body %v", b)
	}
}
