package console

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
)

// serverIP is the fake stack's public address in these tests.
const serverIP = "93.184.216.34"

// fakeNames answers the console's lookups and certificate probes.
type fakeNames struct {
	mu      sync.Mutex
	names   map[string][]string
	certs   map[string]bool
	probed  []string
	lookups []string
}

func (d *fakeNames) install(s *Server) {
	s.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.lookups = append(d.lookups, host)
		var out []netip.Addr
		for _, a := range d.names[host] {
			out = append(out, netip.MustParseAddr(a))
		}
		if len(out) == 0 {
			return nil, errors.New("no such host")
		}
		return out, nil
	}
	s.probeCert = func(_ context.Context, host string) bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		d.probed = append(d.probed, host)
		return d.certs[host]
	}
}

func (d *fakeNames) set(host string, addrs ...string) {
	d.mu.Lock()
	d.names[host] = addrs
	d.mu.Unlock()
}

func newDomainTeam(t *testing.T) (*appTeam, *fakeNames, string) {
	t.Helper()
	f := newAppTeam(t)
	d := &fakeNames{names: map[string][]string{"127.0.0.1": {serverIP}}, certs: map[string]bool{"status.example.test": true}}
	d.install(f.e.srv)
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	f.g.mu.Lock()
	f.g.apps[0].State, f.g.apps[0].Placed, f.g.apps[0].Hosts = "running", true, []string{"status.example.test"}
	f.g.mu.Unlock()
	return f, d, appID
}

func TestAppDomainAddCheckAndRemove(t *testing.T) {
	f, d, appID := newDomainTeam(t)
	base := "/installs/" + f.devIn + "/apps/" + appID + "/domains"

	// The page lists the hosts with their certificates, and no IP.
	page := f.dev.do("GET", base, nil)
	body := page.Body.String()
	if page.Code != http.StatusOK || !strings.Contains(body, "status.example.test") || !strings.Contains(body, "Certificate issued") {
		t.Fatalf("domains page: %d\n%s", page.Code, body)
	}
	if strings.Contains(body, serverIP) {
		t.Fatal("the domains page shows the server's IP before a domain is being added")
	}

	tok := f.dev.csrf(base)
	post := func(action, host string) (int, string) {
		rec := f.dev.do("POST", base, url.Values{"csrf": {tok}, "action": {action}, "host": {host}})
		return rec.Code, rec.Body.String()
	}

	// Names the console refuses, before the gateway hears of them.
	for _, bad := range []string{"", "localhost", "metadata.google.internal", "169.254.169.254", "10.0.0.1.sslip.io",
		"*.acme.org", "hatchyard.acme.org", "status.example.test", "a b.acme.org", "acme", "x.test", "console.example.test"} {
		if code, _ := post("add", bad); code != http.StatusBadRequest {
			t.Errorf("add %q: %d, want 400", bad, code)
		}
	}
	if len(f.g.hostSets) != 0 {
		t.Fatal("a refused name reached the gateway")
	}

	// Add: the record to create, with the server's IP, and Check DNS.
	code, body := post("add", "Status.Acme.org.")
	if code != http.StatusOK || !strings.Contains(body, serverIP) || !strings.Contains(body, "status.acme.org") || !strings.Contains(body, `value="check"`) {
		t.Fatalf("add: %d\n%s", code, body)
	}
	if len(f.g.hostSets) != 0 || len(f.g.queued) != 1 {
		t.Fatal("adding changed the stack before DNS was checked")
	}

	// The name points elsewhere: nothing changes.
	d.set("status.acme.org", "198.51.100.200")
	code, body = post("check", "status.acme.org")
	if code != http.StatusOK || !strings.Contains(body, "points somewhere other than this server") || len(f.g.hostSets) != 0 {
		t.Fatalf("check elsewhere: %d\n%s", code, body)
	}
	// Half of it elsewhere (an old AAAA record) is still a mismatch.
	d.set("status.acme.org", serverIP, "2001:db8::1")
	if code, body = post("check", "status.acme.org"); len(f.g.hostSets) != 0 {
		t.Fatalf("check half: %d\n%s", code, body)
	}

	// It points here: the domain is kept on the app and the app deployed.
	d.set("status.acme.org", serverIP)
	code, body = post("check", "status.acme.org")
	if code != http.StatusOK || !strings.Contains(body, "is added to status") {
		t.Fatalf("check: %d\n%s", code, body)
	}
	if len(f.g.hostSets) != 1 || !slices.Equal(f.g.hostSets[0], []string{"status.acme.org"}) {
		t.Fatalf("host sets %v", f.g.hostSets)
	}
	last := f.g.queued[len(f.g.queued)-1]
	if last.Kind != "recipe" || last.Action != "upgrade" || last.App != appID {
		t.Fatalf("queued %+v", last)
	}
	if !strings.Contains(body, "Waiting for the next deploy") {
		t.Fatalf("the new domain is not shown as waiting:\n%s", body)
	}

	// Once served, its certificate is probed; until issued it waits.
	f.g.mu.Lock()
	f.g.apps[0].Hosts = []string{"status.example.test", "status.acme.org"}
	f.g.mu.Unlock()
	body = f.dev.do("GET", base, nil).Body.String()
	if !strings.Contains(body, "Waiting for the certificate") {
		t.Fatalf("no waiting certificate:\n%s", body)
	}
	d.mu.Lock()
	d.certs["status.acme.org"] = true
	probed := slices.Clone(d.probed)
	d.mu.Unlock()
	if !slices.Contains(probed, "status.acme.org") {
		t.Fatalf("probed %v", probed)
	}
	if body = f.dev.do("GET", base, nil).Body.String(); strings.Count(body, "Certificate issued") != 2 {
		t.Fatalf("certificates:\n%s", body)
	}

	// A second app may not take it.
	if code, _ := post("add", "status.acme.org"); code != http.StatusBadRequest {
		t.Fatalf("add again: %d", code)
	}

	// Remove: the list without it, and a deploy.
	queued := len(f.g.queued)
	code, body = post("remove", "status.acme.org")
	if code != http.StatusOK || len(f.g.hostSets) != 2 || len(f.g.hostSets[1]) != 0 || len(f.g.queued) != queued+1 {
		t.Fatalf("remove: %d %v\n%s", code, f.g.hostSets, body)
	}
	// Only a domain of the app's own can be removed.
	if code, _ := post("remove", "status.example.test"); code != http.StatusBadRequest {
		t.Fatalf("remove a platform host: %d", code)
	}
}

// A contributor sees the domains but not the server's IP, and cannot add
// or remove one.
func TestContributorCannotChangeDomains(t *testing.T) {
	f, d, appID := newDomainTeam(t)
	d.set("status.acme.org", serverIP)
	base := "/installs/" + f.conIn + "/apps/" + appID + "/domains"
	page := f.con.do("GET", base, nil)
	if body := page.Body.String(); page.Code != http.StatusOK || strings.Contains(body, serverIP) || strings.Contains(body, `value="add"`) {
		t.Fatalf("contributor page: %d\n%s", page.Code, body)
	}
	tok := f.con.csrf(base)
	for _, action := range []string{"add", "check", "remove"} {
		rec := f.con.do("POST", base, url.Values{"csrf": {tok}, "action": {action}, "host": {"status.acme.org"}})
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), serverIP) {
			t.Errorf("contributor %s: %d", action, rec.Code)
		}
	}
	if rec := f.con.do("POST", "/installs/"+f.conIn+"/domain", url.Values{"csrf": {tok}, "base": {"apps.acme.org"}}); rec.Code != http.StatusForbidden {
		t.Errorf("contributor base domain: %d", rec.Code)
	}
	if body := f.con.do("GET", "/installs/"+f.conIn+"/edit", nil).Body.String(); strings.Contains(body, serverIP) {
		t.Error("the contributor's settings show the server's IP")
	}
	if len(f.g.hostSets) != 0 {
		t.Fatal("a contributor changed the stack")
	}
}

// With a base domain, a new app also gets <app>.<base>, and the settings
// show admins and developers the wildcard record.
func TestBaseDomain(t *testing.T) {
	f, _, _ := newDomainTeam(t)
	settings := "/installs/" + f.devIn + "/edit"
	tok := f.dev.csrf(settings)
	for _, bad := range []string{"*.acme.org", "localhost", "10.0.0.1.sslip.io", "hatchyard.acme.org", "example.test"} {
		if rec := f.dev.do("POST", "/installs/"+f.devIn+"/domain", url.Values{"csrf": {tok}, "base": {bad}}); rec.Code != http.StatusBadRequest {
			t.Errorf("base %q: %d", bad, rec.Code)
		}
	}
	rec := f.dev.do("POST", "/installs/"+f.devIn+"/domain", url.Values{"csrf": {tok}, "base": {"Apps.Acme.org"}})
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, "*.apps.acme.org") || !strings.Contains(body, serverIP) {
		t.Fatalf("set base: %d\n%s", rec.Code, body)
	}
	if code, _ := installApp(f.dev, f.devIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"web"}, "size": {"small"}}); code != http.StatusSeeOther {
		t.Fatalf("install: %d", code)
	}
	in := f.g.appInputs[len(f.g.appInputs)-1]
	if !slices.Equal(in.ExtraHosts, []string{"web.apps.acme.org"}) {
		t.Fatalf("extra hosts %v", in.ExtraHosts)
	}
	// Cleared, new apps get none.
	f.dev.do("POST", "/installs/"+f.devIn+"/domain", url.Values{"csrf": {tok}, "base": {""}})
	installApp(f.dev, f.devIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"web2"}, "size": {"small"}})
	if in := f.g.appInputs[len(f.g.appInputs)-1]; len(in.ExtraHosts) != 0 {
		t.Fatalf("extra hosts after clearing %v", in.ExtraHosts)
	}
}

// A stack is shown by its name and domain. An ordered server's address
// (yard.<ip>.sslip.io) and its IP appear nowhere but on Connect your AI,
// which says plainly that the name holds the IP, and under Technical
// details for site admins.
func TestStackPagesHideTheIP(t *testing.T) {
	e := newInstallEnv(t)
	const ip = "203.0.113.77"
	admin := e.addAccount("site@example.test", "a long test password", true)
	user := e.addAccount("user@example.test", "a long test password", false)
	mk := func(acct int64, id string) {
		sealed, err := e.srv.sealer.Seal(id, []byte(gwKeyA))
		if err != nil {
			t.Fatal(err)
		}
		if err := e.store.CreateInstall(Install{ID: id, AccountID: acct, Name: "Droplet box", URL: sslipGatewayURL(ip),
			InstallID: gwInstallID, SealedKey: sealed, CreatedAt: e.clock.Now(), PinIP: ip}); err != nil {
			t.Fatal(err)
		}
	}
	userIn, adminIn := strings.Repeat("a", 32), strings.Repeat("b", 32)
	mk(user, userIn)
	mk(admin, adminIn)

	ub := e.browser("192.0.2.140")
	ub.mustSignIn("user@example.test", "a long test password")
	for _, p := range []string{"/", "/apps", "/marketplace", "/installs/" + userIn, "/installs/" + userIn + "/edit", "/installs/" + userIn + "/remove",
		"/installs/" + userIn + "/apps", "/installs/" + userIn + "/market", "/installs/" + userIn + "/calls", "/installs/" + userIn + "/scans"} {
		rec := ub.do("GET", p, nil)
		body := rec.Body.String()
		if strings.Contains(body, ip) || strings.Contains(body, gwInstallID) {
			t.Errorf("%s shows the IP or the install id", p)
		}
		if strings.Contains(body, "Technical details") {
			t.Errorf("%s shows technical details to a member", p)
		}
	}
	if body := ub.do("GET", "/", nil).Body.String(); !strings.Contains(body, "No domain yet") {
		t.Error("the stack list does not say the stack has no domain")
	}
	keys := ub.do("GET", "/installs/"+userIn+"/keys", nil).Body.String()
	if !strings.Contains(keys, "https://yard."+ip+".sslip.io/mcp") || !strings.Contains(keys, "Add your own domain") || !strings.Contains(keys, "read the server") {
		t.Errorf("Connect your AI on an sslip stack:\n%s", keys)
	}

	ab := e.browser("192.0.2.141")
	ab.mustSignIn("site@example.test", "a long test password")
	body := ab.do("GET", "/installs/"+adminIn, nil).Body.String()
	tech := strings.Index(body, "Technical details")
	if tech < 0 || !strings.Contains(body[tech:], ip) || strings.Contains(body[:tech], ip) {
		t.Errorf("the site admin's overview: technical details at %d", tech)
	}
}

func TestStackDomainOf(t *testing.T) {
	for _, tc := range []struct {
		url, domain string
		ip          bool
	}{
		{"https://yard.example.org", "example.org", false},
		{"https://yard.203.0.113.7.sslip.io", "203.0.113.7.sslip.io", true},
		{"https://yard.203-0-113-7.nip.io", "203-0-113-7.nip.io", true},
		{"https://203.0.113.7", "", true},
		{"https://[2001:db8::1]", "", true},
		{"https://gw.box-10-0-0-1.example.org", "gw.box-10-0-0-1.example.org", true},
	} {
		d, ip := stackDomainOf(tc.url)
		if (ip != tc.ip) || (!tc.ip && d != tc.domain) {
			t.Errorf("%s: %q %v", tc.url, d, ip)
		}
	}
}

// The certificate probe dials only public addresses.
func TestPublicOnly(t *testing.T) {
	for _, a := range []string{"127.0.0.1:443", "10.0.0.5:443", "169.254.169.254:443", "[::1]:443", "[fd00:ec2::254]:443", "192.168.1.1:443", "100.100.100.200:443"} {
		if publicOnly(a) == nil {
			t.Errorf("%s passed", a)
		}
	}
	if err := publicOnly(serverIP + ":443"); err != nil {
		t.Errorf("a public address: %v", err)
	}
}
