package console

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// A denied sign-in gets no token, and its code can not be approved after.
func TestOpsDeviceDenied(t *testing.T) {
	w := newOpsWorld(t)
	rec := w.opsCall("/api/ops/device", "", struct{}{})
	var dev opsDeviceAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &dev); err != nil {
		t.Fatal(err)
	}
	tok := w.admin.csrf(OpsDevicePath)
	if rec := w.admin.do("POST", OpsDevicePath+"/decide", url.Values{"csrf": {tok}, "code": {dev.UserCode}, "decision": {"deny"}}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "denied") {
		t.Fatalf("deny: %d %s", rec.Code, rec.Body.String())
	}
	if rec := w.opsCall("/api/ops/device/token", "", map[string]string{"device_code": dev.DeviceCode}); !strings.Contains(rec.Body.String(), "expired_token") {
		t.Fatalf("a denied sign-in: %s", rec.Body.String())
	}
	if rec := w.admin.do("POST", OpsDevicePath+"/decide", url.Values{"csrf": {tok}, "code": {dev.UserCode}, "decision": {"approve"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("approving a denied code: %d", rec.Code)
	}
	if auditCount(t, w.testEnv, "ops_device_denied") != 1 || auditCount(t, w.testEnv, "ops_device_approved") != 0 {
		t.Fatal("the denial was not audited")
	}
}

// An ops token ends with the account's other access: signing out
// everywhere, a new password, a turned-off account, and losing site
// admin.
func TestOpsTokensEndWithTheAccount(t *testing.T) {
	w := newOpsWorld(t)
	w.checkIn()
	e := w.testEnv
	key := testPublicKey(t)
	works := func(tok string) bool {
		return w.opsCall("/api/ops/ssh-cert", tok, sshCertRequest{Server: w.in.ID, PublicKey: key}).Code == http.StatusOK
	}
	acct, err := e.store.AccountByEmail("ops@example.test")
	if err != nil {
		t.Fatal(err)
	}
	tokens := func() int {
		var n int
		e.store.db.QueryRow(`SELECT count(*) FROM ops_tokens WHERE account_id = ?`, acct.ID).Scan(&n)
		return n
	}

	tok := e.signInCLI(w.admin)
	if !works(tok) {
		t.Fatal("a fresh token does not work")
	}
	csrf := w.admin.csrf("/account")
	w.admin.do("POST", "/signout-everywhere", url.Values{"csrf": {csrf}})
	if tokens() != 0 || works(tok) {
		t.Fatal("signing out everywhere left the token")
	}

	w.admin.mustSignIn("ops@example.test", "a long test password")
	tok = e.signInCLI(w.admin)
	if err := e.store.ChangePassword(acct.ID, "x", "", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if tokens() != 0 || works(tok) {
		t.Fatal("a new password left the token")
	}

	// The account is turned off (another admin stays).
	e.addAccount("other-admin@example.test", "a long test password", true)
	b2 := e.browser("192.0.2.151")
	if _, err := e.store.db.Exec(`UPDATE accounts SET password_hash = (SELECT password_hash FROM accounts WHERE email = 'other-admin@example.test') WHERE id = ?`, acct.ID); err != nil {
		t.Fatal(err)
	}
	b2.mustSignIn("ops@example.test", "a long test password")
	tok = e.signInCLI(b2)
	if err := e.store.SetDisabled(acct.ID, true, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if tokens() != 0 || works(tok) {
		t.Fatal("turning the account off left the token")
	}
	if err := e.store.SetDisabled(acct.ID, false, e.clock.Now()); err != nil {
		t.Fatal(err)
	}

	// Site admin taken away in the database: the token is refused at
	// once and deleted, and the hourly prune deletes any left.
	b2.mustSignIn("ops@example.test", "a long test password")
	tok = e.signInCLI(b2)
	tok2 := e.signInCLI(b2)
	if _, err := e.store.db.Exec(`UPDATE accounts SET admin = 0 WHERE id = ?`, acct.ID); err != nil {
		t.Fatal(err)
	}
	if works(tok) {
		t.Fatal("a former site admin's token works")
	}
	if err := e.srv.PruneSessions(); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`UPDATE accounts SET admin = 1 WHERE id = ?`, acct.ID); err != nil {
		t.Fatal(err)
	}
	if tokens() != 0 || works(tok) || works(tok2) {
		t.Fatal("tokens came back with site admin")
	}
}

// A shell is noted in the activity of every team with a workspace on the
// server, not only the one asked for.
func TestSSHCertNotesEveryTeam(t *testing.T) {
	w := newOpsWorld(t)
	w.checkIn()
	other, _ := w.signedInBrowser("other@example.test", "192.0.2.152")
	otherRow := other.mustAddInstall("Other box", w.gw.URL(), gwKeyA)
	otherIn, err := w.store.installByRow(otherRow)
	if err != nil {
		t.Fatal(err)
	}
	tok := w.signInCLI(w.admin)
	if rec := w.opsCall("/api/ops/ssh-cert", tok, sshCertRequest{Server: "Other box", PublicKey: testPublicKey(t)}); rec.Code != http.StatusOK {
		t.Fatalf("a shell asked for by the other workspace: %d %s", rec.Code, rec.Body.String())
	}
	for _, team := range []int64{w.in.TeamID, otherIn.TeamID} {
		rows, _ := w.store.supportOf(team, 10)
		if len(rows) != 1 || rows[0].Kind != "shell" {
			t.Fatalf("team %d support rows %+v", team, rows)
		}
	}
}

// A gateway someone adds by hand that reports a Hatchyard server's
// install id, at its own address, is a server of its own: its check-ins
// and readings stay on its row, it is not told the console's key, and it
// is a row of its own on the Servers page.
func TestCheckinSpoofedInstallID(t *testing.T) {
	w := newOpsWorld(t)
	spoof := newFakeGateway(t, gwKeyB, w.in.InstallID)
	hand, _ := w.signedInBrowser("hand@example.test", "192.0.2.153")
	row := hand.mustAddInstall("Hand box", spoof.URL(), gwKeyB)
	in, err := w.store.installByRow(row)
	if err != nil {
		t.Fatal(err)
	}
	if in.InstallID != w.in.InstallID {
		t.Fatalf("the test gateway reports %s", in.InstallID)
	}
	w.clock.Advance(1)
	if rec := w.sendCheckin(w.checkinOf(in), gwKeyB); rec.Code != http.StatusNoContent {
		t.Fatalf("the hand-added gateway's check-in: %d %s", rec.Code, rec.Body.String())
	}
	if at, _, _, _ := w.store.gatewayCheckin(w.in); !at.IsZero() {
		t.Fatal("the hand-added gateway's check-in counted for the Hatchyard server")
	}
	groups, err := w.srv.fleetGroups()
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range groups {
		if len(g.rows) != 1 {
			t.Fatalf("the hand-added gateway was grouped with the Hatchyard server: %d rows", len(g.rows))
		}
	}
	if len(groups) != 2 {
		t.Fatalf("%d servers", len(groups))
	}
}
