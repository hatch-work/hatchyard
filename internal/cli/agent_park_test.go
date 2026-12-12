package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/setuprecord"
)

const testParkReportURL = "https://console.example.com/api/servers/park-report"

// parkDisk is the fake data disk of the latest parkAgent.
var parkDisk *fakeDisk

// parkStartFails has the start after a failed park fail too.
var parkStartFails bool

// parkQueue is the gateway as the agent sees it while parking: it stops
// answering once k3s is stopped.
type parkQueue struct {
	mu      sync.Mutex
	finals  []queueUpdate
	answers func() bool
}

func (q *parkQueue) InstallID(context.Context) (string, error) { return testInstallID, nil }

func (q *parkQueue) NextInstall(context.Context, time.Duration) (gateway.InstallRequest, bool, error) {
	return gateway.InstallRequest{}, false, nil
}

func (q *parkQueue) ReportInstall(_ context.Context, id string, u gateway.InstallUpdate) (gateway.InstallRequest, error) {
	if q.answers != nil && !q.answers() {
		return gateway.InstallRequest{}, errors.New("connection refused")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if u.State != "running" {
		q.finals = append(q.finals, queueUpdate{id: id, InstallUpdate: u})
	}
	return gateway.InstallRequest{ID: id, State: u.State}, nil
}

// sentReport is one POST to the report address.
type sentReport struct {
	url, sig string
	body     []byte
	rep      gateway.ParkReport
}

// parkPoster records the reports; status answers each try.
type parkPoster struct {
	sent   []sentReport
	status func(try int) (int, error)
}

func (p *parkPoster) post(_ context.Context, url string, body []byte, sig string) (int, error) {
	var rep gateway.ParkReport
	if err := json.Unmarshal(body, &rep); err != nil {
		return 0, err
	}
	p.sent = append(p.sent, sentReport{url: url, sig: sig, body: append([]byte(nil), body...), rep: rep})
	if p.status != nil {
		return p.status(len(p.sent))
	}
	return 204, nil
}

// parkAgent is an agent on an old server with a data disk, its gateway
// answering while k3s runs, and its report address recorded.
func parkAgent(t *testing.T) (*keepDisk, *agent, *parkQueue, *parkPoster, string) {
	t.Helper()
	k, _, disk := installKeepDisk(t)
	parkDisk = disk
	dir := oldServer(t, k)
	q := &parkQueue{answers: func() bool { return k.k3sUp }}
	p := &parkPoster{}
	saved := agentParkDeps
	t.Cleanup(func() { agentParkDeps = saved })
	agentParkDeps.post = p.post
	agentParkDeps.patience = time.Minute
	agentParkDeps.underSystemd = func() bool { return true }
	// The transient unit runs hatchyard agent park-run; here, in this
	// process.
	agentParkDeps.parkOutside = func(ctx context.Context, dir, id string, out io.Writer) error {
		k.call("park-run")
		if code := runAgent([]string{"park-run", "--config-dir", dir, "--request", id}, IO{Stdout: out, Stderr: out}); code != 0 {
			return fmt.Errorf("exit status %d", code)
		}
		return nil
	}
	parkDeps.startAgain = func(ctx context.Context, dir string, log func(string)) error {
		k.call("startAgain")
		if parkStartFails {
			return errors.New("k3s did not start")
		}
		k.k3sUp = true
		return nil
	}
	parkStartFails = false
	agentDeps.ticker = func(time.Duration) (<-chan time.Time, func()) { return make(chan time.Time), func() {} }
	agentDeps.sleep = func(context.Context, time.Duration) {}
	a := &agent{dir: dir, key: fakeOperatorKey, installID: testInstallID, q: q, mu: new(sync.Mutex), out: new(bytes.Buffer), errOut: new(bytes.Buffer)}
	return k, a, q, p, dir
}

func parkRequest() gateway.InstallRequest {
	return gateway.InstallRequest{ID: "park-1", InstallID: testInstallID, Kind: "park", Action: "run", Bundle: gateway.ParkBundle,
		ReportURL: testParkReportURL, Set: map[string]string{gateway.ParkReportURLKey: testParkReportURL}, State: "running"}
}

// onlyReport is the one report sent, checked for its signature, address
// and request.
func onlyReport(t *testing.T, p *parkPoster) gateway.ParkReport {
	t.Helper()
	if len(p.sent) != 1 {
		t.Fatalf("%d reports sent, want 1", len(p.sent))
	}
	s := p.sent[0]
	if s.url != testParkReportURL || !gateway.VerifyParkReport(fakeOperatorKey, s.body, s.sig) {
		t.Fatalf("report to %s, signature %q does not verify", s.url, s.sig)
	}
	if s.rep.InstallID != testInstallID || s.rep.InstallRequest != "park-1" || s.rep.At.IsZero() {
		t.Fatalf("report %+v", s.rep)
	}
	if strings.Contains(string(s.body), fakeOperatorKey) {
		t.Fatal("the report holds the operator key")
	}
	return s.rep
}

func doneState(t *testing.T, dir, id string) string {
	t.Helper()
	done, err := loadAgentDone(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range done {
		if e.ID == id {
			return e.State
		}
	}
	return ""
}

// The agent parks as park does, without stopping its own service, and
// sends a signed report with safe_to_delete only once its own run has
// unmounted the disk. The gateway is gone by then, so nothing more is
// reported to it, and the agent stops its own service.
func TestAgentParksAndReportsSafeToDelete(t *testing.T) {
	k, a, q, p, dir := parkAgent(t)
	key := saveKey(t, dir)
	a.handle(context.Background(), parkRequest())
	// The park runs outside the agent's sandbox (hatchyard agent
	// park-run), and never stops the agent's own service.
	if got := strings.Join(k.calls, ","); got != "park-run,stopApps,unmount" {
		t.Fatalf("calls %s", got)
	}
	if r, ok := readParkResult(dir, "park-1"); !ok || !r.Parked {
		t.Fatalf("result %+v %t", r, ok)
	}
	rep := onlyReport(t, p)
	if rep.State != gateway.ParkStateParked || !rep.SafeToDelete || !strings.Contains(rep.Message, "safe to delete") {
		t.Fatalf("report %+v", rep)
	}
	if len(q.finals) != 0 {
		t.Fatalf("reported to the gateway: %+v", q.finals)
	}
	if !a.parked {
		t.Fatal("the agent does not know it parked the server")
	}
	if _, ok := readParked(dir); !ok {
		t.Fatal("no parked note")
	}
	// The request is in the record as done, so a server brought back from
	// this disk never runs it again.
	o, err := setuprecord.Open(k.record(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range o.Config {
		if e.Name == agentDoneFile && strings.Contains(string(e.Data), `"park-1"`) && strings.Contains(string(e.Data), `"done"`) {
			found = true
		}
	}
	if !found {
		t.Fatal("the record does not hold the park request as done")
	}
	h, err := setuprecord.ReadHeader(k.record())
	if err != nil || !h.Parked {
		t.Fatalf("header %+v %v", h, err)
	}
	// It stops its own service, without waiting for itself.
	k.calls = nil
	a.afterLoop(context.Background())
	if got := strings.Join(k.calls, ","); got != "systemctl stop --no-block "+agentUnitName {
		t.Fatalf("after: %s", got)
	}
}

// Handed out again once the server is back (its gateway's lease ran
// out), the request is acknowledged and not run again.
func TestAgentDoesNotParkTwice(t *testing.T) {
	k, a, q, p, dir := parkAgent(t)
	saveKey(t, dir)
	a.handle(context.Background(), parkRequest())
	// Brought back: k3s runs, the disk is mounted.
	k.k3sUp, k.calls, p.sent, a.parked = true, nil, nil, false
	k.diskState.Mounted, k.diskState.Marker = true, true
	a.handle(context.Background(), parkRequest())
	if len(k.calls) != 0 || len(p.sent) != 0 || a.parked {
		t.Fatalf("ran again: %v %d", k.calls, len(p.sent))
	}
	if len(q.finals) != 1 || q.finals[0].State != "done" || !strings.Contains(q.finals[0].Message, "already handled") {
		t.Fatalf("finals %+v", q.finals)
	}
}

// Every way park ends without unmounting the disk itself is reported
// failed and never safe, to the report address and, while it answers, to
// the gateway; the request is never run again.
func TestAgentParkFailuresAreNeverSafe(t *testing.T) {
	for name, c := range map[string]struct {
		setup   func(t *testing.T, k *keepDisk, dir string)
		want    string
		calls   string
		gateway bool // the gateway still answers at the end
	}{
		"no data disk": {func(t *testing.T, k *keepDisk, dir string) {
			if err := updateInstall(dir, func(in *config.Install) { in.DataDisk = nil }); err != nil {
				t.Fatal(err)
			}
		}, "keeps its apps' data on the root disk", "", true},
		"etcd":          {func(t *testing.T, k *keepDisk, dir string) { parkDeps.etcd = func(string) bool { return true } }, "etcd", "", true},
		"many machines": {func(t *testing.T, k *keepDisk, dir string) { k.nodes = 2 }, "one machine", "park-run", true},
		"no recovery key": {func(t *testing.T, k *keepDisk, dir string) {
			if err := os.Remove(filepath.Join(dir, recoveryKeyFile)); err != nil {
				t.Fatal(err)
			}
		}, "no recovery key", "", true},
		"disk not ready": {func(t *testing.T, k *keepDisk, dir string) {
			k.diskState.Marker = false
			parkDisk.state = k.diskState
		}, "Nothing was changed", "", true},
		"apps do not stop": {func(t *testing.T, k *keepDisk, dir string) {
			parkDeps.stopApps = func(context.Context, string, func(string)) error {
				k.call("stopApps")
				k.k3sUp = false
				return errors.New("draining the node timed out")
			}
		}, "draining the node timed out", "park-run,stopApps,startAgain", true},
		"disk stays mounted": {func(t *testing.T, k *keepDisk, dir string) {
			parkDeps.unmount = func(context.Context, func(string)) error { k.call("unmount"); return errors.New("the disk is busy") }
		}, "do not delete the server yet", "park-run,stopApps,unmount,startAgain", true},
		"cannot start again": {func(t *testing.T, k *keepDisk, dir string) {
			parkDeps.unmount = func(context.Context, func(string)) error { k.call("unmount"); return errors.New("the disk is busy") }
			parkStartFails = true
		}, "Someone with a shell on the server must run: sudo hatchyard up --data-disk auto", "park-run,stopApps,unmount,startAgain", false},
		"the run says nothing": {func(t *testing.T, k *keepDisk, dir string) {
			agentParkDeps.parkOutside = func(context.Context, string, string, io.Writer) error {
				k.call("park-run")
				return errors.New("systemd-run: exit status 1")
			}
		}, "ended without saying how it went", "park-run", true},
	} {
		t.Run(name, func(t *testing.T) {
			k, a, q, p, dir := parkAgent(t)
			saveKey(t, dir)
			c.setup(t, k, dir)
			a.handle(context.Background(), parkRequest())
			if got := strings.Join(k.calls, ","); got != c.calls {
				t.Fatalf("calls %q, want %q", got, c.calls)
			}
			rep := onlyReport(t, p)
			if rep.State != gateway.ParkStateFailed || rep.SafeToDelete || !strings.Contains(rep.Message, c.want) {
				t.Fatalf("report %+v", rep)
			}
			if rep.ServerStopped != (name == "cannot start again") {
				t.Fatalf("server_stopped %t", rep.ServerStopped)
			}
			if strings.HasSuffix(c.calls, "startAgain") && !parkStartFails && !strings.Contains(rep.Message, "The server was started again") {
				t.Fatalf("report %+v", rep)
			}
			if c.gateway && (len(q.finals) != 1 || q.finals[0].State != "failed" || !strings.Contains(q.finals[0].Message, c.want)) {
				t.Fatalf("gateway finals %+v", q.finals)
			}
			if a.parked {
				t.Fatal("the agent thinks it parked the server")
			}
			if st := doneState(t, dir, "park-1"); st != "failed" {
				t.Fatalf("done state %q", st)
			}
			if _, err := loadRecoveryKey(dir); name == "no recovery key" && err == nil {
				t.Fatal("a recovery key was made, and shown in the request's message")
			}
		})
	}
}

// A report the report address does not take is tried again until the
// patience runs out; a refusal (4xx) ends it at once. Either way nothing
// else says safe.
func TestAgentParkReportRetries(t *testing.T) {
	k, a, _, p, dir := parkAgent(t)
	saveKey(t, dir)
	p.status = func(try int) (int, error) {
		if try < 3 {
			return 0, errors.New("connection reset")
		}
		if try < 5 {
			return 503, nil
		}
		return 200, nil
	}
	a.handle(context.Background(), parkRequest())
	if len(p.sent) != 5 || !p.sent[4].rep.SafeToDelete {
		t.Fatalf("sent %d", len(p.sent))
	}
	for _, s := range p.sent {
		if !bytes.Equal(s.body, p.sent[0].body) {
			t.Fatal("a retry sent another body")
		}
	}
	_ = k

	_, a, _, p, dir = parkAgent(t)
	saveKey(t, dir)
	p.status = func(int) (int, error) { return 401, nil }
	a.handle(context.Background(), parkRequest())
	if len(p.sent) != 1 {
		t.Fatalf("a refused report was sent %d times", len(p.sent))
	}

	_, a, _, p, dir = parkAgent(t)
	saveKey(t, dir)
	p.status = func(int) (int, error) { return 0, errors.New("no route to host") }
	agentParkDeps.patience = 10 * time.Second
	a.handle(context.Background(), parkRequest())
	if len(p.sent) < 2 || len(p.sent) > 10 {
		t.Fatalf("a lost report was sent %d times", len(p.sent))
	}
}

// A request whose report address is not one the gateway takes is refused
// before anything runs; nothing is sent there.
func TestAgentParkChecksTheReportAddress(t *testing.T) {
	k, a, q, p, dir := parkAgent(t)
	saveKey(t, dir)
	for _, u := range []string{"http://console.example.com/r", "https://192.0.2.1/r", "https://169.254.169.254/latest", ""} {
		req := parkRequest()
		req.ID = "park-" + u
		req.ReportURL, req.Set = u, map[string]string{gateway.ParkReportURLKey: u}
		a.handle(context.Background(), req)
	}
	if len(k.calls) != 0 || len(p.sent) != 0 || len(q.finals) != 4 {
		t.Fatalf("calls %v, sent %d, finals %d", k.calls, len(p.sent), len(q.finals))
	}
	for _, f := range q.finals {
		if f.State != "failed" || !strings.Contains(f.Message, "nothing was run") {
			t.Fatalf("final %+v", f)
		}
	}
}

// An agent run by hand shares the server's mounts and parks in its own
// process. A result left by an earlier park never counts for this one.
func TestAgentParksInItsOwnProcessWhenRunByHand(t *testing.T) {
	k, a, _, p, dir := parkAgent(t)
	saveKey(t, dir)
	agentParkDeps.underSystemd = func() bool { return false }
	if err := writeParkResult(dir, parkResult{Request: "park-0", Parked: true}); err != nil {
		t.Fatal(err)
	}
	a.handle(context.Background(), parkRequest())
	if got := strings.Join(k.calls, ","); got != "stopApps,unmount" {
		t.Fatalf("calls %s", got)
	}
	if rep := onlyReport(t, p); !rep.SafeToDelete {
		t.Fatalf("report %+v", rep)
	}
	k.calls = nil
	a.afterLoop(context.Background())
	if len(k.calls) != 0 {
		t.Fatalf("by hand, the agent stopped a service: %v", k.calls)
	}

	// A result for another request is not this run's word.
	_, a, _, p, dir = parkAgent(t)
	saveKey(t, dir)
	agentParkDeps.parkOutside = func(_ context.Context, dir, _ string, _ io.Writer) error {
		return writeParkResult(dir, parkResult{Request: "park-0", Parked: true})
	}
	a.handle(context.Background(), parkRequest())
	if rep := onlyReport(t, p); rep.SafeToDelete || a.parked {
		t.Fatalf("report %+v", rep)
	}
}

// A redirect is not followed and ends the report like a refusal.
func TestAgentParkReportRedirectIsARefusal(t *testing.T) {
	_, a, _, p, dir := parkAgent(t)
	saveKey(t, dir)
	p.status = func(int) (int, error) { return 302, nil }
	a.handle(context.Background(), parkRequest())
	if len(p.sent) != 1 {
		t.Fatalf("sent %d times", len(p.sent))
	}
}

// The report goes to public addresses only: the agent sends from the
// server's own network.
func TestParkReportGoesToPublicAddressesOnly(t *testing.T) {
	for _, s := range []string{"127.0.0.1", "10.42.0.5", "192.168.1.1", "172.16.0.1", "169.254.169.254", "100.64.0.1", "0.0.0.0", "::1", "fe80::1", "fd00:ec2::254", "224.0.0.1"} {
		if publicIP(net.ParseIP(s)) {
			t.Errorf("%s counts as public", s)
		}
		if err := publicOnly("tcp", net.JoinHostPort(s, "443"), nil); err == nil {
			t.Errorf("%s was not refused", s)
		}
	}
	for _, s := range []string{"192.0.2.10", "198.51.100.7", "203.0.113.9", "2001:db8::1"} {
		if !publicIP(net.ParseIP(s)) {
			t.Errorf("%s does not count as public", s)
		}
	}
}
