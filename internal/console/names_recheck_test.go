package console

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// newEnvWithNames is a console whose ordering has workspace names
// configured under example.com with dns, run through New and so through its
// startup check.
func newEnvWithNames(t *testing.T, dns DNSClient) *testEnv {
	return newEnvWith(t, "", func(c *Config) {
		c.Provision = &ProvisionConfig{DO: newFakeDO(), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64", Version: "dev",
			Names: &WorkspaceNames{DNS: dns, Domain: "example.com"}}
	})
}

// A startup check that fails for a passing reason does not leave names off
// until the next restart: the sweep checks again and turns them on.
func TestNamesStartupHiccupTurnsOnAtSweep(t *testing.T) {
	dns := newRecordingDNS()
	dns.checkErr = &doError{op: "check domain", status: http.StatusInternalServerError}
	e := newEnvWithNames(t, dns)
	if d := e.srv.workspaceDomain(); d != "" {
		t.Fatalf("workspaceDomain = %q after a failed check", d)
	}
	want := "Workspace names are off: the console could not check example.com at DigitalOcean just now. It checks again every few minutes."
	if got := e.srv.namesOffText(); got != want {
		t.Fatalf("namesOff = %q", got)
	}
	ctx := context.Background()
	e.srv.SweepOrders(ctx)
	if d := e.srv.workspaceDomain(); d != "" || e.srv.namesOffText() != want {
		t.Fatalf("still failing: %q, %q", d, e.srv.namesOffText())
	}
	dns.mu.Lock()
	dns.checkErr = nil
	dns.mu.Unlock()
	e.srv.SweepOrders(ctx)
	if d := e.srv.workspaceDomain(); d != "example.com" || e.srv.namesOffText() != "" {
		t.Fatalf("after a good check: %q, %q", d, e.srv.namesOffText())
	}
	if n := strings.Count(e.log.String(), "workspace names are on (example.com)"); n != 1 {
		t.Fatalf("%d 'names are on' lines: %s", n, e.log.String())
	}
}

// A token that cannot read the domain keeps the token text, at startup and
// at every sweep.
func TestNamesOffTokenTextStays(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			e := newEnvWithNames(t, &stubDNS{checkErr: &doError{op: "check domain", status: status}})
			want := "Workspace names are off: the DigitalOcean token can't read example.com."
			if got := e.srv.namesOffText(); !strings.HasPrefix(got, want) {
				t.Fatalf("namesOff = %q", got)
			}
			e.srv.SweepOrders(context.Background())
			if got := e.srv.namesOffText(); !strings.HasPrefix(got, want) || e.srv.workspaceDomain() != "" {
				t.Fatalf("after a sweep: %q", got)
			}
		})
	}
}

// The real client's missing domain counts as a token that cannot read it.
func TestDNSCheckDomainMissingIsTokenText(t *testing.T) {
	_, c := newDOServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
	err := c.CheckDomain(context.Background(), "example.com")
	if err == nil || !strings.HasPrefix(namesOffReason("example.com", err), "Workspace names are off: the DigitalOcean token can't read") {
		t.Fatalf("404: %v", err)
	}
}

const namesDownOrder = "New workspaces can't be ordered right now because their address can't be set up. The console checks again every few minutes; see Health."

// While names are configured but off, no new order is taken: it would get
// a bare IP address.
func TestOrderRefusedWhileNamesConfiguredButOff(t *testing.T) {
	e, _ := newNamedEnv(t)
	e.namesDown()
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	unescape := func(s string) string { return strings.ReplaceAll(s, "&#39;", "'") }
	if body := unescape(b.do("GET", "/servers/new", nil).Body.String()); !strings.Contains(body, namesDownOrder) {
		t.Fatalf("the form does not say ordering is held: %s", body)
	}
	rec := b.do("POST", "/servers", url.Values{"csrf": {b.csrf("/servers/new")}, "name": {"Acme"},
		"team": {strconv.FormatInt(teamOf(t, e.testEnv, acct), 10)}})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(unescape(rec.Body.String()), namesDownOrder) {
		t.Fatalf("order: %d %s", rec.Code, rec.Body.String())
	}
	var orders, slugs int
	e.store.db.QueryRow(`SELECT count(*) FROM orders`).Scan(&orders)
	e.store.db.QueryRow(`SELECT count(*) FROM workspace_slugs`).Scan(&slugs)
	if e.do.createdCount() != 0 || orders != 0 || slugs != 0 {
		t.Fatalf("%d droplets, %d orders, %d slugs", e.do.createdCount(), orders, slugs)
	}
}

// Readers of the live names never race the sweep that turns them on.
func TestNamesRecheckRaceFree(t *testing.T) {
	e, dns := newNamedEnv(t)
	e.namesDown()
	dns.mu.Lock()
	dns.checkErr = nil
	dns.mu.Unlock()
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = e.srv.workspaceDomain()
				_ = e.srv.namesOffText()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 20; j++ {
			e.srv.names.Store(nil)
			e.srv.checkNames(context.Background())
		}
	}()
	wg.Wait()
	if e.srv.workspaceDomain() != "example.com" {
		t.Fatal("names are not on")
	}
}

// A workspace's records are deleted only under the domain they were made
// in. With HATCHYARD_WORKSPACE_DOMAIN changed, its server is kept.
func TestDeleteKeepsServerWhenDomainChanged(t *testing.T) {
	e, dns := newNamedEnv(t)
	acct, id, tok := e.orderAcme()
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
		t.Fatalf("naming: %d", rec.Code)
	}
	for _, r := range e.storedRecords(id) {
		if r.Domain != "example.com" {
			t.Fatalf("stored domain %q", r.Domain)
		}
	}
	e.srv.useNames(&WorkspaceNames{DNS: dns, Domain: "names.example.com"})
	b := e.adminBrowser()
	rec := b.do("POST", "/admin/servers/"+id+"/delete", url.Values{"csrf": {b.csrf("/admin/servers/" + id + "/delete")}, "confirm": {"Acme"}})
	body := strings.ReplaceAll(rec.Body.String(), "&#39;", "'")
	if rec.Code == http.StatusSeeOther || !strings.Contains(body, "This workspace's address is under a different domain than the one set now, so it can't be removed. Set HATCHYARD_WORKSPACE_DOMAIN back, or remove the records by hand.") {
		t.Fatalf("delete: %d %s", rec.Code, body)
	}
	if e.do.dropletCount() != 1 || len(e.do.deletedTags) != 0 || len(e.storedRecords(id)) != 2 || len(dns.deleteDomains) != 0 {
		t.Fatalf("something changed: %d droplets, deletes under %v", e.do.dropletCount(), dns.deleteDomains)
	}
	// The sweep keeps it too.
	e.markDeleting(id)
	e.sweep()
	if o := e.order(acct, id); o.State != orderDeleting || e.do.dropletCount() != 1 || len(dns.deleteDomains) != 0 {
		t.Fatalf("after the sweep: %s, %d droplets, deletes under %v", o.State, e.do.dropletCount(), dns.deleteDomains)
	}
	// Set back, the records go under the domain they were made in.
	e.srv.useNames(&WorkspaceNames{DNS: dns, Domain: "example.com"})
	e.sweep()
	if o := e.order(acct, id); o.State != orderDeleted || e.do.dropletCount() != 0 {
		t.Fatalf("set back: %s, %d droplets", o.State, e.do.dropletCount())
	}
	if len(dns.deleteDomains) != 2 || dns.deleteDomains[0] != "example.com" || dns.deleteDomains[1] != "example.com" {
		t.Fatalf("deletes under %v", dns.deleteDomains)
	}
}

// orderAgain orders a workspace named Acme from b for team, offering the
// address acme first and then another.
func orderAgain(e *orderEnv, b *browser, team int64) *http.Response {
	e.srv.slugGen = slugSequence("acme", "bcde2345")
	b.do("POST", "/servers", url.Values{"csrf": {b.csrf("/servers/new")}, "name": {"Acme"}, "team": {strconv.FormatInt(team, 10)}})
	return b.last.Result()
}

// An order whose name never got records gives the name back at once when it
// is deleted; one that was named holds it for 30 days.
func TestFailedOrderFreesItsName(t *testing.T) {
	for _, named := range []bool{false, true} {
		t.Run("named="+strconv.FormatBool(named), func(t *testing.T) {
			e, _ := newNamedEnv(t)
			acct, id, tok := e.orderAcme()
			if named {
				if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
					t.Fatalf("naming: %d", rec.Code)
				}
			}
			if rec := e.progress(tok, "naming", true); rec.Code != http.StatusNoContent {
				t.Fatalf("failed naming: %d %s", rec.Code, rec.Body.String())
			}
			b := e.adminBrowser()
			if rec := b.do("POST", "/admin/servers/"+id+"/delete", url.Values{"csrf": {b.csrf("/admin/servers/" + id + "/delete")}, "confirm": {"Acme"}}); rec.Code != http.StatusSeeOther {
				t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
			}
			res := orderAgain(e, b, teamOf(t, e.testEnv, acct))
			m := orderLink.FindStringSubmatch(res.Header.Get("Location"))
			if res.StatusCode != http.StatusSeeOther || m == nil {
				t.Fatalf("order again: %d %s", res.StatusCode, b.last.Body.String())
			}
			// A held address is skipped for a new one; a free one is used.
			want := "acme"
			if named {
				want = "bcde2345"
			}
			var got string
			if err := e.store.db.QueryRow(`SELECT slug FROM orders WHERE id = ?`, m[1]).Scan(&got); err != nil || got != want {
				t.Fatalf("named=%v: the new order got %q (%v), want %q", named, got, err, want)
			}
		})
	}
}

// A record that may exist without its stored id is an Error the Health page
// lists, with its name and domain.
func TestLostRecordIDReachesHealth(t *testing.T) {
	oe, _ := newObsEnv(t, "")
	oe.srv.allowLoopbackHTTP = true
	e := orderEnvOn(oe)
	dns := namedOn(e)
	dns.createErr[1] = &doError{op: "create record", status: http.StatusInternalServerError}
	_, _, tok := e.orderAcme()
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("naming: %d", rec.Code)
	}
	body := e.adminBrowser().do("GET", "/admin/health", nil).Body.String()
	for _, want := range []string{"a DNS record may have been created without its ID being stored", "acme.example.com"} {
		if !strings.Contains(body, want) {
			t.Errorf("Health lacks %q", want)
		}
	}
}

// The Suspend form is only for workspaces with their own name.
func TestSuspendFormOnlyForNamedWorkspaces(t *testing.T) {
	e, _ := newNamedEnv(t)
	_, named := e.readyAcme()
	b := e.adminBrowser()
	acct := e.addAccount("plain@example.test", "a long test password", false)
	plain := strings.Repeat("a", 32)
	seedOrder(t, e.testEnv, acct, plain, "Plain", orderReady, time.Hour)
	e.makeLegacyUnnamed(plain) // ordered before names were required
	body := b.do("GET", "/admin/servers", nil).Body.String()
	if !strings.Contains(body, "/admin/servers/"+named+"/suspend") {
		t.Fatal("no Suspend form for the named workspace")
	}
	if strings.Contains(body, "/admin/servers/"+plain+"/suspend") {
		t.Fatal("a Suspend form for a workspace without a name")
	}
}

func TestOrdersInstallRowIndex(t *testing.T) {
	e := newEnv(t, "")
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'orders_install_row'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("index: %d %v", n, err)
	}
}

// The workspace domain must not hold the console's own address.
func TestNamesDomainSeparateFromConsole(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "console.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	sealer, err := NewSealer(bytes.Repeat([]byte{4}, 32))
	if err != nil {
		t.Fatal(err)
	}
	for domain, ok := range map[string]bool{"console.example.test": false, "example.test": false, "le.example.test": true, "example.com": true} {
		_, err := New(Config{Store: st, Sealer: sealer, PublicURL: testPublicURL, Log: &bytes.Buffer{},
			Provision: &ProvisionConfig{DO: newFakeDO(), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64", Version: "dev",
				Names: &WorkspaceNames{DNS: &stubDNS{}, Domain: domain}}})
		if ok && err != nil {
			t.Errorf("%s: %v", domain, err)
		}
		if !ok && (err == nil || err.Error() != "HATCHYARD_WORKSPACE_DOMAIN must be a separate domain from the console's own address.") {
			t.Errorf("%s: %v", domain, err)
		}
	}
}
