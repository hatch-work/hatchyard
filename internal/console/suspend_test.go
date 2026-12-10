package console

import (
	"context"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"
)

const suspendedBanner = "This workspace is suspended. Contact support."

// readyAcme orders the workspace acme and takes it through naming and
// registration, so it is ready with two stored records.
func (e *orderEnv) readyAcme() (acct int64, id string) {
	t := e.t
	t.Helper()
	e.srv.checkOrderGateway = func(ctx context.Context, _, key string, _ netip.Addr) (string, *checkProblem) {
		return checkGatewayWith(ctx, e.srv.gatewayClient(e.gw.URL(), key))
	}
	acct, id, tok := e.orderAcme()
	if rec := e.progress(tok, "naming", false); rec.Code != http.StatusOK {
		t.Fatalf("naming: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.register(tok, "https://yard.acme.example.com", gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	if o := e.order(acct, id); o.State != orderReady || len(e.storedRecords(id)) != 2 {
		t.Fatalf("not ready with two records: %s, %d", o.State, len(e.storedRecords(id)))
	}
	return acct, id
}

// pinToFakeGateway points the install's connection at the fake gateway on
// 127.0.0.1, keeping its name. Left on 203.0.113.7, a documentation address
// nothing answers on, every workspace page waits out gatewayTimeout.
func (e *orderEnv) pinToFakeGateway(installRow string) {
	e.t.Helper()
	port := e.gw.URL()[strings.LastIndex(e.gw.URL(), ":"):]
	if _, err := e.store.db.Exec(`UPDATE installs SET url = ?, pin_ip = '127.0.0.1' WHERE id = ?`, "http://yard.acme.example.com"+port, installRow); err != nil {
		e.t.Fatal(err)
	}
}

func (b *browser) suspend(id, reason string) *http.Response {
	return b.act("suspend", id, reason)
}

func (b *browser) restore(id, reason string) *http.Response {
	return b.act("restore", id, reason)
}

func (b *browser) act(what, id, reason string) *http.Response {
	b.e.t.Helper()
	return b.do("POST", "/admin/servers/"+id+"/"+what, url.Values{"csrf": {b.csrf("/admin/servers")}, "reason": {reason}}).Result()
}

func TestSuspendDropsOnlyThatWorkspacesRecords(t *testing.T) {
	e, dns := newNamedEnv(t)
	_, a := e.readyAcme()
	// A second named workspace, B, with its own stored records.
	for _, name := range []string{"beta", "*.beta"} {
		r := DNSRecord{Type: "A", Name: name, Data: "203.0.113.8", TTL: 300}
		rid, _ := dns.CreateRecord(context.Background(), "example.com", r)
		r.ID = rid
		if err := e.store.AddDNSRecord("b"+strings.Repeat("0", 31), r, e.clock.Now()); err != nil {
			t.Fatal(err)
		}
	}
	before := dns.createCount()
	stored := e.storedRecords(a)
	admin := e.adminBrowser()
	if res := admin.suspend(a, "abuse report"); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("suspend: %d", res.StatusCode)
	}
	want := []int64{stored[0].ID, stored[1].ID}
	if want[0] > want[1] {
		want[0], want[1] = want[1], want[0]
	}
	if got := dns.deleted(); len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("deleted %v, want %v", got, want)
	}
	if len(e.storedRecords(a)) != 0 || len(e.storedRecords("b"+strings.Repeat("0", 31))) != 2 {
		t.Fatal("the stored rows are not A gone, B kept")
	}
	if got := dns.held(); len(got) != 2 || got[0].Name != "*.beta" || got[1].Name != "beta" {
		t.Fatalf("zone after: %+v", got)
	}
	if dns.createCount() != before {
		t.Fatal("suspending made records")
	}
	if e.do.dropletCount() != 1 {
		t.Fatal("suspending touched the server")
	}
}

func TestRestoreRecreatesRecords(t *testing.T) {
	e, dns := newNamedEnv(t)
	acct, id := e.readyAcme()
	old := e.storedRecords(id)
	admin := e.adminBrowser()
	if res := admin.suspend(id, "abuse report"); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("suspend: %d", res.StatusCode)
	}
	o := e.order(acct, id)
	if o.SuspendedAt == nil || o.SuspendReason != "abuse report" || o.State != orderReady {
		t.Fatalf("after suspend: %+v", o)
	}
	if res := admin.restore(id, "resolved"); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("restore: %d", res.StatusCode)
	}
	if o := e.order(acct, id); o.SuspendedAt != nil || o.SuspendReason != "" {
		t.Fatalf("after restore: %+v", o)
	}
	now := e.storedRecords(id)
	if len(now) != 2 {
		t.Fatalf("%d rows after restore", len(now))
	}
	for _, r := range now {
		if r.ID == old[0].ID || r.ID == old[1].ID {
			t.Fatalf("record id %d was reused", r.ID)
		}
	}
	if got := dns.held(); len(got) != 2 || got[0].Name != "*.acme" || got[0].Data != "203.0.113.7" || got[1].Name != "acme" {
		t.Fatalf("zone: %+v", got)
	}
}

func TestSuspendNonAdminGets404(t *testing.T) {
	e, dns := newNamedEnv(t)
	_, id := e.readyAcme()
	teamAdmin, _ := e.signedInBrowser("boss@example.test", "192.0.2.101")
	dev, _ := joinTeam(t, teamAdmin, "dev@example.test", "developer", "", "192.0.2.102")
	out := e.browser("192.0.2.103")
	out.do("GET", "/signin", nil) // the sign-in page sets the anonymous token
	creates, deletes := dns.createCount(), len(dns.deleted())
	for name, b := range map[string]*browser{"team admin": teamAdmin, "developer": dev, "signed out": out} {
		for _, what := range []string{"suspend", "restore"} {
			form := url.Values{"reason": {"because"}}
			if b == out {
				form.Set("csrf", csrfCookieOf(out))
			} else {
				form.Set("csrf", b.csrf("/team"))
			}
			if rec := b.do("POST", "/admin/servers/"+id+"/"+what, form); rec.Code != http.StatusNotFound {
				t.Errorf("%s %s: %d", name, what, rec.Code)
			}
		}
	}
	if dns.createCount() != creates || len(dns.deleted()) != deletes {
		t.Fatal("DNS was called")
	}
	if o, _ := e.store.AnyOrder(id); o.SuspendedAt != nil {
		t.Fatal("the order was suspended")
	}
}

func csrfCookieOf(b *browser) string {
	if c := b.cookies[csrfCookie]; c != nil {
		return c.Value
	}
	b.e.t.Fatal("no anonymous csrf cookie")
	return ""
}

func TestSuspendNeedsReason(t *testing.T) {
	e, dns := newNamedEnv(t)
	acct, id := e.readyAcme()
	admin := e.adminBrowser()
	for _, reason := range []string{"", "   ", strings.Repeat("x", 201), "bad\x00reason"} {
		res := admin.suspend(id, reason)
		if res.StatusCode != http.StatusBadRequest {
			t.Fatalf("reason %q: %d", reason, res.StatusCode)
		}
	}
	if body := admin.last.Body.String(); !strings.Contains(body, "Give a reason; it goes in the audit log.") {
		t.Fatalf("no message: %s", body)
	}
	if len(dns.deleted()) != 0 || e.order(acct, id).SuspendedAt != nil {
		t.Fatal("a suspend without a reason changed something")
	}
	if res := admin.suspend(id, strings.Repeat("x", 200)); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("a 200 character reason: %d", res.StatusCode)
	}
}

func TestSuspendOnlyRunningNamedWorkspace(t *testing.T) {
	e, dns := newNamedEnv(t)
	_, id, _ := e.orderAcme() // booting, not ready
	admin := e.adminBrowser()
	if res := admin.suspend(id, "why"); res.StatusCode != http.StatusConflict ||
		!strings.Contains(admin.last.Body.String(), "Only a running workspace with its own name can be suspended.") {
		t.Fatalf("booting order: %d %s", res.StatusCode, admin.last.Body.String())
	}
	if len(dns.deleted()) != 0 {
		t.Fatal("records were deleted")
	}
}

// With names off the records cannot be deleted, so the workspace stays as it is.
func TestSuspendWhileNamesOffRefused(t *testing.T) {
	e, _ := newNamedEnv(t)
	acct, id := e.readyAcme()
	e.namesDown()
	admin := e.adminBrowser()
	if res := admin.suspend(id, "why"); res.StatusCode != http.StatusServiceUnavailable ||
		!strings.Contains(admin.last.Body.String(), "Workspace names are off, so this workspace&#39;s address can&#39;t be removed right now. Check Health.") {
		t.Fatalf("names off: %d %s", res.StatusCode, admin.last.Body.String())
	}
	if e.order(acct, id).SuspendedAt != nil || len(e.storedRecords(id)) != 2 {
		t.Fatal("something changed")
	}
}

func TestSuspendAudited(t *testing.T) {
	e, _ := newNamedEnv(t)
	_, id := e.readyAcme()
	admin := e.adminBrowser()
	admin.suspend(id, "spam site")
	admin.restore(id, "owner fixed it")
	if e.auditCount("workspace_suspended", "order "+id+": spam site") != 1 || e.auditCount("workspace_restored", "order "+id+": owner fixed it") != 1 {
		t.Fatal("the audit rows are missing")
	}
	var who int64
	if err := e.store.db.QueryRow(`SELECT account_id FROM audit WHERE action = 'workspace_suspended'`).Scan(&who); err != nil {
		t.Fatal(err)
	}
	if a, err := e.store.AccountByEmail("admin@example.test"); err != nil || a.ID != who {
		t.Fatalf("audited account %d, want the admin", who)
	}
}

func TestAdminServersShowsSuspendAndRestore(t *testing.T) {
	e, _ := newNamedEnv(t)
	_, id := e.readyAcme()
	admin := e.adminBrowser()
	body := admin.do("GET", "/admin/servers", nil).Body.String()
	if !strings.Contains(body, `action="/admin/servers/`+id+`/suspend"`) || strings.Contains(body, "Suspended") || strings.Contains(body, "/restore") {
		t.Fatalf("before: %s", body)
	}
	admin.suspend(id, "why")
	body = admin.do("GET", "/admin/servers", nil).Body.String()
	if !strings.Contains(body, `action="/admin/servers/`+id+`/restore"`) || !strings.Contains(body, "Suspended") || strings.Contains(body, "/suspend\"") {
		t.Fatalf("after: %s", body)
	}
}

func TestCustomerSeesSuspended(t *testing.T) {
	e, _ := newNamedEnv(t)
	acct, id := e.readyAcme()
	o := e.order(acct, id)
	e.pinToFakeGateway(o.InstallRow)
	cust := e.browser("192.0.2.77")
	cust.mustSignIn("ops@example.test", "a long test password")
	page := "/installs/" + o.InstallRow
	if body := cust.do("GET", page, nil).Body.String(); strings.Contains(body, suspendedBanner) {
		t.Fatal("the banner shows before the suspend")
	}
	admin := e.adminBrowser()
	admin.suspend(id, "why")
	for _, p := range []string{page, page + "/apps"} {
		rec := cust.do("GET", p, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), suspendedBanner) {
			t.Fatalf("%s: %d, no banner", p, rec.Code)
		}
	}
	admin.restore(id, "ok")
	if body := cust.do("GET", page, nil).Body.String(); strings.Contains(body, suspendedBanner) {
		t.Fatal("the banner stays after the restore")
	}
}

func TestDeleteSuspendedReleasesSlug(t *testing.T) {
	e, dns := newNamedEnv(t)
	acct, id := e.readyAcme()
	admin := e.adminBrowser()
	admin.suspend(id, "why")
	deletes := len(dns.deleted())
	csrf := admin.csrf("/admin/servers/" + id + "/delete")
	if res := admin.do("POST", "/admin/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {"Acme"}}); res.Code != http.StatusSeeOther {
		t.Fatalf("delete: %d %s", res.Code, res.Body.String())
	}
	if o := e.order(acct, id); o.State != orderDeleted {
		t.Fatalf("state %s", o.State)
	}
	if !e.slugReleased("acme") {
		t.Fatal("the address was not released")
	}
	if len(dns.deleted()) != deletes || e.do.dropletCount() != 0 {
		t.Fatal("unexpected DNS deletes or the droplet is still there")
	}
}
