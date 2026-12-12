package console

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// opsWorld is a console with one server it created (ready, at 127.0.0.1)
// and a site admin signed in.
type opsWorld struct {
	*orderEnv
	admin *browser
	in    Install
}

func newOpsWorld(t *testing.T) *opsWorld {
	t.Helper()
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.150")
	id := b.mustOrder("Fleet one")
	if rec := e.register(e.do.tokenOf(t, 0), e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	o := e.order(acct, id)
	in, err := e.store.installByRow(o.InstallRow)
	if err != nil {
		t.Fatal(err)
	}
	return &opsWorld{orderEnv: e, admin: b, in: in}
}

// checkIn sends the server's check-in and returns the answer.
func (w *opsWorld) checkIn() *httptest.ResponseRecorder {
	w.t.Helper()
	w.clock.Advance(time.Second)
	return w.sendCheckin(w.checkinOf(w.in), gwKeyA)
}

// opsCall posts body to an ops API route with token.
func (e *testEnv) opsCall(path, token string, body any) *httptest.ResponseRecorder {
	e.t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", testPublicURL+path, bytes.NewReader(raw))
	req.RemoteAddr = "198.51.100.20:50000"
	req.Header.Set("User-Agent", "hatchyard-ops-test/1")
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

// signInCLI runs the device sign-in with b allowing it, and returns the
// ops token.
func (e *testEnv) signInCLI(b *browser) string {
	e.t.Helper()
	rec := e.opsCall("/api/ops/device", "", struct{}{})
	var dev opsDeviceAnswer
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &dev) != nil {
		e.t.Fatalf("device: %d %s", rec.Code, rec.Body.String())
	}
	if dev.VerifyURL != testPublicURL+OpsDevicePath || len(dev.UserCode) != 9 {
		e.t.Fatalf("device answer %+v", dev)
	}
	if rec := e.opsCall("/api/ops/device/token", "", map[string]string{"device_code": dev.DeviceCode}); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "authorization_pending") {
		e.t.Fatalf("token before it is allowed: %d %s", rec.Code, rec.Body.String())
	}
	// Step one, the code, allows nothing: it shows where the sign-in was
	// started.
	tok := b.csrf(OpsDevicePath)
	rec = b.do("POST", OpsDevicePath, url.Values{"csrf": {tok}, "code": {strings.ToLower(strings.ReplaceAll(dev.UserCode, "-", ""))}})
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "started from <strong>198.51.100.20</strong>") ||
		!strings.Contains(body, "hatchyard-ops-test/1") || !strings.Contains(body, "Approve only if you started it yourself") {
		e.t.Fatalf("confirm: %d %s", rec.Code, body)
	}
	if rec := e.opsCall("/api/ops/device/token", "", map[string]string{"device_code": dev.DeviceCode}); !strings.Contains(rec.Body.String(), "authorization_pending") {
		e.t.Fatal("entering the code allowed the sign-in")
	}
	if rec := b.do("POST", OpsDevicePath+"/decide", url.Values{"csrf": {tok}, "code": {dev.UserCode}, "decision": {"approve"}}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "is signed in") {
		e.t.Fatalf("approve: %d %s", rec.Code, rec.Body.String())
	}
	var detail string
	e.store.db.QueryRow(`SELECT detail FROM audit WHERE action = 'ops_device_approved' ORDER BY id DESC`).Scan(&detail)
	if !strings.Contains(detail, "198.51.100.20") {
		e.t.Fatalf("approval audited as %q", detail)
	}
	rec = e.opsCall("/api/ops/device/token", "", map[string]string{"device_code": dev.DeviceCode})
	var got struct{ Token string }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || !strings.HasPrefix(got.Token, opsTokenPrefix) {
		e.t.Fatalf("token: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.opsCall("/api/ops/device/token", "", map[string]string{"device_code": dev.DeviceCode}); !strings.Contains(rec.Body.String(), "expired_token") {
		e.t.Fatal("a device code gave a second token")
	}
	if strings.Contains(dbSnapshot(e.t, e.store.db), got.Token) {
		e.t.Fatal("the ops token itself is stored")
	}
	return got.Token
}

func testPublicKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	k, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k)))
}

// A server the console created is told the console's key and its own
// principal in the answer to its check-in; a server added by hand is
// told nothing (204, TestCheckinRecorded).
func TestCheckinAnswerCarriesTheKey(t *testing.T) {
	w := newOpsWorld(t)
	rec := w.checkIn()
	var ans gateway.CheckinAnswer
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &ans) != nil {
		t.Fatalf("check-in: %d %s", rec.Code, rec.Body.String())
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(ans.SSHCA))
	if err != nil || pub.Type() != ssh.KeyAlgoED25519 || ans.SSHPrincipal != "hatchyard-"+w.in.InstallID {
		t.Fatalf("answer %+v %v", ans, err)
	}
	// The key is made once and kept, sealed.
	again := w.checkIn()
	if again.Body.String() != rec.Body.String() || auditCount(t, w.testEnv, "ssh_ca_created") != 1 {
		t.Fatal("the key changed between check-ins")
	}
	var sealed []byte
	if err := w.store.db.QueryRow(`SELECT sealed FROM ssh_ca`).Scan(&sealed); err != nil || bytes.Contains(sealed, []byte(ans.SSHCA)) {
		t.Fatalf("the stored key: %v", err)
	}
}

// A signed-in command line gets a certificate for one server, good for
// 15 minutes, for that server's principal only, signed by the key the
// server trusts; it is audited, and the team sees it in its activity.
func TestSSHCertIssued(t *testing.T) {
	w := newOpsWorld(t)
	var ans gateway.CheckinAnswer
	json.Unmarshal(w.checkIn().Body.Bytes(), &ans)
	token := w.signInCLI(w.admin)
	rec := w.opsCall("/api/ops/ssh-cert", token, sshCertRequest{Server: "fleet one", PublicKey: testPublicKey(t)})
	var got sshCertAnswer
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
		t.Fatalf("cert: %d %s", rec.Code, rec.Body.String())
	}
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(got.Certificate))
	if err != nil {
		t.Fatal(err)
	}
	cert, ok := k.(*ssh.Certificate)
	if !ok {
		t.Fatal("not a certificate")
	}
	ca, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(ans.SSHCA))
	now := w.clock.Now()
	if !bytes.Equal(cert.SignatureKey.Marshal(), ca.Marshal()) || cert.CertType != ssh.UserCert ||
		len(cert.ValidPrincipals) != 1 || cert.ValidPrincipals[0] != ans.SSHPrincipal ||
		time.Unix(int64(cert.ValidBefore), 0).Sub(now) != sshCertLife || now.Sub(time.Unix(int64(cert.ValidAfter), 0)) != sshCertSkew ||
		strings.Contains(cert.KeyId, "@") || !strings.Contains(cert.KeyId, "account ") || !strings.Contains(cert.KeyId, w.in.ID) {
		t.Fatalf("certificate %+v", cert)
	}
	if _, fwd := cert.Permissions.Extensions["permit-port-forwarding"]; fwd || len(cert.Permissions.CriticalOptions) != 1 || cert.Permissions.CriticalOptions["source-address"] != "198.51.100.20" {
		t.Fatal("the certificate allows more than a terminal")
	}
	checker := ssh.CertChecker{IsUserAuthority: func(auth ssh.PublicKey) bool { return bytes.Equal(auth.Marshal(), ca.Marshal()) }, Clock: func() time.Time { return now }, SupportedCriticalOptions: []string{"source-address"}}
	if err := checker.CheckCert(ans.SSHPrincipal, cert); err != nil {
		t.Fatalf("the server would refuse it: %v", err)
	}
	if err := checker.CheckCert("hatchyard-"+strings.Repeat("9", 32), cert); err == nil {
		t.Fatal("another server would take it")
	}
	if got.Address != "127.0.0.1" || got.User != "root" || got.HostAlias != "hatchyard-"+w.in.ID || got.Name != "Fleet one" {
		t.Fatalf("answer %+v", got)
	}
	if auditCount(t, w.testEnv, "ssh_cert_issued") != 1 {
		t.Fatal("not audited")
	}
	rows, _ := w.store.supportOf(w.in.TeamID, 10)
	if len(rows) != 1 || rows[0].Kind != "shell" {
		t.Fatalf("support rows %+v", rows)
	}
}

// Certificates are refused without a live token of an enabled site
// admin, for a server added by hand or one not checked in lately, for a
// key that is not ed25519, and past 20 an hour.
func TestSSHCertRefusals(t *testing.T) {
	w := newOpsWorld(t)
	w.checkIn()
	token := w.signInCLI(w.admin)
	key := testPublicKey(t)
	ask := func(tok, server, k string) int {
		return w.opsCall("/api/ops/ssh-cert", tok, sshCertRequest{Server: server, PublicKey: k}).Code
	}
	if c := ask("", w.in.ID, key); c != http.StatusUnauthorized {
		t.Errorf("no token: %d", c)
	}
	if c := ask(opsTokenPrefix+strings.Repeat("a", 43), w.in.ID, key); c != http.StatusUnauthorized {
		t.Errorf("an unknown token: %d", c)
	}
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	rsaPub, _ := ssh.NewPublicKey(&rsaKey.PublicKey)
	if c := ask(token, w.in.ID, string(ssh.MarshalAuthorizedKey(rsaPub))); c != http.StatusBadRequest {
		t.Errorf("an RSA key: %d", c)
	}
	if c := ask(token, "no such box", key); c != http.StatusNotFound {
		t.Errorf("an unknown server: %d", c)
	}
	// A server someone added by hand.
	g := newFakeGateway(t, gwKeyB, strings.Repeat("d", 32))
	hand := w.admin.mustAddInstall("Hand box", g.URL(), gwKeyB)
	if c := ask(token, hand, key); c != http.StatusForbidden {
		t.Errorf("a hand-added server: %d", c)
	}
	w.clock.Advance(16 * time.Minute)
	if c := ask(token, w.in.ID, key); c != http.StatusConflict {
		t.Errorf("a server not checked in lately: %d", c)
	}
	w.checkIn()
	for i := range sshCertsPerHour {
		if c := ask(token, w.in.ID, key); c != http.StatusOK {
			t.Fatalf("cert %d: %d", i, c)
		}
	}
	if c := ask(token, w.in.ID, key); c != http.StatusTooManyRequests {
		t.Errorf("past the hourly cap: %d", c)
	}
	// An account that is no longer a site admin: its token stops working.
	if _, err := w.store.db.Exec(`UPDATE accounts SET admin = 0 WHERE email = 'ops@example.test'`); err != nil {
		t.Fatal(err)
	}
	if c := ask(token, w.in.ID, key); c != http.StatusUnauthorized {
		t.Errorf("a former admin: %d", c)
	}
	// The token ends after 8 hours.
	w.clock.Advance(opsTokenLife)
	if _, err := w.store.db.Exec(`UPDATE accounts SET admin = 1 WHERE email = 'ops@example.test'`); err != nil {
		t.Fatal(err)
	}
	if c := ask(token, w.in.ID, key); c != http.StatusUnauthorized {
		t.Errorf("an expired token: %d", c)
	}
}

// Only a site admin may allow a command line's sign-in; a wrong code
// allows nothing.
func TestOpsDeviceOnlySiteAdmins(t *testing.T) {
	e := newInstallEnv(t)
	cust, _ := e.signedInBrowser("cust@example.test", "192.0.2.191")
	if rec := cust.do("GET", OpsDevicePath, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("a customer opens the page: %d", rec.Code)
	}
	tok := cust.csrf("/account")
	if rec := cust.do("POST", OpsDevicePath, url.Values{"csrf": {tok}, "code": {"ABCD-EFGH"}}); rec.Code != http.StatusNotFound {
		t.Fatalf("a customer posts a code: %d", rec.Code)
	}
	admin, _ := e.signedInSiteAdmin("ops@example.test", "192.0.2.150")
	tok = admin.csrf(OpsDevicePath)
	if rec := admin.do("POST", OpsDevicePath, url.Values{"csrf": {tok}, "code": {"ABCD-EFGH"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("a wrong code: %d", rec.Code)
	}
	if auditCount(t, e, "ops_device_approved") != 0 {
		t.Fatal("a wrong code was allowed")
	}
}
