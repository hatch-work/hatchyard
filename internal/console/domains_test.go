package console

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// serverIP is the fake stack's public address in these tests (a public
// one: the console ignores documentation ranges), and wsDomain its domain.
const (
	serverIP = "93.184.216.34"
	wsDomain = "ws.example.test"
)

// fakeNames answers the console's lookups, CNAME lookups, TXT lookups and
// certificate probes. A name with no entry of its own resolves through a
// "*.<parent>" entry, as a wildcard record does, and a CNAME is followed
// as a resolver follows it.
type fakeNames struct {
	mu     sync.Mutex
	names  map[string][]string
	cnames map[string]string
	txts   map[string][]string
	certs  map[string]bool
	probed []string
}

// entry is host's own entry in m, or its parent's wildcard entry.
func entry[V any](m map[string]V, host string) (V, bool) {
	if v, ok := m[host]; ok {
		return v, true
	}
	if _, parent, cut := strings.Cut(host, "."); cut {
		v, ok := m["*."+parent]
		return v, ok
	}
	var zero V
	return zero, false
}

// canonical follows host's CNAME chain to its end. d.mu is held.
func (d *fakeNames) canonical(host string) string {
	for i := 0; i < 8; i++ {
		next, ok := entry(d.cnames, host)
		if !ok {
			break
		}
		host = next
	}
	return host
}

func (d *fakeNames) install(s *Server) {
	s.lookupCNAME = func(_ context.Context, host string) (string, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.canonical(host) + ".", nil
	}
	s.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		addrs, _ := entry(d.names, d.canonical(host))
		var out []netip.Addr
		for _, a := range addrs {
			out = append(out, netip.MustParseAddr(a))
		}
		if len(out) == 0 {
			return nil, errors.New("no such host")
		}
		return out, nil
	}
	s.lookupTXT = func(_ context.Context, name string) ([]string, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if v, ok := d.txts[name]; ok {
			return v, nil
		}
		return nil, errors.New("no such record")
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

// cname points host at target with a CNAME record, in place of any
// address records it had; "" removes it.
func (d *fakeNames) cname(host, target string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cnames == nil {
		d.cnames = map[string]string{}
	}
	delete(d.names, host)
	if target == "" {
		delete(d.cnames, host)
		return
	}
	d.cnames[host] = target
}

func (d *fakeNames) txt(name string, values ...string) {
	d.mu.Lock()
	d.txts[name] = values
	d.mu.Unlock()
}

func (d *fakeNames) probes() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.probed)
}

// nameWorkspace gives the test's one workspace the name yard.<wsDomain>,
// as the console names one, with its connection still pinned to the fake
// gateway. Without a name of its own a workspace takes no custom domain.
func nameWorkspace(t *testing.T, e *testEnv, g *fakeGateway) {
	t.Helper()
	port := g.URL()[strings.LastIndex(g.URL(), ":"):]
	if _, err := e.store.db.Exec(`UPDATE installs SET url = ?, pin_ip = '127.0.0.1'`, "http://yard."+wsDomain+port); err != nil {
		t.Fatal(err)
	}
}

func newDomainTeam(t *testing.T) (*appTeam, *fakeNames, string) {
	t.Helper()
	f := newAppTeam(t)
	// The workspace is named yard.ws.example.test, with ws.example.test and
	// a wildcard under it, as the console names one; the connection stays
	// pinned to the fake gateway.
	nameWorkspace(t, f.e, f.g)
	d := &fakeNames{names: map[string][]string{"yard." + wsDomain: {serverIP}, wsDomain: {serverIP}, "*." + wsDomain: {serverIP}},
		txts: map[string][]string{}, certs: map[string]bool{"status." + wsDomain: true}}
	d.install(f.e.srv)
	code, appID := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("install: %d %s", code, appID)
	}
	f.g.mu.Lock()
	f.g.apps[0].State, f.g.apps[0].Placed, f.g.apps[0].Hosts = "running", true, []string{"status.ws.example.test"}
	f.g.mu.Unlock()
	return f, d, appID
}

// teamToken is the team's TXT proof token.
func teamToken(t *testing.T, f *appTeam) string {
	t.Helper()
	tok, err := f.e.store.TeamDomainToken(f.team(t), f.e.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

type domainPoster struct {
	b    *browser
	base string
	tok  string
}

func (p domainPoster) post(action, host string) (int, string) {
	rec := p.b.do("POST", p.base, url.Values{"csrf": {p.tok}, "action": {action}, "host": {host}})
	return rec.Code, rec.Body.String()
}

func TestAppDomainAddCheckAndRemove(t *testing.T) {
	f, d, appID := newDomainTeam(t)
	base := "/installs/" + f.devIn + "/apps/" + appID + "/domains"

	// The page lists the hosts with their certificates, and no IP.
	page := f.dev.do("GET", base, nil)
	body := page.Body.String()
	if page.Code != http.StatusOK || !strings.Contains(body, "status.ws.example.test") || !strings.Contains(body, "Certificate issued") {
		t.Fatalf("domains page: %d\n%s", page.Code, body)
	}
	if strings.Contains(body, serverIP) {
		t.Fatal("the domains page shows the server's IP before a domain is being added")
	}
	p := domainPoster{f.dev, base, f.dev.csrf(base)}

	// Names the console refuses, before the gateway hears of them.
	for _, bad := range []string{"", "localhost", "metadata.google.internal", "169.254.169.254", "10.0.0.1.sslip.io",
		"*.acme.org", "hatchyard.acme.org", "status.ws.example.test", "a b.acme.org", "acme", "x.test", "console.example.test"} {
		if code, _ := p.post("add", bad); code != http.StatusBadRequest {
			t.Errorf("add %q: %d, want 400", bad, code)
		}
	}
	if len(f.g.hostSets) != 0 {
		t.Fatal("a refused name reached the gateway")
	}

	// Add: a CNAME record to the app's own name in the workspace, the TXT
	// record with the team's token, and Check DNS. No address anywhere.
	token := teamToken(t, f)
	code, body := p.post("add", "Status.Acme.org.")
	if code != http.StatusOK || ipv4Re.MatchString(body) || !strings.Contains(body, "<td>CNAME</td><td><code>status.acme.org</code></td><td><code>status."+wsDomain+"</code>") || !strings.Contains(body, "_hatchyard-verify.status.acme.org") ||
		!strings.Contains(body, token) || !strings.Contains(body, `value="check"`) {
		t.Fatalf("add: %d\n%s", code, body)
	}
	if len(f.g.hostSets) != 0 || len(f.g.queued) != 1 {
		t.Fatal("adding changed the stack before DNS was checked")
	}

	// It points somewhere private: nothing changes, and the private
	// answer is never shown.
	d.set("status.acme.org", "10.1.2.3")
	d.txt("_hatchyard-verify.status.acme.org", token)
	code, body = p.post("check", "status.acme.org")
	if code != http.StatusOK || !strings.Contains(body, "points somewhere else") || strings.Contains(body, "10.1.2.3") || len(f.g.hostSets) != 0 {
		t.Fatalf("check private: %d\n%s", code, body)
	}
	// Half of it elsewhere (an old AAAA record) is still a mismatch.
	d.set("status.acme.org", serverIP, "2606:4700::1")
	if code, body = p.post("check", "status.acme.org"); len(f.g.hostSets) != 0 {
		t.Fatalf("check half: %d\n%s", code, body)
	}

	// It points here, but the TXT proof is missing or wrong: nothing
	// changes. A co-tenant on the same IP cannot claim the name.
	d.set("status.acme.org", serverIP)
	d.txt("_hatchyard-verify.status.acme.org", "hatchyard-verify-someone-else")
	code, body = p.post("check", "status.acme.org")
	if code != http.StatusOK || !strings.Contains(body, "_hatchyard-verify.status.acme.org") || !strings.Contains(body, "proves the name is yours") || len(f.g.hostSets) != 0 {
		t.Fatalf("check without proof: %d\n%s", code, body)
	}

	// Both, the name now a CNAME chain to the app's name in the
	// workspace: the domain is kept on the app and the app deployed.
	d.cname("status.acme.org", "edge.acme.org")
	d.cname("edge.acme.org", "status."+wsDomain)
	d.txt("_hatchyard-verify.status.acme.org", "some other record", token)
	code, body = p.post("check", "status.acme.org")
	if code != http.StatusOK || !strings.Contains(body, "is added to status") {
		t.Fatalf("check: %d\n%s", code, body)
	}
	if len(f.g.hostSets) != 1 || !slices.Equal(f.g.hostSets[0], []string{"status.acme.org"}) {
		t.Fatalf("host sets %v", f.g.hostSets)
	}
	if ok, _ := f.e.store.DomainVerified(f.team(t), "status.acme.org"); !ok {
		t.Fatal("the proof is not kept")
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
	f.g.apps[0].Hosts = []string{"status.ws.example.test", "status.acme.org"}
	f.g.mu.Unlock()
	if body = f.dev.do("GET", base, nil).Body.String(); !strings.Contains(body, "Waiting for the certificate") {
		t.Fatalf("no waiting certificate:\n%s", body)
	}
	d.mu.Lock()
	d.certs["status.acme.org"] = true
	d.mu.Unlock()
	f.e.clock.Advance(certCacheFor + time.Second)
	if body = f.dev.do("GET", base, nil).Body.String(); strings.Count(body, "Certificate issued") != 2 {
		t.Fatalf("certificates:\n%s", body)
	}

	// A second add of it is refused.
	if code, _ := p.post("add", "status.acme.org"); code != http.StatusBadRequest {
		t.Fatalf("add again: %d", code)
	}

	// Remove: the list without it, a deploy, and the proof forgotten.
	queued := len(f.g.queued)
	code, body = p.post("remove", "status.acme.org")
	if code != http.StatusOK || len(f.g.hostSets) != 2 || len(f.g.hostSets[1]) != 0 || len(f.g.queued) != queued+1 {
		t.Fatalf("remove: %d %v\n%s", code, f.g.hostSets, body)
	}
	if ok, _ := f.e.store.DomainVerified(f.team(t), "status.acme.org"); ok {
		t.Fatal("the proof outlived the removal")
	}
	// Until the deploy, the app still serves it: it shows as removing,
	// with a retry, and not among the active names.
	if !strings.Contains(body, "Being removed") || !strings.Contains(body, `value="retry"`) || strings.Count(body, "Certificate issued") != 1 {
		t.Fatalf("removing:\n%s", body)
	}
	queued = len(f.g.queued)
	if code, body = p.post("retry", "status.acme.org"); code != http.StatusOK || len(f.g.queued) != queued+1 {
		t.Fatalf("retry: %d\n%s", code, body)
	}
	// Only a domain of the app's own can be removed, and only one being
	// removed retried.
	if code, _ := p.post("remove", "status.ws.example.test"); code != http.StatusBadRequest {
		t.Fatalf("remove a platform host: %d", code)
	}
	if code, _ := p.post("retry", "status.ws.example.test"); code != http.StatusBadRequest {
		t.Fatalf("retry a platform host: %d", code)
	}

	// Adding it back means proving it again: without the TXT record, no.
	f.g.mu.Lock()
	f.g.apps[0].Hosts = []string{"status.ws.example.test"}
	f.g.mu.Unlock()
	d.txt("_hatchyard-verify.status.acme.org")
	if code, body = p.post("check", "status.acme.org"); len(f.g.hostSets) != 2 {
		t.Fatalf("re-add without proof: %d\n%s", code, body)
	}
	// With it, yes: the third change of the name today.
	d.txt("_hatchyard-verify.status.acme.org", token)
	if code, body = p.post("check", "status.acme.org"); len(f.g.hostSets) != 3 {
		t.Fatalf("re-add: %d\n%s", code, body)
	}
	// A fourth change of the same name today is refused, in plain words.
	code, body = p.post("remove", "status.acme.org")
	if code != http.StatusTooManyRequests || !strings.Contains(body, "3 times") || !strings.Contains(body, "Let&#39;s Encrypt") || len(f.g.hostSets) != 3 {
		t.Fatalf("fourth change: %d\n%s", code, body)
	}
	f.e.clock.Advance(25 * time.Hour)
	f.dev.mustSignIn("dev@example.test", "a long test password")
	p.tok = f.dev.csrf(base)
	if code, _ := p.post("remove", "status.acme.org"); code != http.StatusOK || len(f.g.hostSets) != 4 {
		t.Fatalf("a day later: %d", code)
	}
}

// At most 10 domains a day on one stack.
func TestDomainAddsPerStackPerDay(t *testing.T) {
	f, d, appID := newDomainTeam(t)
	for i := 0; i < maxDomainAddsPerDay; i++ {
		if err := f.e.store.RecordDomainChange(gwInstallID, fmt.Sprintf("d%d.acme.org", i), "add", f.e.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	base := "/installs/" + f.devIn + "/apps/" + appID + "/domains"
	p := domainPoster{f.dev, base, f.dev.csrf(base)}
	d.set("new.acme.org", serverIP)
	d.txt("_hatchyard-verify.new.acme.org", teamToken(t, f))
	for _, action := range []string{"add", "check"} {
		code, body := p.post(action, "new.acme.org")
		if code != http.StatusTooManyRequests || !strings.Contains(body, "10 domains in the last 24 hours") || strings.Contains(body, serverIP) {
			t.Fatalf("%s: %d\n%s", action, code, body)
		}
	}
	if len(f.g.hostSets) != 0 {
		t.Fatal("the limit let a domain through")
	}
	f.e.clock.Advance(25 * time.Hour)
	f.dev.mustSignIn("dev@example.test", "a long test password")
	p.tok = f.dev.csrf(base)
	if code, _ := p.post("check", "new.acme.org"); code != http.StatusOK || len(f.g.hostSets) != 1 {
		t.Fatalf("a day later: %d", code)
	}
}

// One page view probes at most 3 certificates, and an answer is kept 10
// minutes.
func TestCertificateProbesAreCappedAndCached(t *testing.T) {
	f, d, appID := newDomainTeam(t)
	hosts := []string{"a.acme.org", "b.acme.org", "c.acme.org", "d.acme.org", "e.acme.org"}
	f.g.mu.Lock()
	f.g.apps[0].Hosts = hosts
	f.g.mu.Unlock()
	page := "/installs/" + f.conIn + "/apps/" + appID + "/domains"
	f.con.do("GET", page, nil)
	if n := len(d.probes()); n != maxProbesPerView {
		t.Fatalf("first view probed %d", n)
	}
	body := f.con.do("GET", page, nil).Body.String()
	if n := len(d.probes()); n != len(hosts) {
		t.Fatalf("second view: %d probes in all", n)
	}
	if strings.Contains(body, "Not checked yet") {
		t.Fatal("a cached host shows as not checked")
	}
	f.con.do("GET", page, nil)
	if n := len(d.probes()); n != len(hosts) {
		t.Fatalf("cached answers were probed again: %d", n)
	}
	f.e.clock.Advance(certCacheFor + time.Second)
	f.con.do("GET", page, nil)
	if n := len(d.probes()); n != len(hosts)+maxProbesPerView {
		t.Fatalf("after 10 minutes: %d", n)
	}
}

// A contributor sees the domains but not the server's IP or the team's
// token, and cannot add or remove one.
func TestContributorCannotChangeDomains(t *testing.T) {
	f, d, appID := newDomainTeam(t)
	d.set("status.acme.org", serverIP)
	token := teamToken(t, f)
	d.txt("_hatchyard-verify.status.acme.org", token)
	base := "/installs/" + f.conIn + "/apps/" + appID + "/domains"
	page := f.con.do("GET", base, nil)
	if body := page.Body.String(); page.Code != http.StatusOK || strings.Contains(body, serverIP) || strings.Contains(body, token) || strings.Contains(body, `value="add"`) {
		t.Fatalf("contributor page: %d\n%s", page.Code, body)
	}
	tok := f.con.csrf(base)
	for _, action := range []string{"add", "check", "remove", "retry"} {
		rec := f.con.do("POST", base, url.Values{"csrf": {tok}, "action": {action}, "host": {"status.acme.org"}})
		if rec.Code != http.StatusForbidden || strings.Contains(rec.Body.String(), serverIP) {
			t.Errorf("contributor %s: %d", action, rec.Code)
		}
	}
	for _, action := range []string{"", "check"} {
		if rec := f.con.do("POST", "/installs/"+f.conIn+"/domain", url.Values{"csrf": {tok}, "action": {action}, "base": {"apps.acme.org"}}); rec.Code != http.StatusForbidden {
			t.Errorf("contributor base domain %q: %d", action, rec.Code)
		}
	}
	if body := f.con.do("GET", "/installs/"+f.conIn+"/edit", nil).Body.String(); strings.Contains(body, serverIP) || strings.Contains(body, token) {
		t.Error("the contributor's settings show the server's IP or the token")
	}
	if len(f.g.hostSets) != 0 {
		t.Fatal("a contributor changed the stack")
	}
}

// A base domain, which only a team admin sets, is used only once the
// team's TXT proof and the wildcard record are both checked; then a new app
// a developer installs also gets <app>.<base>.
func TestBaseDomain(t *testing.T) {
	f, d, _ := newDomainTeam(t)
	settings := "/installs/" + f.adminIn + "/edit"
	tok := f.admin.csrf(settings)
	post := func(form url.Values) (int, string) {
		form.Set("csrf", tok)
		rec := f.admin.do("POST", "/installs/"+f.adminIn+"/domain", form)
		return rec.Code, rec.Body.String()
	}
	for _, bad := range []string{"*.acme.org", "localhost", "10.0.0.1.sslip.io", "hatchyard.acme.org", "example.test"} {
		if code, _ := post(url.Values{"base": {bad}}); code != http.StatusBadRequest {
			t.Errorf("base %q: %d", bad, code)
		}
	}
	token := teamToken(t, f)
	code, body := post(url.Values{"base": {"Apps.Acme.org"}})
	if code != http.StatusOK || ipv4Re.MatchString(body) || !strings.Contains(body, "<td>CNAME</td><td><code>*.apps.acme.org</code></td><td><code>"+wsDomain+"</code>") ||
		!strings.Contains(body, "_hatchyard-verify.apps.acme.org") || !strings.Contains(body, token) || !strings.Contains(body, "Not in use yet") {
		t.Fatalf("set base: %d\n%s", code, body)
	}
	install := func(name string) []string {
		t.Helper()
		if code, msg := installApp(f.dev, f.devIn, url.Values{"recipe": {"uptime-kuma"}, "name": {name}, "size": {"small"}}); code != http.StatusSeeOther {
			t.Fatalf("install %s: %d %s", name, code, msg)
		}
		return f.g.appInputs[len(f.g.appInputs)-1].ExtraHosts
	}
	// Unchecked: no names under it.
	if hs := install("web0"); len(hs) != 0 {
		t.Fatalf("an unchecked base domain gave %v", hs)
	}
	// The wildcard without the proof, then the proof without the wildcard.
	d.set("*.apps.acme.org", serverIP)
	if code, body = post(url.Values{"action": {"check"}}); !strings.Contains(body, "proves the domain is yours") || strings.Contains(body, "New apps also get") {
		t.Fatalf("check without proof: %d\n%s", code, body)
	}
	d.set("*.apps.acme.org")
	d.txt("_hatchyard-verify.apps.acme.org", token)
	if code, body = post(url.Values{"action": {"check"}}); !strings.Contains(body, "do not resolve yet") {
		t.Fatalf("check without wildcard: %d\n%s", code, body)
	}
	if hs := install("web1"); len(hs) != 0 {
		t.Fatalf("a half-checked base domain gave %v", hs)
	}
	// Both, the wildcard a CNAME to the workspace's name.
	d.cname("*.apps.acme.org", wsDomain)
	if code, body = post(url.Values{"action": {"check"}}); code != http.StatusOK || !strings.Contains(body, "New apps also get") {
		t.Fatalf("check: %d\n%s", code, body)
	}
	if hs := install("web"); !slices.Equal(hs, []string{"web.apps.acme.org"}) {
		t.Fatalf("extra hosts %v", hs)
	}
	// Changed, it must be checked again; cleared, new apps get none.
	post(url.Values{"base": {"other.acme.org"}})
	if hs := install("web2"); len(hs) != 0 {
		t.Fatalf("a changed base domain gave %v", hs)
	}
	if ok, _ := f.e.store.DomainVerified(f.team(t), "apps.acme.org"); ok {
		t.Fatal("the old base domain's proof outlived the change")
	}
	post(url.Values{"base": {""}})
	if hs := install("web3"); len(hs) != 0 {
		t.Fatalf("extra hosts after clearing %v", hs)
	}
}

// The credential approval page names a stack by its domain, never by an
// sslip.io address.
func TestStackLabel(t *testing.T) {
	if got := stackLabel("https://yard.203.0.113.7.sslip.io"); strings.Contains(got, "203") {
		t.Fatalf("sslip label %q", got)
	}
	if got := stackLabel("https://yard.acme.org"); got != "acme.org" {
		t.Fatalf("label %q", got)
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
		if err := e.store.CreateInstall(Install{ID: id, TeamID: teamOf(t, e, acct), AccountID: acct, Name: "Droplet box", URL: sslipGatewayURL(ip),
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
		"/installs/" + userIn + "/apps", "/installs/" + userIn + "/market", "/installs/" + userIn + "/calls", "/installs/" + userIn + "/scans",
		"/installs/" + userIn + "/apps?view=fit", "/installs/" + userIn + "/market/templates/website"} {
		rec := ub.do("GET", p, nil)
		body := rec.Body.String()
		if strings.Contains(body, ip) || strings.Contains(body, gwInstallID) {
			t.Errorf("%s shows the IP or the install id", p)
		}
		if strings.Contains(body, "Technical details") {
			t.Errorf("%s shows technical details to a member", p)
		}
	}
	if body := ub.do("GET", "/workspaces", nil).Body.String(); strings.Contains(body, "No domain yet") {
		t.Error("the stack list nags that the stack has no domain")
	}
	keys := ub.do("GET", "/installs/"+userIn+"/keys", nil).Body.String()
	if strings.Contains(keys, ip) || strings.Contains(keys, "sslip.io") || strings.Contains(keys, "/mcp") || strings.Contains(keys, "Add your own domain") ||
		!strings.Contains(keys, "Your AI address is being set up. It will appear here shortly.") || strings.Contains(keys, "Admin: ") {
		t.Errorf("Connect your AI on an sslip stack:\n%s", keys)
	}

	// Not even a site admin sees the IP-based address, under Technical
	// details or anywhere else: they get the calm line and one line on
	// what is happening.
	ab := e.browser("192.0.2.141")
	ab.mustSignIn("site@example.test", "a long test password")
	body := ab.do("GET", "/installs/"+adminIn, nil).Body.String()
	if strings.Contains(body, ip) || strings.Contains(body, "sslip.io") {
		t.Error("the site admin's workspace page shows the IP")
	}
	if body := ab.do("GET", "/installs/"+adminIn+"/edit", nil).Body.String(); !strings.Contains(body, "Technical details") {
		t.Error("the site admin's workspace settings lack the technical details")
	}
	for _, p := range []string{"/installs/" + adminIn + "/keys", "/installs/" + adminIn + "/apps?view=fit", "/installs/" + adminIn + "/edit"} {
		body := ab.do("GET", p, nil).Body.String()
		if strings.Contains(body, ip) || strings.Contains(body, "sslip.io") || strings.Contains(body, "/mcp") {
			t.Errorf("%s shows the site admin an IP-based address", p)
		}
	}
	keys = ab.do("GET", "/installs/"+adminIn+"/keys", nil).Body.String()
	if !strings.Contains(keys, "Your AI address is being set up. It will appear here shortly.") ||
		!strings.Contains(keys, "Admin: this workspace still uses its temporary address; it is being moved to its own name.") {
		t.Errorf("the site admin's Connect your AI lacks the calm line or the admin line:\n%s", keys)
	}
	rec := ab.do("POST", "/installs/"+adminIn+"/keys", url.Values{"csrf": {ab.csrf("/installs/" + adminIn + "/keys")}, "name": {"laptop"}, "grant": {"gitea:read"}})
	if made := rec.Body.String(); strings.Contains(made, ip) || strings.Contains(made, "sslip.io") || strings.Contains(made, "claude mcp add") ||
		(rec.Code == http.StatusOK && strings.Contains(made, "Copy it now") && !strings.Contains(made, "Your AI address is being set up.")) {
		t.Errorf("the site admin's new key page: %d\n%s", rec.Code, made)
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

// ipv4Re finds anything written like an IPv4 address.
var ipv4Re = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}\b`)

// The records a domain needs name no address, for anyone: a CNAME to the
// app's own name in the workspace, or at a bare domain an ALIAS or ANAME
// with the www. fallback. A CNAME chain to the workspace verifies; a name
// pointing elsewhere does not, and what it points at is never shown.
func TestDomainRecordsAreCNAMEs(t *testing.T) {
	f, d, appID := newDomainTeam(t)
	token := teamToken(t, f)
	for _, who := range []*browser{f.dev, f.admin} {
		in := f.devIn
		if who == f.admin {
			in = f.adminIn
		}
		p := domainPoster{who, "/installs/" + in + "/apps/" + appID + "/domains", ""}
		p.tok = who.csrf(p.base)
		code, body := p.post("add", "www.acme.org")
		if code != http.StatusOK || ipv4Re.MatchString(body) || !strings.Contains(body, "<td>CNAME</td><td><code>www.acme.org</code></td><td><code>status."+wsDomain+"</code>") {
			t.Errorf("add www: %d\n%s", code, body)
		}
		code, body = p.post("add", "acme.org")
		if code != http.StatusOK || ipv4Re.MatchString(body) ||
			!strings.Contains(body, "Use your DNS provider's ALIAS or ANAME (or CNAME flattening) record pointing at status."+wsDomain+"; if your provider has none, use www.acme.org instead.") {
			t.Errorf("add apex: %d\n%s", code, body)
		}
	}

	p := domainPoster{f.dev, "/installs/" + f.devIn + "/apps/" + appID + "/domains", ""}
	p.tok = f.dev.csrf(p.base)
	d.txt("_hatchyard-verify.www.acme.org", token)
	// A CNAME to a name elsewhere, which resolves elsewhere: not verified,
	// and neither its name's address nor the server's is shown.
	d.set("other.example.net", "198.51.100.9")
	d.cname("www.acme.org", "other.example.net")
	code, body := p.post("check", "www.acme.org")
	if code != http.StatusOK || !strings.Contains(body, "points somewhere else") || ipv4Re.MatchString(body) || len(f.g.hostSets) != 0 {
		t.Fatalf("check elsewhere: %d\n%s", code, body)
	}
	// A CNAME chain to the workspace's name: verified.
	d.cname("www.acme.org", "www-acme.cdn.example.net")
	d.cname("www-acme.cdn.example.net", "status."+wsDomain)
	if code, body = p.post("check", "www.acme.org"); code != http.StatusOK || !strings.Contains(body, "is added to status") || ipv4Re.MatchString(body) || len(f.g.hostSets) != 1 {
		t.Fatalf("check chain: %d\n%s", code, body)
	}
	// An ALIAS at a bare domain shows only addresses: they match.
	d.txt("_hatchyard-verify.acme.org", token)
	d.set("acme.org", serverIP)
	if code, body = p.post("check", "acme.org"); code != http.StatusOK || !strings.Contains(body, "is added to status") || len(f.g.hostSets) != 2 {
		t.Fatalf("check alias: %d\n%s", code, body)
	}
	for _, page := range []string{p.base, "/installs/" + f.adminIn + "/edit"} {
		if body := f.admin.do("GET", page, nil).Body.String(); ipv4Re.MatchString(body) {
			t.Errorf("%s shows an IPv4 address", page)
		}
	}
}

// A workspace whose only name is made from its IP takes no custom domain:
// its domains page and settings say so in one line, and adding or
// checking one is refused, with no address shown.
func TestNoCustomDomainsWithoutAName(t *testing.T) {
	f, d, appID := newDomainTeam(t)
	port := f.g.URL()[strings.LastIndex(f.g.URL(), ":"):]
	for _, q := range []string{`UPDATE installs SET url = ?`, `UPDATE stack_apps SET gateway_url = ?`} {
		if _, err := f.e.store.db.Exec(q, "http://yard.203.0.113.7.sslip.io"+port); err != nil {
			t.Fatal(err)
		}
	}
	d.set("www.acme.org", serverIP)
	base := "/installs/" + f.adminIn + "/apps/" + appID + "/domains"
	for _, page := range []string{base, "/installs/" + f.adminIn + "/edit"} {
		body := f.admin.do("GET", page, nil).Body.String()
		if !strings.Contains(body, noNameLine) || strings.Contains(body, `name="base"`) || strings.Contains(body, `value="add"`) || ipv4Re.MatchString(body) {
			t.Errorf("%s:\n%s", page, body)
		}
	}
	p := domainPoster{f.admin, base, f.admin.csrf(base)}
	for _, action := range []string{"add", "check"} {
		if code, body := p.post(action, "www.acme.org"); code != http.StatusConflict || !strings.Contains(body, noNameLine) || ipv4Re.MatchString(body) {
			t.Errorf("%s: %d\n%s", action, code, body)
		}
	}
	rec := f.admin.do("POST", "/installs/"+f.adminIn+"/domain", url.Values{"csrf": {p.tok}, "base": {"apps.acme.org"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), noNameLine) {
		t.Errorf("base domain: %d", rec.Code)
	}
	if len(f.g.hostSets) != 0 {
		t.Fatal("a domain reached the gateway")
	}
}

// One test says whether a host or URL is made from a server's IP, for every
// page that shows an address: dotted, dashed and hex sslip.io names, the
// other IP-name services, and IPs themselves.
func TestIPBasedHost(t *testing.T) {
	for in, want := range map[string]bool{
		"chat.203.0.113.7.sslip.io":        true,
		"chat-203-0-113-7.sslip.io":        true,
		"app.c0000207.sslip.io":            true,
		"app.c0000207.sslip.io.":           true,
		"sslip.io":                         true,
		"app.example.nip.io":               true,
		"app.192.0.2.7.nip.io":             true,
		"app.traefik.me":                   true,
		"203.0.113.7":                      true,
		"https://yard.c0000207.sslip.io":   true,
		"https://[2001:db8::1]:8443/x":     true,
		"192-0-2-7.example.com":            true,
		"203-0-113-7.example.com":          true,
		"build-2024-12-05-1.example.com":   false,
		"v1.2.3.4.example.com":             false,
		"":                                 true,
		"status.example.org":               false,
		"https://yard.example.com:8443/mc": false,
		"app2.example.test":                false,
	} {
		if got := ipBasedHost(in); got != want {
			t.Errorf("ipBasedHost(%q) = %v, want %v", in, got, want)
		}
	}
	if _, ipBased := stackDomainOf("https://yard.c0000207.sslip.io"); !ipBased {
		t.Error("stackDomainOf misses a hex sslip.io address")
	}
	a := gateway.App{Hosts: []string{"app.c0000207.sslip.io", "app.example.com"}}
	if got := appURLs(a); len(got) != 1 || got[0] != "https://app.example.com" {
		t.Errorf("appURLs = %v, want only the real domain", got)
	}
	if got := appHosts(a); len(got) != 2 || got[0] != "app.example.com" {
		t.Errorf("appHosts = %v, want the real domain first", got)
	}
	// A team's own domain with numbers in it stays a real domain.
	if got := appURLs(gateway.App{Hosts: []string{"build-2024-12-05-1.example.com", "v1.2.3.4.example.com"}}); len(got) != 2 {
		t.Errorf("appURLs = %v, want both real domains", got)
	}
}
