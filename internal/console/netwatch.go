package console

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// The network watch checks every server from the outside, the way its
// customers reach it. Every netTick it asks each gateway's open /healthz and
// opens TCP 443 on the server's pinned IP: netDownAfter misses in a row open
// the console problem server_down, and the first success clears it. The
// results are kept in memory only, like the health sweep's; a restart starts
// them afresh, and the console_problems table records the episodes. Nothing
// here is shown to customers: the site admin's Servers page draws it.
//
// The watch connects only to an install's pinned IP (Install.PinIP), or,
// for an added install with no pinned IP, to its URL through the console's
// checked gateway client.
const (
	// netTick is how often the watch runs.
	netTick = 30 * time.Second
	// netCheckTimeout bounds each check of each server, so a slow or
	// hanging server cannot hold up the others or the next tick.
	netCheckTimeout = 5 * time.Second
	// netDownAfter is how many misses in a row open server_down: two, about
	// a minute. A miss between successes never opens it.
	netDownAfter = 2
	// netWorkers is how many servers are checked at once.
	netWorkers = 8
)

// netCheck is one check's last result. A zero Checked is a check not made
// yet, or not made for this server; Detail then says why.
type netCheck struct {
	OK      bool
	Checked time.Time
	Detail  string
	// Latency is how long /healthz took to answer, for Answering only.
	Latency time.Duration
}

// netStatus is what the watch last found for one server.
type netStatus struct {
	Answering netCheck
	// misses is how many liveness checks in a row failed.
	misses int
}

// netState is the watch's memory, keyed by install row id. running is set
// while a tick runs, so a tick that would overlap it is skipped rather than
// stacked.
type netState struct {
	mu      sync.Mutex
	byID    map[string]*netStatus
	running atomic.Bool
}

// netProblemKinds are the problem kinds the watch raises, with their key
// prefixes (each key is "<prefix>:<install row id>").
var netProblemKinds = map[string]string{
	problemServerDown:    "server-down",
	problemServerPorts:   "server-ports",
	problemServerCert:    "server-cert",
	problemServerAddress: "server-address",
}

// netProblemKey is the console problem key of kind for install row id.
func netProblemKey(kind, id string) string { return netProblemKinds[kind] + ":" + id }

// SweepNetwork runs the network watch at start and every netTick until ctx
// ends. Each tick has its number, counted from 0, which decides the checks
// that run less often.
func (s *Server) SweepNetwork(ctx context.Context) {
	t := time.NewTicker(netTick)
	defer t.Stop()
	for n := 0; ; n++ {
		// A tick runs in the background, so one that runs long does not
		// delay the next; netTickOnce skips a tick while another runs.
		go s.netTickOnce(ctx, n)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// netStatuses is a copy of what the watch last found, by install row id.
func (s *Server) netStatuses() map[string]netStatus {
	s.netw.mu.Lock()
	defer s.netw.mu.Unlock()
	out := make(map[string]netStatus, len(s.netw.byID))
	for id, st := range s.netw.byID {
		out[id] = *st
	}
	return out
}

// netCheckLimit is how long each check may take.
func (s *Server) netCheckLimit() time.Duration {
	if s.netTimeout > 0 {
		return s.netTimeout
	}
	return netCheckTimeout
}

// netResult is one server's results from one tick.
type netResult struct {
	answering netCheck
	// aborted is a tick that ended (the console stopping) before the
	// server's checks finished: nothing it found is recorded.
	aborted bool
}

// netTickOnce runs tick n: it checks every server, at most netWorkers at
// once, records what it found, and opens or clears the problems. While an
// earlier tick still runs, it does nothing.
func (s *Server) netTickOnce(ctx context.Context, n int) {
	if !s.netw.running.CompareAndSwap(false, true) {
		return
	}
	defer s.netw.running.Store(false)
	installs, err := s.store.AllInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "network watch: the installs could not be read", "err", err)
		return
	}
	results := make([]netResult, len(installs))
	sem := make(chan struct{}, netWorkers)
	var wg sync.WaitGroup
	for i := range installs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[i].aborted = true
				return
			}
			defer func() { <-sem }()
			results[i] = s.netCheckServer(ctx, &installs[i].Install)
		}()
	}
	wg.Wait()

	type change struct {
		in   *Install
		down bool
		st   netStatus
	}
	var changes []change
	known := map[string]bool{}
	s.netw.mu.Lock()
	if s.netw.byID == nil {
		s.netw.byID = map[string]*netStatus{}
	}
	for i := range installs {
		in := &installs[i].Install
		known[in.ID] = true
		r := results[i]
		if r.aborted {
			continue
		}
		st := s.netw.byID[in.ID]
		if st == nil {
			st = &netStatus{}
			s.netw.byID[in.ID] = st
		}
		st.Answering = r.answering
		if r.answering.OK {
			st.misses = 0
		} else {
			st.misses++
		}
		changes = append(changes, change{in: in, down: st.misses >= netDownAfter, st: *st})
	}
	// Forget servers that were removed.
	for id := range s.netw.byID {
		if !known[id] {
			delete(s.netw.byID, id)
		}
	}
	s.netw.mu.Unlock()

	for _, c := range changes {
		key := netProblemKey(problemServerDown, c.in.ID)
		switch {
		case c.down:
			s.raiseProblem(ctx, key, problemServerDown, c.in.TeamID,
				fmt.Sprintf("%s has not answered %d checks in a row: %s", c.in.Name, c.st.misses, c.st.Answering.Detail))
		case c.st.Answering.OK:
			s.clearProblem(ctx, key)
		}
	}
	s.netClearRemoved(ctx, known)
}

// netClearRemoved clears the watch's open problems of servers that are no
// longer installs, including those left open by a console that stopped.
func (s *Server) netClearRemoved(ctx context.Context, known map[string]bool) {
	ps, err := s.store.OpenProblems()
	if err != nil {
		s.log.ErrorContext(ctx, "network watch: the console's problems could not be read", "err", err)
		return
	}
	for _, p := range ps {
		prefix, ok := netProblemKinds[p.Kind]
		if !ok {
			continue
		}
		id, found := strings.CutPrefix(p.Key, prefix+":")
		if found && !known[id] {
			s.clearProblem(ctx, p.Key)
		}
	}
}

// netCheckServer runs one server's checks for the tick.
func (s *Server) netCheckServer(ctx context.Context, in *Install) netResult {
	var r netResult
	r.answering = s.netLiveness(ctx, in)
	if ctx.Err() != nil {
		r.aborted = true
	}
	return r
}

// netPinIP is the install's pinned IP, if it has a valid one.
func netPinIP(in *Install) (netip.Addr, bool) {
	ip, err := netip.ParseAddr(in.PinIP)
	if err != nil {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}

// netLiveness is the liveness check: /healthz answers 200 and, for a
// server with a pinned IP, TCP 443 on that IP accepts a connection.
func (s *Server) netLiveness(ctx context.Context, in *Install) netCheck {
	limit := s.netCheckLimit()
	c := netCheck{Checked: s.now()}
	hctx, cancel := context.WithTimeout(ctx, limit)
	start := time.Now()
	err := s.netHealthz(hctx, in)
	c.Latency = time.Since(start)
	timedOut := hctx.Err() != nil
	cancel()
	if err != nil {
		if timedOut {
			c.Detail = fmt.Sprintf("Did not answer within %s.", plainSeconds(limit))
		} else {
			c.Detail = "The gateway's health check did not answer 200."
		}
		return c
	}
	if ip, ok := netPinIP(in); ok {
		if !s.netPortOpen(ctx, ip, 443) {
			c.Detail = "The health check answered, but port 443 did not accept a connection."
			return c
		}
	}
	c.OK = true
	c.Detail = fmt.Sprintf("Answered in %d ms.", c.Latency.Milliseconds())
	return c
}

// plainSeconds is d in words, such as "5 seconds".
func plainSeconds(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%d ms", d.Milliseconds())
	}
	n := int(d.Seconds() + 0.5)
	if n == 1 {
		return "1 second"
	}
	return fmt.Sprintf("%d seconds", n)
}

// netHealthz asks the gateway's open /healthz, through the pinned client
// for an ordered server. It sends no key, and asks the connection to close,
// so the watch keeps no idle connections between ticks.
func (s *Server) netHealthz(ctx context.Context, in *Install) error {
	if s.netHealth != nil {
		return s.netHealth(ctx, in)
	}
	hc := s.gatewayHTTP
	if ip, ok := netPinIP(in); ok {
		hc = s.pinnedHTTP(ip)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(in.URL, "/")+"/healthz", nil)
	if err != nil {
		return err
	}
	req.Close = true
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the gateway answered %d on /healthz", resp.StatusCode)
	}
	return nil
}

// netPortOpen reports whether TCP port on ip accepts a connection within
// the check's timeout. The connection is closed at once.
func (s *Server) netPortOpen(ctx context.Context, ip netip.Addr, port int) bool {
	ctx, cancel := context.WithTimeout(ctx, s.netCheckLimit())
	defer cancel()
	conn, err := s.netDialer()(ctx, "tcp", net.JoinHostPort(ip.String(), fmt.Sprint(port)))
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// netDialer is the watch's TCP dialer: the test seam, or a dialer that
// checks every address as the gateway client does, so the watch never
// connects to the console's own host or a private network.
func (s *Server) netDialer() func(ctx context.Context, network, addr string) (net.Conn, error) {
	if s.netDial != nil {
		return s.netDial
	}
	d := &net.Dialer{Control: func(_, address string, _ syscall.RawConn) error {
		return s.dialCheck(address)
	}}
	return d.DialContext
}
