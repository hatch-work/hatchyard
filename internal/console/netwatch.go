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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

// The network watch checks every server from the outside, the way its
// customers reach it. It runs three loops, so the quick liveness check
// never waits on the slower ones, nor they on the traffic reads:
//
//   - Liveness, every netTick: it asks each gateway's open /healthz and
//     opens TCP on the server's pinned IP at the gateway's port (443).
//     netDownAfter misses in a row open the console problem server_down,
//     alerted at once; the first success clears it.
//   - The slow checks, about every netSlowEvery ticks, for a server this
//     console ordered (one with a pinned IP): the gateway's name and its
//     workspace's names point at that IP (server_address), its certificate
//     is valid with more than certMinLeft left (server_cert_expiring), and
//     the internal ports in netClosedPorts refuse connections
//     (server_ports_open). Each server gets netSlowDeadline for them all.
//   - Traffic, about every netTrafficEvery ticks: each ordered server's
//     public traffic in and out from DigitalOcean's monitoring, averaged
//     over trafficWindow. The DigitalOcean token's rate limit is shared
//     with ordering servers, so the reads go one at a time, at most
//     trafficCallsPerMinute a minute, and stop while the token's hourly
//     budget is under trafficReserve. A run that cannot read every server
//     within trafficRunFor stops, and the next one goes on from there.
//
// The liveness and slow loops each check netWorkers servers at once. Each
// loop skips a run while its last one still runs, rather than stacking
// them, and decides what is due from when it last ran, not from a count of
// ticks. The results are kept in memory only, like the health sweep's; a
// restart starts them afresh, and the console_problems table records the
// episodes. Nothing here is shown to customers: the site admin's Servers
// page draws it.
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
	// netWorkers is how many servers each loop checks at once.
	netWorkers = 8
	// netSlowEvery is how many ticks apart the slow checks run (address,
	// HTTPS and closed ports): about every 10 minutes.
	netSlowEvery = 20
	// netSlowDeadline bounds one server's slow checks together; a check the
	// deadline cuts short counts as not made.
	netSlowDeadline = 15 * time.Second
	// netPortTimeout bounds each closed-port probe. A cloud firewall drops
	// packets silently, so a closed port often does not answer at all.
	netPortTimeout = 2 * time.Second
	// certMinLeft is how long a gateway's certificate must still be valid.
	// Let's Encrypt certificates renew 30 days before they end, so under 14
	// days left means renewing has failed for two weeks.
	certMinLeft = 14 * 24 * time.Hour
	// netTrafficEvery is how many ticks apart traffic is read: about every
	// 5 minutes, the length of the window it averages, so reading more
	// often would show nothing new and spend the DigitalOcean token's rate
	// limit, which ordering servers shares.
	netTrafficEvery = 10
	// trafficWindow is how far back each traffic read averages.
	trafficWindow = 5 * time.Minute
	// trafficNoAccessRetry is how long a DigitalOcean key without
	// monitoring scope is left alone before it is asked again. The owner
	// has parked key-scope changes, so it raises no problem and logs
	// nothing; the Servers page says why there are no numbers.
	trafficNoAccessRetry = time.Hour
	// trafficRateLimitWait is how long traffic reads stop, for every
	// server, after DigitalOcean answers 429 without a usable
	// ratelimit-reset time.
	trafficRateLimitWait = 15 * time.Minute
	// trafficCallsPerMinute is the most traffic calls the watch makes in
	// any minute. DigitalOcean allows 250 a minute and 5,000 an hour per
	// token. Runs read for trafficRunFor of each trafficWindow, so traffic
	// alone uses at most about 3,240 an hour; the rest is left for
	// ordering servers, data disks and the orphan sweep.
	trafficCallsPerMinute = 60
	// trafficCallGap is the least time between two traffic calls, which
	// keeps them within trafficCallsPerMinute in any minute.
	trafficCallGap = time.Minute / trafficCallsPerMinute
	// trafficRunFor is how long one traffic run may read before it stops
	// and leaves the rest to the next run: a tick less than the time
	// between runs, so a run is over before the next is due.
	trafficRunFor = netTrafficEvery*netTick - netTick
	// trafficReserve is how much of the token's hourly budget (5,000
	// requests) traffic reads leave for ordering servers: under it, they
	// wait until DigitalOcean's ratelimit-reset time.
	trafficReserve = 1000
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
	trafficNoAnswer = "Not available just now: DigitalOcean did not give the numbers. Tried again in 5 minutes."
	// trafficRateLimited is the traffic note while reads wait for
	// DigitalOcean's rate limit to reset.
	trafficRateLimited = "Not available just now: the DigitalOcean key reached its rate limit. Read again once it resets."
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
// server did not answer its last liveness check; server_down covers it.
const netNotAnswering = "Not checked: the server did not answer."

// netOutOfTime is the detail of a slow check that netSlowDeadline cut
// short. It leaves the check's problem as it was.
const netOutOfTime = "Not checked: the server's checks ran out of time."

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

// netState is the watch's memory, keyed by install row id. liveRunning,
// slowRunning and trafficRunning are set while a run of each loop is under
// way, so a run that would overlap it is skipped rather than stacked.
type netState struct {
	mu             sync.Mutex
	byID           map[string]*netStatus
	liveRunning    atomic.Bool
	slowRunning    atomic.Bool
	trafficRunning atomic.Bool
	// trafficAt is the earliest the next traffic call may start;
	// trafficAfter is the install row id the last traffic run read last,
	// so the next run starts with the one after it. reserveLow is true
	// from when traffic reads first waited for the token's budget until
	// an answer shows the budget at or above trafficReserve again.
	trafficAt    time.Time
	trafficAfter string
	reserveLow   bool
	// lastSlow and lastTraffic are when the slow checks and traffic were
	// last started; zero before the first.
	lastSlow, lastTraffic time.Time
	// noAccess is when DigitalOcean last refused the key for monitoring;
	// zero when it has not, or has answered since. rateLimited is until
	// when traffic reads wait after a 429; zero when they do not.
	noAccess    time.Time
	rateLimited time.Time
	// swept is true once the liveness loop has cleared the problems of
	// servers that are gone; it clears them again only when one goes.
	swept bool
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

// SweepNetwork runs the network watch until ctx ends: liveness at start and
// every netTick, and the slow checks and traffic when they are due. Each
// run is in the background, so one that runs long delays neither the next
// tick nor the other loop.
func (s *Server) SweepNetwork(ctx context.Context) {
	t := time.NewTicker(netTick)
	defer t.Stop()
	for {
		go s.netLiveTick(ctx)
		slow, traffic := s.netDue(s.now())
		if slow {
			go s.netSlowTick(ctx)
		}
		if traffic {
			go s.netTrafficTick(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// netDue reports whether the slow checks and traffic are due at now: never
// started, or started at least their interval ago (less half a tick, so a
// tick that fires a little early does not wait a whole tick more).
func (s *Server) netDue(now time.Time) (slow, traffic bool) {
	s.netw.mu.Lock()
	defer s.netw.mu.Unlock()
	due := func(last time.Time, every int) bool {
		return last.IsZero() || now.Sub(last) >= time.Duration(every)*netTick-netTick/2
	}
	return due(s.netw.lastSlow, netSlowEvery), due(s.netw.lastTraffic, netTrafficEvery)
}

// netTickOnce runs tick n of a steady watch, in order: liveness, then the
// slow checks on every netSlowEvery-th tick and traffic on every
// netTrafficEvery-th, counted from 0. The tests drive the watch with it.
func (s *Server) netTickOnce(ctx context.Context, n int) {
	s.netLiveTick(ctx)
	if n%netSlowEvery == 0 {
		s.netSlowTick(ctx)
	}
	if n%netTrafficEvery == 0 {
		s.netTrafficTick(ctx)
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

// netPool runs check(i) for each i below n, at most netWorkers at once, and
// waits for them. An index not started before ctx ends is reported in the
// returned slice as skipped.
func netPool(ctx context.Context, n int, check func(i int)) (skipped []bool) {
	skipped = make([]bool, n)
	sem := make(chan struct{}, netWorkers)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				skipped[i] = true
				return
			}
			defer func() { <-sem }()
			check(i)
		}()
	}
	wg.Wait()
	return skipped
}

// netLiveTick runs one liveness check of every server, records what it
// found, opens or clears server_down, and forgets servers that are gone.
// While an earlier run still runs, it does nothing.
func (s *Server) netLiveTick(ctx context.Context) {
	if !s.netw.liveRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.netw.liveRunning.Store(false)
	installs, err := s.store.AllInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "network watch: the installs could not be read", "err", err)
		return
	}
	// A server stopped on purpose is not down.
	installs = s.withoutParked(ctx, installs)
	results := make([]netCheck, len(installs))
	skipped := netPool(ctx, len(installs), func(i int) {
		results[i] = s.netLiveness(ctx, &installs[i].Install)
	})
	if ctx.Err() != nil {
		return // the console is stopping: what was found is not recorded
	}

	type change struct {
		in        *Install
		st        netStatus
		wasMissed bool // the previous check missed, or there was none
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
		if skipped[i] {
			continue
		}
		st := s.netw.byID[in.ID]
		fresh := st == nil || st.Answering.Checked.IsZero()
		if st == nil {
			st = &netStatus{}
			s.netw.byID[in.ID] = st
		}
		was := fresh || st.misses > 0
		st.Answering = results[i]
		if results[i].OK {
			st.misses = 0
		} else {
			st.misses++
		}
		changes = append(changes, change{in: in, st: *st, wasMissed: was})
	}
	// Forget servers that were removed.
	sweep := !s.netw.swept
	for id := range s.netw.byID {
		if !known[id] {
			delete(s.netw.byID, id)
			sweep = true
		}
	}
	s.netw.swept = true
	s.netw.mu.Unlock()

	for _, c := range changes {
		switch {
		case c.st.misses >= netDownAfter:
			s.netDown(ctx, c.in, c.in.Name+" did not answer the last checks in a row (about a minute or more): "+c.st.Answering.Detail)
		case c.st.Answering.OK && c.wasMissed:
			// Only after a miss, or the first check since the console
			// started: a healthy server costs no database write each tick.
			s.netUp(ctx, c.in)
		}
	}
	if sweep {
		s.netClearRemoved(ctx, known)
	}
}

// netSlowResult is one server's results from one slow run.
type netSlowResult struct {
	address, https, ports netCheck
}

// netSlowTick runs the slow checks for every server, each server within
// netSlowDeadline, records what it found and opens or clears the slow
// checks' problems. While an earlier run still runs, it does nothing.
func (s *Server) netSlowTick(ctx context.Context) {
	if !s.netw.slowRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.netw.slowRunning.Store(false)
	s.netw.mu.Lock()
	s.netw.lastSlow = s.now()
	s.netw.mu.Unlock()
	installs, err := s.store.AllInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "network watch: the installs could not be read", "err", err)
		return
	}
	installs = s.withoutParked(ctx, installs)
	// down is each server whose last liveness check missed: its
	// certificate is not checked while it does not answer.
	down := make([]bool, len(installs))
	s.netw.mu.Lock()
	for i := range installs {
		if st := s.netw.byID[installs[i].ID]; st != nil && !st.Answering.Checked.IsZero() && !st.Answering.OK {
			down[i] = true
		}
	}
	s.netw.mu.Unlock()
	results := make([]netSlowResult, len(installs))
	skipped := netPool(ctx, len(installs), func(i int) {
		sctx, cancel := context.WithTimeout(ctx, netSlowDeadline)
		defer cancel()
		results[i] = s.netSlowServer(sctx, &installs[i].Install, down[i])
	})
	if ctx.Err() != nil {
		return
	}

	s.netw.mu.Lock()
	if s.netw.byID == nil {
		s.netw.byID = map[string]*netStatus{}
	}
	for i := range installs {
		if skipped[i] {
			continue
		}
		r := results[i]
		st := s.netw.byID[installs[i].ID]
		if st == nil {
			st = &netStatus{}
			s.netw.byID[installs[i].ID] = st
		}
		st.Address, st.HTTPS, st.Ports = r.address, r.https, r.ports
	}
	s.netw.mu.Unlock()

	for i := range installs {
		if skipped[i] {
			continue
		}
		in, r := &installs[i].Install, results[i]
		s.netSlowProblem(ctx, in, problemServerAddress, r.address)
		s.netSlowProblem(ctx, in, problemServerCert, r.https)
		s.netSlowProblem(ctx, in, problemServerPorts, r.ports)
	}
}

// netDown opens server_down for in. The owner wants to know at once when a
// server goes down, so a new episode is alerted here, not at the health
// sweep's next run (up to HealthEvery later). The alert goes through the
// same capture and key ("console:<key>") the sweep uses, and the sweep's
// episode is marked alerted, so the sweep does not alert it again. An
// episode already open only has its detail brought up to date. An install
// removed while its check ran is left alone.
func (s *Server) netDown(ctx context.Context, in *Install, detail string) {
	key := netProblemKey(problemServerDown, in.ID)
	if _, err := s.store.Install(in.TeamID, in.ID); errors.Is(err, ErrNotFound) {
		return
	}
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
	// A new episode: its since is now, so a health sweep that read the
	// problems before it opened keeps it (sweepHealthOnce).
	s.health.mu.Lock()
	s.health.since[p.key] = s.now()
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
		if prefix, ok := netProblemKinds[p.Kind]; ok {
			id, found := strings.CutPrefix(p.Key, prefix+":")
			if found && !known[id] {
				s.clearProblem(ctx, p.Key)
			}
			continue
		}
		// The private network's (netproblems.go): no read comes for a
		// server that is gone.
		if prefix, ok := netProblemPrefixes[p.Kind]; ok {
			if id, found := netProblemServer(p.Key, prefix); found && !known[id] {
				s.clearProblem(ctx, p.Key)
			}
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

// netSlowServer runs one server's slow checks, all within ctx's deadline
// (netSlowDeadline). The closed ports are probed first, as they take at
// most netPortTimeout. The certificate is not checked while down: the
// server did not answer its last liveness check.
func (s *Server) netSlowServer(ctx context.Context, in *Install, down bool) netSlowResult {
	var r netSlowResult
	ip, ok := netPinIP(in)
	if !ok {
		nc := netCheck{Detail: netNotOurs}
		r.address, r.https, r.ports = nc, nc, nc
		return r
	}
	r.ports = netInTime(ctx, s.netPorts(ctx, ip))
	r.address = netInTime(ctx, s.netAddress(ctx, in, ip))
	if down {
		r.https = netCheck{Detail: netNotAnswering}
	} else {
		r.https = netInTime(ctx, s.netHTTPS(ctx, in, ip))
	}
	return r
}

// netTrafficTick reads the traffic of the servers, one at a time and paced
// (netTrafficPace), in order of install row id starting after the one the
// last run read last, and records each as it is read. It stops after
// trafficRunFor, leaving the rest to the next run, and while the token's
// budget is under trafficReserve, leaving the servers' last traffic as it
// was. While an earlier run still runs, it does nothing.
func (s *Server) netTrafficTick(ctx context.Context) {
	if !s.netw.trafficRunning.CompareAndSwap(false, true) {
		return
	}
	defer s.netw.trafficRunning.Store(false)
	start := s.now()
	s.netw.mu.Lock()
	s.netw.lastTraffic = start
	after := s.netw.trafficAfter
	s.netw.mu.Unlock()
	installs, err := s.store.AllInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "network watch: the installs could not be read", "err", err)
		return
	}
	installs = s.withoutParked(ctx, installs)
	for _, i := range netRoundRobin(installs, after) {
		in := &installs[i].Install
		if ctx.Err() != nil || !s.now().Before(start.Add(trafficRunFor)) {
			return
		}
		t, read := s.netTraffic(ctx, in)
		if !read {
			return
		}
		s.netw.mu.Lock()
		if s.netw.byID == nil {
			s.netw.byID = map[string]*netStatus{}
		}
		st := s.netw.byID[in.ID]
		if st == nil {
			st = &netStatus{}
			s.netw.byID[in.ID] = st
		}
		st.Traffic = t
		s.netw.trafficAfter = in.ID
		s.netw.mu.Unlock()
	}
}

// netRoundRobin is the indexes of installs in order of install row id,
// starting with the first id after after and going round.
func netRoundRobin(installs []adminInstall, after string) []int {
	order := make([]int, len(installs))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return strings.Compare(installs[a].ID, installs[b].ID) })
	first := 0
	for first < len(order) && installs[order[first]].ID <= after {
		first++
	}
	return append(order[first:], order[:first]...)
}

// netTrafficPace waits until the next traffic call may start, then marks
// the one after it trafficCallGap later. Only the traffic loop calls it,
// one call at a time.
func (s *Server) netTrafficPace(ctx context.Context) error {
	s.netw.mu.Lock()
	at := s.netw.trafficAt
	s.netw.mu.Unlock()
	if wait := at.Sub(s.now()); wait > 0 {
		if err := s.netWait(ctx, wait); err != nil {
			return err
		}
	}
	s.netw.mu.Lock()
	s.netw.trafficAt = s.now().Add(trafficCallGap)
	s.netw.mu.Unlock()
	return nil
}

// netWait waits d, or until ctx ends: the test seam, or a timer.
func (s *Server) netWait(ctx context.Context, d time.Duration) error {
	if s.netSleep != nil {
		return s.netSleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// netReserveLow reports whether the DigitalOcean token's hourly budget, as
// its last answer gave it, is under trafficReserve at now: until the
// ratelimit-reset time that answer gave, or for trafficRateLimitWait after
// it when it gave none that is usable. It logs once at Warn per episode
// of a low budget: the episode ends only when an answer shows the budget
// at or above trafficReserve, not when a reset time passes, so a budget
// that hovers near the reserve does not log on every run.
func (s *Server) netReserveLow(ctx context.Context, now time.Time) bool {
	low, recovered := false, false
	var until time.Time
	if r, ok := s.provision.DO.(doRateLimitReader); ok {
		if rl, ok := r.RateLimit(); ok && rl.Remaining < trafficReserve {
			until = rl.Reset
			if !until.After(rl.Seen) || until.Sub(rl.Seen) > time.Hour {
				until = rl.Seen.Add(trafficRateLimitWait)
			}
			low = now.Before(until)
		} else if ok {
			recovered = true
		}
	}
	s.netw.mu.Lock()
	was := s.netw.reserveLow
	switch {
	case low:
		s.netw.reserveLow = true
	case recovered:
		s.netw.reserveLow = false
	}
	s.netw.mu.Unlock()
	if low && !was {
		s.log.WarnContext(ctx, "network watch: the DigitalOcean key's hourly rate limit is running low; traffic reads wait until it resets", "until", until)
	}
	return low
}

// netInTime is c, or "not checked" when c failed after the server's
// deadline had run out: the failure may be the deadline's, not the
// server's.
func netInTime(ctx context.Context, c netCheck) netCheck {
	if !c.OK && ctx.Err() != nil {
		return netCheck{Detail: netOutOfTime}
	}
	return c
}

// netTraffic reads the ordered server's public traffic in and out from
// DigitalOcean: two calls, as the API takes one direction per call, each
// paced by netTrafficPace. While the key is known to lack monitoring scope
// it asks nothing for trafficNoAccessRetry, and after a 429 it asks
// nothing, for any server, until the rate limit resets. read is false when
// it did not read and the server's last traffic stands: the token's budget
// is under trafficReserve, or the console is stopping.
func (s *Server) netTraffic(ctx context.Context, in *Install) (t netTraffic, read bool) {
	droplet, err := s.store.OrderDropletByInstall(in.ID)
	if errors.Is(err, ErrNotFound) {
		return netTraffic{Note: netNotOurs}, true
	}
	if err != nil {
		s.log.ErrorContext(ctx, "network watch: the server's order could not be read", "install_id", in.InstallID, "err", err)
		return netTraffic{Note: trafficNoAnswer}, true
	}
	if s.provision == nil || s.provision.DO == nil {
		return netTraffic{Note: trafficOff}, true
	}
	now := s.now()
	s.netw.mu.Lock()
	refused := !s.netw.noAccess.IsZero() && now.Sub(s.netw.noAccess) < trafficNoAccessRetry
	limited := now.Before(s.netw.rateLimited)
	s.netw.mu.Unlock()
	if refused {
		return netTraffic{Note: trafficNoAccess}, true
	}
	if limited {
		return netTraffic{Note: trafficRateLimited}, true
	}
	if s.netReserveLow(ctx, now) {
		return netTraffic{}, false
	}
	t = netTraffic{Checked: now}
	for _, d := range []struct {
		dir string
		out *float64
	}{{"inbound", &t.InMbps}, {"outbound", &t.OutMbps}} {
		if s.netTrafficPace(ctx) != nil {
			return netTraffic{}, false
		}
		// The window ends when the call is made, after any wait.
		now := s.now()
		bctx, cancel := context.WithTimeout(ctx, s.netCheckLimit())
		v, err := s.provision.DO.DropletBandwidth(bctx, droplet, d.dir, now.Add(-trafficWindow), now)
		cancel()
		if err != nil {
			if diskAccessOf(err) == diskAccessNo {
				s.netw.mu.Lock()
				s.netw.noAccess = now
				s.netw.mu.Unlock()
				return netTraffic{Note: trafficNoAccess}, true
			}
			var de *doError
			if errors.As(err, &de) && de.status == http.StatusTooManyRequests {
				s.netRateLimited(ctx, now, de.reset)
				return netTraffic{Note: trafficRateLimited}, true
			}
			return netTraffic{Note: trafficNoAnswer}, true
		}
		*d.out = v
	}
	s.netw.mu.Lock()
	s.netw.noAccess = time.Time{}
	s.netw.mu.Unlock()
	return t, true
}

// netRateLimited stops traffic reads for every server until reset, the
// time DigitalOcean's ratelimit-reset gave, or for trafficRateLimitWait
// when it gave none that is usable (or one more than an hour away). It
// logs once at Warn when the wait starts: the same token orders servers,
// so the operators should know it ran short.
func (s *Server) netRateLimited(ctx context.Context, now, reset time.Time) {
	until := reset
	if !until.After(now) || until.Sub(now) > time.Hour {
		until = now.Add(trafficRateLimitWait)
	}
	s.netw.mu.Lock()
	was := now.Before(s.netw.rateLimited)
	if until.After(s.netw.rateLimited) {
		s.netw.rateLimited = until
	}
	s.netw.mu.Unlock()
	if !was {
		s.log.WarnContext(ctx, "network watch: DigitalOcean's rate limit was reached; traffic reads wait until it resets", "until", until)
	}
}

// netHost is the host name of the install's gateway URL.
func netHost(in *Install) string {
	u, err := url.Parse(in.URL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// netPort is the port of the install's gateway URL: 443 unless the URL
// names another.
func netPort(in *Install) string {
	if u, err := url.Parse(in.URL); err == nil && u.Port() != "" {
		return u.Port()
	}
	return "443"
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

// netAllAre reports whether the addresses of ip's family in addrs are
// all ip, and there is at least one. Ordered servers have no IPv6, so an
// AAAA record (once IPv6 is turned on somewhere) is not a mismatch.
func netAllAre(addrs []netip.Addr, ip netip.Addr) bool {
	n := 0
	for _, a := range addrs {
		a = a.Unmap()
		if a.Is4() != ip.Is4() {
			continue
		}
		if a != ip {
			return false
		}
		n++
	}
	return n > 0
}

// netHTTPS checks the certificate the server answers with on ip:443 for
// the gateway's name: valid for it, with more than certMinLeft left.
func (s *Server) netHTTPS(ctx context.Context, in *Install, ip netip.Addr) netCheck {
	c := netCheck{Checked: s.now()}
	host := netHost(in)
	tctx, cancel := context.WithTimeout(ctx, s.netCheckLimit())
	cert, err := s.netCert(tctx, ip.String(), host, netPort(in))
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

// netCert is the certificate ip:port answers with for host, verified for
// host: the test seam, or a real TLS handshake through the watch's checked
// dialer. It trusts what the gateway client trusts: the system's roots, or
// those of an injected client (Config.GatewayHTTP).
func (s *Server) netCert(ctx context.Context, ip, host, port string) (*x509.Certificate, error) {
	if s.netTLS != nil {
		return s.netTLS(ctx, ip, host)
	}
	if host == "" {
		return nil, errors.New("no host name to check the certificate for")
	}
	conn, err := s.netDialer()(ctx, "tcp", net.JoinHostPort(ip, port))
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if t, ok := s.gatewayHTTP.Transport.(*http.Transport); ok && t.TLSClientConfig != nil {
		cfg.RootCAs = t.TLSClientConfig.RootCAs
	}
	tc := tls.Client(conn, cfg)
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
// The ports are tried at once, each for at most netPortTimeout; a port that
// does not answer in time counts as closed.
func (s *Server) netPorts(ctx context.Context, ip netip.Addr) netCheck {
	open := make([]bool, len(netClosedPorts))
	var wg sync.WaitGroup
	for i, p := range netClosedPorts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			open[i] = s.netPortOpen(ctx, ip, fmt.Sprint(p.port), min(netPortTimeout, s.netCheckLimit()))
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
// server with a pinned IP, TCP on that IP at the gateway's port (443)
// accepts a connection.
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
		if !s.netPortOpen(ctx, ip, netPort(in), limit) {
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
// timeout. The connection is closed at once.
func (s *Server) netPortOpen(ctx context.Context, ip netip.Addr, port string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := s.netDialer()(ctx, "tcp", net.JoinHostPort(ip.String(), port))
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
