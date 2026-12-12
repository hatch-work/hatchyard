package console

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// netEnv is a console with one customer account whose network checks reach
// nothing real: every dial is refused unless a test opens the port, and
// every check gives up after a short timeout.
func netEnv(t *testing.T) (*testEnv, int64) {
	t.Helper()
	e := newEnv(t, "")
	acct := e.addAccount("owner@example.test", "a long test password", false)
	e.srv.netTimeout = 300 * time.Millisecond
	e.srv.netDial = netDialOpen(nil)
	e.srv.netHealth = func(context.Context, *Install) error { return nil }
	// The slow checks pass: a certificate with 30 days left, and names that
	// point at the pinned IP the tests use.
	e.srv.netTLS = func(context.Context, string, string) (*x509.Certificate, error) {
		return &x509.Certificate{NotAfter: e.clock.Now().Add(30 * 24 * time.Hour)}, nil
	}
	e.srv.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("203.0.113.5")}, nil
	}
	// The pause between traffic calls moves the test clock instead.
	e.srv.netSleep = func(ctx context.Context, d time.Duration) error {
		e.clock.Advance(d)
		return ctx.Err()
	}
	return e, acct
}

// netDialOpen is a dialer on which only the given ports of any address
// connect; every other dial is refused.
func netDialOpen(open map[string]bool) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(_ context.Context, _, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if !open[port] && port != "443" {
			return nil, errors.New("connection refused")
		}
		if port == "443" && open["443-closed"] {
			return nil, errors.New("connection refused")
		}
		a, b := net.Pipe()
		b.Close()
		return a, nil
	}
}

// netInstall stores an install for the network checks: pinIP empty is an
// added (not ordered) server.
func netInstall(t *testing.T, e *testEnv, acct int64, id, pinIP string) {
	t.Helper()
	seedInstall(t, e, acct, id, "Box "+id[:4], nil, "operator-key", pinIP)
	// The gateway on its usual port, 443.
	if _, err := e.store.db.Exec(`UPDATE installs SET url = ? WHERE id = ?`, "https://gateway.example.test", id); err != nil {
		t.Fatal(err)
	}
}

// netProblem reports whether the console problem key is open.
func netProblem(t *testing.T, e *testEnv, key string) (consoleProblem, bool) {
	t.Helper()
	ps, err := e.store.OpenProblems()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range ps {
		if p.Key == key {
			return p, true
		}
	}
	return consoleProblem{}, false
}

var (
	netIDA = strings.Repeat("a", 32)
	netIDB = strings.Repeat("b", 32)
)

// healthScript makes netHealth answer each tick's call from results, by
// install, in order: false is a miss.
func healthScript(e *testEnv, results map[string][]bool) {
	var mu sync.Mutex
	at := map[string]int{}
	e.srv.netHealth = func(_ context.Context, in *Install) error {
		mu.Lock()
		defer mu.Unlock()
		rs := results[in.ID]
		i := at[in.ID]
		at[in.ID]++
		if i < len(rs) && !rs[i] {
			return errors.New("the gateway could not be reached")
		}
		return nil
	}
}

func TestNetDownAfterTwoMisses(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	healthScript(e, map[string][]bool{netIDA: {false, false}})
	ctx := context.Background()
	key := "server-down:" + netIDA

	e.srv.netTickOnce(ctx, 0)
	if _, open := netProblem(t, e, key); open {
		t.Fatal("one miss opened server_down")
	}
	st := e.srv.netStatuses()[netIDA]
	if st.Answering.OK || st.Answering.Checked.IsZero() || st.Answering.Detail == "" {
		t.Fatalf("after a miss: %+v", st.Answering)
	}
	e.srv.netTickOnce(ctx, 1)
	p, open := netProblem(t, e, key)
	if !open {
		t.Fatal("two misses in a row did not open server_down")
	}
	if p.Kind != problemServerDown || p.TeamID != teamOf(t, e, acct) {
		t.Fatalf("problem %+v", p)
	}
	if got := problemLabel(p.Kind); got != "Server not answering" {
		t.Fatalf("label %q", got)
	}
}

func TestNetDownClearsOnSuccess(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	healthScript(e, map[string][]bool{netIDA: {false, false, true}})
	ctx := context.Background()
	for n := range 2 {
		e.srv.netTickOnce(ctx, n)
	}
	if _, open := netProblem(t, e, "server-down:"+netIDA); !open {
		t.Fatal("not opened")
	}
	e.srv.netTickOnce(ctx, 2)
	if _, open := netProblem(t, e, "server-down:"+netIDA); open {
		t.Fatal("the first success did not clear server_down")
	}
	st := e.srv.netStatuses()[netIDA]
	if !st.Answering.OK {
		t.Fatalf("after a success: %+v", st.Answering)
	}
}

func TestNetFlapNeverOpens(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	healthScript(e, map[string][]bool{netIDA: {false, true, false, true}})
	for n := range 4 {
		e.srv.netTickOnce(context.Background(), n)
		if _, open := netProblem(t, e, "server-down:"+netIDA); open {
			t.Fatalf("a flapping server opened server_down at tick %d", n)
		}
	}
}

// A server whose port 443 refuses is down even when /healthz answers.
func TestNetPort443Counts(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	e.srv.netDial = netDialOpen(map[string]bool{"443-closed": true})
	for n := range 2 {
		e.srv.netTickOnce(context.Background(), n)
	}
	if _, open := netProblem(t, e, "server-down:"+netIDA); !open {
		t.Fatal("a server refusing 443 twice is not down")
	}
}

func TestNetRemovedInstallDropped(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	healthScript(e, map[string][]bool{netIDA: {false, false}})
	ctx := context.Background()
	for n := range 2 {
		e.srv.netTickOnce(ctx, n)
	}
	if _, open := netProblem(t, e, "server-down:"+netIDA); !open {
		t.Fatal("not opened")
	}
	if err := e.store.DeleteInstall(teamOf(t, e, acct), netIDA); err != nil {
		t.Fatal(err)
	}
	e.srv.netTickOnce(ctx, 2)
	if _, ok := e.srv.netStatuses()[netIDA]; ok {
		t.Fatal("a removed install's state is kept")
	}
	if _, open := netProblem(t, e, "server-down:"+netIDA); open {
		t.Fatal("a removed install's problem is still open")
	}
}

func TestNetSlowServerDoesNotBlock(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	netInstall(t, e, acct, netIDB, "203.0.113.6")
	e.srv.netHealth = func(ctx context.Context, in *Install) error {
		if in.ID == netIDA {
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	start := time.Now()
	e.srv.netTickOnce(context.Background(), 0)
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("one hanging server held the tick for %s", d)
	}
	sts := e.srv.netStatuses()
	if a := sts[netIDA].Answering; a.OK || !strings.Contains(a.Detail, "Did not answer within") {
		t.Fatalf("hanging server: %+v", a)
	}
	if b := sts[netIDB].Answering; !b.OK || b.Checked.IsZero() {
		t.Fatalf("the other server was not recorded: %+v", b)
	}
}

// A tick that is still running when the next starts makes the next skip.
func TestNetOverlappingTickSkipped(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	e.srv.netTimeout = 10 * time.Second
	e.srv.netHealth = func(ctx context.Context, in *Install) error {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil
	}
	done := make(chan struct{})
	go func() {
		e.srv.netTickOnce(context.Background(), 0)
		close(done)
	}()
	<-started
	e.srv.netTickOnce(context.Background(), 1)
	close(release)
	<-done
	if n := calls.Load(); n != 1 {
		t.Fatalf("an overlapping tick ran: %d health calls", n)
	}
}

func TestNetPortsOpenRaises(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	dial := netDialOpen(map[string]bool{"6443": true})
	var mu sync.Mutex
	var hosts []string
	e.srv.netDial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		mu.Lock()
		hosts = append(hosts, host)
		mu.Unlock()
		return dial(ctx, network, addr)
	}
	e.srv.netTickOnce(context.Background(), 0)
	// Every dial went to the pinned IP: the liveness port and the four
	// closed ports.
	if len(hosts) != 5 {
		t.Fatalf("dials %v", hosts)
	}
	for _, h := range hosts {
		if h != "203.0.113.5" {
			t.Fatalf("dialled %q, not the pinned IP", h)
		}
	}
	p, open := netProblem(t, e, "server-ports:"+netIDA)
	if !open || p.Kind != problemServerPorts || !strings.Contains(p.Detail, "6443") || strings.Contains(p.Detail, "10250") {
		t.Fatalf("ports problem %+v open=%v", p, open)
	}
	if st := e.srv.netStatuses()[netIDA].Ports; st.OK || !strings.Contains(st.Detail, "6443 is open") {
		t.Fatalf("ports check %+v", st)
	}
}

func TestNetPortsClosedClears(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	e.srv.netDial = netDialOpen(map[string]bool{"2379": true, "2380": true})
	e.srv.netTickOnce(context.Background(), 0)
	if _, open := netProblem(t, e, "server-ports:"+netIDA); !open {
		t.Fatal("not opened")
	}
	e.srv.netDial = netDialOpen(nil)
	e.srv.netTickOnce(context.Background(), netSlowEvery)
	if _, open := netProblem(t, e, "server-ports:"+netIDA); open {
		t.Fatal("closed ports did not clear the problem")
	}
	if st := e.srv.netStatuses()[netIDA].Ports; !st.OK || st.Checked.IsZero() {
		t.Fatalf("ports check %+v", st)
	}
}

func TestNetCertExpiringRaises(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	left := 5 * 24 * time.Hour
	var gotIP, gotHost string
	e.srv.netTLS = func(_ context.Context, ip, host string) (*x509.Certificate, error) {
		gotIP, gotHost = ip, host
		return &x509.Certificate{NotAfter: e.clock.Now().Add(left)}, nil
	}
	e.srv.netTickOnce(context.Background(), 0)
	if gotIP != "203.0.113.5" || gotHost != "gateway.example.test" {
		t.Fatalf("checked %q with name %q", gotIP, gotHost)
	}
	p, open := netProblem(t, e, "server-cert:"+netIDA)
	if !open || p.Kind != problemServerCert || !strings.Contains(p.Detail, "5 days left") {
		t.Fatalf("cert problem %+v open=%v", p, open)
	}
	left = 30 * 24 * time.Hour
	e.srv.netTickOnce(context.Background(), netSlowEvery)
	if _, open := netProblem(t, e, "server-cert:"+netIDA); open {
		t.Fatal("a certificate with 30 days left did not clear the problem")
	}
	if st := e.srv.netStatuses()[netIDA].HTTPS; !st.OK || !strings.Contains(st.Detail, "30 days left") {
		t.Fatalf("https check %+v", st)
	}
}

func TestNetCertInvalidRaises(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	e.srv.netTLS = func(context.Context, string, string) (*x509.Certificate, error) {
		return nil, errors.New("x509: certificate is valid for other.example.test")
	}
	e.srv.netTickOnce(context.Background(), 0)
	if _, open := netProblem(t, e, "server-cert:"+netIDA); !open {
		t.Fatal("an invalid certificate did not open the problem")
	}
	if st := e.srv.netStatuses()[netIDA].HTTPS; st.OK || st.Detail == "" {
		t.Fatalf("https check %+v", st)
	}
}

func TestNetAddressMismatchRaises(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	netInstall(t, e, acct, netIDB, "203.0.113.5")
	e.srv.names.Store(&WorkspaceNames{Domain: "example.test"})
	if _, err := e.store.db.Exec(`UPDATE installs SET url = ? WHERE id = ?`, "https://yard.ws1.example.test", netIDA); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.db.Exec(`UPDATE installs SET url = ? WHERE id = ?`, "https://gw.elsewhere.test", netIDB); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var asked []string
	e.srv.lookupIP = func(_ context.Context, host string) ([]netip.Addr, error) {
		mu.Lock()
		asked = append(asked, host)
		mu.Unlock()
		return []netip.Addr{netip.MustParseAddr("203.0.113.9")}, nil
	}
	e.srv.netTickOnce(context.Background(), 0)
	var wild, gwA, gwB int
	for _, h := range asked {
		switch {
		case h == "yard.ws1.example.test":
			gwA++
		case h == "gw.elsewhere.test":
			gwB++
		case strings.HasPrefix(h, "hy-check-") && strings.HasSuffix(h, ".ws1.example.test") && len(h) > len("hy-check-.ws1.example.test"):
			wild++
		default:
			t.Errorf("looked up %q", h)
		}
	}
	if gwA != 1 || gwB != 1 || wild != 1 {
		t.Fatalf("lookups %v", asked)
	}
	for _, id := range []string{netIDA, netIDB} {
		p, open := netProblem(t, e, "server-address:"+id)
		if !open || p.Kind != problemServerAddress {
			t.Fatalf("address problem of %s: %+v open=%v", id[:4], p, open)
		}
		if strings.Contains(p.Detail, "203.0.113") {
			t.Fatalf("the detail shows an IP: %q", p.Detail)
		}
	}
	// Pointing at the server clears it.
	e.srv.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("203.0.113.5")}, nil
	}
	e.srv.netTickOnce(context.Background(), netSlowEvery)
	if _, open := netProblem(t, e, "server-address:"+netIDA); open {
		t.Fatal("a name pointing at the server did not clear the problem")
	}
	if st := e.srv.netStatuses()[netIDA].Address; !st.OK {
		t.Fatalf("address check %+v", st)
	}
}

func TestNetSlowChecksOnlyEvery20Ticks(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	var calls atomic.Int32
	e.srv.netTLS = func(context.Context, string, string) (*x509.Certificate, error) {
		calls.Add(1)
		return &x509.Certificate{NotAfter: e.clock.Now().Add(30 * 24 * time.Hour)}, nil
	}
	for n := 0; n <= netSlowEvery; n++ {
		e.srv.netTickOnce(context.Background(), n)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("the slow checks ran %d times in 21 ticks, want 2 (ticks 0 and 20)", n)
	}
}

func TestNetNoPinIPSkipsSlowChecks(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "")
	e.srv.netTLS = func(context.Context, string, string) (*x509.Certificate, error) {
		t.Error("an added server's certificate was checked")
		return nil, errors.New("no")
	}
	e.srv.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		t.Error("an added server's address was checked")
		return nil, errors.New("no")
	}
	e.srv.netDial = func(context.Context, string, string) (net.Conn, error) {
		t.Error("an added server was dialled")
		return nil, errors.New("no")
	}
	e.srv.netTickOnce(context.Background(), 0)
	st := e.srv.netStatuses()[netIDA]
	if !st.Answering.OK {
		t.Fatalf("answering %+v", st.Answering)
	}
	for name, c := range map[string]netCheck{"address": st.Address, "https": st.HTTPS, "ports": st.Ports} {
		if c.OK || !c.Checked.IsZero() || c.Detail != "Not checked: not a server this console ordered." {
			t.Errorf("%s: %+v", name, c)
		}
	}
}

// trafficEnv is netEnv with ordering set up on a fake DigitalOcean and one
// ordered server, install netIDA on droplet 4242.
func trafficEnv(t *testing.T) (*testEnv, *fakeDO) {
	t.Helper()
	e, acct := netEnv(t)
	do := newFakeDO()
	do.bandwidth = map[string]float64{"inbound": 1.25, "outbound": 12.5}
	e.srv.provision = &ProvisionConfig{DO: do, Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64"}
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	orderID := strings.Repeat("c", 32)
	seedOrder(t, e, acct, orderID, "Box", orderReady, time.Hour)
	if _, err := e.store.db.Exec(`UPDATE orders SET install_row = ?, droplet_id = 4242 WHERE id = ?`, netIDA, orderID); err != nil {
		t.Fatal(err)
	}
	return e, do
}

func TestNetTrafficRecorded(t *testing.T) {
	e, do := trafficEnv(t)
	acct := e.addAccount("added@example.test", "a long test password", false)
	netInstall(t, e, acct, netIDB, "")
	e.srv.netTickOnce(context.Background(), 0)
	sts := e.srv.netStatuses()
	tr := sts[netIDA].Traffic
	if tr.InMbps != 1.25 || tr.OutMbps != 12.5 || tr.Note != "" || tr.Checked.IsZero() {
		t.Fatalf("traffic %+v", tr)
	}
	if do.bandwidthCallCount() != 2 {
		t.Fatalf("%d bandwidth calls, want 2", do.bandwidthCallCount())
	}
	if tr := sts[netIDB].Traffic; tr.Note != "Not checked: not a server this console ordered." || !tr.Checked.IsZero() {
		t.Fatalf("added server's traffic %+v", tr)
	}
	if got, err := e.store.OrderDropletByInstall(netIDB); got != 0 || !errors.Is(err, ErrNotFound) {
		t.Fatalf("added server's droplet %d %v", got, err)
	}
}

func TestNetTrafficNoAccessQuiet(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(fmt.Sprint(status), func(t *testing.T) { testNetTrafficNoAccess(t, status) })
	}
}

func testNetTrafficNoAccess(t *testing.T, status int) {
	e, do := trafficEnv(t)
	do.bandwidthErr = &doError{op: "read bandwidth", status: status, msg: "You do not have access for the attempted action."}
	e.log.Reset()
	e.srv.netTickOnce(context.Background(), 0)
	tr := e.srv.netStatuses()[netIDA].Traffic
	if tr.Note != "Not available: the DigitalOcean key cannot read monitoring." {
		t.Fatalf("traffic %+v", tr)
	}
	ps, _ := e.store.OpenProblems()
	if len(ps) != 0 {
		t.Fatalf("no access opened problems: %+v", ps)
	}
	if strings.Contains(e.log.String(), "level=ERROR") || strings.Contains(e.log.String(), "level=WARN") {
		t.Fatalf("no access logged: %s", e.log.String())
	}
	calls := do.bandwidthCallCount()
	if calls != 1 {
		t.Fatalf("%d calls after a %d, want 1", calls, status)
	}
	for _, n := range []int{10, 20, 30} {
		e.clock.Advance(5 * time.Minute)
		e.srv.netTickOnce(context.Background(), n)
	}
	if do.bandwidthCallCount() != calls {
		t.Fatal("DigitalOcean was asked again within the hour")
	}
	if tr := e.srv.netStatuses()[netIDA].Traffic; tr.Note != "Not available: the DigitalOcean key cannot read monitoring." {
		t.Fatalf("traffic within the hour %+v", tr)
	}
	e.clock.Advance(time.Hour)
	do.mu.Lock()
	do.bandwidthErr = nil
	do.mu.Unlock()
	e.srv.netTickOnce(context.Background(), 40)
	if do.bandwidthCallCount() != calls+2 {
		t.Fatalf("not asked again after an hour: %d calls", do.bandwidthCallCount())
	}
	if tr := e.srv.netStatuses()[netIDA].Traffic; tr.Note != "" || tr.OutMbps != 12.5 {
		t.Fatalf("traffic once allowed %+v", tr)
	}
}

// Traffic is read every 10 ticks (about 5 minutes): ticks 0 and 10 in 11.
func TestNetTrafficEvery10Ticks(t *testing.T) {
	e, do := trafficEnv(t)
	for n := range 11 {
		e.srv.netTickOnce(context.Background(), n)
	}
	if got := do.bandwidthCallCount(); got != 4 {
		t.Fatalf("%d bandwidth calls in 11 ticks, want 4 (in and out on ticks 0 and 10)", got)
	}
}

// A 429 stops traffic reads for every server until DigitalOcean's reset
// time, or 15 minutes without one, with one Warn line.
func TestNetTrafficRateLimitBacksOff(t *testing.T) {
	for _, withReset := range []bool{true, false} {
		t.Run(fmt.Sprint("reset=", withReset), func(t *testing.T) {
			e, do := trafficEnv(t)
			acct := e.addAccount("second@example.test", "a long test password", false)
			netInstall(t, e, acct, netIDB, "203.0.113.5")
			orderID := strings.Repeat("d", 32)
			seedOrder(t, e, acct, orderID, "Box two", orderReady, time.Hour)
			if _, err := e.store.db.Exec(`UPDATE orders SET install_row = ?, droplet_id = 4343 WHERE id = ?`, netIDB, orderID); err != nil {
				t.Fatal(err)
			}
			wait := 15 * time.Minute
			de := &doError{op: "read bandwidth", status: 429, msg: "API rate limit exceeded"}
			if withReset {
				wait = 7 * time.Minute
				de.reset = e.clock.Now().Add(wait)
			}
			do.bandwidthErr = de
			e.log.Reset()
			e.srv.netTickOnce(context.Background(), 0)
			first := do.bandwidthCallCount()
			if first < 1 || first > 2 {
				t.Fatalf("%d calls on the first read", first)
			}
			for _, id := range []string{netIDA, netIDB} {
				if tr := e.srv.netStatuses()[id].Traffic; !strings.Contains(tr.Note, "rate limit") {
					t.Fatalf("traffic of %s: %+v", id[:4], tr)
				}
			}
			if n := strings.Count(e.log.String(), "level=WARN"); n != 1 || !strings.Contains(e.log.String(), "rate limit") {
				t.Fatalf("%d Warn lines: %s", n, e.log.String())
			}
			if ps, _ := e.store.OpenProblems(); len(ps) != 0 {
				t.Fatalf("a rate limit opened problems: %+v", ps)
			}
			e.clock.Advance(wait - time.Minute)
			e.srv.netTickOnce(context.Background(), 10)
			if do.bandwidthCallCount() != first {
				t.Fatal("traffic was read before the rate limit reset")
			}
			do.mu.Lock()
			do.bandwidthErr = nil
			do.mu.Unlock()
			e.clock.Advance(time.Minute)
			e.srv.netTickOnce(context.Background(), 20)
			if do.bandwidthCallCount() != first+4 {
				t.Fatalf("not read again after the reset: %d calls", do.bandwidthCallCount())
			}
		})
	}
}

// pacedDO is a fake DigitalOcean that notes, by the test clock, when each
// bandwidth call was made and for which droplet, and gives the rate limit
// a test sets.
type pacedDO struct {
	*fakeDO
	clock    *fakeClock
	mu       sync.Mutex
	at       []time.Time
	droplets []int64
	limit    doRateLimit
	limitSet bool
}

func (p *pacedDO) DropletBandwidth(ctx context.Context, droplet int64, dir string, start, end time.Time) (float64, error) {
	p.mu.Lock()
	p.at = append(p.at, p.clock.Now())
	p.droplets = append(p.droplets, droplet)
	p.mu.Unlock()
	return p.fakeDO.DropletBandwidth(ctx, droplet, dir, start, end)
}

func (p *pacedDO) RateLimit() (doRateLimit, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.limit, p.limitSet
}

func (p *pacedDO) setLimit(rl doRateLimit) {
	p.mu.Lock()
	p.limit, p.limitSet = rl, true
	p.mu.Unlock()
}

// calls is a copy of the call times and droplets so far.
func (p *pacedDO) calls() ([]time.Time, []int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.at), slices.Clone(p.droplets)
}

// trafficFleet is netEnv with ordering set up on a pacedDO and n ordered
// servers: install i has row id %032x of i+1 and droplet 10000+i, so
// their order by row id is their order by droplet.
func trafficFleet(t *testing.T, n int) (*testEnv, *pacedDO) {
	t.Helper()
	e, acct := netEnv(t)
	do := &pacedDO{fakeDO: newFakeDO(), clock: e.clock}
	do.bandwidth = map[string]float64{"inbound": 1.25, "outbound": 12.5}
	e.srv.provision = &ProvisionConfig{DO: do, Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64"}
	team := teamOf(t, e, acct)
	at := e.clock.Now().Add(-time.Hour)
	for i := range n {
		id := fmt.Sprintf("%032x", i+1)
		netInstall(t, e, acct, id, "203.0.113.5")
		orderID := fmt.Sprintf("o%031x", i+1)
		o := Order{ID: orderID, TeamID: team, AccountID: acct, Name: "Box", State: orderReady, TokenHash: "hash-" + orderID,
			TokenExpiresAt: at.Add(2 * time.Hour), Region: "nyc3", Size: "s-2vcpu-8gb", Image: "ubuntu-24-04-x64", CreatedAt: at, Slug: "seed-" + orderID}
		if err := e.store.CreateOrder(o, orderLimits{n + 1, n + 1, n + 1, n + 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.db.Exec(`UPDATE orders SET install_row = ?, droplet_id = ? WHERE id = ?`, id, 10000+i, orderID); err != nil {
			t.Fatal(err)
		}
	}
	return e, do
}

// trafficRunAt moves the test clock to at, if it is not there yet, and
// runs the traffic loop once.
func trafficRunAt(e *testEnv, at time.Time) {
	if d := at.Sub(e.clock.Now()); d > 0 {
		e.clock.Advance(d)
	}
	e.srv.netTrafficTick(context.Background())
}

// With 300 ordered servers, traffic calls are spread out: no minute holds
// more than trafficCallsPerMinute of them, and a run is over before the
// next one is due.
func TestNetTrafficPaced(t *testing.T) {
	e, do := trafficFleet(t, 300)
	base := e.clock.Now()
	for run := range 3 {
		trafficRunAt(e, base.Add(time.Duration(run)*netTrafficEvery*netTick))
		if end := e.clock.Now(); end.Sub(base) > time.Duration(run)*netTrafficEvery*netTick+netTrafficEvery*netTick-netTick/2 {
			t.Fatalf("run %d ended %s after the start, past when the next is due", run, end.Sub(base))
		}
	}
	at, _ := do.calls()
	if len(at) < 3*250 {
		t.Fatalf("only %d calls in three runs", len(at))
	}
	first := 0
	for i := range at {
		for at[i].Sub(at[first]) >= time.Minute {
			first++
		}
		if n := i - first + 1; n > trafficCallsPerMinute {
			t.Fatalf("%d traffic calls in the minute before %s", n, at[i].Sub(base))
		}
	}
}

// A run that cannot read every server in time stops, and the next run
// goes on with the servers after the last one read, so all are read.
func TestNetTrafficRoundRobin(t *testing.T) {
	const n = 200
	e, do := trafficFleet(t, n)
	base := e.clock.Now()
	trafficRunAt(e, base)
	_, first := do.calls()
	read := map[int64]bool{}
	for _, d := range first {
		read[d] = true
	}
	if len(read) == 0 || len(read) >= n {
		t.Fatalf("the first run read %d of %d servers; want it cut short", len(read), n)
	}
	last := first[len(first)-1]
	trafficRunAt(e, base.Add(netTrafficEvery*netTick))
	_, all := do.calls()
	if next := all[len(first)]; next != last+1 {
		t.Fatalf("the second run started with droplet %d, want %d", next, last+1)
	}
	for _, d := range all[len(first):] {
		read[d] = true
	}
	if len(read) != n {
		t.Fatalf("two runs read %d of %d servers", len(read), n)
	}
	sts := e.srv.netStatuses()
	for i := range n {
		if tr := sts[fmt.Sprintf("%032x", i+1)].Traffic; tr.Checked.IsZero() || tr.OutMbps != 12.5 {
			t.Fatalf("server %d traffic %+v", i, tr)
		}
	}
}

// While the token's hourly budget is under trafficReserve, traffic is not
// read and each server keeps its last numbers; after DigitalOcean's reset
// time, it is read again.
func TestNetTrafficKeepsReserve(t *testing.T) {
	for _, withReset := range []bool{true, false} {
		t.Run(fmt.Sprint("reset=", withReset), func(t *testing.T) {
			e, do := trafficFleet(t, 2)
			id := fmt.Sprintf("%032x", 1)
			do.setLimit(doRateLimit{Remaining: 4000, Reset: e.clock.Now().Add(time.Minute), Seen: e.clock.Now()})
			e.srv.netTickOnce(context.Background(), 0)
			before := e.srv.netStatuses()[id].Traffic
			at, _ := do.calls()
			if len(at) != 4 || before.OutMbps != 12.5 {
				t.Fatalf("%d calls, traffic %+v", len(at), before)
			}

			wait := trafficRateLimitWait
			rl := doRateLimit{Remaining: trafficReserve - 1, Seen: e.clock.Now()}
			if withReset {
				wait = 20 * time.Minute
				rl.Reset = e.clock.Now().Add(wait)
			}
			do.setLimit(rl)
			do.fakeDO.mu.Lock()
			do.bandwidth = map[string]float64{"inbound": 3, "outbound": 4}
			do.fakeDO.mu.Unlock()
			e.log.Reset()
			for n := 10; e.clock.Now().Add(netTrafficEvery * netTick).Before(rl.Seen.Add(wait)); n += 10 {
				e.clock.Advance(netTrafficEvery * netTick)
				e.srv.netTickOnce(context.Background(), n)
			}
			if got, _ := do.calls(); len(got) != 4 {
				t.Fatalf("%d calls while the budget was low, want none after the first 4", len(got)-4)
			}
			if tr := e.srv.netStatuses()[id].Traffic; tr != before {
				t.Fatalf("traffic changed while the budget was low: %+v, was %+v", tr, before)
			}
			if n := strings.Count(e.log.String(), "level=WARN"); n != 1 || !strings.Contains(e.log.String(), "rate limit") {
				t.Fatalf("%d Warn lines: %s", n, e.log.String())
			}
			if ps, _ := e.store.OpenProblems(); len(ps) != 0 {
				t.Fatalf("a low budget opened problems: %+v", ps)
			}

			e.clock.Advance(netTrafficEvery * netTick)
			e.srv.netTickOnce(context.Background(), 1000)
			if got, _ := do.calls(); len(got) != 8 {
				t.Fatalf("%d calls after the reset, want 4 more", len(got)-4)
			}
			if tr := e.srv.netStatuses()[id].Traffic; tr.InMbps != 3 || tr.OutMbps != 4 || !tr.Checked.After(before.Checked) {
				t.Fatalf("traffic after the reset %+v", tr)
			}
		})
	}
}

// The next run starts after the server read last, by row id, even when
// that server has since been removed; past the last id it goes round.
func TestNetRoundRobinAfterRemoved(t *testing.T) {
	installs := []adminInstall{
		{Install: Install{ID: "f"}}, {Install: Install{ID: "b"}}, {Install: Install{ID: "d"}},
	}
	ids := func(after string) string {
		var out string
		for _, i := range netRoundRobin(installs, after) {
			out += installs[i].ID
		}
		return out
	}
	for after, want := range map[string]string{"": "bdf", "b": "dfb", "c": "dfb", "e": "fbd", "f": "bdf", "z": "bdf"} {
		if got := ids(after); got != want {
			t.Errorf("after %q: %s, want %s", after, got, want)
		}
	}
}

// A budget that hovers around the reserve, low on one answer and back
// above it on the next before falling again, logs one Warn per episode:
// the episode ends only on an answer at or above the reserve, and a
// reset time passing does not end it.
func TestNetTrafficReserveWarnsOnce(t *testing.T) {
	e, do := trafficFleet(t, 1)
	e.log.Reset()
	n := 0
	tick := func() {
		e.clock.Advance(netTrafficEvery * netTick)
		n += netTrafficEvery
		e.srv.netTickOnce(context.Background(), n)
	}
	low := func() {
		// Reset between this tick and the next.
		do.setLimit(doRateLimit{Remaining: trafficReserve - 1, Reset: e.clock.Now().Add(netTrafficEvery*netTick + 2*time.Minute), Seen: e.clock.Now()})
	}
	// Low, then its reset passes and reads resume, still low: one episode.
	for range 4 {
		low()
		before := do.bandwidthCallCount()
		tick() // waits
		if do.bandwidthCallCount() != before {
			t.Fatal("traffic was read while the budget was low")
		}
		tick() // past the reset: reads, budget still low
		if do.bandwidthCallCount() != before+2 {
			t.Fatal("traffic was not read after the reset")
		}
	}
	if got := strings.Count(e.log.String(), "level=WARN"); got != 1 {
		t.Fatalf("%d Warn lines in one low episode: %s", got, e.log.String())
	}
	// An answer at the reserve ends the episode; the next low one warns.
	do.setLimit(doRateLimit{Remaining: trafficReserve, Reset: e.clock.Now().Add(time.Minute), Seen: e.clock.Now()})
	tick()
	low()
	tick()
	if got := strings.Count(e.log.String(), "level=WARN"); got != 2 {
		t.Fatalf("%d Warn lines after a recovery and a new low: %s", got, e.log.String())
	}
}

func TestAdminServersShowsChecks(t *testing.T) {
	e, acct := netEnv(t)
	e.addAccount("admin@example.test", "admin-password-1", true)
	a := e.browser("192.0.2.10")
	a.mustSignIn("admin@example.test", "admin-password-1")
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	netInstall(t, e, acct, netIDB, "")
	now := e.clock.Now()
	e.srv.netw.mu.Lock()
	e.srv.netw.byID = map[string]*netStatus{netIDA: {
		Answering: netCheck{OK: true, Checked: now.Add(-20 * time.Second), Latency: 87 * time.Millisecond, Detail: "The health check answered 200 and port 443 accepted a connection."},
		Address:   netCheck{OK: true, Checked: now, Detail: "The gateway's name points at the server."},
		HTTPS:     netCheck{OK: true, Checked: now, Detail: "45 days left."},
		Ports:     netCheck{Checked: now, Detail: "6443 is open to the internet (6443 Kubernetes API)."},
		Traffic:   netTraffic{InMbps: 1.25, OutMbps: 12.5, Checked: now},
	}}
	e.srv.netw.mu.Unlock()

	rec := a.do("GET", "/admin/servers", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin servers: %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Answering", "87 ms", "Checked 20s ago",
		"Address", "Closed ports", "6443 is open",
		"HTTPS", "45 days left",
		"Traffic", "1.2 Mbps in", "12.5 Mbps out",
		"Not checked yet",
		`<span class="pill pill-ok"`, ">OK</span>", ">Problem</span>",
		`title="6443 is open to the internet (6443 Kubernetes API)."`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the Servers page lacks %q", want)
		}
	}
	if strings.Contains(body, "203.0.113") {
		t.Error("the Servers page shows a server's IP")
	}

	// It stays a site admin's page.
	u, _ := e.signedInBrowser("user@example.test", "192.0.2.12")
	if rec := u.do("GET", "/admin/servers", nil); rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "Closed ports") {
		t.Fatalf("a customer saw the Servers page: %d", rec.Code)
	}
}

// A new server_down episode alerts at once, under the health sweep's key,
// and the sweep run right after does not alert it again.
func TestNetDownAlertsImmediately(t *testing.T) {
	e, acct := netEnv(t)
	c := &captureLog{}
	e.srv.capture = c.capture
	e.srv.healthTimeout = 300 * time.Millisecond
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	healthScript(e, map[string][]bool{netIDA: {false, false, true}})
	ctx := context.Background()
	e.srv.netTickOnce(ctx, 0)
	if c.n() != 0 {
		t.Fatalf("one miss alerted: %d", c.n())
	}
	e.srv.netTickOnce(ctx, 1)
	if c.n() != 1 {
		t.Fatalf("%d alerts after two misses, want 1", c.n())
	}
	c.mu.Lock()
	key, msg := c.keys[0], c.msgs[0]
	c.mu.Unlock()
	if key != consoleProblemKey("server-down:"+netIDA) || !strings.Contains(msg, "Server not answering") {
		t.Fatalf("alert %q %q", key, msg)
	}
	e.srv.sweepHealthOnce(ctx, e.clock.Now())
	if c.n() != 1 {
		t.Fatalf("the health sweep alerted the episode again: %d alerts", c.n())
	}
	// Coming back is noted in the log at Info.
	e.log.Reset()
	e.srv.netTickOnce(ctx, 2)
	if l := e.log.String(); !strings.Contains(l, "server answering again") || !strings.Contains(l, "level=INFO") || !strings.Contains(l, netIDA) {
		t.Fatalf("log after coming back: %s", l)
	}
	e.log.Reset()
	e.srv.netTickOnce(ctx, 3)
	if strings.Contains(e.log.String(), "server answering again") {
		t.Fatal("a server already answering was logged as coming back")
	}
}

// While server_down stays open, more misses do not alert again; a new
// episode after it cleared does.
func TestNetDownNoRealertWhileOpen(t *testing.T) {
	e, acct := netEnv(t)
	c := &captureLog{}
	e.srv.capture = c.capture
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	healthScript(e, map[string][]bool{netIDA: {false, false, false, false, false, true, false, false}})
	ctx := context.Background()
	for n := range 5 {
		e.srv.netTickOnce(ctx, n)
	}
	if c.n() != 1 {
		t.Fatalf("%d alerts in one episode, want 1", c.n())
	}
	for n := 5; n < 8; n++ {
		e.srv.netTickOnce(ctx, n)
	}
	if c.n() != 2 {
		t.Fatalf("%d alerts after a second episode, want 2", c.n())
	}
}

// A server_down the watch alerts while a health sweep is asking the
// gateways (after the sweep read the problems) is not forgotten by that
// sweep, so the next sweep does not alert it again. Its gateway being
// unreachable is not alerted either while server_down is open.
func TestNetDownAlertSurvivesSweepRace(t *testing.T) {
	e, acct := netEnv(t)
	c := &captureLog{}
	e.srv.capture = c.capture
	e.srv.healthTimeout = 300 * time.Millisecond
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	healthScript(e, map[string][]bool{netIDA: {false, false, false, false, false, false, false, false}})
	ctx := context.Background()
	e.srv.afterHealthReport = func() {
		e.srv.afterHealthReport = nil
		e.srv.netTickOnce(ctx, 1)
		e.srv.netTickOnce(ctx, 3)
	}
	e.srv.sweepHealthOnce(ctx, e.clock.Now())
	if c.n() != 1 {
		t.Fatalf("%d alerts after the watch found the server down, want 1", c.n())
	}
	for range 4 {
		e.clock.Advance(5 * time.Minute)
		e.srv.netTickOnce(ctx, 5)
		e.srv.sweepHealthOnce(ctx, e.clock.Now())
	}
	if n := c.n(); n != 1 {
		c.mu.Lock()
		keys := append([]string(nil), c.keys...)
		c.mu.Unlock()
		t.Fatalf("one outage alerted %d times: %v", n, keys)
	}
}

// Liveness never waits on the slow checks: while every server's
// certificate check hangs, a liveness run still finishes and is recorded.
func TestNetLivenessNotHeldBySlowChecks(t *testing.T) {
	e, acct := netEnv(t)
	for i := range netWorkers + 2 {
		netInstall(t, e, acct, fmt.Sprintf("%032x", i+1), "203.0.113.5")
	}
	release := make(chan struct{})
	var hung atomic.Int32
	e.srv.netTLS = func(ctx context.Context, _, _ string) (*x509.Certificate, error) {
		hung.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, errors.New("released")
	}
	done := make(chan struct{})
	go func() {
		e.srv.netSlowTick(context.Background())
		close(done)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for hung.Load() < netWorkers && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hung.Load() < netWorkers {
		t.Fatalf("only %d certificate checks started", hung.Load())
	}
	start := time.Now()
	e.srv.netLiveTick(context.Background())
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("liveness waited %s on the slow checks", d)
	}
	for id, st := range e.srv.netStatuses() {
		if !st.Answering.OK {
			t.Errorf("%s not recorded answering: %+v", id[:4], st.Answering)
		}
	}
	close(release)
	<-done
}

// The loop decides what is due from when each last ran, so skipped ticks
// cannot starve the slow checks or traffic.
func TestNetDueByTime(t *testing.T) {
	e, _ := netEnv(t)
	now := e.clock.Now()
	if slow, traffic := e.srv.netDue(now); !slow || !traffic {
		t.Fatal("nothing has run, yet not due")
	}
	e.srv.netSlowTick(context.Background())
	e.srv.netTrafficTick(context.Background())
	for _, c := range []struct {
		after         time.Duration
		slow, traffic bool
	}{{30 * time.Second, false, false}, {5*time.Minute - 15*time.Second, false, true}, {10*time.Minute - 15*time.Second, true, true}} {
		slow, traffic := e.srv.netDue(now.Add(c.after))
		if slow != c.slow || traffic != c.traffic {
			t.Errorf("after %s: slow %v traffic %v", c.after, slow, traffic)
		}
	}
}

// An AAAA record does not count as pointing somewhere else; an A record
// elsewhere still does.
func TestNetAddressIgnoresIPv6(t *testing.T) {
	e, acct := netEnv(t)
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	e.srv.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("203.0.113.5"), netip.MustParseAddr("2001:db8::5")}, nil
	}
	e.srv.netTickOnce(context.Background(), 0)
	if st := e.srv.netStatuses()[netIDA].Address; !st.OK {
		t.Fatalf("an AAAA record failed the address check: %+v", st)
	}
	e.srv.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("2001:db8::5")}, nil
	}
	e.srv.netTickOnce(context.Background(), netSlowEvery)
	if st := e.srv.netStatuses()[netIDA].Address; st.OK {
		t.Fatal("a name with no A record passed the address check")
	}
}

// An install removed while its check ran is not alerted as down.
func TestNetRemovedMidCheckNoAlert(t *testing.T) {
	e, acct := netEnv(t)
	c := &captureLog{}
	e.srv.capture = c.capture
	netInstall(t, e, acct, netIDA, "203.0.113.5")
	calls := 0
	e.srv.netHealth = func(context.Context, *Install) error {
		calls++
		if calls == 2 {
			if err := e.store.DeleteInstall(teamOf(t, e, acct), netIDA); err != nil {
				t.Error(err)
			}
		}
		return errors.New("the gateway could not be reached")
	}
	e.srv.netTickOnce(context.Background(), 1)
	e.srv.netTickOnce(context.Background(), 3)
	if c.n() != 0 {
		t.Fatal("a removed install was alerted as down")
	}
	if _, open := netProblem(t, e, "server-down:"+netIDA); open {
		t.Fatal("a removed install's server_down opened")
	}
}

// The real network paths, with no seams: /healthz goes to the pinned
// address whatever DNS says, a redirect is refused, the certificate must
// be for the gateway's name, and the dial guard refuses addresses the
// console never connects to.
func TestNetRealPaths(t *testing.T) {
	e, acct := netEnv(t)
	e.srv.netDial, e.srv.netHealth, e.srv.netTLS = nil, nil, nil
	e.srv.allowLoopbackHTTP = true
	var redirect atomic.Bool
	var hits atomic.Int32
	gw := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/healthz" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if redirect.Load() {
			http.Redirect(w, r, "https://elsewhere.example.test/healthz", http.StatusFound)
			return
		}
		w.Write([]byte("ok"))
	}))
	t.Cleanup(gw.Close)
	_, port, _ := net.SplitHostPort(gw.Listener.Addr().String())
	// httptest's certificate is for example.com; DNS says example.com is at
	// 192.0.2.1, which is not the server.
	e.srv.resolver = fakeDNS(net.ParseIP("192.0.2.1"))
	hc, err := e.srv.newGatewayHTTPClient(gw.Client())
	if err != nil {
		t.Fatal(err)
	}
	e.srv.gatewayHTTP = hc
	netInstall(t, e, acct, netIDA, "127.0.0.1")
	if _, err := e.store.db.Exec(`UPDATE installs SET url = ? WHERE id = ?`, "https://example.com:"+port, netIDA); err != nil {
		t.Fatal(err)
	}
	in, err := e.store.Install(teamOf(t, e, acct), netIDA)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if c := e.srv.netLiveness(ctx, &in); !c.OK || hits.Load() != 1 {
		t.Fatalf("pinned liveness: %+v, %d hits", c, hits.Load())
	}
	redirect.Store(true)
	if c := e.srv.netLiveness(ctx, &in); c.OK {
		t.Fatal("a redirect from /healthz was followed")
	}
	redirect.Store(false)

	if _, err := e.srv.netCert(ctx, "127.0.0.1", "example.com", port); err != nil {
		t.Fatalf("the gateway's certificate for its name: %v", err)
	}
	if _, err := e.srv.netCert(ctx, "127.0.0.1", "other.example.test", port); err == nil {
		t.Fatal("a certificate for another name was accepted")
	}

	for _, ip := range []string{"169.254.169.254", "224.0.0.1", "10.0.0.1"} {
		if e.srv.netPortOpen(ctx, netip.MustParseAddr(ip), port, time.Second) {
			t.Errorf("the dial guard let the watch connect to %s", ip)
		}
	}
	// The guard is what refused: loopback, which tests allow, connects.
	if !e.srv.netPortOpen(ctx, netip.MustParseAddr("127.0.0.1"), port, time.Second) {
		t.Fatal("the gateway's own port did not connect")
	}
}
