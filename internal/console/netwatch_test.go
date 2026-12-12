package console

import (
	"context"
	"errors"
	"net"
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
