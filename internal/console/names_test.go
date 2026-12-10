package console

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// recordingDNS is a DigitalOcean domain as the tests see it: it keeps the
// records in memory and remembers every call. (fakeDNS is the resolver in
// orders_sweep_test.go.)
type recordingDNS struct {
	mu      sync.Mutex
	next    int64
	records map[int64]DNSRecord
	creates []DNSRecord
	deletes []int64
	// createErr fails the create call with that number (1 is the first).
	createErr map[int]error
	deleteErr error
	// checkErr fails CheckDomain; deleteDomains is the domain of each
	// delete call.
	checkErr      error
	deleteDomains []string
}

func newRecordingDNS() *recordingDNS {
	return &recordingDNS{next: 500, records: map[int64]DNSRecord{}, createErr: map[int]error{}}
}

func (f *recordingDNS) CheckDomain(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.checkErr
}

func (f *recordingDNS) CreateRecord(_ context.Context, _ string, r DNSRecord) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, r)
	if err := f.createErr[len(f.creates)]; err != nil {
		return 0, err
	}
	f.next++
	r.ID = f.next
	f.records[r.ID] = r
	return r.ID, nil
}

func (f *recordingDNS) DeleteRecord(_ context.Context, domain string, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteDomains = append(f.deleteDomains, domain)
	if f.deleteErr != nil {
		return f.deleteErr
	}
	f.deletes = append(f.deletes, id)
	delete(f.records, id)
	return nil
}

func (f *recordingDNS) createCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.creates)
}

// held is the zone's records without their ids, sorted.
func (f *recordingDNS) held() []DNSRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []DNSRecord
	for _, r := range f.records {
		r.ID = 0
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (f *recordingDNS) deleted() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]int64(nil), f.deletes...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// useNames turns workspace names on, configured and live, as for a console
// whose startup check passed.
func (s *Server) useNames(n *WorkspaceNames) {
	s.provision.Names = n
	s.names.Store(n)
}

// namesDown turns configured names off, as a failed check does, and makes
// every later check fail too, so a sweep does not turn them on again.
func (e *orderEnv) namesDown() {
	if f, ok := e.srv.provision.Names.DNS.(*recordingDNS); ok {
		f.mu.Lock()
		f.checkErr = &doError{op: "check domain", status: http.StatusInternalServerError}
		f.mu.Unlock()
	}
	e.srv.names.Store(nil)
}

// newNamedEnv is a console with workspace names on under example.com. Each
// droplet DigitalOcean makes gets 203.0.113.7.
func newNamedEnv(t *testing.T) (*orderEnv, *recordingDNS) {
	e := newOrderEnv(t)
	return e, namedOn(e)
}

// namedOn turns workspace names on in e, as newNamedEnv does.
func namedOn(e *orderEnv) *recordingDNS {
	dns := newRecordingDNS()
	e.srv.useNames(&WorkspaceNames{DNS: dns, Domain: "example.com"})
	e.do.ip = "203.0.113.7"
	// Each order's gateway is at its own name, as on a real console.
	e.srv.orderGatewayURL = orderGatewayURL
	// 203.0.113.0/24 is a documentation range, which the address check
	// counts as private.
	e.srv.allowPrivateGateways = true
	return dns
}

// orderAcme orders a workspace with the address acme and returns the
// account, the order id and its registration token.
func (e *orderEnv) orderAcme() (int64, string, string) {
	t := e.t
	t.Helper()
	b, acct := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	e.srv.slugGen = slugSequence("acme")
	rec := b.do("POST", "/servers", url.Values{"csrf": {b.csrf("/servers/new")}, "name": {"Acme"},
		"team": {strconv.FormatInt(teamOf(t, e.testEnv, acct), 10)}})
	m := orderLink.FindStringSubmatch(rec.Header().Get("Location"))
	if rec.Code != http.StatusSeeOther || m == nil {
		t.Fatalf("order: %d %s", rec.Code, rec.Body.String())
	}
	return acct, m[1], e.do.tokenOf(t, 0)
}

func (e *orderEnv) storedRecords(id string) []DNSRecord {
	e.t.Helper()
	rs, err := e.store.DNSRecords(id)
	if err != nil {
		e.t.Fatal(err)
	}
	return rs
}

func (e *orderEnv) auditCount(action, detail string) int {
	e.t.Helper()
	var n int
	if err := e.store.db.QueryRow(`SELECT count(*) FROM audit WHERE action = ? AND detail = ?`, action, detail).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestNamingCreatesBothRecords(t *testing.T) {
	e, dns := newNamedEnv(t)
	acct, id, tok := e.orderAcme()

	// The address never comes from the request: a body with one is refused.
	raw := `{"token":"` + tok + `","step":"naming","failed":false,"ip":"198.51.100.9"}`
	if rec := e.api("198.51.100.7", "/api/register/progress", "application/json", raw); rec.Code != http.StatusBadRequest || dns.createCount() != 0 {
		t.Fatalf("a body with an address: %d, %d creates", rec.Code, dns.createCount())
	}

	rec := e.progress(tok, "naming", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("naming: %d %s", rec.Code, rec.Body.String())
	}
	want := []DNSRecord{{Type: "A", Name: "*.acme", Data: "203.0.113.7", TTL: 300}, {Type: "A", Name: "acme", Data: "203.0.113.7", TTL: 300}}
	if got := dns.held(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("records: %+v", got)
	}
	if rs := e.storedRecords(id); len(rs) != 2 {
		t.Fatalf("%d stored records", len(rs))
	}
	if o := e.order(acct, id); o.State != orderInstalling || o.Step != "naming" {
		t.Fatalf("order after naming: %s %s", o.State, o.Step)
	}
}

func TestNamingTwiceCreatesNoMore(t *testing.T) {
	e, dns := newNamedEnv(t)
	_, id, tok := e.orderAcme()
	for i := 0; i < 2; i++ {
		if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
			t.Fatalf("naming %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if n := dns.createCount(); n != 2 {
		t.Fatalf("%d creates", n)
	}
	if rs := e.storedRecords(id); len(rs) != 2 {
		t.Fatalf("%d stored records", len(rs))
	}
}

func TestNamingPartialFailureRetries(t *testing.T) {
	e, dns := newNamedEnv(t)
	_, id, tok := e.orderAcme()
	dns.createErr[2] = errors.New("DigitalOcean create record: status 500")
	rec := e.progress(tok, "naming", false)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "try again") || strings.Contains(rec.Body.String(), tok) {
		t.Fatalf("partial failure: %d %s", rec.Code, rec.Body.String())
	}
	if rs := e.storedRecords(id); len(rs) != 1 {
		t.Fatalf("%d stored records after a partial failure", len(rs))
	}
	if strings.Contains(e.log.String(), tok) {
		t.Fatal("the log carries the token")
	}
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
		t.Fatalf("retry: %d %s", rec.Code, rec.Body.String())
	}
	if n := dns.createCount(); n != 3 || dns.creates[2].Name != "*.acme" {
		t.Fatalf("creates: %+v", dns.creates)
	}
	if rs := e.storedRecords(id); len(rs) != 2 {
		t.Fatalf("%d stored records after the retry", len(rs))
	}
}

func TestNamingWrongTokenRefused(t *testing.T) {
	e, dns := newNamedEnv(t)
	e.orderAcme()
	wrong, _ := randomToken()
	today := e.progress(wrong, "booting", false)
	rec := e.progress(wrong, "naming", false)
	if rec.Code != http.StatusForbidden || rec.Code != today.Code || rec.Body.String() != today.Body.String() {
		t.Fatalf("wrong token: %d %s (today %d %s)", rec.Code, rec.Body.String(), today.Code, today.Body.String())
	}
	if n := dns.createCount(); n != 0 {
		t.Fatalf("%d creates", n)
	}
}

// Only an address the console would connect to gets a name.
func TestNamingRefusesAddressThatIsNotPublic(t *testing.T) {
	for _, tc := range []struct {
		ip           string
		allowPrivate bool
	}{{"169.254.169.254", true}, {"10.0.0.5", false}, {"203.0.113.7", false}} {
		t.Run(tc.ip, func(t *testing.T) {
			e, dns := newNamedEnv(t)
			e.do.ip = tc.ip
			e.srv.allowPrivateGateways = tc.allowPrivate
			_, id, tok := e.orderAcme()
			if rec := e.progress(tok, "naming", false); rec.Code != http.StatusForbidden ||
				!strings.Contains(rec.Body.String(), `"this server's address cannot be given a name"`) {
				t.Fatalf("naming %s: %d %s", tc.ip, rec.Code, rec.Body.String())
			}
			if n := dns.createCount(); n != 0 || len(e.storedRecords(id)) != 0 {
				t.Fatalf("%d creates", n)
			}
		})
	}
}

// A legacy order without an address has nothing to name.
func TestNamingWithoutSlugDoesNothing(t *testing.T) {
	e := newOrderEnv(t)
	b, _ := e.signedInSiteAdmin("ops@example.test", "192.0.2.70")
	e.makeLegacyUnnamed(b.mustOrder("Plain"))
	dns := newRecordingDNS()
	e.srv.useNames(&WorkspaceNames{DNS: dns, Domain: "example.com"})
	if rec := e.progress(e.do.tokenOf(t, 0), "naming", false); rec.Code != http.StatusOK || dns.createCount() != 0 {
		t.Fatalf("naming without a slug: %d, %d creates", rec.Code, dns.createCount())
	}
}

func TestNamingFailureReason(t *testing.T) {
	e, _ := newNamedEnv(t)
	acct, id, tok := e.orderAcme()
	if rec := e.progress(tok, "naming", true); rec.Code != http.StatusNoContent {
		t.Fatalf("failed naming: %d %s", rec.Code, rec.Body.String())
	}
	if o := e.order(acct, id); o.State != orderFailed || o.Reason != "The console could not create this workspace's address. It is still running: delete it below, then order again. If it keeps failing, tell the console's admin." {
		t.Fatalf("order: %s %q", o.State, o.Reason)
	}
}

func TestUserDataUsesWorkspaceDomain(t *testing.T) {
	in := goldenInput
	in.Domain = "acme.example.com"
	got, err := renderUserData(in)
	if err != nil {
		t.Fatal(err)
	}
	// Every 20 seconds, at most 30 tries: within the API's 60 calls per 10
	// minutes. A 403 ends the loop at once.
	for _, want := range []string{`DOMAIN="acme.example.com"`, `"step":"naming"`, `-lt 30 ]`, "sleep 20", "403) break ;;"} {
		if !strings.Contains(got, want) {
			t.Errorf("the script lacks %s", want)
		}
	}
	if strings.Contains(got, "sslip.io") {
		t.Error("the script still uses sslip.io")
	}
	// naming comes after the address is known and before the install.
	if i, j := strings.Index(got, `"step":"naming"`), strings.Index(got, "step installing_hatchyard"); i < 0 || j < 0 || i > j {
		t.Error("naming is not before the install")
	}
	for _, bad := range []string{"acme.example.com\"; reboot; \"", "acme", "Acme.example.com", "$(reboot).example.com", "acme..example.com"} {
		in.Domain = bad
		if _, err := renderUserData(in); err == nil {
			t.Errorf("domain %q was accepted", bad)
		}
	}

	// The order form puts <slug>.<domain> in the droplet's user data.
	e, _ := newNamedEnv(t)
	e.orderAcme()
	if ud := e.do.created[0].UserData; !strings.Contains(ud, `DOMAIN="acme.example.com"`) || strings.Contains(ud, "sslip.io") {
		t.Fatal("the ordered droplet's user data does not use its address")
	}
}

// No server is set up without its own name: an empty domain is refused, and
// the script has no fallback to a name made from the server's IP.
func TestUserDataRefusesNoDomain(t *testing.T) {
	in := goldenInput
	in.Domain = ""
	if got, err := renderUserData(in); err == nil {
		t.Fatalf("an empty domain was accepted:\n%s", got)
	}
	got, err := renderUserData(goldenInput)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "sslip.io") || strings.Contains(got, "$IP.") {
		t.Fatal("the script still falls back to a name made from the IP")
	}
}

func TestUserDataWithDomainIsValidShell(t *testing.T) {
	in := goldenInput
	in.Domain = "acme.example.com"
	got, err := renderUserData(in)
	if err != nil {
		t.Fatal(err)
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	path := filepath.Join(t.TempDir(), "userdata.sh")
	if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(sh, "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v\n%s", err, out)
	}
}

func TestRegisterNamedWorkspace(t *testing.T) {
	e, _ := newNamedEnv(t)
	// The fake gateway stands in for the server at its named address.
	e.srv.checkOrderGateway = func(ctx context.Context, _, key string, _ netip.Addr) (string, *checkProblem) {
		return checkGatewayWith(ctx, e.srv.gatewayClient(e.gw.URL(), key))
	}
	acct, id, tok := e.orderAcme()
	if rec := e.register(tok, "https://yard.203.0.113.7.sslip.io", gwKeyA); rec.Code != http.StatusForbidden {
		t.Fatalf("sslip address: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.register(tok, "https://yard.acme.example.com", gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("named address: %d %s", rec.Code, rec.Body.String())
	}
	o := e.order(acct, id)
	in, err := e.store.Install(teamOf(t, e.testEnv, acct), o.InstallRow)
	if err != nil {
		t.Fatal(err)
	}
	// Its own domain, acme.example.com, is no base domain.
	if in.URL != "https://yard.acme.example.com" || in.BaseDomain != "" || in.BaseVerified || in.PinIP != "203.0.113.7" {
		t.Fatalf("install: %+v", in)
	}
	if n := e.auditCount("workspace_named", "order "+id+" as acme"); n != 1 {
		t.Fatalf("%d workspace_named audits", n)
	}
}

// makeLegacyUnnamed turns order id into one made before every ordered server
// needed a name: no address, none held for it.
func (e *orderEnv) makeLegacyUnnamed(id string) {
	e.t.Helper()
	if _, err := e.store.db.Exec(`UPDATE orders SET slug = '' WHERE id = ?`, id); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`DELETE FROM workspace_slugs WHERE order_id = ?`, id); err != nil {
		e.t.Fatal(err)
	}
}

// An order made before names were required has no address, and its server
// is still setting up at the sslip name of its IP: it may still register
// there, and only there.
func TestLegacyUnnamedOrderStillRegisters(t *testing.T) {
	e, _ := newNamedEnv(t)
	e.srv.checkOrderGateway = func(ctx context.Context, _, key string, _ netip.Addr) (string, *checkProblem) {
		return checkGatewayWith(ctx, e.srv.gatewayClient(e.gw.URL(), key))
	}
	acct, id, tok := e.orderAcme()
	e.makeLegacyUnnamed(id)
	for _, wrong := range []string{"https://yard.acme.example.com", "https://yard.203.0.113.8.sslip.io"} {
		if rec := e.register(tok, wrong, gwKeyA); rec.Code != http.StatusForbidden {
			t.Fatalf("%s: %d %s", wrong, rec.Code, rec.Body.String())
		}
	}
	if rec := e.register(tok, "https://yard.203.0.113.7.sslip.io", gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("legacy sslip address: %d %s", rec.Code, rec.Body.String())
	}
	o := e.order(acct, id)
	in, err := e.store.Install(teamOf(t, e.testEnv, acct), o.InstallRow)
	if err != nil {
		t.Fatal(err)
	}
	if in.URL != "https://yard.203.0.113.7.sslip.io" || in.BaseDomain != "" || in.PinIP != "203.0.113.7" {
		t.Fatalf("install: %+v", in)
	}
}

// markDeleting puts an order in deleting, as a delete during the droplet's
// create leaves it, and moves the clock past the wait for that create.
func (e *orderEnv) markDeleting(id string) {
	e.t.Helper()
	if _, err := e.store.db.Exec(`UPDATE orders SET state = ? WHERE id = ?`, orderDeleting, id); err != nil {
		e.t.Fatal(err)
	}
	e.clock.Advance(2*doTimeout + time.Minute)
}

func (e *orderEnv) slugReleased(slug string) bool {
	e.t.Helper()
	var at *int64
	if err := e.store.db.QueryRow(`SELECT released_at FROM workspace_slugs WHERE slug = ?`, slug).Scan(&at); err != nil {
		e.t.Fatal(err)
	}
	return at != nil
}

func TestDeleteDropsOnlyStoredRecords(t *testing.T) {
	e, dns := newNamedEnv(t)
	acct, id, tok := e.orderAcme()
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
		t.Fatalf("naming: %d", rec.Code)
	}
	stored := e.storedRecords(id)
	// A record the console did not make, such as the console's own.
	dns.records[99] = DNSRecord{ID: 99, Type: "A", Name: "acme-other", Data: "198.51.100.20", TTL: 300}

	e.markDeleting(id)
	e.sweep()
	if o := e.order(acct, id); o.State != orderDeleted {
		t.Fatalf("state %s", o.State)
	}
	want := []int64{stored[0].ID, stored[1].ID}
	sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
	if got := dns.deleted(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("deleted %v, want %v", got, want)
	}
	if _, ok := dns.records[99]; !ok {
		t.Fatal("a record the console did not make was deleted")
	}
	if rs := e.storedRecords(id); len(rs) != 0 {
		t.Fatalf("%d rows left", len(rs))
	}
	if !e.slugReleased("acme") {
		t.Fatal("the address was not released")
	}
}

// The delete form drops the records too.
func TestDeleteFormDropsRecords(t *testing.T) {
	e, dns := newNamedEnv(t)
	_, id, tok := e.orderAcme()
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
		t.Fatalf("naming: %d", rec.Code)
	}
	b := e.adminBrowser()
	csrf := b.csrf("/admin/servers/" + id + "/delete")

	dns.deleteErr = errors.New("DigitalOcean delete record: status 500")
	if rec := b.do("POST", "/admin/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {"Acme"}}); rec.Code == http.StatusSeeOther {
		t.Fatal("the delete went on although the records were not deleted")
	}
	if e.do.dropletCount() != 1 || len(e.storedRecords(id)) != 2 {
		t.Fatal("a failed record delete changed something")
	}
	dns.deleteErr = nil
	if rec := b.do("POST", "/admin/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {"Acme"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if len(dns.deleted()) != 2 || len(e.storedRecords(id)) != 0 || !e.slugReleased("acme") {
		t.Fatal("the delete form did not drop the records and release the address")
	}
}

func TestDeleteKeepsDeletingWhenDNSFails(t *testing.T) {
	e, dns := newNamedEnv(t)
	acct, id, tok := e.orderAcme()
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
		t.Fatalf("naming: %d", rec.Code)
	}
	dns.deleteErr = errors.New("DigitalOcean delete record: status 500")
	e.markDeleting(id)
	e.sweep()
	if o := e.order(acct, id); o.State != orderDeleting {
		t.Fatalf("state %s after a failed record delete", o.State)
	}
	// The server stays until its records are gone, so they never point at
	// an address DigitalOcean may give someone else.
	if e.do.dropletCount() != 1 || len(e.storedRecords(id)) != 2 {
		t.Fatalf("%d droplets, %d rows", e.do.dropletCount(), len(e.storedRecords(id)))
	}
	dns.deleteErr = nil
	e.sweep()
	if o := e.order(acct, id); o.State != orderDeleted || e.do.dropletCount() != 0 || len(e.storedRecords(id)) != 0 {
		t.Fatalf("after the retry: %s, %d droplets", o.State, e.do.dropletCount())
	}
}

func TestSweepDropsOrphanRecords(t *testing.T) {
	e, dns := newNamedEnv(t)
	acct, id, tok := e.orderAcme()
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
		t.Fatalf("naming: %d", rec.Code)
	}
	// The order was marked deleted but its records were left behind, as a
	// crash between the two would.
	if err := e.store.DeleteOrder(acct, id, "", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	// And a row whose order is gone altogether.
	gone := strings.Repeat("e", 32)
	dns.records[77] = DNSRecord{ID: 77, Type: "A", Name: "gone", Data: "198.51.100.21", TTL: 300}
	if err := e.store.AddDNSRecord(gone, DNSRecord{ID: 77, Type: "A", Name: "gone", Domain: "example.com"}, e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	dns.records[99] = DNSRecord{ID: 99, Type: "A", Name: "kept", Data: "198.51.100.20", TTL: 300}

	e.sweep()
	if got := dns.deleted(); len(got) != 3 {
		t.Fatalf("deleted %v", got)
	}
	if _, ok := dns.records[99]; !ok || len(dns.records) != 1 {
		t.Fatalf("records left: %+v", dns.records)
	}
	if len(e.storedRecords(id)) != 0 || len(e.storedRecords(gone)) != 0 {
		t.Fatal("orphan rows left")
	}
	if e.auditCount("orphan_dns_deleted", "order "+id) != 1 || e.auditCount("orphan_dns_deleted", "order "+gone) != 1 {
		t.Fatal("orphan_dns_deleted not audited")
	}
	// A live order's records are not orphans.
	e2, dns2 := newNamedEnv(t)
	_, id2, tok2 := e2.orderAcme()
	e2.progress(tok2, "naming", false)
	e2.sweep()
	if len(dns2.deleted()) != 0 || len(e2.storedRecords(id2)) != 2 {
		t.Fatal("a live order's records were swept")
	}
}

// A delete that comes in while naming waits for the lock wins: nothing makes
// the records again.
func TestNamingAfterDeleteCreatesNothing(t *testing.T) {
	for _, state := range []string{orderDeleting, orderDeleted} {
		t.Run(state, func(t *testing.T) {
			e, dns := newNamedEnv(t)
			acct, id, _ := e.orderAcme()
			stale := e.order(acct, id)
			if _, err := e.store.db.Exec(`UPDATE orders SET state = ? WHERE id = ?`, state, id); err != nil {
				t.Fatal(err)
			}
			if err := e.srv.ensureRecords(context.Background(), &stale); !errors.Is(err, errOrderNotNamable) {
				t.Fatalf("ensureRecords: %v", err)
			}
			if n := dns.createCount(); n != 0 || len(e.storedRecords(id)) != 0 {
				t.Fatalf("%d creates", n)
			}
		})
	}
}

// namedWithRecordsNamesOff is a named workspace with its records, on a
// console whose names have since gone off.
func namedWithRecordsNamesOff(t *testing.T) (*orderEnv, int64, string) {
	e, _ := newNamedEnv(t)
	acct, id, tok := e.orderAcme()
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
		t.Fatalf("naming: %d", rec.Code)
	}
	e.namesDown()
	return e, acct, id
}

func TestDeleteFormKeepsServerWhileNamesOff(t *testing.T) {
	e, acct, id := namedWithRecordsNamesOff(t)
	b := e.adminBrowser()
	rec := b.do("POST", "/admin/servers/"+id+"/delete", url.Values{"csrf": {b.csrf("/admin/servers/" + id + "/delete")}, "confirm": {"Acme"}})
	body := strings.ReplaceAll(rec.Body.String(), "&#39;", "'")
	if rec.Code == http.StatusSeeOther || !strings.Contains(body, "This workspace's address can't be removed while workspace names are off, so the server is kept until it can be. Try again later. If it keeps happening, tell the console's admin.") {
		t.Fatalf("delete with names off: %d %s", rec.Code, body)
	}
	if e.do.dropletCount() != 1 || len(e.do.deletedTags) != 0 || len(e.storedRecords(id)) != 2 || e.order(acct, id).State == orderDeleted {
		t.Fatal("the server or its records changed")
	}
}

func TestSweepKeepsDeletingWhileNamesOff(t *testing.T) {
	e, acct, id := namedWithRecordsNamesOff(t)
	e.markDeleting(id)
	e.sweep()
	if o := e.order(acct, id); o.State != orderDeleting || e.do.dropletCount() != 1 || len(e.storedRecords(id)) != 2 {
		t.Fatalf("after the sweep: %s, %d droplets", o.State, e.do.dropletCount())
	}
	if l := e.log.String(); !strings.Contains(l, "WARN") || !strings.Contains(l, "workspace names are off") || !strings.Contains(l, id) {
		t.Fatalf("no warning with the order id: %s", l)
	}
}

func TestOrphanDropletKeptWhileItsOrderHasRecords(t *testing.T) {
	e, acct, id := namedWithRecordsNamesOff(t)
	// The order is deleted but its records remain (a crash, or names off).
	if err := e.store.DeleteOrder(acct, id, "", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	e.sweep() // noted as an orphan
	e.clock.Advance(defaultFailedRetention + time.Hour)
	e.sweep() // past the retention time
	if e.do.dropletCount() != 1 || len(e.do.deletedTags) != 0 {
		t.Fatal("an orphan droplet was deleted while its order still has DNS records")
	}
}

// A freshly ordered, named workspace installs a public app: its own domain
// is not a base domain that would give the app a refused second name.
func TestOrderedWorkspaceInstallsPublicApp(t *testing.T) {
	e, _ := newNamedEnv(t)
	e.srv.checkOrderGateway = func(ctx context.Context, _, key string, _ netip.Addr) (string, *checkProblem) {
		return checkGatewayWith(ctx, e.srv.gatewayClient(e.gw.URL(), key))
	}
	acct, id, tok := e.orderAcme()
	if rec := e.register(tok, "https://yard.acme.example.com", gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	o := e.order(acct, id)
	// Reach the fake gateway at the workspace's name, without the pin.
	if _, err := e.store.db.Exec(`UPDATE installs SET pin_ip = '' WHERE id = ?`, o.InstallRow); err != nil {
		t.Fatal(err)
	}
	e.srv.gatewayHTTP = &http.Client{Transport: toFake{strings.TrimPrefix(e.gw.URL(), "http://")}}
	b := e.browser("192.0.2.71")
	b.mustSignIn("ops@example.test", "a long test password")
	code, out := installApp(b, o.InstallRow, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	if code != http.StatusSeeOther {
		t.Fatalf("a public app on a freshly ordered workspace: %d: %s", code, out)
	}
}

// A workspace already stored with its own domain as its base domain, as
// ordered workspaces once were, reads as having none; a base of the
// team's own elsewhere, or none at all, reads as stored.
func TestOwnDomainBaseReadsAsUnset(t *testing.T) {
	for _, tc := range []struct {
		base, url string
		usable    bool
	}{
		{"acme.example.com", "https://yard.acme.example.com", false},
		{"apps.acme.example.com", "https://yard.acme.example.com", false},
		{"203.0.113.7.sslip.io", "https://yard.203.0.113.7.sslip.io", false},
		{"apps.team.example.org", "https://yard.acme.example.com", true},
		{"notacme.example.com", "https://yard.acme.example.com", true},
		{"apps.team.example.org", "https://yard.203.0.113.7.sslip.io", true},
		{"", "https://yard.acme.example.com", true},
	} {
		if got := usableBase(tc.base, tc.url); got != tc.usable {
			t.Errorf("usableBase(%q, %q) = %v, want %v", tc.base, tc.url, got, tc.usable)
		}
	}
}
