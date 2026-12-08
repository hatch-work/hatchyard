package console

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func (e *orderEnv) sweep() { e.srv.SweepOrders(context.Background()) }

func TestSweepFailsOrdersPastTwoHours(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.90")
	id := b.mustOrder("Quiet server")
	e.clock.Advance(time.Hour)
	e.sweep()
	if o := e.order(acct, id); o.State != orderBooting {
		t.Fatalf("after 1 hour: %s", o.State)
	}
	e.clock.Advance(time.Hour + time.Minute)
	e.sweep()
	if o := e.order(acct, id); o.State != orderFailed || !strings.Contains(o.Reason, "2 hours") {
		t.Fatalf("after 2 hours: %+v", o)
	}
	if e.do.dropletCount() != 1 {
		t.Fatal("the droplet went before the retention time")
	}
}

func TestSweepDeletesFailedDropletsAfterRetention(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.91")
	failedID := b.mustOrder("Broken")
	readyID := b.mustOrder("Fine")
	if rec := e.progress(e.do.tokenOf(t, 0), "adding_gitea", true); rec.Code != http.StatusNoContent {
		t.Fatalf("progress: %d", rec.Code)
	}
	if rec := e.register(e.do.tokenOf(t, 1), e.gw.URL(), gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	e.clock.Advance(23 * time.Hour)
	e.sweep()
	if e.order(acct, failedID).State != orderFailed || len(e.do.deletedTags) != 0 {
		t.Fatal("a failed droplet went before the retention time")
	}
	e.clock.Advance(2 * time.Hour)
	e.sweep()
	o := e.order(acct, failedID)
	if o.State != orderDeleted || !strings.Contains(o.Reason, "deleted automatically 24 hours after it failed") {
		t.Fatalf("failed order after retention: %+v", o)
	}
	if len(e.do.deletedTags) != 1 || e.do.deletedTags[0] != orderTag(failedID) {
		t.Fatalf("deleted tags: %v", e.do.deletedTags)
	}
	if e.order(acct, readyID).State != orderReady || e.do.dropletCount() != 1 {
		t.Fatal("the sweeper touched a ready server")
	}
	// The retention is a setting.
	e.srv.provision.FailedRetention = time.Hour
	b.mustSignIn("buyer@example.test", "a long test password") // the session idled out
	id := b.mustOrder("Broken again")
	e.progress(e.do.tokenOf(t, 2), "booting", true)
	e.clock.Advance(61 * time.Minute)
	e.sweep()
	if e.order(acct, id).State != orderDeleted {
		t.Fatal("a 1-hour retention was not used")
	}
}

func TestSweepFindsAndDeletesOrphanDroplets(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.92")
	liveID := b.mustOrder("Live")
	goneID := b.mustOrder("Gone")
	// An order marked deleted whose droplet is still there (say, a delete
	// that failed half way), a droplet whose order the console never had,
	// and a droplet of someone else entirely.
	if err := e.store.DeleteOrder(acct, goneID, "", e.clock.Now()); err != nil {
		t.Fatal(err)
	}
	unknown := e.do.addDroplet(orderTag("ffffffffffffffffffffffffffffffff"))
	other := e.do.addDroplet("production")

	e.sweep()
	orphans, _ := e.store.ListOrphans()
	if len(orphans) != 2 {
		t.Fatalf("orphans after the first sweep: %+v", orphans)
	}
	if len(e.do.deletedTags) != 0 {
		t.Fatal("an orphan was deleted before the retention time")
	}
	a := e.adminBrowser()
	page := a.do("GET", "/admin/servers", nil).Body.String()
	if !strings.Contains(page, orderTag(goneID)) || !strings.Contains(page, itoa(unknown)) {
		t.Fatal("the admin page does not list the orphans")
	}

	e.clock.Advance(25 * time.Hour)
	e.sweep()
	got := strings.Join(e.do.deletedTags, " ")
	if !strings.Contains(got, orderTag(goneID)) || !strings.Contains(got, "ffffffffffffffffffffffffffffffff") || len(e.do.deletedTags) != 2 {
		t.Fatalf("deleted tags: %v", e.do.deletedTags)
	}
	if orphans, _ := e.store.ListOrphans(); len(orphans) != 0 {
		t.Fatalf("orphans left: %+v", orphans)
	}
	e.do.mu.Lock()
	_, otherThere := e.do.droplets[other]
	e.do.mu.Unlock()
	if !otherThere {
		t.Fatal("the sweeper deleted a droplet without an order tag")
	}
	// The live order failed at 2 hours and its droplet went after the
	// retention, by its own tag; it was never an orphan.
	if o := e.order(acct, liveID); o.State != orderFailed {
		t.Fatalf("live order: %s", o.State)
	}
	// A droplet that is gone is forgotten.
	e.sweep()
	if orphans, _ := e.store.ListOrphans(); len(orphans) != 0 {
		t.Fatal("orphan rows linger")
	}
}

// adminBrowser signs in an admin account.
func (e *orderEnv) adminBrowser() *browser {
	e.addAccount("admin@example.test", "the admin's long password", true)
	a := e.browser("192.0.2.99")
	a.mustSignIn("admin@example.test", "the admin's long password")
	return a
}

// A delete that arrives while DigitalOcean is still making the droplet must
// not leave the droplet running.
func TestDeleteWhileTheDropletIsBeingCreated(t *testing.T) {
	for _, tc := range []struct {
		name          string
		deleteFailsAt bool // the order's own delete after create fails; the sweeper finishes
	}{{"the order request deletes it", false}, {"the sweeper deletes it", true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newOrderEnv(t)
			b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.93")
			e.do.started, e.do.release = make(chan struct{}), make(chan struct{})
			team := b.ownTeamOption()
			tok := b.csrf("/servers/new")
			session := b.cookies[sessionCookie].Value
			done := make(chan int)
			go func() {
				form := url.Values{"csrf": {tok}, "team": {team}, "name": {"Hasty"}}
				req := httptest.NewRequest("POST", testPublicURL+"/servers", strings.NewReader(form.Encode()))
				req.RemoteAddr = "192.0.2.93:40000"
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.AddCookie(&http.Cookie{Name: sessionCookie, Value: session})
				rec := httptest.NewRecorder()
				e.h.ServeHTTP(rec, req)
				done <- rec.Code
			}()
			<-e.do.started
			list, _ := e.store.ListOrders(acct)
			if len(list) != 1 || list[0].State != orderCreating {
				t.Fatalf("orders while creating: %+v", list)
			}
			id := list[0].ID
			if rec := b.do("POST", "/servers/"+id+"/delete", url.Values{"csrf": {tok}, "confirm": {"Hasty"}}); rec.Code != http.StatusSeeOther {
				t.Fatalf("delete while creating: %d %s", rec.Code, rec.Body.String())
			}
			if o := e.order(acct, id); o.State != orderDeleting {
				t.Fatalf("state after the early delete: %s", o.State)
			}
			if tc.deleteFailsAt {
				e.do.deleteErr = errors.New("DigitalOcean delete droplets: status 500")
			}
			close(e.do.release)
			<-done
			o := e.order(acct, id)
			if o.DropletID == 0 {
				t.Fatal("the droplet id was not recorded")
			}
			if tc.deleteFailsAt {
				if o.State != orderDeleting || e.do.dropletCount() != 1 {
					t.Fatalf("after a failed delete: %s, %d droplets", o.State, e.do.dropletCount())
				}
				e.do.deleteErr = nil
				e.sweep() // the droplet appears in the listing: deleted by tag
				e.clock.Advance(2 * time.Minute)
				e.sweep() // and the order is finished
				o = e.order(acct, id)
			}
			if o.State != orderDeleted || e.do.dropletCount() != 0 {
				t.Fatalf("after create returned: %s, %d droplets", o.State, e.do.dropletCount())
			}
		})
	}
}

func TestAdminServersPageAndDelete(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.94")
	id := b.mustOrder("Customer box")
	// Ordering is for site admins; a customer reaches neither Hosting nor
	// the admin page.
	cust, _ := e.signedInBrowser("customer@example.test", "192.0.2.95")
	if rec := cust.do("GET", "/admin/servers", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("a customer on the admin page: %d", rec.Code)
	}
	if rec := cust.do("GET", "/servers/"+id, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("a customer on Hosting: %d", rec.Code)
	}
	a := e.adminBrowser()
	page := a.do("GET", "/admin/servers", nil)
	body := page.Body.String()
	if page.Code != http.StatusOK || !strings.Contains(body, "Customer box") || !strings.Contains(body, "buyer@example.test") || !strings.Contains(body, itoa(e.do.next)) {
		t.Fatalf("admin page: %d %s", page.Code, body)
	}
	if rec := a.do("GET", "/admin/servers/"+id+"/delete", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `action="/admin/servers/`+id+`/delete"`) {
		t.Fatalf("admin delete page: %d", rec.Code)
	}
	csrf := a.csrf("/admin/servers/" + id + "/delete")
	if rec := a.do("POST", "/admin/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {"customer box"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong name: %d", rec.Code)
	}
	rec := a.do("POST", "/admin/servers/"+id+"/delete", url.Values{"csrf": {csrf}, "confirm": {"Customer box"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/admin/servers" {
		t.Fatalf("admin delete: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if e.order(acct, id).State != orderDeleted || len(e.do.deletedTags) != 1 || e.do.deletedTags[0] != orderTag(id) {
		t.Fatal("the admin delete did not delete by the order's tag")
	}
}

func TestOrdersKeepTheirAccount(t *testing.T) {
	e := newOrderEnv(t)
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.95")
	b.mustOrder("Billed box")
	if _, err := e.store.db.Exec(`DELETE FROM accounts WHERE id = ?`, acct); err == nil {
		t.Fatal("an account with orders was deleted; its billing rows would go with it")
	}
	if n, _ := e.store.CountLiveOrders(acct); n != 1 {
		t.Fatal("the order is gone")
	}
}

// fakeDNS is a resolver that answers every A question with ip, whatever the
// name: a DNS answer that does not match the droplet.
func fakeDNS(ip net.IP) *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			for {
				var n uint16
				if err := binary.Read(server, binary.BigEndian, &n); err != nil {
					return
				}
				q := make([]byte, n)
				if _, err := io.ReadFull(server, q); err != nil || len(q) < 12 {
					return
				}
				end := 12
				for end < len(q) && q[end] != 0 {
					end += int(q[end]) + 1
				}
				end += 5 // the root label, type and class
				if end > len(q) {
					return
				}
				qtype := binary.BigEndian.Uint16(q[end-4:])
				resp := append([]byte{}, q[:2]...)
				resp = append(resp, 0x81, 0x80, 0, 1)
				if qtype == 1 {
					resp = append(resp, 0, 1)
				} else {
					resp = append(resp, 0, 0)
				}
				resp = append(resp, 0, 0, 0, 0)
				resp = append(resp, q[12:end]...)
				if qtype == 1 {
					resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
					resp = append(resp, ip.To4()...)
				}
				binary.Write(server, binary.BigEndian, uint16(len(resp)))
				server.Write(resp)
			}
		}()
		return client, nil
	}}
}

// An ordered server's gateway is reached at the droplet IP DigitalOcean
// reports, with TLS for its name: what DNS says for the name does not
// matter.
func TestOrderedGatewayIsDialedAtTheDropletIP(t *testing.T) {
	e := newOrderEnv(t)
	tlsGW := httptest.NewTLSServer(e.gw.srv.Config.Handler)
	t.Cleanup(tlsGW.Close)
	_, port, _ := net.SplitHostPort(tlsGW.Listener.Addr().String())
	// httptest's certificate is for example.com; DNS says example.com is
	// at 192.0.2.1, which is not the droplet.
	e.srv.resolver = fakeDNS(net.ParseIP("192.0.2.1"))
	hc, err := e.srv.newGatewayHTTPClient(tlsGW.Client())
	if err != nil {
		t.Fatal(err)
	}
	e.srv.gatewayHTTP = hc
	gwURL := "https://example.com:" + port
	e.srv.orderGatewayURL = func(*Order, string, string) string { return gwURL }

	// Without the pin, the console goes where DNS says, and that is refused.
	err = e.srv.gatewayClient(gwURL, gwKeyA).Health(context.Background())
	if err == nil || !strings.Contains(err.Error(), "192.0.2.1") {
		t.Fatalf("unpinned: %v (the fake DNS answer was not used)", err)
	}

	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.96")
	id := b.mustOrder("Pinned")
	if rec := e.register(e.do.tokenOf(t, 0), gwURL, gwKeyA); rec.Code != http.StatusOK {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	o := e.order(acct, id)
	in, err := e.store.Install(teamOf(t, e.testEnv, acct), o.InstallRow)
	if err != nil || in.PinIP != "127.0.0.1" || in.URL != gwURL {
		t.Fatalf("install: %+v %v", in, err)
	}
	// Every later call goes to the pinned IP too.
	rec := b.do("GET", "/installs/"+in.ID, nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "could not reach") {
		t.Fatalf("overview of the pinned install: %d %s", rec.Code, rec.Body.String())
	}
}

// orderErrors points the console's log at a buffer and returns a function
// that reads the Error lines logged so far.
func (e *orderEnv) orderErrors() func() []map[string]any {
	var out bytes.Buffer
	e.srv.log = slog.New(slog.NewJSONHandler(&out, nil))
	return func() []map[string]any { return linesAt(logLines(e.t, &out), "ERROR") }
}

// A server that reports a failed step is logged once, at Error, so it
// reaches Sentry.
func TestFailedProgressLogsOneError(t *testing.T) {
	e := newOrderEnv(t)
	errs := e.orderErrors()
	b, _ := e.signedInSiteAdmin("buyer@example.test", "192.0.2.93")
	id := b.mustOrder("Broken")
	if rec := e.progress(e.do.tokenOf(t, 0), "adding_gitea", true); rec.Code != http.StatusNoContent {
		t.Fatalf("progress: %d", rec.Code)
	}
	got := errs()
	if len(got) != 1 || got[0]["msg"] != "order: the server stopped setting up" || got[0]["order_id"] != id || got[0]["step"] != "adding_gitea" {
		t.Fatalf("error lines: %v", got)
	}
}

// An order that runs out of time is logged once, at Error, by whichever of
// the page and the sweep fails it first.
func TestExpiredOrderLogsOneError(t *testing.T) {
	e := newOrderEnv(t)
	errs := e.orderErrors()
	b, acct := e.signedInSiteAdmin("buyer@example.test", "192.0.2.94")
	id := b.mustOrder("Slow")
	stale := e.order(acct, id)
	e.clock.Advance(2*time.Hour + time.Minute)
	e.sweep()
	e.sweep()
	e.srv.expireOrder(context.Background(), &stale) // already failed: not logged again
	got := errs()
	if len(got) != 1 || got[0]["msg"] != "order: the server did not finish setting up within 2 hours" || got[0]["order_id"] != id {
		t.Fatalf("error lines: %v", got)
	}
	if e.order(acct, id).State != orderFailed {
		t.Fatal("the order was not failed")
	}
}
