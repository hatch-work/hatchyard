package console

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

// The network watch checks every server from the outside, the way its
// customers reach it. Every netTick it asks each gateway's open /healthz and
// opens TCP 443 on the server's pinned IP: netDownAfter misses in a row open
// the console problem server_down, and the first success clears it. Every
// netSlowEvery ticks, for a server this console ordered (one with a pinned
// IP), it also checks that the gateway's name and its workspace's names
// point at that IP (server_address), that its certificate is valid with
// more than certMinLeft left (server_cert_expiring), and that the internal
// ports in netClosedPorts refuse connections (server_ports_open). Every
// netTrafficEvery ticks it reads each ordered server's public traffic in
// and out from DigitalOcean's monitoring, averaged over trafficWindow. The
// results are kept in memory only, like the health sweep's; a restart starts
// them afresh, and the console_problems table records the episodes. Nothing
// here is shown to customers: the site admin's Servers page draws it.
//
// The watch connects only to an install's pinned IP (Install.PinIP), or,
// for an added install with no pinned IP, to its URL through the console's
// checked gateway client. Traffic is read from DigitalOcean's API only.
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
	// netSlowEvery is how many ticks apart the slow checks run (address,
	// HTTPS and closed ports): on tick 0 and every 20th tick, about every
	// 10 minutes.
	netSlowEvery = 20
	// certMinLeft is how long a gateway's certificate must still be valid.
	// Let's Encrypt certificates renew 30 days before they end, so under 14
	// days left means renewing has failed for two weeks.
	certMinLeft = 14 * 24 * time.Hour
	// netTrafficEvery is how many ticks apart traffic is read: about every
	// minute.
	netTrafficEvery = 2
	// trafficWindow is how far back each traffic read averages.
	trafficWindow = 5 * time.Minute
	// trafficNoAccessRetry is how long a DigitalOcean key without
	// monitoring scope is left alone before it is asked again. The owner
	// has parked key-scope changes, so it raises no problem and logs
	// nothing; the Servers page says why there are no numbers.
	trafficNoAccessRetry = time.Hour
)

const (
	// trafficNoAccess is the traffic note while the key cannot read
	// monitoring.
	trafficNoAccess = "Not available: the DigitalOcean key cannot read monitoring."
	// trafficOff is the traffic note on a console that does not order
	// servers.
	trafficOff = "Not available: ordering servers is not set up on this console."
	// trafficNoAnswer is the traffic note when DigitalOcean did not give
	// numbers just now; the next read tries again.
	trafficNoAnswer = "Not available just now: DigitalOcean did not give the numbers. Tried again in a minute."
)

// netClosedPorts are the server's internal ports that must not accept a
// connection from the internet, with what listens on each.
var netClosedPorts = []struct {
	port int
	what string
}{
	{6443, "Kubernetes API"},
	{10250, "kubelet"},
	{2379, "etcd"},
	{2380, "etcd peers"},
}

// netNotOurs is the detail of a check the watch does not make for a server
// it did not order: it has no pinned IP to check against or connect to.
const netNotOurs = "Not checked: not a server this console ordered."

// netNotAnswering is the detail of an HTTPS check skipped because the
// server did not answer this tick; server_down covers it.
const netNotAnswering = "Not checked: the server did not answer."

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
	// Address, HTTPS and Ports are the slow checks.
	Address, HTTPS, Ports netCheck
	// Traffic is the last traffic read.
	Traffic netTraffic
	// misses is how many liveness checks in a row failed.
	misses int
}

// netTraffic is a server's public traffic, in Mbps averaged over
// trafficWindow, as last read. A non-empty Note says why there are no
// numbers; a zero Checked is a read not made.
type netTraffic struct {
	InMbps, OutMbps float64
	Checked         time.Time
	Note            string
}

// netState is the watch's memory, keyed by install row id. running is set
// while a tick runs, so a tick that would overlap it is skipped rather than
// stacked.
type netState struct {
	mu      sync.Mutex
	byID    map[string]*netStatus
	running atomic.Bool
	// noAccess is when DigitalOcean last refused the key for monitoring;
	// zero when it has not, or has answered since.
	noAccess time.Time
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
	// slow is true when the slow checks were due this tick: address,
	// https and ports are their results. For a server with no pinned IP
	// they say it was not checked and why.
	slow                  bool
	address, https, ports netCheck
	// traffic, when traffic was due, is its read.
	trafficDue bool
	traffic    netTraffic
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
			results[i] = s.netCheckServer(ctx, &installs[i].Install, n%netSlowEvery == 0, n%netTrafficEvery == 0)
		}()
	}
	wg.Wait()

	type change struct {
		in   *Install
		down bool
		slow bool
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
		if r.slow {
			st.Address, st.HTTPS, st.Ports = r.address, r.https, r.ports
		}
		if r.trafficDue {
			st.Traffic = r.traffic
		}
		if r.answering.OK {
			st.misses = 0
		} else {
			st.misses++
		}
		changes = append(changes, change{in: in, down: st.misses >= netDownAfter, slow: r.slow, st: *st})
	}
	// Forget servers that were removed.
	for id := range s.netw.byID {
		if !known[id] {
			delete(s.netw.byID, id)
		}
	}
	s.netw.mu.Unlock()

	for _, c := range changes {
		switch {
		case c.down:
			s.netDown(ctx, c.in, c.in.Name+" did not answer the last checks in a row (about a minute or more): "+c.st.Answering.Detail)
		case c.st.Answering.OK:
			s.netUp(ctx, c.in)
		}
		if c.slow {
			s.netSlowProblem(ctx, c.in, problemServerAddress, c.st.Address)
			s.netSlowProblem(ctx, c.in, problemServerCert, c.st.HTTPS)
			s.netSlowProblem(ctx, c.in, problemServerPorts, c.st.Ports)
		}
	}
	s.netClearRemoved(ctx, known)
}

// netDown opens server_down for in. The owner wants to know at once when a
// server goes down, so a new episode is alerted here, not at the health
// sweep's next run (up to HealthEvery later). The alert goes through the
// same capture and key ("console:<key>") the sweep uses, and the sweep's
// episode is marked alerted, so the sweep does not alert it again. An
// episode already open only has its detail brought up to date.
func (s *Server) netDown(ctx context.Context, in *Install, detail string) {
	key := netProblemKey(problemServerDown, in.ID)
	opened, err := s.store.OpenProblemOpened(key, problemServerDown, in.TeamID, detail, s.now())
	if err == nil && !opened {
		err = s.store.SetProblemDetail(key, detail)
	}
	if err != nil {
		s.log.ErrorContext(ctx, "a console problem could not be recorded", "problem_key", key, "err", err)
		return
	}
	if !opened {
		return
	}
	p := consoleHealthProblem(consoleProblemRow{key: key, kind: problemServerDown, teamID: in.TeamID,
		Label: problemLabel(problemServerDown), Detail: shorten(obs.HidePII(detail))})
	s.health.mu.Lock()
	if _, seen := s.health.since[p.key]; !seen {
		s.health.since[p.key] = s.now()
	}
	s.health.alerted[p.key] = true
	s.health.mu.Unlock()
	s.capture(ctx, p.msg, p.key, append(p.attrs, slog.String("install_id", in.InstallID))...)
}

// netUp clears server_down for in, and notes in the log when that ends an
// episode.
func (s *Server) netUp(ctx context.Context, in *Install) {
	key := netProblemKey(problemServerDown, in.ID)
	cleared, err := s.store.ClearProblemCleared(key, s.now())
	if err != nil {
		s.log.ErrorContext(ctx, "a console problem could not be cleared", "problem_key", key, "err", err)
		return
	}
	if cleared {
		s.log.InfoContext(ctx, "network watch: server answering again", "install_id", in.InstallID)
	}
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

// netSlowProblem opens or clears the problem kind of in to match the slow
// check c. A check not made (zero Checked) leaves the problem as it is.
func (s *Server) netSlowProblem(ctx context.Context, in *Install, kind string, c netCheck) {
	if c.Checked.IsZero() {
		return
	}
	key := netProblemKey(kind, in.ID)
	if c.OK {
		s.clearProblem(ctx, key)
		return
	}
	s.raiseProblem(ctx, key, kind, in.TeamID, in.Name+": "+c.Detail)
}

// netCheckServer runs one server's checks for the tick: liveness always,
// the slow checks when slow is true, and traffic when traffic is true.
func (s *Server) netCheckServer(ctx context.Context, in *Install, slow, traffic bool) netResult {
	var r netResult
	r.answering = s.netLiveness(ctx, in)
	if slow {
		r.slow = true
		ip, ok := netPinIP(in)
		if !ok {
			nc := netCheck{Detail: netNotOurs}
			r.address, r.https, r.ports = nc, nc, nc
		} else {
			r.address = s.netAddress(ctx, in, ip)
			r.ports = s.netPorts(ctx, ip)
			if r.answering.OK {
				r.https = s.netHTTPS(ctx, in, ip)
			} else {
				r.https = netCheck{Detail: netNotAnswering}
			}
		}
	}
	if traffic {
		r.trafficDue = true
		r.traffic = s.netTraffic(ctx, in)
	}
	if ctx.Err() != nil {
		r.aborted = true
	}
	return r
}

// netTraffic reads the ordered server's public traffic in and out from
// DigitalOcean. While the key is known to lack monitoring scope it asks
// nothing for trafficNoAccessRetry.
func (s *Server) netTraffic(ctx context.Context, in *Install) netTraffic {
	droplet, err := s.store.OrderDropletByInstall(in.ID)
	if errors.Is(err, ErrNotFound) {
		return netTraffic{Note: netNotOurs}
	}
	if err != nil {
		s.log.ErrorContext(ctx, "network watch: the server's order could not be read", "install_id", in.InstallID, "err", err)
		return netTraffic{Note: trafficNoAnswer}
	}
	if s.provision == nil || s.provision.DO == nil {
		return netTraffic{Note: trafficOff}
	}
	now := s.now()
	s.netw.mu.Lock()
	refused := !s.netw.noAccess.IsZero() && now.Sub(s.netw.noAccess) < trafficNoAccessRetry
	s.netw.mu.Unlock()
	if refused {
		return netTraffic{Note: trafficNoAccess}
	}
	t := netTraffic{Checked: now}
	for _, d := range []struct {
		dir string
		out *float64
	}{{"inbound", &t.InMbps}, {"outbound", &t.OutMbps}} {
		bctx, cancel := context.WithTimeout(ctx, s.netCheckLimit())
		v, err := s.provision.DO.DropletBandwidth(bctx, droplet, d.dir, now.Add(-trafficWindow), now)
		cancel()
		if err != nil {
			if diskAccessOf(err) == diskAccessNo {
				s.netw.mu.Lock()
				s.netw.noAccess = now
				s.netw.mu.Unlock()
				return netTraffic{Note: trafficNoAccess}
			}
			return netTraffic{Note: trafficNoAnswer}
		}
		*d.out = v
	}
	s.netw.mu.Lock()
	s.netw.noAccess = time.Time{}
	s.netw.mu.Unlock()
	return t
}

// netHost is the host name of the install's gateway URL.
func netHost(in *Install) string {
	u, err := url.Parse(in.URL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// netAddress checks that the gateway's name points only at the server's
// pinned IP, and, for a gateway named under the workspace domain
// (yard.<slug>.<domain>), that a random name under the workspace's
// wildcard (*.<slug>.<domain>) does too: that is where its apps live. The
// addresses are compared, never shown.
func (s *Server) netAddress(ctx context.Context, in *Install, ip netip.Addr) netCheck {
	c := netCheck{Checked: s.now()}
	host := netHost(in)
	if host == "" {
		c.Detail = "The gateway's address has no host name."
		return c
	}
	type probe struct{ name, shown string }
	probes := []probe{{host, host}}
	if domain := strings.ToLower(s.workspaceDomain()); domain != "" && strings.HasSuffix(host, "."+domain) {
		if _, parent, ok := strings.Cut(host, "."); ok && strings.HasSuffix(parent, "."+domain) {
			b := make([]byte, 6)
			rand.Read(b)
			probes = append(probes, probe{"hy-check-" + hex.EncodeToString(b) + "." + parent, "Names under " + parent})
		}
	}
	var bad []string
	for _, p := range probes {
		lctx, cancel := context.WithTimeout(ctx, s.netCheckLimit())
		addrs, err := s.lookup(lctx, p.name)
		cancel()
		switch {
		case err != nil || len(addrs) == 0:
			bad = append(bad, p.shown+" does not resolve.")
		case !netAllAre(addrs, ip):
			bad = append(bad, p.shown+" points somewhere else.")
		}
	}
	if len(bad) > 0 {
		c.Detail = strings.Join(bad, " ")
		return c
	}
	c.OK = true
	if len(probes) > 1 {
		c.Detail = "The gateway's name and its workspace's names point at the server."
	} else {
		c.Detail = "The gateway's name points at the server."
	}
	return c
}

// netAllAre reports whether every address in addrs is ip.
func netAllAre(addrs []netip.Addr, ip netip.Addr) bool {
	for _, a := range addrs {
		if a.Unmap() != ip {
			return false
		}
	}
	return true
}

// netHTTPS checks the certificate the server answers with on ip:443 for
// the gateway's name: valid for it, with more than certMinLeft left.
func (s *Server) netHTTPS(ctx context.Context, in *Install, ip netip.Addr) netCheck {
	c := netCheck{Checked: s.now()}
	host := netHost(in)
	tctx, cancel := context.WithTimeout(ctx, s.netCheckLimit())
	cert, err := s.netCert(tctx, ip.String(), host)
	cancel()
	if err != nil {
		c.Detail = "The certificate is not valid for " + host + ", or could not be read."
		return c
	}
	left := cert.NotAfter.Sub(c.Checked)
	days := int(left / (24 * time.Hour))
	if left < certMinLeft {
		c.Detail = fmt.Sprintf("%s left; it should have renewed by now.", plainDays(days))
		if left <= 0 {
			c.Detail = "The certificate has expired."
		}
		return c
	}
	c.OK = true
	c.Detail = plainDays(days) + " left."
	return c
}

// plainDays is n days in words, such as "5 days".
func plainDays(n int) string {
	if n == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", n)
}

// netCert is the certificate ip:443 answers with for host, verified for
// host against the system's roots: the test seam, or a real TLS handshake
// through the watch's checked dialer.
func (s *Server) netCert(ctx context.Context, ip, host string) (*x509.Certificate, error) {
	if s.netTLS != nil {
		return s.netTLS(ctx, ip, host)
	}
	if host == "" {
		return nil, errors.New("no host name to check the certificate for")
	}
	conn, err := s.netDialer()(ctx, "tcp", net.JoinHostPort(ip, "443"))
	if err != nil {
		return nil, err
	}
	tc := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	defer tc.Close()
	if err := tc.HandshakeContext(ctx); err != nil {
		return nil, err
	}
	certs := tc.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, errors.New("no certificate")
	}
	return certs[0], nil
}

// netPorts checks that each of netClosedPorts on ip refuses a connection.
// The ports are tried at once, each with the check's timeout; a port that
// does not answer in time counts as closed.
func (s *Server) netPorts(ctx context.Context, ip netip.Addr) netCheck {
	open := make([]bool, len(netClosedPorts))
	var wg sync.WaitGroup
	for i, p := range netClosedPorts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			open[i] = s.netPortOpen(ctx, ip, p.port)
		}()
	}
	wg.Wait()
	c := netCheck{Checked: s.now()}
	var all, ports, named []string
	for i, p := range netClosedPorts {
		all = append(all, fmt.Sprint(p.port))
		if open[i] {
			ports = append(ports, fmt.Sprint(p.port))
			named = append(named, fmt.Sprintf("%d %s", p.port, p.what))
		}
	}
	if len(ports) == 0 {
		c.OK = true
		c.Detail = plainList(all) + " are closed."
		return c
	}
	verb := " is open"
	if len(ports) > 1 {
		verb = " are open"
	}
	c.Detail = plainList(ports) + verb + " to the internet (" + plainList(named) +
		"). Only the web ports should answer; close the others with a firewall."
	return c
}

// plainList joins words as "a", "a and b" or "a, b and c".
func plainList(words []string) string {
	switch len(words) {
	case 0:
		return ""
	case 1:
		return words[0]
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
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
	c.Detail = "The health check answered 200"
	if _, ok := netPinIP(in); ok {
		c.Detail += " and port 443 accepted a connection"
	}
	c.Detail += "."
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

// --- the admin Servers page ---

// netCell is one check as the Servers page draws it: a pill with a word
// (never color alone), a short value, and the detail both as the pill's
// title and as visible small text.
type netCell struct {
	Tone   string // the pill's tone: ok, bad or plain
	Word   string // "OK", "Problem" or "Not checked"
	Value  string // such as "87 ms" or "45 days left"; may be empty
	Detail string
	When   string // "Checked 20s ago", or empty when not checked
}

// netRow is one server's checks on the Servers page. Seen is false while
// the watch has no results for it yet.
type netRow struct {
	Name, Email                               string
	Seen                                      bool
	Answering, Address, HTTPS, Ports, Traffic netCell
}

// netRows are every install's checks, in the order of the installs.
func (s *Server) netRows(installs []adminInstall) []netRow {
	sts := s.netStatuses()
	now := s.now()
	rows := make([]netRow, 0, len(installs))
	for _, ai := range installs {
		row := netRow{Name: ai.Name, Email: ai.Email}
		st, ok := sts[ai.ID]
		if ok {
			row.Seen = true
			row.Answering = netCellOf(st.Answering, now)
			if st.Answering.OK {
				row.Answering.Value = fmt.Sprintf("%d ms", st.Answering.Latency.Milliseconds())
			}
			row.Address = netCellOf(st.Address, now)
			row.HTTPS = netCellOf(st.HTTPS, now)
			row.Ports = netCellOf(st.Ports, now)
			row.Traffic = netTrafficCell(st.Traffic, now)
		}
		rows = append(rows, row)
	}
	return rows
}

// netCellOf is a check's cell: OK or Problem once checked, Not checked
// before (or for a check the watch does not make for the server).
func netCellOf(c netCheck, now time.Time) netCell {
	cell := netCell{Detail: c.Detail}
	switch {
	case c.Checked.IsZero():
		cell.Tone, cell.Word = "plain", "Not checked"
		if cell.Detail == "" {
			cell.Detail = "Not checked yet."
		}
		return cell
	case c.OK:
		cell.Tone, cell.Word = "ok", "OK"
	default:
		cell.Tone, cell.Word = "bad", "Problem"
	}
	cell.When = checkedAgo(now, c.Checked)
	return cell
}

// netTrafficCell is the traffic cell: the numbers once read, else why not.
func netTrafficCell(t netTraffic, now time.Time) netCell {
	if t.Checked.IsZero() || t.Note != "" {
		d := t.Note
		if d == "" {
			d = "Not checked yet."
		}
		return netCell{Tone: "plain", Word: "Not checked", Detail: d}
	}
	return netCell{Tone: "ok", Word: "OK", Value: fmt.Sprintf("%.1f Mbps in · %.1f Mbps out", t.InMbps, t.OutMbps),
		Detail: "Public traffic, averaged over the last 5 minutes.", When: checkedAgo(now, t.Checked)}
}

// checkedAgo is "Checked 20s ago" under a minute, else "Checked 3 minutes
// ago" in agoText's words.
func checkedAgo(now, t time.Time) string {
	d := now.Sub(t)
	if d < 0 {
		d = 0
	}
	if d < time.Minute {
		return fmt.Sprintf("Checked %ds ago", int(d/time.Second))
	}
	return "Checked " + agoText(now, t)
}
