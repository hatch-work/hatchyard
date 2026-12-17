package console

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"html"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"rsc.io/qr"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// netTeam is an app team whose fake gateway has its private network on,
// with a connector, the admin's VPN device and the developer's.
func netTeam(t *testing.T) *appTeam {
	t.Helper()
	f := newAppTeam(t)
	f.g.setNet(client.Network{Enabled: true,
		Connectors: []client.Device{{ID: "conn-a", Name: "Head office", Kind: client.DeviceConnector, Connected: true, Transport: client.TransportFast,
			LastSeen: f.e.clock.Now().Add(-4 * time.Minute), Version: "v1.4.0", LANAddress: "192.0.2.20"}},
		People: []client.Device{
			{ID: "vpn-boss", Name: "Boss laptop", Kind: client.DevicePerson, Member: subjectOf(f.adminID), Connected: true, Transport: client.TransportFallback},
			{ID: "vpn-dev", Name: "Dev phone", Kind: client.DevicePerson, Member: subjectOf(f.devID)},
		},
		OfficeTargets: []client.OfficeTarget{{Connector: "conn-a", Target: "192.0.2.30:5432", Name: "Orders database"}},
	})
	return f
}

// netPath is the workspace's Private network page.
func (f *appTeam) netPath() string { return "/installs/" + f.adminIn + "/network" }

// netPost posts form to the network page's path+sub as b, with b's CSRF
// token from page, and a create form's one-time value from page when form
// has none.
func netPost(b *browser, page, sub string, form url.Values) (int, string) {
	b.e.t.Helper()
	form.Set("csrf", b.csrf(page))
	if !form.Has("once") && (strings.HasSuffix(sub, "/connectors") || strings.HasSuffix(sub, "/vpn")) {
		form.Set("once", onceFor(b.do("GET", page, nil).Body.String(), sub[strings.LastIndex(sub, "/"):]))
	}
	rec := b.do("POST", sub, form)
	return rec.Code, rec.Body.String()
}

// onceOf is the first create form's one-time value on page.
func onceOf(page string) string {
	m := regexp.MustCompile(`name="once" value="([^"]+)"`).FindStringSubmatch(page)
	if m == nil {
		return ""
	}
	return m[1]
}

// onceFor is the one-time value of the create form on page whose action
// ends in suffix ("/vpn" or "/connectors").
func onceFor(page, suffix string) string {
	m := regexp.MustCompile(`action="[^"]*` + regexp.QuoteMeta(suffix) + `"[^>]*>\s*<input[^>]*>\s*<input type="hidden" name="once" value="([^"]+)"`).FindStringSubmatch(page)
	if m == nil {
		return ""
	}
	return m[1]
}

// netFlat is text with each run of spaces as one.
func netFlat(text string) string { return strings.Join(strings.Fields(text), " ") }

// changesOnly are the calls that change something.
func changesOnly(calls []string) []string {
	return slices.DeleteFunc(slices.Clone(calls), func(c string) bool { return strings.HasPrefix(c, "GET ") })
}

// auditText is every audit line, as "action detail".
func auditText(t *testing.T, e *testEnv) string {
	t.Helper()
	rows, err := e.store.db.Query(`SELECT action || ' ' || detail FROM audit`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var l string
		rows.Scan(&l)
		b.WriteString(l + "\n")
	}
	return b.String()
}

// turnOn turns the network on as the admin, from the Team page.
func turnOn(t *testing.T, f *appTeam) {
	t.Helper()
	code, body := netPost(f.admin, "/team", "/installs/"+f.adminIn+"/network/switch", url.Values{"enabled": {"on"}})
	if code != http.StatusOK || !strings.Contains(body, "Private network is on for Boss box") {
		t.Fatalf("turn on: %d %s", code, body)
	}
}

// Off by default, as the gateway: no tab, page, badge, choice or
// indicator anywhere, and the sidebar and header make no gateway call.
func TestNetworkDenyByDefault(t *testing.T) {
	f := newAppTeam(t)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(appID, func(a *gateway.App) { a.AllowMode, a.AllowFrom = client.AllowTunnel, []gateway.AllowEntry{} })
	other, otherPath := controlApp(t, f, "uptime-kuma", "wiki", "running")
	f.g.changeApp(other, func(a *gateway.App) { a.AllowMode, a.AllowFrom = gateway.AllowAnyone, []gateway.AllowEntry{} })

	for _, b := range []*browser{f.admin, f.dev, f.con} {
		for _, p := range []string{"/installs/" + f.adminIn, "/installs/" + f.adminIn + "/apps", otherPath, "/credentials"} {
			body := b.do("GET", p, nil).Body.String()
			if strings.Contains(body, "/network\"") || strings.Contains(body, "Private network</a>") || strings.Contains(body, "data-vpn") {
				t.Errorf("%s shows the network while it is off", p)
			}
			if strings.Contains(body, netReachChoice) {
				t.Errorf("%s offers %s while the network is off", p, netReachChoice)
			}
		}
	}
	if list := f.admin.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String(); strings.Contains(list, `pill-plain">`+netPrivateBadge+`</span>`) {
		t.Error("the Apps list shows the Private badge while the network is off")
	}
	_ = path
	rec := f.dev.do("GET", f.netPath(), nil)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "The private network is off") {
		t.Fatalf("the page while off: %d", rec.Code)
	}
	// Pages other than the Team card and the tab itself never ask.
	before := len(f.g.netCalls())
	f.dev.do("GET", "/installs/"+f.adminIn, nil)
	f.dev.do("GET", "/installs/"+f.adminIn+"/apps", nil)
	f.dev.do("GET", otherPath, nil)
	if n := len(f.g.netCalls()); n != before {
		t.Errorf("pages called the network routes %d times while it is off", n-before)
	}
	// A change while off is refused and sends nothing.
	if code, _ := netPost(f.admin, "/installs/"+f.adminIn+"/keys", f.netPath()+"/vpn", url.Values{"name": {"Laptop"}}); code != http.StatusConflict {
		t.Errorf("a VPN setup while off: %d", code)
	}
	if ch := changesOnly(f.g.netCalls()); len(ch) != 0 {
		t.Errorf("changes sent while off: %v", ch)
	}
	// The indicator's endpoint says off, with nothing else.
	if body := f.dev.do("GET", f.netPath()+"/me", nil).Body.String(); strings.TrimSpace(body) != `{"on":false,"devices":0,"connected":false}` {
		t.Errorf("me while off: %s", body)
	}
}

// The Team page's switch: team admins only, with a recent sign-in and a
// CSRF token; on, the tab shows in the sidebar.
func TestNetworkSwitchRolesAndStepUp(t *testing.T) {
	f := newAppTeam(t)
	team := f.admin.do("GET", "/team", nil).Body.String()
	card := between(team, `id="h-team-network"`, "</section>")
	if !strings.Contains(card, "Boss box") || !strings.Contains(card, "Turn on") || !strings.Contains(card, ">Off<") {
		t.Fatalf("the card: %s", card)
	}
	if dev := f.dev.do("GET", "/team", nil).Body.String(); strings.Contains(dev, "h-team-network") {
		t.Error("a developer sees the switch")
	}
	switchPath := "/installs/" + f.adminIn + "/network/switch"
	for name, b := range map[string]*browser{"developer": f.dev, "contributor": f.con} {
		if code, _ := netPost(b, "/installs/"+f.adminIn+"/keys", switchPath, url.Values{"enabled": {"on"}}); code != http.StatusForbidden {
			t.Errorf("%s turned it on: %d", name, code)
		}
	}
	// No CSRF token: refused before anything runs.
	if rec := f.admin.do("POST", switchPath, url.Values{"enabled": {"on"}}); rec.Code == http.StatusOK {
		t.Errorf("no csrf: %d", rec.Code)
	}
	// A sign-in older than the step-up window.
	f.e.clock.Advance(SecretStepUpWindow + time.Minute)
	stale := f.admin.do("GET", "/team", nil).Body.String()
	if !strings.Contains(html.UnescapeString(between(stale, `id="h-team-network"`, "</section>")), stepUpWords[stepUpNetwork].Text) {
		t.Errorf("the card does not ask to confirm: %s", between(stale, `id="h-team-network"`, "</section>"))
	}
	if code, body := netPost(f.admin, "/team", switchPath, url.Values{"enabled": {"on"}}); code != http.StatusForbidden || !strings.Contains(html.UnescapeString(body), stepUpWords[stepUpNetwork].Text) {
		t.Errorf("stale session: %d", code)
	}
	if ch := changesOnly(f.g.netCalls()); len(ch) != 0 {
		t.Fatalf("refused switches reached the server: %v", ch)
	}
	confirm := stepUpHrefFor("/team", stepUpNetwork)
	if rec := f.admin.do("POST", stepUpPath, url.Values{"csrf": {f.admin.csrf(confirm)}, "password": {"a long test password"}, "next": {"/team"}, "for": {string(stepUpNetwork)}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("confirm: %d", rec.Code)
	}
	turnOn(t, f)
	if ch := changesOnly(f.g.netCalls()); len(ch) != 1 || ch[0] != `PUT /api/network {"enabled":true}` {
		t.Fatalf("calls: %v", ch)
	}
	if !strings.Contains(auditText(t, f.e), "network_switched stack "+gwInstallID+" on") {
		t.Error("not audited")
	}
	for _, b := range []*browser{f.admin, f.dev, f.con} {
		if body := b.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String(); !strings.Contains(body, `href="/installs/`+f.adminIn+`/network"`) {
			t.Error("no tab once on")
		}
	}
	// Off again: the tab goes, nothing is removed.
	code, body := netPost(f.admin, "/team", switchPath, url.Values{"enabled": {"off"}})
	if code != http.StatusOK || !strings.Contains(body, "none was removed") {
		t.Fatalf("off: %d", code)
	}
	if body := f.dev.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String(); strings.Contains(body, "/network\"") {
		t.Error("the tab stays once off")
	}
}

// Every member sees the connectors and their own VPN devices; admins see
// everyone's, with who has them, and the forms to manage connectors.
func TestNetworkPageByRole(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	admin := f.admin.do("GET", f.netPath(), nil)
	if admin.Code != http.StatusOK {
		t.Fatalf("admin: %d", admin.Code)
	}
	text := netFlat(visibleText(admin.Body.String()))
	for _, want := range []string{"Connectors", "Head office", "Connected (fast path)", "last seen 4 minutes ago", "v1.4.0", "192.0.2.20",
		"People's VPN", "Boss laptop", "Dev phone", "dev@example.test", "Connected (fallback)", "Not connected", "never connected",
		"Office systems your apps can reach", "192.0.2.30:5432", "Add connector", "Get my VPN setup"} {
		if !strings.Contains(text, want) {
			t.Errorf("the admin's page lacks %q", want)
		}
	}
	if !strings.Contains(admin.Body.String(), `value="Orders database"`) {
		t.Error("an admin cannot name office systems")
	}
	dev := f.dev.do("GET", f.netPath(), nil).Body.String()
	dtext := netFlat(visibleText(dev))
	if !strings.Contains(dtext, "Dev phone") || strings.Contains(dtext, "Boss laptop") || strings.Contains(dtext, "Someone") {
		t.Errorf("a developer sees others' devices: %s", dtext)
	}
	if strings.Contains(dev, "Add connector") || strings.Contains(dev, "?remove=") || strings.Contains(dev, `name="target"`) || !strings.Contains(dtext, "Orders database") {
		t.Error("a developer gets admin forms, or not the office systems")
	}
	con := f.con.do("GET", f.netPath(), nil).Body.String()
	if ctext := visibleText(con); strings.Contains(ctext, "Dev phone") || !strings.Contains(ctext, "You have no VPN setup yet.") || !strings.Contains(ctext, "Get my VPN setup") {
		t.Errorf("the contributor's page: %s", ctext)
	}
	// The page is in the layout, its tab current.
	for name, body := range map[string]string{"admin": admin.Body.String(), "developer": dev, "contributor": con} {
		if !strings.Contains(body, `<aside class="sidebar"`) || !strings.Contains(body, `<header class="topbar">`) ||
			!strings.Contains(body, `href="/installs/`+f.adminIn+`/network" aria-current="page"`) || !strings.Contains(body, "<h1>Private network</h1>") {
			t.Errorf("%s: the page is not in the layout", name)
		}
	}
}

// Add connector: team admins only; the join code and the docker run line
// are shown once, with copy buttons, and never logged or audited.
func TestNetworkConnectorJoinShownOnce(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	for name, b := range map[string]*browser{"developer": f.dev, "contributor": f.con} {
		if code, _ := netPost(b, f.netPath(), f.netPath()+"/connectors", url.Values{"name": {"Branch"}}); code != http.StatusForbidden {
			t.Errorf("%s added a connector: %d", name, code)
		}
	}
	if code, _ := netPost(f.admin, f.netPath(), f.netPath()+"/connectors", url.Values{"name": {" "}}); code != http.StatusBadRequest {
		t.Errorf("no name: %d", code)
	}
	code, body := netPost(f.admin, f.netPath(), f.netPath()+"/connectors", url.Values{"name": {"Branch office"}})
	if code != http.StatusCreated {
		t.Fatalf("add: %d %s", code, body)
	}
	text := visibleText(body)
	for _, want := range []string{"Set up Branch office", fakeJoinCode, "docker run", "expires in 1 hour", "it is not shown again", netConnectorWhere} {
		if !strings.Contains(text, want) {
			t.Errorf("the answer lacks %q", want)
		}
	}
	if !strings.Contains(body, `data-copy="`+fakeJoinCode+`"`) || strings.Count(body, "data-copy=") != 2 {
		t.Error("no copy buttons for the code and the line")
	}
	if strings.Contains(withoutConsoleJS(body), "<script") {
		t.Error("the page has its own script")
	}
	if again := f.admin.do("GET", f.netPath(), nil).Body.String(); strings.Contains(again, fakeJoinCode) {
		t.Error("the join code is shown again")
	}
	if strings.Contains(f.e.log.String(), fakeJoinCode) || strings.Contains(auditText(t, f.e), fakeJoinCode) {
		t.Error("the join code reached the log or the audit")
	}
	if !strings.Contains(auditText(t, f.e), "network_connector_added") {
		t.Error("not audited")
	}

	// Remove: confirm first, admins only.
	confirm := f.admin.do("GET", f.netPath()+"?remove=conn-a", nil).Body.String()
	if !strings.Contains(confirm, "Remove Head office? The office stops reaching your private apps at once.") {
		t.Error("no confirmation")
	}
	if code, _ := netPost(f.dev, f.netPath(), f.netPath()+"/connectors/conn-a/remove", url.Values{}); code != http.StatusForbidden {
		t.Errorf("a developer removed a connector: %d", code)
	}
	code, body = netPost(f.admin, f.netPath(), f.netPath()+"/connectors/conn-a/remove", url.Values{})
	if code != http.StatusOK || !strings.Contains(body, "Head office was removed.") {
		t.Fatalf("remove: %d", code)
	}
	if slices.ContainsFunc(f.g.netNow().Connectors, func(d client.Device) bool { return d.ID == "conn-a" }) {
		t.Error("the connector is still there")
	}
}

// Removing the last connector says which private apps no office reaches
// now: people with a VPN setup still do.
func TestNetworkRemoveLastConnectorNamesApps(t *testing.T) {
	f := netTeam(t)
	appID, _ := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(appID, func(a *gateway.App) { a.AllowMode, a.AllowFrom = client.AllowTunnel, []gateway.AllowEntry{} })
	code, body := netPost(f.admin, f.netPath(), f.netPath()+"/connectors/conn-a/remove", url.Values{})
	if code != http.StatusOK || !strings.Contains(body, html.EscapeString(gateway.StrandedAppsText([]string{"crm"}, true))) {
		t.Fatalf("remove the last: %d %s", code, between(body, "<main", "</main>"))
	}
}

// Get my VPN setup: any member, for themselves; the setup comes only in
// that answer (a QR code and a data: download), never in a log, the
// audit or any later answer.
func TestNetworkVPNSetupShownOnce(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	code, body := netPost(f.con, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"Con laptop"}})
	if code != http.StatusCreated {
		t.Fatalf("setup: %d %s", code, body)
	}
	if p := f.g.netNow().People; len(p) == 0 || p[len(p)-1].Name != "Con laptop" || p[len(p)-1].Member != subjectOf(f.conID(t)) {
		t.Fatalf("the device is not the member's who asked: %+v", p)
	}
	b64 := base64.StdEncoding.EncodeToString([]byte(fakeVPNConfig))
	if !strings.Contains(body, `href="data:application/octet-stream;base64,`+b64+`"`) || !strings.Contains(body, `download="`+netDownloadName+`"`) {
		t.Error("no download link from this answer")
	}
	if !strings.Contains(body, `<svg class="qr"`) || !strings.Contains(body, `aria-label="VPN setup for Con laptop"`) {
		t.Error("no QR code")
	}
	if strings.Contains(body, "FAKE-PRIVATE-KEY") {
		t.Error("the setup is in the page as text")
	}
	if !strings.Contains(visibleText(body), "it is not shown again") {
		t.Error("the page does not say it is shown once")
	}
	// The gateway was sent the name only.
	if ch := changesOnly(f.g.netCalls()); ch[len(ch)-1] != `POST /api/network/people {"name":"Con laptop"}` {
		t.Errorf("sent %v", ch)
	}
	// Nothing fetches it again.
	again := f.con.do("GET", f.netPath(), nil).Body.String()
	if strings.Contains(again, b64) || strings.Contains(again, `class="qr"`) || !strings.Contains(visibleText(again), "Con laptop") {
		t.Error("a second fetch shows the setup, or not the device")
	}
	for _, p := range []string{f.netPath() + "/vpn", f.netPath() + "/vpn/vpn1", f.netPath() + "/vpn.conf"} {
		if rec := f.con.do("GET", p, nil); rec.Code == http.StatusOK {
			t.Errorf("GET %s: %d", p, rec.Code)
		}
	}
	for name, s := range map[string]string{"log": f.e.log.String(), "audit": auditText(t, f.e)} {
		if strings.Contains(s, "FAKE-PRIVATE-KEY") || strings.Contains(s, b64) {
			t.Errorf("the setup reached the %s", name)
		}
	}
	if !strings.Contains(auditText(t, f.e), "network_vpn_created") {
		t.Error("not audited")
	}
}

// Revoke: a member their own device only, an admin anyone's; a site admin
// viewing an account changes nothing.
func TestNetworkRevokeRoles(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	revoke := func(b *browser, id string) int {
		code, _ := netPost(b, f.netPath(), f.netPath()+"/vpn/"+id+"/revoke", url.Values{})
		return code
	}
	if code := revoke(f.dev, "vpn-boss"); code != http.StatusNotFound {
		t.Errorf("a developer revoked an admin's device: %d", code)
	}
	if code := revoke(f.con, "vpn-dev"); code != http.StatusNotFound {
		t.Errorf("a contributor revoked a developer's device: %d", code)
	}
	if ch := changesOnly(f.g.netCalls()); len(ch) != 1 {
		t.Fatalf("refused revokes reached the server: %v", ch)
	}
	// A site admin viewing the developer's account.
	site, _ := f.e.signedInSiteAdmin("site@example.test", "192.0.2.150")
	beginView(t, site, f.devID)
	if rec := site.do("POST", f.netPath()+"/vpn/vpn-dev/revoke", url.Values{"csrf": {site.csrf(f.netPath())}}); rec.Code == http.StatusOK {
		t.Errorf("a viewing site admin revoked: %d", rec.Code)
	}
	if rec := site.do("POST", f.netPath()+"/vpn", url.Values{"csrf": {site.csrf(f.netPath())}, "name": {"x"}}); rec.Code == http.StatusCreated {
		t.Errorf("a viewing site admin made a setup: %d", rec.Code)
	}
	if ch := changesOnly(f.g.netCalls()); len(ch) != 1 {
		t.Fatalf("a viewer's changes reached the server: %v", ch)
	}
	confirm := f.dev.do("GET", f.netPath()+"?revoke=vpn-dev", nil).Body.String()
	if !strings.Contains(confirm, "Revoke Dev phone? Its VPN setup stops working at once.") {
		t.Error("no confirmation")
	}
	if code := revoke(f.dev, "vpn-dev"); code != http.StatusOK {
		t.Errorf("a developer could not revoke their own: %d", code)
	}
	if code := revoke(f.admin, "vpn-boss"); code != http.StatusOK {
		t.Errorf("an admin could not revoke: %d", code)
	}
	if n := f.g.netNow(); len(n.People) != 0 {
		t.Errorf("left: %+v", n.People)
	}
	if !strings.Contains(auditText(t, f.e), "network_vpn_revoked stack "+gwInstallID+" device vpn-dev") {
		t.Error("not audited")
	}
}

// Office systems: admins name them; others read.
func TestNetworkOfficeNames(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	form := url.Values{"connector": {"conn-a"}, "target": {"192.0.2.30:5432"}, "name": {"Stock database"}}
	if code, _ := netPost(f.dev, f.netPath(), f.netPath()+"/office", form); code != http.StatusForbidden {
		t.Errorf("a developer named it: %d", code)
	}
	if code, _ := netPost(f.admin, f.netPath(), f.netPath()+"/office", url.Values{"connector": {"conn-a"}, "target": {"192.0.2.99:1"}, "name": {"x"}}); code != http.StatusNotFound {
		t.Errorf("an unlisted system: %d", code)
	}
	if code, body := netPost(f.admin, f.netPath(), f.netPath()+"/office", form); code != http.StatusOK || !strings.Contains(body, `value="Stock database"`) {
		t.Fatalf("name: %d", code)
	}
	if ch := changesOnly(f.g.netCalls()); ch[len(ch)-1] != `PUT /api/network/office-targets/conn-a/192.0.2.30:5432 {"name":"Stock database"}` {
		t.Errorf("sent %v", ch)
	}
}

// A gateway refusing a change says why in its own plain sentence.
func TestNetworkRefusalPlain(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	f.g.mu.Lock()
	f.g.net.refuse = "This workspace has as many VPN devices as its plan allows."
	f.g.mu.Unlock()
	code, body := netPost(f.dev, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"Tablet"}})
	if code != http.StatusForbidden || !strings.Contains(body, "This workspace has as many VPN devices as its plan allows. Nothing was changed.") {
		t.Fatalf("refusal: %d", code)
	}
}

// The header's indicator: only while on and for a viewer with a device;
// its endpoint answers only the viewer's own state.
func TestNetworkIndicator(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	page := func(b *browser) string { return b.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String() }
	top := func(body string) string { return between(body, `<header class="topbar">`, "</header>") }
	if d := top(page(f.dev)); !strings.Contains(d, `data-vpn="/installs/`+f.adminIn+`/network/me"`) || !strings.Contains(d, "VPN not connected") || !strings.Contains(d, `data-vpn-every="30000"`) {
		t.Errorf("the developer's header: %s", d)
	}
	if a := top(page(f.admin)); !strings.Contains(a, `data-state="connected"`) || !strings.Contains(a, "<span data-vpn-word>VPN connected</span>") {
		t.Errorf("the admin's header: %s", a)
	}
	if c := page(f.con); strings.Contains(c, "data-vpn") {
		t.Error("the contributor, with no device, gets an indicator")
	}
	me := func(b *browser) map[string]any {
		rec := b.do("GET", f.netPath()+"/me", nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("me: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		for _, other := range []string{"Boss laptop", "vpn-boss", "Head office", subjectOf(f.adminID) + `"`} {
			if strings.Contains(rec.Body.String(), other) {
				t.Errorf("me tells of %s: %s", other, rec.Body.String())
			}
		}
		return out
	}
	if d := me(f.dev); d["on"] != true || d["devices"] != float64(1) || d["connected"] != false || len(d) != 3 {
		t.Errorf("the developer's state: %v", d)
	}
	if c := me(f.con); c["devices"] != float64(0) {
		t.Errorf("the contributor's state: %v", c)
	}
	// The developer's phone connects: the next poll after the cache says so.
	n := f.g.netNow()
	n.People[1].Connected, n.People[1].Transport = true, client.TransportFast
	f.g.setNet(n)
	f.e.clock.Advance(netReadTTL + time.Second)
	if d := me(f.dev); d["connected"] != true {
		t.Errorf("after connecting: %v", d)
	}
	js, _ := scriptFS.ReadFile("static/console.js")
	for _, want := range []string{"[data-vpn]", "data-vpn-every", "data-vpn-on", "data-vpn-off", "X-Hatchyard-Passive", "box.hidden = true"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("console.js lacks %s", want)
		}
	}
}

// The Apps list's Private badge and the app card's third choice show only
// while the network is on; the choice needs a connector or a VPN device.
func TestNetworkBadgeAndReachChoice(t *testing.T) {
	f := newAppTeam(t)
	privID, _ := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(privID, func(a *gateway.App) { a.AllowMode, a.AllowFrom = client.AllowTunnel, []gateway.AllowEntry{} })
	appID, path := controlApp(t, f, "uptime-kuma", "wiki", "running")
	f.g.changeApp(appID, func(a *gateway.App) { a.AllowMode, a.AllowFrom = gateway.AllowAnyone, []gateway.AllowEntry{} })
	f.g.setNet(client.Network{})
	turnOn(t, f)

	list := f.admin.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String()
	if strings.Count(list, `pill-plain">`+netPrivateBadge+`</span>`) != 1 {
		t.Errorf("the badge, once on: %s", netFlat(visibleText(list)))
	}
	// On, but nothing to connect with yet.
	card := reachCard(t, f.admin.do("GET", path, nil).Body.String())
	if !strings.Contains(card, `value="`+reachPrivateValue+`" disabled`) || !strings.Contains(card, netNoDevicesText) {
		t.Errorf("the choice with no device: %s", card)
	}
	if res := reachPost(f.admin, path, url.Values{"action": {"mode"}, "mode": {reachPrivateValue}}); res.code != http.StatusConflict {
		t.Errorf("chosen with no device: %d", res.code)
	}
	if got := f.g.allowChanges(); len(got) != 0 {
		t.Fatalf("sent with no device: %v", got)
	}
	// A connector joins.
	f.g.setNet(client.Network{Enabled: true, Connectors: []client.Device{{ID: "c1", Name: "Office", Kind: client.DeviceConnector}}})
	f.e.srv.netReads.drop(f.adminIn)
	card = reachCard(t, f.admin.do("GET", path, nil).Body.String())
	if strings.Contains(card, "disabled") || strings.Contains(card, netNoDevicesText) || !strings.Contains(card, netReachChoice) {
		t.Errorf("the choice with a connector: %s", card)
	}
	if res := reachPost(f.dev, path, url.Values{"action": {"mode"}, "mode": {reachPrivateValue}}); res.code != http.StatusForbidden {
		t.Errorf("a developer chose it: %d", res.code)
	}
	var logs bytes.Buffer
	f.e.srv.log = slog.New(slog.NewJSONHandler(&logs, nil))
	if res := reachPost(f.admin, path, url.Values{"action": {"mode"}, "mode": {reachPrivateValue}}); res.code != http.StatusSeeOther {
		t.Fatalf("choose: %d %s", res.code, res.body)
	}
	if got := f.g.allowChanges(); len(got) != 1 || got[0] != client.AllowTunnel+" " {
		t.Fatalf("sent %v", got)
	}
	// This server was not ordered through the console, so no name can
	// follow the app: the log says so instead of staying silent.
	if !strings.Contains(logs.String(), "a server the console does not name went private") {
		t.Errorf("no log line for an app gone private on a server the console does not name: %s", logs.String())
	}
	if card := reachCard(t, f.admin.do("GET", path, nil).Body.String()); !strings.Contains(card, `value="`+reachPrivateValue+`" checked`) {
		t.Errorf("not shown as chosen: %s", card)
	}
	// Off: it asks first, naming the apps nobody can reach then, and
	// changes nothing until confirmed.
	code, body := netPost(f.admin, "/team", "/installs/"+f.adminIn+"/network/switch", url.Values{"enabled": {"off"}})
	q := netFlat(html.UnescapeString(visibleText(between(body, `id="net-off-q"`, "</div></div>"))))
	if code != http.StatusOK || !strings.Contains(q, netOffConfirmPre+"crm, wiki.") || !strings.Contains(body, `name="confirm" value="yes"`) {
		t.Fatalf("off asks: %d %q", code, q)
	}
	if !f.g.netNow().Enabled || slices.Contains(changesOnly(f.g.netCalls()), `PUT /api/network {"enabled":false}`) {
		t.Fatal("turned off before it was confirmed")
	}
	code, body = netPost(f.admin, "/team", "/installs/"+f.adminIn+"/network/switch", url.Values{"enabled": {"off"}, "confirm": {"yes"}})
	if code != http.StatusOK || f.g.netNow().Enabled || !strings.Contains(body, "Private network is off for Boss box") {
		t.Fatalf("confirmed off: %d %v", code, f.g.netNow().Enabled)
	}
	other, otherPath := controlApp(t, f, "uptime-kuma", "blog", "running")
	f.g.changeApp(other, func(a *gateway.App) { a.AllowMode, a.AllowFrom = gateway.AllowAnyone, []gateway.AllowEntry{} })
	if card := reachCard(t, f.admin.do("GET", otherPath, nil).Body.String()); strings.Contains(card, netReachChoice) {
		t.Error("the choice shows while off")
	}
	if list := f.admin.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String(); strings.Contains(list, `pill-plain">`+netPrivateBadge+`</span>`) {
		t.Error("the badge shows while off")
	}
}

// Removing a member revokes their VPN devices on every server, as the
// console's own call, at once and again in the member drop sweep.
func TestNetworkMemberRemovalRevokesVPN(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	tok := f.admin.csrf("/team")
	rec := f.admin.do("POST", "/team/members/"+strconv.FormatInt(f.devID, 10)+"/remove", url.Values{"csrf": {tok}})
	if rec.Code != http.StatusOK {
		t.Fatalf("remove: %d", rec.Code)
	}
	want := "DELETE /api/network/people?member=" + subjectOf(f.devID)
	if !slices.Contains(f.g.netCalls(), want) {
		t.Fatalf("no revoke: %v", f.g.netCalls())
	}
	if slices.ContainsFunc(f.g.netNow().People, func(d client.Device) bool { return d.Member == subjectOf(f.devID) }) {
		t.Error("their device is left")
	}
	before := len(f.g.netCalls())
	f.e.srv.SweepIssuers(t.Context())
	if calls := f.g.netCalls()[before:]; !slices.Contains(calls, want) {
		t.Errorf("the sweep did not revoke: %v", calls)
	}
}

// A server too old for the network says so, with no switch.
func TestNetworkOldGateway(t *testing.T) {
	f := newAppTeam(t)
	f.g.mu.Lock()
	f.g.net.none = true
	f.g.mu.Unlock()
	card := between(f.admin.do("GET", "/team", nil).Body.String(), `id="h-team-network"`, "</section>")
	if !strings.Contains(card, "has no private network yet") || strings.Contains(card, "Turn on") {
		t.Errorf("the card: %s", card)
	}
	if rec := f.admin.do("GET", f.netPath(), nil); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "has no private network yet") {
		t.Errorf("the page: %d", rec.Code)
	}
}

// Customer words on every network page and card: connector, VPN, office
// network, private; never the machinery's names.
func TestNetworkCustomerWords(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	banned := regexp.MustCompile(`(?i)\bpeers?\b|wireguard|tunnel|netstack|droplet|bundle|operator|gateway`)
	var pages []string
	pages = append(pages, f.admin.do("GET", "/team", nil).Body.String(), f.admin.do("GET", f.netPath(), nil).Body.String(),
		f.dev.do("GET", f.netPath(), nil).Body.String(), f.admin.do("GET", f.netPath()+"?remove=conn-a", nil).Body.String())
	_, joined := netPost(f.admin, f.netPath(), f.netPath()+"/connectors", url.Values{"name": {"Branch"}})
	_, setup := netPost(f.dev, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"Phone"}})
	pages = append(pages, joined, setup)
	for i, p := range pages {
		text := html.UnescapeString(visibleText(p))
		// The docker run line is the server's own words, to paste.
		text = strings.ReplaceAll(text, "docker run -d --network host -e HATCHYARD_JOIN="+fakeJoinCode+" ghcr.io/example/connector", "")
		// The VPN setup card alone names the app to install (owner, 12-14).
		for _, w := range []string{netAppPhone, netAppFile, netAppFree, netWays[2]} {
			text = strings.ReplaceAll(text, w, "")
		}
		if m := banned.FindAllString(text, -1); len(m) > 0 {
			t.Errorf("page %d says %v", i, m)
		}
	}
	for _, w := range []string{netTitle, netConnected, netNotConnected, netVPNConnected, netVPNNot, netReachChoice, netNoDevicesText, netOffText, netOldText,
		stepUpWords[stepUpNetwork].Text} {
		if m := banned.FindString(w); m != "" {
			t.Errorf("%q says %q", w, m)
		}
	}
}

// The QR code drawn is exactly the code rsc.io/qr encodes, with its quiet
// zone, in attributes only (the console's CSP allows no inline style).
func TestQRSVGIsTheCode(t *testing.T) {
	svg, err := qrSVG(fakeVPNConfig, `a "label" <here>`)
	if err != nil {
		t.Fatal(err)
	}
	s := string(svg)
	if strings.Contains(s, "style") || strings.Contains(s, "<script") || !strings.Contains(s, `aria-label="a &#34;label&#34; &lt;here&gt;"`) {
		t.Fatalf("svg: %.200s", s)
	}
	code, _ := qr.Encode(fakeVPNConfig, qr.M)
	side := code.Size + 2*qrQuiet
	dark := make([]bool, side*side)
	d := strings.TrimPrefix(between(s, `<path fill="#000" d="`, `"/>`), `<path fill="#000" d="`)
	for _, m := range regexp.MustCompile(`M(\d+) (\d+)h(\d+)v1h-(\d+)z`).FindAllStringSubmatch(d, -1) {
		x, _ := strconv.Atoi(m[1])
		y, _ := strconv.Atoi(m[2])
		n, _ := strconv.Atoi(m[3])
		for i := 0; i < n; i++ {
			dark[y*side+x+i] = true
		}
	}
	for y := 0; y < side; y++ {
		for x := 0; x < side; x++ {
			want := x >= qrQuiet && y >= qrQuiet && code.Black(x-qrQuiet, y-qrQuiet)
			if dark[y*side+x] != want {
				t.Fatalf("module %d,%d: drawn %v, code %v", x, y, dark[y*side+x], want)
			}
		}
	}
}

// The card with the front door: Only through your network is a box
// beside Only these networks, never both, and keeps the app's access.
func TestNetworkReachChoiceWithDoor(t *testing.T) {
	f := newAppTeam(t)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(appID, func(a *gateway.App) { a.Access, a.AllowMode = gateway.AccessAnyone, gateway.AllowAnyone })
	f.g.setNet(client.Network{People: []client.Device{{ID: "v1", Name: "Laptop", Kind: client.DevicePerson, Member: "1"}}})
	if card := reachCard(t, f.admin.do("GET", path, nil).Body.String()); strings.Contains(card, netReachChoice) {
		t.Fatal("the box shows while off")
	}
	turnOn(t, f)
	card := reachCard(t, f.admin.do("GET", path, nil).Body.String())
	if !strings.Contains(card, `name="`+reachPrivateValue+`" value="on"> `+netReachChoice) {
		t.Fatalf("no box: %s", card)
	}
	if r := reachPost(f.admin, path, url.Values{"action": {"who"}, "access": {"anyone"}, "networks": {"on"}, reachPrivateValue: {"on"}}); r.code != http.StatusBadRequest {
		t.Errorf("both: %d", r.code)
	}
	if r := reachPost(f.admin, path, url.Values{"action": {"who"}, "access": {"anyone"}, reachPrivateValue: {"on"}}); r.code != http.StatusSeeOther {
		t.Fatalf("private: %d %s", r.code, r.body)
	}
	// Saving again with the box ticked changes nothing; unticked loosens.
	if r := reachPost(f.admin, path, url.Values{"action": {"who"}, "access": {"anyone"}, reachPrivateValue: {"on"}}); r.code != http.StatusSeeOther {
		t.Fatalf("again: %d", r.code)
	}
	// A form that did not draw the box (no private_shown) keeps it private.
	if r := reachPost(f.admin, path, url.Values{"action": {"who"}, "access": {"anyone"}}); r.code != http.StatusSeeOther {
		t.Fatalf("no box: %d", r.code)
	}
	if !strings.Contains(reachCard(t, f.admin.do("GET", path, nil).Body.String()), `name="private_shown" value="1"`) {
		t.Error("the card does not say it drew the box")
	}
	if r := reachPost(f.admin, path, url.Values{"action": {"who"}, "access": {"anyone"}, "private_shown": {"1"}}); r.code != http.StatusSeeOther {
		t.Fatalf("anyone: %d", r.code)
	}
	if got := f.g.allowChanges(); !slices.Equal(got, []string{client.AllowTunnel + " ", gateway.AllowAnyone + " "}) {
		t.Errorf("sent %v", got)
	}
}

// A made device's one-time setup or join code is shown even when the
// re-read after it fails or says off: the list is drawn as read before.
func TestNetworkShownOnceSurvivesReread(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after func(n *fakeNetRoutes)
	}{
		{"the re-read fails", func(n *fakeNetRoutes) { n.readFail = http.StatusBadGateway }},
		{"the re-read says off", func(n *fakeNetRoutes) { n.n.Enabled = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := netTeam(t)
			turnOn(t, f)
			f.g.mu.Lock()
			f.g.net.onCreate = tc.after
			f.g.mu.Unlock()
			code, body := netPost(f.dev, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"Work phone"}})
			if code != http.StatusCreated || !strings.Contains(body, `id="h-setup"`) || !strings.Contains(body, "data:application/octet-stream;base64,") {
				t.Fatalf("setup: %d %s", code, netFlat(visibleText(body)))
			}
			text := netFlat(html.UnescapeString(visibleText(body)))
			if !strings.Contains(text, "Work phone") || !strings.Contains(text, "Dev phone") || !strings.Contains(text, netListStaleText) {
				t.Errorf("the list as read before, with the new device: %s", text)
			}

			f.g.mu.Lock()
			f.g.net.readFail, f.g.net.n.Enabled = 0, true
			f.g.mu.Unlock()
			f.e.srv.netReads.drop(f.adminIn)
			code, body = netPost(f.admin, f.netPath(), f.netPath()+"/connectors", url.Values{"name": {"Branch"}})
			if code != http.StatusCreated || !strings.Contains(body, fakeJoinCode) || !strings.Contains(netFlat(visibleText(body)), "Branch") {
				t.Fatalf("join: %d %s", code, netFlat(visibleText(body)))
			}
		})
	}
}

// A create form's one-time value makes one device however often the form
// is sent; one missing is refused; a failed create gives it back. The
// answer is never kept by a cache, and the page's script takes the secret
// off when the page is left.
func TestNetworkCreateOnce(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	page := f.dev.do("GET", f.netPath(), nil).Body.String()
	once := onceOf(page)
	if len(once) < 32 || !strings.Contains(page, "data-submit-once") {
		t.Fatalf("the form's one-time value %q", once)
	}
	if again := onceOf(f.dev.do("GET", f.netPath(), nil).Body.String()); again == once {
		t.Error("the same one-time value twice")
	}
	f.e.srv.netReads.drop(f.adminIn)
	people := func() int { return len(f.g.netNow().People) }
	before := people()
	form := url.Values{"name": {"Phone"}, "once": {once}}
	rec := f.dev.do("POST", f.netPath()+"/vpn", url.Values{"csrf": {f.dev.csrf(f.netPath())}, "name": form["name"], "once": form["once"]})
	if rec.Code != http.StatusCreated {
		t.Fatalf("first: %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Errorf("the setup answer's Cache-Control %q", cc)
	}
	if !strings.Contains(rec.Body.String(), `aria-labelledby="h-setup" data-once`) {
		t.Error("the setup is not marked to be taken off the page")
	}
	code, body := netPost(f.dev, f.netPath(), f.netPath()+"/vpn", form)
	if code != http.StatusConflict || !strings.Contains(html.UnescapeString(body), netOnceUsedVPN) || strings.Contains(body, "FAKE-PRIVATE-KEY") {
		t.Errorf("sent again: %d", code)
	}
	if people() != before+1 {
		t.Errorf("devices made: %d", people()-before)
	}
	code, _ = netPost(f.dev, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"Phone"}, "once": {""}})
	if code != http.StatusBadRequest || people() != before+1 {
		t.Errorf("no one-time value: %d", code)
	}
	// Refused by the server: the same form may be sent again.
	once = onceOf(f.admin.do("GET", f.netPath(), nil).Body.String())
	f.g.mu.Lock()
	f.g.net.refuse = "Not now."
	f.g.mu.Unlock()
	if code, _ := netPost(f.admin, f.netPath(), f.netPath()+"/connectors", url.Values{"name": {"Branch"}, "once": {once}}); code != http.StatusForbidden {
		t.Fatalf("refused: %d", code)
	}
	f.g.mu.Lock()
	f.g.net.refuse = ""
	f.g.mu.Unlock()
	rec = f.admin.do("POST", f.netPath()+"/connectors", url.Values{"csrf": {f.admin.csrf(f.netPath())}, "name": {"Branch"}, "once": {once}})
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Errorf("again after a refusal: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if code, body := netPost(f.admin, f.netPath(), f.netPath()+"/connectors", url.Values{"name": {"Branch"}, "once": {once}}); code != http.StatusConflict || !strings.Contains(html.UnescapeString(body), netOnceUsedJoin) {
		t.Errorf("join sent again: %d", code)
	}
	js, _ := scriptFS.ReadFile("static/console.js")
	for _, want := range []string{`"pagehide"`, "[data-once]", "data-submit-once", ".disabled = true"} {
		if !strings.Contains(string(js), want) {
			t.Errorf("console.js lacks %s", want)
		}
	}
}

// leaverDevices removes the developer from the team behind the console's
// back (no revoke on removal) and forgets the sweep's row, as if it gave
// up: only a read of the network can catch their device now.
func leaverDevices(t *testing.T, f *appTeam) {
	t.Helper()
	if _, err := f.e.store.RemoveMember(teamOf(t, f.e, f.adminID), f.devID, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.store.db.Exec(`DELETE FROM door_member_drops`); err != nil {
		t.Fatal(err)
	}
	f.e.srv.netReads.drop(f.adminIn)
}

// Every network read the console makes (the tab, the Team page, the
// sweep) revokes the VPN devices of anyone no longer on the team.
func TestNetworkReadRevokesLeavers(t *testing.T) {
	var want string
	for _, tc := range []struct {
		name string
		read func(f *appTeam) string
	}{
		{"the tab", func(f *appTeam) string { return f.admin.do("GET", f.netPath(), nil).Body.String() }},
		{"the Team page", func(f *appTeam) string { return f.admin.do("GET", "/team", nil).Body.String() }},
		{"the sweep", func(f *appTeam) string { f.e.srv.SweepIssuers(t.Context()); return "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := netTeam(t)
			turnOn(t, f)
			want = "DELETE /api/network/people?member=" + subjectOf(f.devID)
			leaverDevices(t, f)
			body := tc.read(f)
			if !slices.Contains(f.g.netCalls(), want) {
				t.Fatalf("not revoked: %v", changesOnly(f.g.netCalls()))
			}
			if slices.ContainsFunc(f.g.netNow().People, func(d client.Device) bool { return d.Member == subjectOf(f.devID) }) {
				t.Error("their device is left")
			}
			if strings.Contains(body, "Dev phone") {
				t.Error("the revoked device is still listed")
			}
			if !slices.ContainsFunc(f.g.netNow().People, func(d client.Device) bool { return d.Member == subjectOf(f.adminID) }) {
				t.Error("a member's device was revoked")
			}
			if !strings.Contains(f.e.log.String(), "revoked the VPN devices of someone no longer on the team") {
				t.Error("not logged")
			}
		})
	}
}

// A server away for more than 7 days still has a leaver's VPN devices
// revoked when it is back: the VPN half of the sweep never gives up.
func TestNetworkLeaverRevokedAfterServerAway(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	if _, err := f.e.store.RemoveMember(teamOf(t, f.e, f.adminID), f.devID, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.g.mu.Lock()
	f.g.down = http.StatusBadGateway
	f.g.mu.Unlock()
	for i := 0; i < 40; i++ { // 10 days
		f.e.srv.SweepIssuers(t.Context())
		f.e.clock.Advance(6 * time.Hour)
	}
	if drops, _ := f.e.store.memberDrops(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), 10); len(drops) != 1 {
		t.Fatalf("gave up on the VPN half: %+v", drops)
	}
	f.g.mu.Lock()
	f.g.down = 0
	f.g.mu.Unlock()
	f.e.clock.Advance(memberDropMaxWait)
	f.e.srv.SweepIssuers(t.Context())
	if slices.ContainsFunc(f.g.netNow().People, func(d client.Device) bool { return d.Member == subjectOf(f.devID) }) {
		t.Fatal("their device lives on")
	}
	if drops, _ := f.e.store.memberDrops(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), 10); len(drops) != 0 {
		t.Fatalf("drops left %+v", drops)
	}
}

// A refused VPN revoke does not keep a leaver on a server's app lists, and
// a refused app list change does not skip the VPN revoke. Until the VPN
// half is done the row stays, past 7 days.
func TestMemberDropHalvesIndependent(t *testing.T) {
	f := newAccessFix(t)
	f.g.changeApp(f.appID, func(a *gateway.App) { a.Members = []int64{f.devID} })
	f.g.setNet(client.Network{Enabled: true, People: []client.Device{{ID: "vpn-dev", Name: "Dev phone", Kind: client.DevicePerson, Member: subjectOf(f.devID)}}})
	f.g.mu.Lock()
	f.g.net.refuseMemberDrop = true
	f.g.mu.Unlock()
	if _, err := f.e.store.RemoveMember(f.team, f.devID, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	f.e.srv.dropLeftMembers(t.Context())
	if s := f.accessSets(); len(s) == 0 || s[len(s)-1] != "remove="+itoa(f.devID) {
		t.Fatalf("still on the app's list: %v", s)
	}
	for i := 0; i < 40; i++ {
		f.e.clock.Advance(6 * time.Hour)
		f.e.srv.dropLeftMembers(t.Context())
	}
	if drops, _ := f.e.store.memberDrops(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), 10); len(drops) != 1 {
		t.Fatalf("gave up with the VPN revoke refused: %+v", drops)
	}
	// The other way: the app lists refuse, the VPN revoke still runs.
	f.g.mu.Lock()
	f.g.net.refuseMemberDrop = false
	f.g.allowRefuse = "never"
	f.g.mu.Unlock()
	f.e.clock.Advance(memberDropMaxWait)
	f.e.srv.dropLeftMembers(t.Context())
	if slices.ContainsFunc(f.g.netNow().People, func(d client.Device) bool { return d.Member == subjectOf(f.devID) }) {
		t.Fatal("a refused app list skipped the VPN revoke")
	}
}

// Two members who each added the same server see the same network state,
// whichever row it was read or switched through.
func TestNetworkStateSharedBySameServerRows(t *testing.T) {
	f := netTeam(t)
	row2 := seedLegacyInstall(t, f.e, teamOf(t, f.e, f.adminID), f.devID, "Boss box again", f.g)
	turnOn(t, f)
	for _, id := range []string{f.adminIn, row2} {
		if !f.e.store.networkOn(id) {
			t.Errorf("row %s is not on", id)
		}
	}
	body := f.dev.do("GET", "/installs/"+row2, nil).Body.String()
	if !strings.Contains(body, `href="/installs/`+row2+`/network"`) || !strings.Contains(body, "data-vpn") {
		t.Error("the developer's own row shows no network")
	}
	var me struct{ On bool }
	json.Unmarshal(f.dev.do("GET", "/installs/"+row2+"/network/me", nil).Body.Bytes(), &me)
	if !me.On {
		t.Error("the indicator through the second row is off")
	}
	if has, _ := f.e.store.vpnOf(row2, f.devID); !has {
		t.Error("the developer's device is not seen through their row")
	}
	code, _ := netPost(f.admin, "/team", "/installs/"+f.adminIn+"/network/switch", url.Values{"enabled": {"off"}, "confirm": {"yes"}})
	if code != http.StatusOK {
		t.Fatal(code)
	}
	for _, id := range []string{f.adminIn, row2} {
		if f.e.store.networkOn(id) {
			t.Errorf("row %s is still on", id)
		}
	}
}

// The workspace switcher on the network page opens another workspace's
// overview where its network is off, never a page saying it is off.
func TestNetworkSwitcherSkipsOff(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	g2 := newFakeGateway(t, gwKeyB, strings.Repeat("e", 32))
	other := f.admin.mustAddInstall("Second box", g2.URL(), gwKeyB)
	body := f.admin.do("GET", f.netPath(), nil).Body.String()
	if !strings.Contains(body, `href="/installs/`+other+`"`) || strings.Contains(body, `href="/installs/`+other+`/network"`) {
		t.Error("the switcher leads to the off network page")
	}
	if !strings.Contains(body, `href="/installs/`+f.adminIn+`/network"`) {
		t.Error("the switcher left out this workspace's network page")
	}
}

// leaverRevokes are the revokes by member the fake got.
func leaverRevokes(f *appTeam) []string {
	return slices.DeleteFunc(changesOnly(f.g.netCalls()), func(c string) bool { return !strings.HasPrefix(c, "DELETE /api/network/people?member=") })
}

// readAsSweep reads the admin's server's network as the sweep does.
func readAsSweep(t *testing.T, f *appTeam) {
	t.Helper()
	in, err := f.e.store.Install(teamOf(t, f.e, f.adminID), f.adminIn)
	if err != nil {
		t.Fatal(err)
	}
	f.e.srv.netReads.drop(in.ID)
	if _, err := f.e.srv.readNetwork(t.Context(), &in, false); err != nil {
		t.Fatal(err)
	}
}

// The leaver revoke acts only on evidence: a member that is not an
// account id the console knows, a list that cannot be read, or a team
// with nobody revokes nothing.
func TestNetworkLeaverRevokeNeedsEvidence(t *testing.T) {
	people := func(f *appTeam, members ...string) {
		ds := []client.Device{{ID: "vpn-boss", Name: "Boss laptop", Kind: client.DevicePerson, Member: subjectOf(f.adminID)},
			{ID: "vpn-boss2", Name: "Boss phone", Kind: client.DevicePerson, Member: subjectOf(f.adminID)},
			{ID: "vpn-boss3", Name: "Boss tablet", Kind: client.DevicePerson, Member: subjectOf(f.adminID)}}
		for i, m := range members {
			ds = append(ds, client.Device{ID: "odd" + strconv.Itoa(i), Name: "Odd", Kind: client.DevicePerson, Member: m})
		}
		f.g.setNet(client.Network{Enabled: true, People: ds})
	}
	t.Run("not an account id", func(t *testing.T) {
		f := netTeam(t)
		turnOn(t, f)
		people(f, "acct:5", "0"+subjectOf(f.devID), "999999", "")
		readAsSweep(t, f)
		if r := leaverRevokes(f); len(r) != 0 {
			t.Errorf("revoked %v", r)
		}
	})
	t.Run("the member list cannot be read", func(t *testing.T) {
		f := netTeam(t)
		turnOn(t, f)
		leaverDevices(t, f)
		in, _ := f.e.store.Install(teamOf(t, f.e, f.adminID), f.adminIn)
		if _, err := f.e.store.db.Exec(`ALTER TABLE memberships RENAME TO memberships_away`); err != nil {
			t.Fatal(err)
		}
		f.e.srv.netReads.drop(in.ID)
		f.e.srv.readNetwork(t.Context(), &in, false)
		if r := leaverRevokes(f); len(r) != 0 {
			t.Errorf("revoked %v", r)
		}
		if strings.Contains(f.e.log.String(), "revoked none") {
			t.Error("stopped only by the safeguard, not before it")
		}
	})
	t.Run("a team with nobody", func(t *testing.T) {
		f := netTeam(t)
		turnOn(t, f)
		in, _ := f.e.store.Install(teamOf(t, f.e, f.adminID), f.adminIn)
		if _, err := f.e.store.db.Exec(`DELETE FROM memberships`); err != nil {
			t.Fatal(err)
		}
		f.e.srv.netReads.drop(in.ID)
		f.e.srv.readNetwork(t.Context(), &in, false)
		if r := leaverRevokes(f); len(r) != 0 {
			t.Errorf("revoked %v", r)
		}
		if strings.Contains(f.e.log.String(), "revoked none") {
			t.Error("stopped only by the safeguard, not before it")
		}
	})
}

// netPeople sets the fake's person devices: n of the developer's and m
// of the admin's.
func netPeople(f *appTeam, n, m int) {
	var ds []client.Device
	for i := 0; i < n; i++ {
		ds = append(ds, client.Device{ID: "dev" + strconv.Itoa(i), Name: "Dev", Kind: client.DevicePerson, Member: subjectOf(f.devID)})
	}
	for i := 0; i < m; i++ {
		ds = append(ds, client.Device{ID: "boss" + strconv.Itoa(i), Name: "Boss", Kind: client.DevicePerson, Member: subjectOf(f.adminID)})
	}
	f.g.setNet(client.Network{Enabled: true, People: ds})
}

// One read revokes none when it would take more than half of a server's
// person devices, or more than leaverRevokeMax, and says so for site
// admins; exactly half, or exactly leaverRevokeMax, still revokes.
func TestNetworkLeaverRevokeSafeguard(t *testing.T) {
	for _, tc := range []struct {
		name          string
		leaver, staff int
		revokes       bool
	}{
		{"exactly half", 1, 1, true},
		{"more than half", 2, 1, false},
		{"exactly 5", leaverRevokeMax, 20, true},
		{"6", leaverRevokeMax + 1, 20, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := netTeam(t)
			turnOn(t, f)
			netPeople(f, tc.leaver, tc.staff)
			leaverDevices(t, f)
			readAsSweep(t, f)
			gone := !slices.ContainsFunc(f.g.netNow().People, func(d client.Device) bool { return d.Member == subjectOf(f.devID) })
			if gone != tc.revokes {
				t.Errorf("revoked %v, want %v (%v)", gone, tc.revokes, leaverRevokes(f))
			}
			if warned := strings.Contains(f.e.log.String(), "revoked none"); warned == tc.revokes {
				t.Errorf("warning for site admins: %v", warned)
			}
		})
	}
}

// A server whose only VPN users leave (2 or fewer person devices) is not
// a mass revoke: they are revoked through the usual budget, said at Warn,
// with no 24-hour hold and no Error for site admins.
func TestNetworkLeaverRevokeSmallServer(t *testing.T) {
	for _, n := range []int{1, 2} {
		f := netTeam(t)
		turnOn(t, f)
		netPeople(f, n, 0)
		leaverDevices(t, f)
		readAsSweep(t, f)
		if slices.ContainsFunc(f.g.netNow().People, func(d client.Device) bool { return d.Member == subjectOf(f.devID) }) {
			t.Fatalf("%d of %d: not revoked (%v)", n, n, leaverRevokes(f))
		}
		log := f.e.log.String()
		if strings.Contains(log, "level=ERROR") || strings.Contains(log, "revoked none") {
			t.Errorf("%d of %d: logged as a mass revoke: %s", n, n, log)
		}
		if !strings.Contains(log, "level=WARN") || !strings.Contains(log, "only VPN") {
			t.Errorf("%d of %d: no warning: %s", n, n, log)
		}
		b := &f.e.srv.leaverBudget
		b.mu.Lock()
		held := len(b.held)
		b.mu.Unlock()
		if held != 0 {
			t.Errorf("%d of %d: a hold latched", n, n)
		}
	}
}

// After a trip, leaver revokes on that server wait 24 hours; and across
// reads at most leaverRevokeMax devices go per server in 24 hours. The
// member drop sweep's recorded removals are not held by either.
func TestNetworkLeaverRevokeBudget(t *testing.T) {
	t.Run("held after a trip", func(t *testing.T) {
		f := netTeam(t)
		turnOn(t, f)
		netPeople(f, 2, 1)
		leaverDevices(t, f)
		readAsSweep(t, f)
		netPeople(f, 1, 3) // would pass alone
		readAsSweep(t, f)
		if r := leaverRevokes(f); len(r) != 0 {
			t.Fatalf("revoked while held: %v", r)
		}
		f.e.clock.Advance(leaverBudgetSpan)
		readAsSweep(t, f)
		if r := leaverRevokes(f); len(r) != 1 {
			t.Errorf("after 24 hours: %v", r)
		}
	})
	t.Run("5 a day", func(t *testing.T) {
		f := netTeam(t)
		turnOn(t, f)
		team := teamOf(t, f.e, f.adminID)
		netPeople(f, leaverRevokeMax, 20)
		leaverDevices(t, f)
		readAsSweep(t, f)
		if r := leaverRevokes(f); len(r) != 1 {
			t.Fatalf("the first 5: %v", r)
		}
		// Another leaver, one device: over the day's budget.
		n := f.g.netNow()
		n.People = append(n.People, client.Device{ID: "con1", Name: "Con", Kind: client.DevicePerson, Member: subjectOf(f.conID(t))})
		f.g.setNet(n)
		if _, err := f.e.store.RemoveMember(team, f.conID(t), f.e.clock.Now()); err != nil {
			t.Fatal(err)
		}
		readAsSweep(t, f)
		if r := leaverRevokes(f); len(r) != 1 {
			t.Fatalf("past the budget: %v", r)
		}
		if !strings.Contains(f.e.log.String(), "already in the last 24 hours") {
			t.Error("no warning for site admins")
		}
		// The sweep's recorded removal is not held.
		if _, vpnOK := f.e.srv.dropFromTeamApps(t.Context(), memberDrop{TeamID: team, AccountID: f.conID(t)}); !vpnOK {
			t.Fatal("the sweep's revoke failed")
		}
		if slices.ContainsFunc(f.g.netNow().People, func(d client.Device) bool { return d.ID == "con1" }) {
			t.Error("the sweep was held by the read's budget")
		}
	})
	t.Run("refunds what was not revoked", func(t *testing.T) {
		var b leaverBudget
		now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
		if b.reserve("s", 5, 20, now) != budgetOK {
			t.Fatal("5")
		}
		b.refund("s", 5)
		if b.reserve("s", 5, 20, now) != budgetOK {
			t.Error("not refunded")
		}
		if b.reserve("s", 1, 20, now) != budgetSpent || b.reserve("other", 1, 20, now) != budgetOK {
			t.Error("the budget is not per server")
		}
	})
	t.Run("forgets a server with nothing booked", func(t *testing.T) {
		var b leaverBudget
		now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
		b.reserve("s", 2, 20, now)
		b.refund("s", 2)
		if _, ok := b.spent["s"]; ok {
			t.Error("a refund to nothing kept the server")
		}
		b.reserve("t", 2, 20, now)
		if b.reserve("t", 0, 20, now.Add(leaverBudgetSpan)) != budgetOK {
			t.Fatal("nothing booked")
		}
		if _, ok := b.spent["t"]; ok {
			t.Error("a server whose bookings aged out was kept")
		}
	})
}

// Another team's row for the same server with another key still counts
// its people as current: the link is the install id and address alone.
func TestNetworkLeaverRevokeOtherKeySameServer(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	f.e.addAccount("other@example.test", "the other lead's long password", false)
	other := f.e.browser("192.0.2.89")
	other.mustSignIn("other@example.test", "the other lead's long password")
	g2 := newFakeGateway(t, gwKeyB, strings.Repeat("e", 32))
	other.mustAddInstall("Their own box", g2.URL(), gwKeyB)
	acct, err := f.e.store.AccountByEmail("other@example.test")
	if err != nil {
		t.Fatal(err)
	}
	id, err := newRowID()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := f.e.srv.sealer.Seal(id, []byte("another operator key"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.e.store.db.Exec(`INSERT INTO installs (`+installInsertColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, teamOf(t, f.e, acct.ID), acct.ID, "Same box, other key", f.g.URL(), f.g.installID, sealed, ts(f.e.clock.Now()), ""); err != nil {
		t.Fatal(err)
	}
	n := f.g.netNow()
	n.People = append(n.People, client.Device{ID: "vpn-other", Name: "Other laptop", Kind: client.DevicePerson, Member: subjectOf(acct.ID)})
	f.g.setNet(n)
	readAsSweep(t, f)
	if r := leaverRevokes(f); len(r) != 0 {
		t.Errorf("revoked %v", r)
	}
}

// A session holds at most netOncePerSession one-time values at once;
// another session is not held by it.
func TestNetworkCreateOncePerSession(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	for i := 0; i < netOncePerSession; i++ {
		if code, _ := netPost(f.dev, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"Phone " + strconv.Itoa(i)}}); code != http.StatusCreated {
			t.Fatalf("create %d: %d", i, code)
		}
	}
	code, body := netPost(f.dev, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"One more"}})
	if code != http.StatusTooManyRequests || !strings.Contains(body, netOnceFull) {
		t.Fatalf("%d %s", code, body)
	}
	// The cap frees itself as values age out, over up to 10 minutes.
	if !strings.Contains(body, "Try again in a few minutes.") {
		t.Errorf("past the session's cap: %d", code)
	}
	if code, _ := netPost(f.admin, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"Boss phone"}}); code != http.StatusCreated {
		t.Errorf("another session: %d", code)
	}
}

// Two teams that each added the same server keep their own people's
// devices: neither team's reads revoke the other's.
func TestNetworkLeaverRevokeTwoTeamsOneServer(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	f.e.addAccount("other@example.test", "the other lead's long password", false)
	other := f.e.browser("192.0.2.88")
	other.mustSignIn("other@example.test", "the other lead's long password")
	otherIn := other.mustAddInstall("Their box", f.g.URL(), gwKeyA)
	acct, err := f.e.store.AccountByEmail("other@example.test")
	if err != nil {
		t.Fatal(err)
	}
	n := f.g.netNow()
	n.People = append(n.People, client.Device{ID: "vpn-other", Name: "Other laptop", Kind: client.DevicePerson, Member: subjectOf(acct.ID)})
	f.g.setNet(n)
	readAsSweep(t, f)
	ot, err := f.e.store.Install(teamOf(t, f.e, acct.ID), otherIn)
	if err != nil {
		t.Fatal(err)
	}
	f.e.srv.netReads.drop(ot.ID)
	if _, err := f.e.srv.readNetwork(t.Context(), &ot, false); err != nil {
		t.Fatal(err)
	}
	if r := leaverRevokes(f); len(r) != 0 {
		t.Errorf("revoked %v", r)
	}
	if len(f.g.netNow().People) != 3 {
		t.Errorf("devices left: %v", f.g.netNow().People)
	}
}

// A create the server failed partway (a 5xx) keeps the form's value used
// and says to check the list; a refusal (4xx) frees it. Each form has its
// own value; the store refuses new values past its cap.
func TestNetworkCreateOnceEdges(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	page := f.admin.do("GET", f.netPath(), nil).Body.String()
	cv, vv := onceFor(page, "/connectors"), onceFor(page, "/vpn")
	if cv == "" || vv == "" || cv == vv {
		t.Fatalf("the forms' values %q %q", cv, vv)
	}
	f.g.mu.Lock()
	f.g.net.createFail = http.StatusInternalServerError
	f.g.mu.Unlock()
	code, body := netPost(f.admin, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"Phone"}, "once": {vv}})
	if code != http.StatusBadGateway || !strings.Contains(html.UnescapeString(body), netMaybeMade) {
		t.Errorf("a 5xx: %d", code)
	}
	f.g.mu.Lock()
	f.g.net.createFail = 0
	f.g.mu.Unlock()
	if code, _ := netPost(f.admin, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"Phone"}, "once": {vv}}); code != http.StatusConflict {
		t.Errorf("sent again after a 5xx: %d", code)
	}
	// The connector form's own value still works.
	if code, _ := netPost(f.admin, f.netPath(), f.netPath()+"/connectors", url.Values{"name": {"Branch"}, "once": {cv}}); code != http.StatusCreated {
		t.Errorf("the connector form: %d", code)
	}
	// Full: a new value is refused, plainly.
	f.e.srv.netOnces.mu.Lock()
	if f.e.srv.netOnces.seen == nil {
		f.e.srv.netOnces.seen = map[string]onceUse{}
	}
	for i := len(f.e.srv.netOnces.seen); i < netOnceMax; i++ {
		f.e.srv.netOnces.seen["filler"+strconv.Itoa(i)] = onceUse{at: f.e.clock.Now(), session: "someone else"}
	}
	f.e.srv.netOnces.mu.Unlock()
	before := len(f.g.netNow().People)
	code, body = netPost(f.admin, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"Phone"}})
	if code != http.StatusTooManyRequests || !strings.Contains(body, netOnceFull) || len(f.g.netNow().People) != before {
		t.Errorf("past the cap: %d", code)
	}
	f.e.clock.Advance(netOnceLife)
	if code, _ := netPost(f.admin, f.netPath(), f.netPath()+"/vpn", url.Values{"name": {"Phone"}}); code != http.StatusCreated {
		t.Errorf("once the old values expire: %d", code)
	}
}

// When whether a leaver was invited back cannot be read, the sweep
// revokes nothing and tries again.
func TestMemberDropUnknownBackRevokesNothing(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	team := teamOf(t, f.e, f.adminID)
	if _, err := f.e.store.db.Exec(`ALTER TABLE memberships RENAME TO memberships_away`); err != nil {
		t.Fatal(err)
	}
	before := len(leaverRevokes(f))
	_, vpnOK := f.e.srv.dropFromTeamApps(t.Context(), memberDrop{TeamID: team, AccountID: f.devID})
	if vpnOK || len(leaverRevokes(f)) != before {
		t.Errorf("revoked on an unknown: ok %v %v", vpnOK, leaverRevokes(f))
	}
}

// The sweep reads a server once, however many of the team's rows it has.
func TestNetworkReconcileOncePerServer(t *testing.T) {
	f := netTeam(t)
	seedLegacyInstall(t, f.e, teamOf(t, f.e, f.adminID), f.devID, "Boss box again", f.g)
	turnOn(t, f)
	before := len(f.g.netCalls())
	f.e.srv.reconcileNetworks(t.Context())
	reads := 0
	for _, c := range f.g.netCalls()[before:] {
		if c == "GET /api/network" {
			reads++
		}
	}
	if reads != 1 {
		t.Errorf("reads %d", reads)
	}
}

// networkAt has f's server check in as running version ("" : never
// checked in, with no release taken for it).
func networkAt(t *testing.T, f *appTeam, version string) {
	t.Helper()
	if version == "" {
		f.e.srv.uncheckedGatewayVersion = ""
		return
	}
	if err := f.e.store.recordCheckin(f.adminIn, version, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
}

// The whole feature follows the server's release: below
// minNetworkGatewayVersion, or when the release is not known, nothing of
// it shows anywhere, its routes answer 404, and nothing calls the server's
// network, the sweep included. At the minimum, all of it works.
func TestNetworkFollowsGatewayVersion(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		shown         bool
	}{
		{"older", "v0.3.44", false},
		{"unknown", "", false},
		{"minimum", minNetworkGatewayVersion, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := netTeam(t)
			privID, _ := controlApp(t, f, "uptime-kuma", "crm", "running")
			f.g.changeApp(privID, func(a *gateway.App) { a.AllowMode, a.AllowFrom = client.AllowTunnel, []gateway.AllowEntry{} })
			openID, openPath := controlApp(t, f, "uptime-kuma", "wiki", "running")
			f.g.changeApp(openID, func(a *gateway.App) { a.AllowMode, a.AllowFrom = gateway.AllowAnyone, []gateway.AllowEntry{} })
			// The console's copy says on: only the release hides it.
			if err := f.e.store.noteNetwork([]string{f.adminIn}, f.g.netNow(), f.e.clock.Now()); err != nil {
				t.Fatal(err)
			}
			networkAt(t, f, tc.version)
			before := len(f.g.netCalls())

			team := f.admin.do("GET", "/team", nil).Body.String()
			if got := strings.Contains(team, `id="h-team-network"`); got != tc.shown {
				t.Errorf("the Team switch shown %v", got)
			}
			if got := f.admin.do("GET", f.netPath(), nil).Code == http.StatusOK; got != tc.shown {
				t.Errorf("the tab answers %v", got)
			}
			if rec := f.dev.do("GET", f.netPath()+"/me", nil); (rec.Code == http.StatusOK) != tc.shown || (!tc.shown && rec.Code != http.StatusNotFound) {
				t.Errorf("/network/me: %d", rec.Code)
			}
			if !tc.shown {
				tok := f.admin.csrf("/team")
				for _, p := range []string{"/switch", "/vpn", "/connectors", "/office", "/vpn/vpn-dev/revoke", "/connectors/conn-a/remove"} {
					if rec := f.admin.do("POST", f.netPath()+p, url.Values{"csrf": {tok}, "enabled": {"off"}, "name": {"X"}}); rec.Code != http.StatusNotFound {
						t.Errorf("POST %s: %d", p, rec.Code)
					}
				}
			}
			over := f.admin.do("GET", "/installs/"+f.adminIn, nil).Body.String()
			if got := strings.Contains(over, "Private network</a>"); got != tc.shown {
				t.Errorf("the sidebar tab shown %v", got)
			}
			if got := strings.Contains(over, "data-vpn"); got != tc.shown {
				t.Errorf("the header line shown %v", got)
			}
			list := f.admin.do("GET", "/installs/"+f.adminIn+"/apps", nil).Body.String()
			if got := strings.Contains(list, `pill-plain">`+netPrivateBadge+`</span>`); got != tc.shown {
				t.Errorf("the badge shown %v", got)
			}
			if got := strings.Contains(reachCard(t, f.admin.do("GET", openPath, nil).Body.String()), netReachChoice); got != tc.shown {
				t.Errorf("the reach choice shown %v", got)
			}
			// The sweep: a leaver's device, and a read of the server.
			leaverDevices(t, f)
			f.e.srv.SweepIssuers(t.Context())
			revoked := !slices.ContainsFunc(f.g.netNow().People, func(d client.Device) bool { return d.Member == subjectOf(f.devID) })
			if revoked != tc.shown {
				t.Errorf("the sweep revoked %v", revoked)
			}
			if !tc.shown && len(f.g.netCalls()) != before {
				t.Errorf("network calls to an older server: %v", f.g.netCalls()[before:])
			}
		})
	}
}

// Removing a member from a team whose server's release has no network
// revokes nothing there and counts as done; once the server reaches the
// release, its next read revokes the device of anyone removed meanwhile.
func TestNetworkLeaverCaughtWhenServerUpgrades(t *testing.T) {
	f := netTeam(t)
	networkAt(t, f, "v0.3.44")
	tok := f.admin.csrf("/team")
	if rec := f.admin.do("POST", "/team/members/"+strconv.FormatInt(f.devID, 10)+"/remove", url.Values{"csrf": {tok}}); rec.Code != http.StatusOK {
		t.Fatalf("remove: %d", rec.Code)
	}
	f.e.srv.SweepIssuers(t.Context())
	if drops, _ := f.e.store.memberDrops(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), 10); len(drops) != 0 {
		t.Fatalf("an older server keeps the removal open: %+v", drops)
	}
	if len(f.g.netCalls()) != 0 {
		t.Fatalf("calls to an older server: %v", f.g.netCalls())
	}
	f.e.clock.Advance(time.Minute)
	networkAt(t, f, minNetworkGatewayVersion)
	f.e.srv.SweepIssuers(t.Context())
	if slices.ContainsFunc(f.g.netNow().People, func(d client.Device) bool { return d.Member == subjectOf(f.devID) }) {
		t.Fatal("the leaver's device lives on after the upgrade")
	}
	if !slices.ContainsFunc(f.g.netNow().People, func(d client.Device) bool { return d.Member == subjectOf(f.adminID) }) {
		t.Error("a member's device was revoked")
	}
}

// An app already reached only through the network, on a server whose
// release has no network or is not known, never becomes public by
// accident: its card keeps the choice, locked, with why; saving the card
// for anything else sends no change of how it is reached; and its other
// reach forms are refused.
func TestNetworkPrivateAppLockedOnOldServer(t *testing.T) {
	for _, version := range []string{"v0.3.44", ""} {
		t.Run("version "+version, func(t *testing.T) {
			for _, door := range []bool{true, false} {
				f := newAppTeam(t)
				appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
				f.g.changeApp(appID, func(a *gateway.App) {
					a.AllowMode, a.AllowFrom = client.AllowTunnel, []gateway.AllowEntry{}
					if door {
						a.Access = gateway.AccessAnyone
					}
				})
				if door {
					readyDoor(t, f.e, teamOf(t, f.e, f.adminID), f.adminIn)
				}
				networkAt(t, f, version)
				card := html.UnescapeString(reachCard(t, f.admin.do("GET", path, nil).Body.String()))
				if !strings.Contains(card, netReachChoice) || !strings.Contains(card, netLockedText) || !strings.Contains(card, "checked disabled> "+netReachChoice) {
					t.Errorf("door %v: the card: %s", door, card)
				}
				if strings.Contains(card, "private_shown") {
					t.Errorf("door %v: a locked box says it was drawn", door)
				}
				if door {
					// Saving the card for its access only; and a forged
					// explicit Anyone: neither changes how it is reached.
					for _, form := range []url.Values{
						{"action": {"who"}, "access": {"members"}},
						{"action": {"who"}, "access": {"anyone"}, "private_shown": {"1"}},
						{"action": {"who"}, "access": {"anyone"}, "networks": {"on"}, "private_shown": {"1"}},
					} {
						reachPost(f.admin, path, form)
					}
				}
				for _, form := range []url.Values{
					{"action": {"mode"}, "mode": {gateway.AllowAnyone}},
					{"action": {"add"}, "cidr": {"203.0.113.0/24"}},
				} {
					if r := reachPost(f.admin, path, form); r.code != http.StatusConflict {
						t.Errorf("door %v: %v: %d", door, form, r.code)
					}
				}
				if got := f.g.allowChanges(); len(got) != 0 {
					t.Errorf("door %v: sent %v", door, got)
				}
			}
		})
	}
}

// The member drop sweep counts a server whose release is known to be
// older as done for VPN devices, and one that never checked in (it cannot
// run the network release), and tries one whose release is not a release
// again.
func TestMemberDropOldDoneUnknownRetried(t *testing.T) {
	for _, tc := range []struct {
		version string
		done    bool
	}{{"v0.3.44", true}, {"", true}, {"not-a-release", false}} {
		t.Run("version "+tc.version, func(t *testing.T) {
			f := netTeam(t)
			if tc.version == "not-a-release" {
				if err := f.e.store.recordCheckin(f.adminIn, tc.version, f.e.clock.Now()); err != nil {
					t.Fatal(err)
				}
			} else {
				networkAt(t, f, tc.version)
			}
			_, vpnOK := f.e.srv.dropFromTeamApps(t.Context(), memberDrop{TeamID: teamOf(t, f.e, f.adminID), AccountID: f.devID})
			if vpnOK != tc.done {
				t.Errorf("done %v, want %v", vpnOK, tc.done)
			}
			if never := strings.Contains(f.e.log.String(), "never checked in"); never != (tc.version == "") {
				t.Errorf("never checked in said %v", never)
			}
			if len(f.g.netCalls()) != 0 {
				t.Errorf("calls %v", f.g.netCalls())
			}
		})
	}
}

// The release that gates the network is read from this team's own rows
// of the server: another team's check-in never decides it.
func TestNetworkVersionFromOwnTeam(t *testing.T) {
	f := netTeam(t)
	f.e.srv.uncheckedGatewayVersion = ""
	f.e.addAccount("other@example.test", "the other lead's long password", false)
	other := f.e.browser("192.0.2.90")
	other.mustSignIn("other@example.test", "the other lead's long password")
	otherIn := other.mustAddInstall("Their box", f.g.URL(), gwKeyA)
	if err := f.e.store.recordCheckin(otherIn, minNetworkGatewayVersion, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if f.e.srv.networkReady(t.Context(), ownIn(t, f)) {
		t.Error("another team's check-in made this team's server ready")
	}
	networkAt(t, f, "v0.3.44")
	f.e.clock.Advance(time.Minute)
	if err := f.e.store.recordCheckin(otherIn, minNetworkGatewayVersion, f.e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if f.e.srv.networkReady(t.Context(), ownIn(t, f)) {
		t.Error("another team's later check-in decided this team's release")
	}
	networkAt(t, f, minNetworkGatewayVersion)
	if !f.e.srv.networkReady(t.Context(), ownIn(t, f)) {
		t.Error("its own check-in at the minimum is not ready")
	}
}

// ownIn is the admin's own row of the server.
func ownIn(t *testing.T, f *appTeam) *Install {
	t.Helper()
	in, err := f.e.store.Install(teamOf(t, f.e, f.adminID), f.adminIn)
	if err != nil {
		t.Fatal(err)
	}
	return &in
}

// In one request the release check reads each server once: a second ask
// gives the first answer without a query; another request reads again.
// Outside a request (a sweep) every ask reads.
func TestNetworkStatusOncePerRequest(t *testing.T) {
	f := netTeam(t)
	f.e.srv.uncheckedGatewayVersion = ""
	networkAt(t, f, minNetworkGatewayVersion)
	req := withNetMemo(t.Context())
	if !f.e.srv.networkReady(req, ownIn(t, f)) {
		t.Fatal("not ready at the minimum")
	}
	networkAt(t, f, "v0.0.1")
	if !f.e.srv.networkReady(req, ownIn(t, f)) {
		t.Error("the same request read the release again")
	}
	if f.e.srv.networkReady(withNetMemo(t.Context()), ownIn(t, f)) {
		t.Error("another request kept the first request's answer")
	}
	if f.e.srv.networkReady(t.Context(), ownIn(t, f)) {
		t.Error("outside a request the answer was kept")
	}
	var got *netMemo
	f.e.srv.trace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = netMemoOf(r.Context())
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if got == nil {
		t.Error("a request has no memo")
	}
}

// On an app reached only through the network, adding a network is not
// drawn as a limit: the card says it moves the app to Only these networks
// and opens it to those ranges from the internet, and the add asks for
// that choice. An add without it is refused with nothing sent.
func TestNetworkAddOnPrivateAppSaysItMoves(t *testing.T) {
	f := newAppTeam(t)
	appID, path := controlApp(t, f, "uptime-kuma", "crm", "running")
	f.g.changeApp(appID, func(a *gateway.App) { a.AllowMode, a.AllowFrom = client.AllowTunnel, []gateway.AllowEntry{} })
	f.g.setNet(client.Network{Enabled: true, Connectors: []client.Device{{ID: "c1", Name: "Office", Kind: client.DeviceConnector}}})
	turnOn(t, f)
	card := html.UnescapeString(reachCard(t, f.admin.do("GET", path, nil).Body.String()))
	if strings.Contains(card, "Adding a network limits") {
		t.Errorf("a private app's card says adding limits it: %s", card)
	}
	if !strings.Contains(card, netMoveOutText("crm")) || !strings.Contains(card, `name="mode" value="networks" required`) {
		t.Errorf("no plain line and choice: %s", card)
	}
	res := reachPost(f.admin, path, url.Values{"action": {"add"}, "cidr": {"203.0.113.0/24"}})
	if res.code != http.StatusBadRequest || !strings.Contains(html.UnescapeString(res.body), netMoveOutRefusal) {
		t.Fatalf("an add without the choice: %d", res.code)
	}
	if got := f.g.allowChanges(); len(got) != 0 {
		t.Fatalf("sent %v", got)
	}
	if res := reachPost(f.admin, path, url.Values{"action": {"add"}, "mode": {gateway.AllowNetworks}, "cidr": {"203.0.113.0/24"}}); res.code != http.StatusSeeOther {
		t.Fatalf("an add with the choice: %d %s", res.code, res.body)
	}
	if got := f.g.allowChanges(); len(got) != 1 || !strings.HasPrefix(got[0], gateway.AllowNetworks+" ") {
		t.Fatalf("sent %v", got)
	}
}

// Never checked in is not ready (the UI gate stays shut) but differs from
// a check-in that could not be read, which stays unknown.
func TestNetworkStatusNeverCheckedInAndReadError(t *testing.T) {
	f := netTeam(t)
	f.e.srv.uncheckedGatewayVersion = ""
	in := ownIn(t, f)
	if got := f.e.srv.networkStatus(t.Context(), in); got != networkNever {
		t.Fatalf("never checked in: %d", got)
	}
	if f.e.srv.networkReady(t.Context(), in) {
		t.Error("never checked in is ready")
	}
	if _, err := f.e.store.db.Exec(`ALTER TABLE installs RENAME COLUMN checkin_version TO cv_gone`); err != nil {
		t.Fatal(err)
	}
	if got := f.e.srv.networkStatus(t.Context(), in); got != networkUnknown {
		t.Errorf("a read error: %d, want unknown", got)
	}
}

// Before Get my VPN setup the page says, in order, the three ways people
// reach a private app: in the office, their own VPN, or the free app.
func TestNetworkSetupWays(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	for _, b := range []*browser{f.admin, f.dev} {
		text := html.UnescapeString(visibleText(b.do("GET", f.netPath(), nil).Body.String()))
		at := 0
		for _, w := range append(slices.Clone(netWays[:]), "Get my VPN setup") {
			i := strings.Index(text[at:], w)
			if i < 0 {
				t.Fatalf("%q missing or out of order: %s", w, text)
			}
			at += i + len(w)
		}
	}
}

// A release read that failed is not kept for the request: the next ask in
// the same request reads again and gives the real answer.
func TestNetworkStatusMemoSkipsReadErrors(t *testing.T) {
	f := netTeam(t)
	f.e.srv.uncheckedGatewayVersion = ""
	networkAt(t, f, minNetworkGatewayVersion)
	in := ownIn(t, f)
	req := withNetMemo(t.Context())
	if _, err := f.e.store.db.Exec(`ALTER TABLE installs RENAME COLUMN checkin_version TO cv_gone`); err != nil {
		t.Fatal(err)
	}
	if got := f.e.srv.networkStatus(req, in); got != networkUnknown {
		t.Fatalf("a read error: %d", got)
	}
	if _, err := f.e.store.db.Exec(`ALTER TABLE installs RENAME COLUMN cv_gone TO checkin_version`); err != nil {
		t.Fatal(err)
	}
	if got := f.e.srv.networkStatus(req, in); got != networkReadyNow {
		t.Errorf("after the error the request kept it: %d", got)
	}
}

// While a server's leaver revokes are held, its only users leaving is
// not said as revoking: nothing is.
func TestNetworkLeaverSmallServerHeldSaysNothing(t *testing.T) {
	f := netTeam(t)
	turnOn(t, f)
	in := ownIn(t, f)
	b := &f.e.srv.leaverBudget
	b.mu.Lock()
	b.held, b.spent = map[string]time.Time{in.InstallID + " " + in.URL: f.e.clock.Now().Add(time.Hour)}, map[string][]time.Time{}
	b.mu.Unlock()
	netPeople(f, 1, 0)
	leaverDevices(t, f)
	readAsSweep(t, f)
	if r := leaverRevokes(f); len(r) != 0 {
		t.Fatalf("revoked while held: %v", r)
	}
	if strings.Contains(f.e.log.String(), "only VPN") {
		t.Error("said it revokes while held")
	}
}

// The count line under the page's intro says how many connectors there
// are, how many are connected, and the VPN devices the viewer sees.
func TestNetworkCountLine(t *testing.T) {
	for _, tc := range []struct {
		conns, connected, devices int
		want                      string
	}{
		{2, 1, 2, "2 connectors, 1 connected · 2 VPN devices"},
		{1, 0, 1, "1 connector, 0 connected · 1 VPN device"},
		{0, 0, 0, "0 connectors · 0 VPN devices"},
	} {
		if got := netCountLine(tc.conns, tc.connected, tc.devices); got != tc.want {
			t.Errorf("netCountLine(%d, %d, %d) = %q, want %q", tc.conns, tc.connected, tc.devices, got, tc.want)
		}
	}
}
