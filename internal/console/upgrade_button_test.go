package console

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// addHandInstall stores a workspace added by hand at gwURL, with an
// operator key that opens and install id idChar repeated: no gateway is
// checked.
func (f *mcpFix) addHandInstall(t *testing.T, name, gwURL, idChar string) string {
	t.Helper()
	id, err := newRowID()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := f.e.srv.sealer.Seal(id, []byte("hy_OPERATORKEYFORTESTS"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.e.store.CreateInstall(Install{ID: id, TeamID: f.team, AccountID: f.adminID, Name: name, URL: gwURL,
		InstallID: strings.Repeat(idChar, 32), SealedKey: sealed, CreatedAt: f.e.clock.Now()}); err != nil {
		t.Fatal(err)
	}
	return id
}

// oldGateway is an https gateway from before sign-in: GET /api/install
// says it runs version, GET /api/installs lists reqs, and every other
// path, the sign-in setting's included, is 404.
func oldGateway(t *testing.T, version string, reqs []gateway.InstallRequest) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/install", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"id": strings.Repeat("9", 32), "version": version})
	})
	mux.HandleFunc("GET /api/installs", func(w http.ResponseWriter, r *http.Request) {
		if reqs == nil {
			reqs = []gateway.InstallRequest{}
		}
		json.NewEncoder(w).Encode(reqs)
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// signInAnswer turns sign-in on for row and returns the page's words,
// checking that it stayed off.
func (f *mcpFix) signInAnswer(t *testing.T, row string) string {
	t.Helper()
	rec := f.signIn(f.admin, row, "on")
	body := html.UnescapeString(rec.Body.String())
	if rec.Code != http.StatusBadGateway || !strings.Contains(body, "Sign-in stays off.") {
		t.Fatalf("turn on: %d %s", rec.Code, body)
	}
	if optedIn(t, f.e, row) {
		t.Fatal("sign-in was left on")
	}
	return body
}

// A saved address where something answers every path with 404, as a web
// server at a domain the server has left: the console says it cannot
// reach the gateway there and how to save the new address, not that the
// gateway is too old.
func TestSignInOldAddressNotTooOld(t *testing.T) {
	f := newMCPFix(t)
	proxy := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(proxy.Close)
	row := f.addHandInstall(t, "Moved", proxy.URL, "1")
	body := f.signInAnswer(t, row)
	// The test server's address is an IP, which is never shown.
	want := "The console cannot reach this workspace's gateway at its saved address."
	if !strings.Contains(body, want) || strings.Contains(body, proxy.URL) || !strings.Contains(body, `"Moved to a new address"`) || strings.Contains(body, "too old") {
		t.Fatalf("answer for a 404-everywhere address:\n%s", body)
	}
	if f.e.audited(t, "gateway_signin_failed") != 1 {
		t.Fatal("the failure was not audited")
	}
}

// A real gateway older than sign-in: the console says which release it
// runs. Too old for the button, it gives the steps on the server; new
// enough, it points at Upgrade server; with an upgrade open, it says so.
func TestSignInOldGatewaySaysVersion(t *testing.T) {
	f := newMCPFix(t)
	f.e.srv.provision = &ProvisionConfig{Version: "v1.2.3"}

	old := oldGateway(t, "v0.3.12", nil)
	body := f.signInAnswer(t, f.addHandInstall(t, "Old", old.URL, "2"))
	if !strings.Contains(body, "This workspace's gateway runs Hatchyard v0.3.12, which is too old for sign-in.") ||
		!strings.Contains(body, "sudo hatchyard upgrade") || strings.Contains(body, "Upgrade server under") {
		t.Fatalf("answer for v0.3.12:\n%s", body)
	}

	can := oldGateway(t, "v0.3.14", nil)
	body = f.signInAnswer(t, f.addHandInstall(t, "Can upgrade", can.URL, "3"))
	if !strings.Contains(body, "runs Hatchyard v0.3.14, which is too old for sign-in. Upgrade it to v1.2.3 with Upgrade server under Hatchyard version on this page") ||
		strings.Contains(body, "sudo") {
		t.Fatalf("answer for v0.3.14:\n%s", body)
	}

	busy := oldGateway(t, "v0.3.14", []gateway.InstallRequest{{ID: "r1", Kind: "upgrade", Version: "v1.2.3", State: "running"}})
	body = f.signInAnswer(t, f.addHandInstall(t, "Upgrading", busy.URL, "4"))
	if !strings.Contains(body, "Its upgrade to v1.2.3 is in progress") {
		t.Fatalf("answer while upgrading:\n%s", body)
	}

	// No pin (a console that is not a release build): the steps on the
	// server, never a button.
	f.e.srv.provision = nil
	body = f.signInAnswer(t, f.addHandInstall(t, "No pin", can.URL, "5"))
	if !strings.Contains(body, "runs Hatchyard v0.3.14, which is too old for sign-in") || !strings.Contains(body, "sudo hatchyard upgrade") {
		t.Fatalf("answer without a pin:\n%s", body)
	}
}

// upgradeEnv is a console pinning v1.2.3 with a team admin, a developer
// and a workspace the admin added by hand on the fake gateway.
type upgradeEnv struct {
	*orderEnv
	admin, dev *browser
	row        string
}

func newUpgradeEnv(t *testing.T) *upgradeEnv {
	e := newOrderEnv(t)
	admin, _ := e.signedInBrowser("owner@example.test", "192.0.2.73")
	dev, _ := joinTeam(t, admin, "dev@example.test", "developer", "", "192.0.2.74")
	row := admin.mustAddInstall("Own box", e.gw.URL(), gwKeyA)
	return &upgradeEnv{orderEnv: e, admin: admin, dev: dev, row: row}
}

func (u *upgradeEnv) settings(b *browser) string {
	return html.UnescapeString(b.do("GET", "/installs/"+u.row+"/edit", nil).Body.String())
}

func (u *upgradeEnv) press(b *browser, row string) *httptest.ResponseRecorder {
	return b.do("POST", "/installs/"+row+"/upgrade", url.Values{"csrf": {b.csrf("/account")}})
}

const upgradeButton = `action="/installs/%s/upgrade"`

func hasButton(page, row string) bool {
	return strings.Contains(page, strings.Replace(upgradeButton, "%s", row, 1))
}

// The button shows for a team admin on a hand-added workspace whose
// gateway can take an upgrade and is below the pin; the steps on the
// server for one too old or a local build; nothing on the pin or when the
// gateway does not answer; progress while an upgrade is open.
func TestUpgradeButtonShown(t *testing.T) {
	u := newUpgradeEnv(t)
	u.gw.setUpgradeInfo("v0.3.14", "")
	page := u.settings(u.admin)
	if !hasButton(page, u.row) || !strings.Contains(page, "Hatchyard version") || !strings.Contains(page, "v0.3.14") || !strings.Contains(page, "v1.2.3") ||
		!strings.Contains(page, "If the upgrade fails, the server puts the old version back by itself.") {
		t.Fatalf("admin's settings for v0.3.14:\n%s", page)
	}
	// A developer sees neither the button nor the part.
	if page := u.settings(u.dev); hasButton(page, u.row) || strings.Contains(page, "Hatchyard version") {
		t.Fatal("a developer was offered the upgrade")
	}
	for v, want := range map[string]string{
		"v0.3.13": "This server runs Hatchyard v0.3.13. The console can upgrade servers from v0.3.14 on; to upgrade this one, install the new release on the server and run sudo hatchyard upgrade there.",
		"dev":     "This server runs a local build of Hatchyard, which the console cannot upgrade.",
	} {
		u.gw.setUpgradeInfo(v, "")
		if page := u.settings(u.admin); hasButton(page, u.row) || !strings.Contains(page, want) {
			t.Fatalf("settings for %s:\n%s", v, page)
		}
	}
	for _, v := range []string{"v1.2.3", "v1.3.0"} {
		u.gw.setUpgradeInfo(v, "")
		if page := u.settings(u.admin); hasButton(page, u.row) || strings.Contains(page, "Hatchyard version") {
			t.Fatalf("settings for %s offer an upgrade", v)
		}
	}
	// Held: the gateway refuses upgrades, so none is offered.
	u.gw.setUpgradeInfo("v0.3.14", "unpaid")
	if page := u.settings(u.admin); hasButton(page, u.row) {
		t.Fatal("a held workspace was offered the upgrade")
	}
	// Not answering: nothing to say.
	u.gw.setUpgradeInfo("v0.3.14", "")
	u.gw.mu.Lock()
	u.gw.down = http.StatusBadGateway
	u.gw.mu.Unlock()
	if page := u.settings(u.admin); hasButton(page, u.row) || strings.Contains(page, "Hatchyard version") {
		t.Fatal("a gateway that does not answer was offered the upgrade")
	}
	u.gw.mu.Lock()
	u.gw.down = 0
	u.gw.requests = append(u.gw.requests, gateway.InstallRequest{ID: "r1", Kind: "upgrade", Version: "v1.2.3", State: "pending", RequestedBy: "ops"})
	u.gw.mu.Unlock()
	if page := u.settings(u.admin); hasButton(page, u.row) || !strings.Contains(page, "Upgrade to v1.2.3 in progress.") {
		t.Fatalf("settings with an upgrade open:\n%s", page)
	}
}

// Pressing it queues one upgrade to the pin, audited, and the page then
// shows it in progress. A second press while it is open is refused.
func TestUpgradeButtonQueues(t *testing.T) {
	u := newUpgradeEnv(t)
	u.gw.setUpgradeInfo("v0.3.14", "")
	rec := u.press(u.admin, u.row)
	body := html.UnescapeString(rec.Body.String())
	if rec.Code != http.StatusOK || !strings.Contains(body, "Upgrade to v1.2.3 started. The server restarts Hatchyard to upgrade, which takes a few minutes") ||
		!strings.Contains(body, "Upgrade to v1.2.3 in progress.") || hasButton(body, u.row) {
		t.Fatalf("press: %d %s", rec.Code, body)
	}
	q := upgradeRequestsSent(u.gw)
	if len(q) != 1 || q[0].Version != upgradePinTest || q[0].Action != gateway.UpgradeAction || q[0].RequestedBy != upgradeButtonBy {
		t.Fatalf("upgrade requests: %+v", q)
	}
	if u.audited(t, "server_upgrade_requested") != 1 {
		t.Fatal("the upgrade was not audited")
	}
	// The gateway refuses a second open upgrade.
	u.gw.mu.Lock()
	u.gw.refuse, u.gw.refuseMsg = http.StatusConflict, "an upgrade of Hatchyard on this server is already waiting or running"
	u.gw.mu.Unlock()
	rec = u.press(u.admin, u.row)
	if body := html.UnescapeString(rec.Body.String()); rec.Code != http.StatusConflict || !strings.Contains(body, "An upgrade of Hatchyard on this server is already waiting or running.") {
		t.Fatalf("second press: %d %s", rec.Code, body)
	}
	// Any other refusal: plain words, not the gateway's.
	u.gw.mu.Lock()
	u.gw.refuse, u.gw.refuseMsg = http.StatusBadRequest, "v1.2.3 is older than v9.9.9"
	u.gw.mu.Unlock()
	rec = u.press(u.admin, u.row)
	if body := html.UnescapeString(rec.Body.String()); rec.Code != http.StatusBadGateway || !strings.Contains(body, "The server did not take the upgrade to v1.2.3. Nothing was changed.") ||
		strings.Contains(body, "v9.9.9") {
		t.Fatalf("refused press: %d %s", rec.Code, body)
	}
	if n := len(upgradeRequestsSent(u.gw)); n != 1 || u.audited(t, "server_upgrade_requested") != 1 {
		t.Fatalf("%d requests after refusals, want 1", n)
	}
}

// Only a team admin may press it, with the form's token; a gateway too
// old, or already on the pin, is not sent one.
func TestUpgradeButtonRefusals(t *testing.T) {
	u := newUpgradeEnv(t)
	u.gw.setUpgradeInfo("v0.3.14", "")
	if rec := u.press(u.dev, u.row); rec.Code != http.StatusForbidden {
		t.Fatalf("a developer pressed it: %d", rec.Code)
	}
	if rec := u.admin.do("POST", "/installs/"+u.row+"/upgrade", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("no csrf: %d", rec.Code)
	}
	u.gw.setUpgradeInfo("v0.3.13", "")
	if rec := u.press(u.admin, u.row); rec.Code != http.StatusConflict || !strings.Contains(html.UnescapeString(rec.Body.String()), "sudo hatchyard upgrade") {
		t.Fatalf("too old: %d %s", rec.Code, rec.Body.String())
	}
	u.gw.setUpgradeInfo(upgradePinTest, "")
	if rec := u.press(u.admin, u.row); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "This server already runs Hatchyard v1.2.3.") {
		t.Fatalf("on the pin: %d %s", rec.Code, rec.Body.String())
	}
	if q := upgradeRequestsSent(u.gw); len(q) != 0 {
		t.Fatalf("refused presses sent %+v", q)
	}
}

// A server Hatchyard ordered keeps itself up to date: no button, and a
// press is refused.
func TestUpgradeButtonNotForOrdered(t *testing.T) {
	e := newOrderEnv(t)
	owner, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.71")
	id := owner.mustOrder("Ordered server")
	if rec := e.register(e.do.tokenOf(t, 0), e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	row := e.order(acct, id).InstallRow
	e.gw.setUpgradeInfo("v0.3.14", "")
	page := html.UnescapeString(owner.do("GET", "/installs/"+row+"/edit", nil).Body.String())
	if hasButton(page, row) || strings.Contains(page, "Hatchyard version") {
		t.Fatal("an ordered server was offered the button")
	}
	rec := owner.do("POST", "/installs/"+row+"/upgrade", url.Values{"csrf": {owner.csrf("/account")}})
	if body := html.UnescapeString(rec.Body.String()); rec.Code != http.StatusConflict || !strings.Contains(body, "Hatchyard runs this server and keeps it up to date itself.") {
		t.Fatalf("ordered press: %d %s", rec.Code, body)
	}
	if q := upgradeRequestsSent(e.gw); len(q) != 0 {
		t.Fatalf("an ordered server was sent %+v by the button", q)
	}
}

// A saved address is named in messages unless it is made from the
// server's IP.
func TestSavedAddressHidesIPs(t *testing.T) {
	for in, want := range map[string]string{
		"https://yard.example.com":         ", https://yard.example.com",
		"https://yard.192.0.2.10.sslip.io": "",
		"https://192.0.2.10":               "",
		"":                                 "",
	} {
		if got := savedAddress(in); got != want {
			t.Errorf("savedAddress(%q) = %q, want %q", in, got, want)
		}
	}
}
