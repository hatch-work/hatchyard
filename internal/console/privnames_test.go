package console

import (
	"bytes"
	"context"
	"errors"
	"html"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

func TestPrivateNameTargets(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	conn := func(lan string, connected bool, ago time.Duration) client.Device {
		d := client.Device{Kind: client.DeviceConnector, LANAddress: lan, Connected: connected}
		if ago >= 0 {
			d.LastSeen = now.Add(-ago)
		}
		return d
	}
	for _, tc := range []struct {
		name  string
		conns []client.Device
		want  []string
	}{
		{"connected", []client.Device{conn("192.168.1.20", true, -1)}, []string{"192.168.1.20"}},
		{"seen under five minutes ago", []client.Device{conn("10.0.0.5", false, 4*time.Minute)}, []string{"10.0.0.5"}},
		{"seen over five minutes ago", []client.Device{conn("10.0.0.5", false, 6*time.Minute)}, nil},
		{"never seen", []client.Device{conn("10.0.0.5", false, -1)}, nil},
		{"none", nil, nil},
		{"no office address", []client.Device{conn("", true, -1)}, nil},
		{"a public address is never published", []client.Device{conn("203.0.113.9", true, -1), conn("8.8.8.8", true, -1)}, nil},
		{"not an IPv4 address", []client.Device{conn("fd00::1", true, -1), conn("office.example.com", true, -1)}, nil},
		{"newest first, connected before seen", []client.Device{conn("10.0.0.1", false, 3*time.Minute), conn("10.0.0.2", false, time.Minute), conn("10.0.0.3", true, -1)},
			[]string{"10.0.0.3", "10.0.0.2", "10.0.0.1"}},
		{"at most three", []client.Device{conn("10.0.0.1", true, -1), conn("10.0.0.2", true, -1), conn("10.0.0.3", true, -1), conn("10.0.0.4", true, -1)},
			[]string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}},
		{"each address once", []client.Device{conn("172.16.0.9", true, -1), conn("172.16.0.9", false, time.Minute)}, []string{"172.16.0.9"}},
	} {
		if got := privateNameTargets(tc.conns, now); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestPrivateNameOf(t *testing.T) {
	for _, tc := range []struct{ host, want string }{
		{"orders.acme.example.com", "orders.acme"},
		{"Orders.ACME.example.com", "orders.acme"},
		{"a.b.acme.example.com", ""},    // two labels under the workspace
		{"acme.example.com", ""},        // the workspace itself
		{"orders.example.com", ""},      // not under the workspace
		{"orders.acme.example.org", ""}, // another domain
		{"orders.notacme.example.com", ""},
		{"-bad.acme.example.com", ""},
	} {
		if got := privateNameOf(tc.host, "acme", "example.com"); got != tc.want {
			t.Errorf("privateNameOf(%q) = %q, want %q", tc.host, got, tc.want)
		}
	}
}

// The workspace's own records are never touched; app records follow the
// wanted set; a name with nowhere to point keeps what it has.
func TestPlanPrivateNames(t *testing.T) {
	const d = "example.com"
	stored := []DNSRecord{
		{ID: 1, Type: "A", Name: "acme", Data: "203.0.113.7", Domain: d},
		{ID: 2, Type: "A", Name: "*.acme", Data: "203.0.113.7", Domain: d},
		{ID: 3, Type: "A", Name: "orders.acme", Data: "10.0.0.1", Domain: d, App: "app-orders"}, // still wanted
		{ID: 4, Type: "A", Name: "orders.acme", Data: "10.0.0.9", Domain: d, App: "app-orders"}, // address moved
		{ID: 5, Type: "A", Name: "gone.acme", Data: "10.0.0.1", Domain: d, App: "app-gone"},     // app left tunnel
		{ID: 6, Type: "A", Name: "wiki.acme", Data: "10.0.0.1", Domain: d, App: "app-wiki"},     // kept: no connector
		{ID: 7, Type: "A", Name: "crm.acme", Data: "10.0.0.1", Domain: d, App: "app-old"},       // name now another app's
		{ID: 8, Type: "A", Name: "orders.acme", Data: "10.0.0.1", Domain: d, App: "app-orders"}, // a second row of 3
	}
	want := map[string]privateName{
		"orders.acme": {App: "app-orders", Addrs: []string{"10.0.0.1", "10.0.0.2"}},
		"crm.acme":    {App: "app-crm", Addrs: []string{"10.0.0.1"}},
	}
	del, add := planPrivateNames(stored, want, map[string]bool{"wiki.acme": true}, d)
	var delIDs []int64
	for _, r := range del {
		delIDs = append(delIDs, r.ID)
	}
	if !slices.Equal(delIDs, []int64{4, 5, 7, 8}) {
		t.Errorf("deletes %v, want [4 5 7 8]", delIDs)
	}
	wantAdd := []DNSRecord{
		{Type: "A", Name: "crm.acme", Data: "10.0.0.1", TTL: privateNameTTL, App: "app-crm"},
		{Type: "A", Name: "orders.acme", Data: "10.0.0.2", TTL: privateNameTTL, App: "app-orders"},
	}
	if !slices.Equal(add, wantAdd) {
		t.Errorf("adds %+v, want %+v", add, wantAdd)
	}
}

// privEnv is a named, ready workspace acme under example.com whose fake
// gateway has its network on, one connected connector at 192.168.1.20
// and a private app orders.
type privEnv struct {
	*orderEnv
	dns   *recordingDNS
	order namedOrder
}

const privAppID = "0123456789abcdef0123456789abcdef"

func newPrivEnv(t *testing.T) *privEnv {
	t.Helper()
	e, dns := newNamedEnv(t)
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
	o := e.order(acct, id)
	if _, err := e.store.db.Exec(`UPDATE installs SET pin_ip = '' WHERE id = ?`, o.InstallRow); err != nil {
		t.Fatal(err)
	}
	e.srv.gatewayHTTP = &http.Client{Transport: toFake{strings.TrimPrefix(e.gw.URL(), "http://")}}
	e.gw.setNet(client.Network{Enabled: true, Connectors: []client.Device{
		{ID: "conn-a", Name: "Head office", Kind: client.DeviceConnector, Connected: true, LANAddress: "192.168.1.20"}}})
	e.gw.mu.Lock()
	e.gw.apps = []gateway.App{{ID: privAppID, Name: "orders", State: "running", AllowMode: client.AllowTunnel,
		Hosts: []string{"orders.acme.example.com"}}}
	e.gw.mu.Unlock()
	orders, err := e.store.namedOrders()
	if err != nil || len(orders) != 1 || orders[0].ID != id || orders[0].Slug != "acme" || orders[0].InstallRow != o.InstallRow {
		t.Fatalf("named orders: %+v %v", orders, err)
	}
	return &privEnv{orderEnv: e, dns: dns, order: orders[0]}
}

// appRecords are the order's stored app records as "name data", sorted.
func (p *privEnv) appRecords() []string {
	var out []string
	for _, r := range p.storedRecords(p.order.ID) {
		if r.App != "" {
			out = append(out, r.Name+" "+r.Data)
		}
	}
	slices.Sort(out)
	return out
}

func (p *privEnv) reconcile() error {
	p.srv.netReads.drop(p.order.InstallRow)
	return p.srv.reconcilePrivateNames(context.Background(), p.order)
}

func (p *privEnv) setApp(f func(a *gateway.App)) {
	p.gw.mu.Lock()
	defer p.gw.mu.Unlock()
	f(&p.gw.apps[0])
}

func TestPrivateNamesFollowTheConnectors(t *testing.T) {
	p := newPrivEnv(t)
	if err := p.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := p.appRecords(); !slices.Equal(got, []string{"orders.acme 192.168.1.20"}) {
		t.Fatalf("records: %v", got)
	}
	// Again: nothing new is made.
	creates := p.dns.createCount()
	if err := p.reconcile(); err != nil || p.dns.createCount() != creates {
		t.Fatalf("second run: %v, %d creates after %d", err, p.dns.createCount(), creates)
	}

	// The connector moves: the name follows it, the old record goes.
	p.gw.setNet(client.Network{Enabled: true, Connectors: []client.Device{
		{ID: "conn-a", Kind: client.DeviceConnector, Connected: true, LANAddress: "192.168.1.30"}}})
	if err := p.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := p.appRecords(); !slices.Equal(got, []string{"orders.acme 192.168.1.30"}) {
		t.Fatalf("after the move: %v", got)
	}

	// Offline for an hour: the record stays.
	p.gw.setNet(client.Network{Enabled: true, Connectors: []client.Device{
		{ID: "conn-a", Kind: client.DeviceConnector, LastSeen: p.clock.Now().Add(-time.Hour), LANAddress: "192.168.1.30"}}})
	if err := p.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := p.appRecords(); !slices.Equal(got, []string{"orders.acme 192.168.1.30"}) {
		t.Fatalf("offline: %v", got)
	}

	// The app goes public again: its records go, the workspace's stay.
	p.setApp(func(a *gateway.App) { a.AllowMode = gateway.AllowAnyone })
	if err := p.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := p.appRecords(); len(got) != 0 {
		t.Fatalf("public app keeps %v", got)
	}
	if rs := p.storedRecords(p.order.ID); len(rs) != 2 {
		t.Fatalf("workspace records: %+v", rs)
	}
}

// The connector moves and the new record cannot be made: the old one
// stays, so the name never falls to the public wildcard.
func TestPrivateNamesAddBeforeDelete(t *testing.T) {
	p := newPrivEnv(t)
	if err := p.reconcile(); err != nil {
		t.Fatal(err)
	}
	p.gw.setNet(client.Network{Enabled: true, Connectors: []client.Device{
		{ID: "conn-a", Kind: client.DeviceConnector, Connected: true, LANAddress: "192.168.1.30"}}})
	p.dns.mu.Lock()
	p.dns.createErr[len(p.dns.creates)+1] = errors.New("DigitalOcean create record: status 500")
	p.dns.mu.Unlock()
	if err := p.reconcile(); err == nil {
		t.Fatal("a failed create was not reported")
	}
	if got := p.appRecords(); !slices.Equal(got, []string{"orders.acme 192.168.1.20"}) {
		t.Fatalf("after a failed add: %v", got)
	}
	if err := p.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := p.appRecords(); !slices.Equal(got, []string{"orders.acme 192.168.1.30"}) {
		t.Fatalf("after the rerun: %v", got)
	}
}

// A create that fails halfway: the rerun makes only what is missing.
func TestPrivateNamesFailureHalfwayThenRerun(t *testing.T) {
	p := newPrivEnv(t)
	p.gw.setNet(client.Network{Enabled: true, Connectors: []client.Device{
		{ID: "a", Kind: client.DeviceConnector, Connected: true, LANAddress: "10.0.0.1"},
		{ID: "b", Kind: client.DeviceConnector, Connected: true, LANAddress: "10.0.0.2"}}})
	p.dns.mu.Lock()
	p.dns.createErr[len(p.dns.creates)+2] = errors.New("DigitalOcean create record: status 500")
	p.dns.mu.Unlock()
	if err := p.reconcile(); err == nil {
		t.Fatal("a failed create was not reported")
	}
	if got := p.appRecords(); len(got) != 1 {
		t.Fatalf("after the failure: %v", got)
	}
	before := p.dns.createCount()
	if err := p.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := p.appRecords(); !slices.Equal(got, []string{"orders.acme 10.0.0.1", "orders.acme 10.0.0.2"}) {
		t.Fatalf("after the rerun: %v", got)
	}
	if n := p.dns.createCount() - before; n != 1 {
		t.Fatalf("the rerun made %d records, want 1", n)
	}
}

// The network turned off: no app records are wanted.
func TestPrivateNamesNetworkOff(t *testing.T) {
	p := newPrivEnv(t)
	if err := p.reconcile(); err != nil || len(p.appRecords()) != 1 {
		t.Fatalf("%v %v", err, p.appRecords())
	}
	p.gw.setNet(client.Network{})
	if err := p.reconcile(); err != nil {
		t.Fatal(err)
	}
	if got := p.appRecords(); len(got) != 0 {
		t.Fatalf("network off keeps %v", got)
	}
}

// A network that could not be read changes nothing.
func TestPrivateNamesReadFailureChangesNothing(t *testing.T) {
	p := newPrivEnv(t)
	if err := p.reconcile(); err != nil {
		t.Fatal(err)
	}
	p.gw.mu.Lock()
	p.gw.net.readFail = http.StatusInternalServerError
	p.gw.mu.Unlock()
	if err := p.reconcile(); !errors.Is(err, errPrivateNamesSkipped) {
		t.Fatalf("read failure: %v", err)
	}
	if got := p.appRecords(); len(got) != 1 {
		t.Fatalf("after a failed read: %v", got)
	}
}

// A workspace the sweep leaves as it is says why in the log, once an hour
// per reason, so a workspace that never gets its names is not silent.
func TestPrivateNamesSkipIsLoggedHourly(t *testing.T) {
	p := newPrivEnv(t)
	var out bytes.Buffer
	p.srv.log = slog.New(slog.NewJSONHandler(&out, nil))
	p.gw.mu.Lock()
	p.gw.net.readFail = http.StatusInternalServerError
	p.gw.mu.Unlock()
	sweep := func() int {
		p.srv.netReads.drop(p.order.InstallRow)
		p.srv.sweepPrivateNames(context.Background())
		return strings.Count(out.String(), skipNetworkUnread.reason)
	}
	if n := sweep(); n != 1 {
		t.Fatalf("first skip logged %d times: %s", n, out.String())
	}
	if !strings.Contains(out.String(), `"order_id":"`+p.order.ID+`"`) {
		t.Errorf("the line does not name the workspace: %s", out.String())
	}
	if n := sweep(); n != 1 {
		t.Fatalf("the same skip within the hour logged again (%d)", n)
	}
	p.clock.Advance(privateNamesSkipLogEvery)
	if n := sweep(); n != 2 {
		t.Fatalf("after an hour: %d lines", n)
	}
}

// An order deleted meanwhile: its records are dropped by the delete, and
// the reconcile makes none again.
func TestPrivateNamesOrderDeletedMeanwhile(t *testing.T) {
	p := newPrivEnv(t)
	if _, err := p.store.db.Exec(`UPDATE orders SET state = ? WHERE id = ?`, orderDeleting, p.order.ID); err != nil {
		t.Fatal(err)
	}
	before := p.dns.createCount()
	if err := p.reconcile(); err != nil {
		t.Fatal(err)
	}
	if p.dns.createCount() != before || len(p.appRecords()) != 0 {
		t.Fatalf("made %d records for a deleted order", p.dns.createCount()-before)
	}
	// Deleting the order drops every record, app records too.
	if err := p.srv.dropRecords(context.Background(), p.order.ID); err != nil {
		t.Fatal(err)
	}
	if rs := p.storedRecords(p.order.ID); len(rs) != 0 {
		t.Fatalf("left: %+v", rs)
	}
}

// The sweep loop reconciles every named workspace, and a kick wakes it.
func TestPrivateNamesSweepAndKick(t *testing.T) {
	p := newPrivEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.srv.RunPrivateNames(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	waitFor := func(want []string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !slices.Equal(p.appRecords(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("records %v, want %v", p.appRecords(), want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor([]string{"orders.acme 192.168.1.20"})
	p.setApp(func(a *gateway.App) { a.AllowMode = gateway.AllowAnyone })
	p.srv.netReads.drop(p.order.InstallRow)
	p.srv.kickPrivateNames()
	waitFor(nil)
}

func TestPrivatePointText(t *testing.T) {
	got := privatePointText("orders.team.example.org", "192.168.1.20")
	if got != "Point orders.team.example.org at 192.168.1.20 in your DNS, so your office opens it by name." {
		t.Fatal(got)
	}
}

// A server set up without its tunnel: the page says it needs a restart,
// and nothing can join.
func TestNetworkPageSaysRestartWhenTunnelNotReady(t *testing.T) {
	f := netTeam(t)
	f.g.mu.Lock()
	f.g.net.noTunnel = true
	f.g.mu.Unlock()
	body := f.admin.do("GET", f.netPath(), nil).Body.String()
	if !strings.Contains(netFlat(html.UnescapeString(body)), netFlat(netRestartText)) {
		t.Fatalf("no restart line:\n%s", body)
	}
	if strings.Contains(body, "/network/connectors\"") || strings.Contains(body, "/network/vpn\"") {
		t.Fatal("a join form shows while the tunnel is not ready")
	}
	f.g.mu.Lock()
	f.g.net.noTunnel = false
	f.g.mu.Unlock()
	page := f.netPath()
	form := map[string][]string{"name": {"Branch"}}
	form["once"] = []string{onceFor(f.admin.do("GET", page, nil).Body.String(), "/connectors")}
	f.g.mu.Lock()
	f.g.net.noTunnel = true
	f.g.mu.Unlock()
	f.e.srv.netReads.drop(f.adminIn)
	code, out := netPost(f.admin, page, page+"/connectors", form)
	if code != http.StatusConflict || !strings.Contains(netFlat(out), "short restart") {
		t.Fatalf("join while not ready: %d %s", code, out)
	}
	for _, c := range changesOnly(f.g.netCalls()) {
		t.Fatalf("a change reached the server: %s", c)
	}
}
