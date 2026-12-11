package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/obs"
)

const testInstallID = "inst-0123"

// fakeQueue is a gateway's install queue over httptest.
type fakeQueue struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	pending    []gateway.InstallRequest
	updates    []queueUpdate
	finals     int
	wantFinals int
	cancel     context.CancelFunc
	// dropNext is how many next calls are cut off as network errors.
	dropNext  int
	nextCalls int
	// stopAfterNext cancels the agent after this many next calls (0: never).
	stopAfterNext int
	// conflictFinal answers a final report with 409.
	conflictFinal bool
	// downReports answers this many reports with 503, as a gateway does
	// while it restarts; downSeen counts them.
	downReports, downSeen int
	idCalls               int
	// heartbeat is told about every running report.
	heartbeat chan gateway.InstallUpdate
	authOK    bool
}

type queueUpdate struct {
	id string
	gateway.InstallUpdate
	// traceparent and requestID are the headers the report came with.
	traceparent string
	requestID   string
}

func newFakeQueue(t *testing.T) *fakeQueue {
	q := &fakeQueue{t: t, authOK: true}
	q.srv = httptest.NewServer(http.HandlerFunc(q.serve))
	t.Cleanup(q.srv.Close)
	return q
}

func (q *fakeQueue) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+fakeOperatorKey {
		q.mu.Lock()
		q.authOK = false
		q.mu.Unlock()
		http.Error(w, `{"error":"bad key"}`, http.StatusUnauthorized)
		return
	}
	switch {
	case r.Method == "GET" && r.URL.Path == "/api/install":
		q.mu.Lock()
		q.idCalls++
		q.mu.Unlock()
		json.NewEncoder(w).Encode(map[string]string{"id": testInstallID})
	case r.Method == "GET" && r.URL.Path == "/api/installs/next":
		if r.URL.Query().Get("wait") != "50s" {
			q.t.Errorf("next asked to wait %q, want 50s", r.URL.Query().Get("wait"))
		}
		q.mu.Lock()
		q.nextCalls++
		if q.stopAfterNext > 0 && q.nextCalls >= q.stopAfterNext && q.cancel != nil {
			q.cancel()
		}
		if q.dropNext > 0 {
			q.dropNext--
			q.mu.Unlock()
			panic(http.ErrAbortHandler)
		}
		if len(q.pending) == 0 {
			q.mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		req := q.pending[0]
		q.pending = q.pending[1:]
		q.mu.Unlock()
		req.State = "running"
		json.NewEncoder(w).Encode(req)
	case r.Method == "PATCH" && strings.HasPrefix(r.URL.Path, "/api/installs/"):
		var u gateway.InstallUpdate
		if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
			q.t.Errorf("bad PATCH body: %v", err)
		}
		id := strings.TrimPrefix(r.URL.Path, "/api/installs/")
		q.mu.Lock()
		if q.downReports > 0 {
			q.downReports--
			q.downSeen++
			q.mu.Unlock()
			http.Error(w, `{"error":"the gateway is starting"}`, http.StatusServiceUnavailable)
			return
		}
		q.updates = append(q.updates, queueUpdate{id, u, r.Header.Get("traceparent"), r.Header.Get("X-Request-ID")})
		hb := q.heartbeat
		final := u.State == "done" || u.State == "failed"
		conflict := final && q.conflictFinal
		if final {
			q.finals++
			if q.finals >= q.wantFinals && q.cancel != nil {
				q.cancel()
			}
		}
		q.mu.Unlock()
		if u.State == "running" && hb != nil {
			hb <- u
		}
		if conflict {
			http.Error(w, `{"error":"request is already finished"}`, http.StatusConflict)
			return
		}
		json.NewEncoder(w).Encode(gateway.InstallRequest{ID: id, State: u.State})
	default:
		http.NotFound(w, r)
	}
}

func (q *fakeQueue) finalUpdates() []queueUpdate {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []queueUpdate
	for _, u := range q.updates {
		if u.State != "running" {
			out = append(out, u)
		}
	}
	return out
}

func agentRequest(id, action, bundle string) gateway.InstallRequest {
	return gateway.InstallRequest{ID: id, InstallID: testInstallID, Nonce: "n-" + id, Action: action, Bundle: bundle,
		Set: map[string]string{}, CreatedAt: time.Now()}
}

// agentHarness wires the agent to the fake queue, fake install ops, a
// ticker the test drives and a sleep that only records.
type agentHarness struct {
	q      *fakeQueue
	f      *fakeInstall
	dir    string
	ticks  chan time.Time
	mu     sync.Mutex
	sleeps []time.Duration
	ctx    context.Context
}

func newAgentHarness(t *testing.T, installed map[string]config.Installed) *agentHarness {
	t.Helper()
	h := &agentHarness{q: newFakeQueue(t), f: installFakes(t), dir: t.TempDir(), ticks: make(chan time.Time)}
	writeInstall(t, h.dir, installed)
	in, err := config.LoadInstall(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	in.Gateway.InstallID = testInstallID
	if err := config.SaveInstall(h.dir, in); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	h.ctx = ctx
	h.q.cancel = cancel
	saved := agentDeps
	t.Cleanup(func() { agentDeps = saved })
	savedSweep := sweepRetained
	t.Cleanup(func() { sweepRetained = savedSweep })
	sweepRetained = func(ctx context.Context, cfg *config.Install) ([]string, error) { return nil, nil }
	agentDeps.newQueue = func(url, key string) installQueue {
		if url != "https://yard.example.com" {
			t.Errorf("agent talks to %q", url)
		}
		return client.New(h.q.srv.URL, key)
	}
	agentDeps.signalContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	agentDeps.ticker = func(d time.Duration) (<-chan time.Time, func()) {
		if d != 60*time.Second {
			t.Errorf("heartbeat every %v, want 60s", d)
		}
		return h.ticks, func() {}
	}
	agentDeps.sleep = func(ctx context.Context, d time.Duration) {
		h.mu.Lock()
		h.sleeps = append(h.sleeps, d)
		h.mu.Unlock()
	}
	return h
}

func (h *agentHarness) run(t *testing.T) (int, string, string) {
	t.Helper()
	code, out, errOut := run(t, "agent", "--config-dir", h.dir)
	if h.ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("the agent did not finish in time; stdout %q stderr %q", out, errOut)
	}
	return code, out, errOut
}

func TestAgentRunsAddAndReportsDone(t *testing.T) {
	h := newAgentHarness(t, nil)
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "add", "gitea")}
	h.q.wantFinals = 1
	code, out, errOut := h.run(t)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if strings.Join(h.f.ops.calls, ",") != "add gitea" {
		t.Fatalf("installer calls %v", h.f.ops.calls)
	}
	finals := h.q.finalUpdates()
	if len(finals) != 1 || finals[0].id != "r1" || finals[0].State != "done" {
		t.Fatalf("final reports %+v", finals)
	}
	if !strings.Contains(finals[0].Message, "gitea is ready at https://gitea.example.com") {
		t.Fatalf("done message %q", finals[0].Message)
	}
	if got := loadBundles(t, h.dir)["gitea"]; got.Revision == 0 {
		t.Fatal("gitea was not recorded")
	}
	b, err := os.ReadFile(filepath.Join(h.dir, "agent-done.json"))
	if err != nil || !strings.Contains(string(b), `"r1"`) {
		t.Fatalf("agent-done.json %q, %v", b, err)
	}
	if fi, err := os.Stat(filepath.Join(h.dir, "agent-done.json")); err == nil && isUnixPerm() && fi.Mode().Perm() != 0o600 {
		t.Fatalf("agent-done.json mode %v", fi.Mode().Perm())
	}
	assertNoKey(t, out, errOut)
}

func TestAgentFetchesAndSavesInstallID(t *testing.T) {
	h := newAgentHarness(t, nil)
	in, _ := config.LoadInstall(h.dir)
	in.Gateway.InstallID = ""
	if err := config.SaveInstall(h.dir, in); err != nil {
		t.Fatal(err)
	}
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "add", "gitea")}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	in, _ = config.LoadInstall(h.dir)
	if in.Gateway.InstallID != testInstallID || h.q.idCalls != 1 {
		t.Fatalf("install id %q after %d calls", in.Gateway.InstallID, h.q.idCalls)
	}
	if f := h.q.finalUpdates(); len(f) != 1 || f[0].State != "done" {
		t.Fatalf("finals %+v", f)
	}
}

// blockingOps is fakeOps whose Add waits for the test.
type blockingOps struct {
	*fakeOps
	started chan struct{}
	release chan struct{}
}

func (b *blockingOps) Add(ctx context.Context, name string, t bundles.Target, installed []string) error {
	b.fakeOps.in.Log("[2/7]", "install "+name+" with Helm")
	close(b.started)
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.fakeOps.Add(ctx, name, t, installed)
}

func TestAgentHeartbeatsDuringLongRun(t *testing.T) {
	h := newAgentHarness(t, nil)
	ops := &blockingOps{fakeOps: h.f.ops, started: make(chan struct{}), release: make(chan struct{})}
	installDeps.newInstaller = func(in *bundles.Installer) bundleOps {
		h.f.ops.in = in
		return ops
	}
	hb := make(chan gateway.InstallUpdate, 4)
	h.q.heartbeat = hb
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "add", "gitea")}
	h.q.wantFinals = 1
	done := make(chan struct{})
	var code int
	go func() {
		code, _, _ = run(t, "agent", "--config-dir", h.dir)
		close(done)
	}()
	select {
	case <-ops.started:
	case <-h.ctx.Done():
		t.Fatal("the add never started")
	}
	for i := 0; i < 2; i++ {
		h.ticks <- time.Now()
		select {
		case u := <-hb:
			if u.Progress != "[2/7] install gitea with Helm" {
				t.Fatalf("heartbeat progress %q", u.Progress)
			}
		case <-h.ctx.Done():
			t.Fatal("no heartbeat")
		}
	}
	close(ops.release)
	<-done
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if f := h.q.finalUpdates(); len(f) != 1 || f[0].State != "done" {
		t.Fatalf("finals %+v", f)
	}
}

func TestAgentStopsWithoutReportingWhenCancelled(t *testing.T) {
	h := newAgentHarness(t, nil)
	ops := &blockingOps{fakeOps: h.f.ops, started: make(chan struct{}), release: make(chan struct{})}
	installDeps.newInstaller = func(in *bundles.Installer) bundleOps {
		h.f.ops.in = in
		return ops
	}
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "add", "gitea")}
	done := make(chan struct{})
	var code int
	var errOut string
	go func() {
		code, _, errOut = run(t, "agent", "--config-dir", h.dir)
		close(done)
	}()
	<-ops.started
	h.q.cancel() // SIGTERM
	<-done
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if f := h.q.finalUpdates(); len(f) != 0 {
		t.Fatalf("a cancelled run was reported: %+v", f)
	}
	if fileExists(filepath.Join(h.dir, "agent-done.json")) {
		t.Fatal("a cancelled run was recorded as finished")
	}
	if !strings.Contains(errOut, "left running") {
		t.Fatalf("stderr %q", errOut)
	}
}

func assertRefused(t *testing.T, h *agentHarness, want string) {
	t.Helper()
	code, out, errOut := h.run(t)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if len(h.f.ops.calls) != 0 {
		t.Fatalf("installer ran: %v", h.f.ops.calls)
	}
	f := h.q.finalUpdates()
	if len(f) != 1 || f[0].State != "failed" || !strings.Contains(f[0].Message, want) {
		t.Fatalf("finals %+v, want failed with %q", f, want)
	}
	assertNoKey(t, out, errOut, f[0].Message)
}

func TestAgentRefusesForeignInstallID(t *testing.T) {
	h := newAgentHarness(t, nil)
	r := agentRequest("r1", "add", "gitea")
	r.InstallID = "someone-else"
	h.q.pending = []gateway.InstallRequest{r}
	h.q.wantFinals = 1
	assertRefused(t, h, "another Hatchyard install")
}

func TestAgentRefusesReplayedID(t *testing.T) {
	h := newAgentHarness(t, nil)
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "add", "gitea"), agentRequest("r1", "add", "gitea")}
	h.q.wantFinals = 2
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if strings.Join(h.f.ops.calls, ",") != "add gitea" {
		t.Fatalf("installer calls %v, want one add", h.f.ops.calls)
	}
	f := h.q.finalUpdates()
	if len(f) != 2 || f[1].id != "r1" || f[1].State != "done" || !strings.Contains(f[1].Message, "already handled") {
		t.Fatalf("finals %+v", f)
	}
}

func TestAgentRefusesUnknownBundle(t *testing.T) {
	h := newAgentHarness(t, nil)
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "add", "nope")}
	h.q.wantFinals = 1
	assertRefused(t, h, "update hatchyard on the box")
}

func TestAgentRefusesUnknownAction(t *testing.T) {
	h := newAgentHarness(t, nil)
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "reinstall", "gitea")}
	h.q.wantFinals = 1
	assertRefused(t, h, `"reinstall"`)
}

func TestAgentRefusesUndeclaredSetKey(t *testing.T) {
	h := newAgentHarness(t, nil)
	r := agentRequest("r1", "add", "gitea")
	r.Set = map[string]string{"title": "x"}
	h.q.pending = []gateway.InstallRequest{r}
	h.q.wantFinals = 1
	assertRefused(t, h, "gitea has no setting called title")
}

func TestAgentAcceptsDeclaredSetKey(t *testing.T) {
	h := newAgentHarness(t, nil)
	r := agentRequest("r1", "add", "jenkins")
	r.Set = map[string]string{"skip_orgs": "a,b"}
	h.q.pending = []gateway.InstallRequest{r}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if h.f.ops.target.Set["skip_orgs"] != "a,b" {
		t.Fatalf("target %+v", h.f.ops.target)
	}
	if f := h.q.finalUpdates(); len(f) != 1 || f[0].State != "done" {
		t.Fatalf("finals %+v", f)
	}
}

func TestAgentRefusesBadSetKeyShape(t *testing.T) {
	h := newAgentHarness(t, nil)
	r := agentRequest("r1", "add", "jenkins")
	r.Set = map[string]string{"9bad key": "x"}
	h.q.pending = []gateway.InstallRequest{r}
	h.q.wantFinals = 1
	assertRefused(t, h, "invalid --set key")
}

func TestAgentReportsFailureScrubbed(t *testing.T) {
	h := newAgentHarness(t, nil)
	h.f.ops.addErr = errors.New("step 3 (install gitea with Helm) failed: the chart said ghp_abcdefSECRET123 and " + fakeOperatorKey)
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "add", "gitea")}
	h.q.wantFinals = 1
	code, out, errOut := h.run(t)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	f := h.q.finalUpdates()
	if len(f) != 1 || f[0].State != "failed" || !strings.Contains(f[0].Message, "step 3 (install gitea with Helm) failed") {
		t.Fatalf("finals %+v", f)
	}
	for _, s := range []string{f[0].Message, out, errOut} {
		if strings.Contains(s, "ghp_abcdefSECRET123") || strings.Contains(s, fakeOperatorKey) {
			t.Fatalf("a secret got through: %q", s)
		}
	}
}

func TestAgentLockBusyFailsPlainly(t *testing.T) {
	h := newAgentHarness(t, nil)
	installDeps.newInstaller = func(in *bundles.Installer) bundleOps { return in }
	// A live holder: this test takes the lock and keeps it.
	unlock, err := fileLock(h.dir)(bundles.InstallLock)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "add", "gitea")}
	h.q.wantFinals = 1
	h.run(t)
	f := h.q.finalUpdates()
	if len(f) != 1 || f[0].State != "failed" || f[0].Message != "another hatchyard command is running on the box; try again. The lock file is "+filepath.Join(h.dir, "hatchyard.lock")+". If nothing else is running on the box, delete that file and try again." {
		t.Fatalf("finals %+v", f)
	}
}

func TestAgentRunsRemoveWithPurge(t *testing.T) {
	h := newAgentHarness(t, twoBundles())
	r := agentRequest("r1", "remove", "argocd")
	r.Purge = true
	h.q.pending = []gateway.InstallRequest{r}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if strings.Join(h.f.ops.calls, ",") != "remove argocd" || !h.f.ops.purge {
		t.Fatalf("calls %v purge %v", h.f.ops.calls, h.f.ops.purge)
	}
	if f := h.q.finalUpdates(); len(f) != 1 || f[0].State != "done" || !strings.Contains(f[0].Message, "argocd is removed, with all its data.") {
		t.Fatalf("finals %+v", f)
	}
}

func TestAgentRunsUpgrade(t *testing.T) {
	h := newAgentHarness(t, map[string]config.Installed{"gitea": {Version: "old", Revision: 1, Set: map[string]string{"k": "v"}}})
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "upgrade", "gitea")}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if strings.Join(h.f.ops.calls, ",") != "add gitea" || h.f.ops.target.Set["k"] != "v" {
		t.Fatalf("calls %v target %+v", h.f.ops.calls, h.f.ops.target)
	}
	if f := h.q.finalUpdates(); len(f) != 1 || f[0].State != "done" || !strings.Contains(f[0].Message, "gitea upgraded to") {
		t.Fatalf("finals %+v", f)
	}
}

func TestAgentFinalConflictIsHandledElsewhere(t *testing.T) {
	h := newAgentHarness(t, nil)
	h.q.conflictFinal = true
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "add", "gitea")}
	h.q.wantFinals = 1
	_, _, errOut := h.run(t)
	if !strings.Contains(errOut, "already handled elsewhere") {
		t.Fatalf("stderr %q", errOut)
	}
	b, _ := os.ReadFile(filepath.Join(h.dir, "agent-done.json"))
	if !strings.Contains(string(b), `"r1"`) {
		t.Fatalf("r1 not recorded: %q", b)
	}
}

func TestAgentBacksOffOnNetworkError(t *testing.T) {
	h := newAgentHarness(t, nil)
	// A fresh connection per request, so the HTTP client never retries a dropped one on its own.
	h.q.srv.Config.SetKeepAlivesEnabled(false)
	h.q.dropNext = 6
	h.q.stopAfterNext = 8
	code, _, errOut := h.run(t)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	h.mu.Lock()
	got := append([]time.Duration(nil), h.sleeps...)
	h.mu.Unlock()
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, 60 * time.Second}
	if len(got) < len(want) {
		t.Fatalf("sleeps %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sleeps %v, want %v", got, want)
		}
	}
	if n := strings.Count(errOut, "could not reach the gateway"); n != 6 {
		t.Fatalf("%d network lines in %q", n, errOut)
	}
}

func TestAgentKeepsDoneListToLast100(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 120; i++ {
		if err := recordAgentDone(dir, agentDoneEntry{ID: "id" + string(rune('A'+i%26)) + strings.Repeat("x", i), State: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	list, err := loadAgentDone(dir)
	if err != nil || len(list) != 100 {
		t.Fatalf("%d entries, %v", len(list), err)
	}
	if list[len(list)-1].ID != "id"+string(rune('A'+119%26))+strings.Repeat("x", 119) {
		t.Fatalf("newest entry lost: %q", list[len(list)-1].ID)
	}
}

// fakeSystemd records what agent install does.
type fakeSystemd struct {
	argv [][]string
	err  error
}

func installFakeSystemd(t *testing.T, goos string, euid int) (*fakeSystemd, string) {
	t.Helper()
	saved := agentDeps
	t.Cleanup(func() { agentDeps = saved })
	s := &fakeSystemd{}
	unit := filepath.Join(t.TempDir(), "hatchyard-agent.service")
	agentDeps.goos = func() string { return goos }
	agentDeps.euid = func() int { return euid }
	agentDeps.executable = func() (string, error) { return "/usr/local/bin/hatchyard", nil }
	agentDeps.unitPath = unit
	agentDeps.systemctl = func(args ...string) error {
		s.argv = append(s.argv, append([]string{"systemctl"}, args...))
		return s.err
	}
	return s, unit
}

// writeK3sInstall is writeInstall on k3s, whose kubeconfig the service can read.
func writeK3sInstall(t *testing.T, dir string) {
	t.Helper()
	writeInstall(t, dir, nil)
	in, _ := config.LoadInstall(dir)
	in.Kubeconfig = "/etc/rancher/k3s/k3s.yaml"
	if err := config.SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
}

func TestAgentInstallRefusesKubeconfigInHome(t *testing.T) {
	s, unit := installFakeSystemd(t, "linux", 0)
	dir := t.TempDir()
	writeInstall(t, dir, nil) // kubeconfig in /home/me
	code, _, errOut := run(t, "agent", "install", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "cannot read /home/me/.kube/config") || len(s.argv) != 0 || fileExists(unit) {
		t.Fatalf("exit %d stderr %q argv %v", code, errOut, s.argv)
	}
}

func TestAgentInstallWritesUnitAndEnables(t *testing.T) {
	s, unit := installFakeSystemd(t, "linux", 0)
	dir := t.TempDir()
	writeK3sInstall(t, dir)
	code, out, errOut := run(t, "agent", "install", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	b, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	content := string(b)
	for _, want := range []string{
		"ExecStart=/usr/local/bin/hatchyard agent --config-dir " + systemdArg(dir) + "\n",
		"Restart=always\n", "User=root\n", "NoNewPrivileges=yes\n", "ProtectSystem=full\n",
		"ProtectHome=yes\n", "PrivateTmp=yes\n", "ReadWritePaths=" + systemdArg(dir) + " /usr/local/bin\n",
		"WantedBy=multi-user.target\n",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("unit lacks %q:\n%s", want, content)
		}
	}
	got := make([]string, len(s.argv))
	for i, a := range s.argv {
		got[i] = strings.Join(a, " ")
	}
	if strings.Join(got, "|") != "systemctl daemon-reload|systemctl enable --now hatchyard-agent" {
		t.Fatalf("systemctl calls %v", got)
	}
	for _, want := range []string{"Wrote " + unit, "hatchyard-agent is enabled and running", "journalctl -u hatchyard-agent"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout lacks %q: %q", want, out)
		}
	}

	// Running it again is safe.
	code, out, errOut = run(t, "agent", "install", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "already up to date") {
		t.Fatalf("second run: exit %d stdout %q stderr %q", code, out, errOut)
	}
	b2, _ := os.ReadFile(unit)
	if string(b2) != content || len(s.argv) != 4 {
		t.Fatalf("second run changed the unit or skipped systemctl: %v", s.argv)
	}
}

func TestAgentInstallRefusesNonRootOrNonLinux(t *testing.T) {
	for _, tc := range []struct {
		goos string
		euid int
		want string
	}{
		{"darwin", 0, "needs Linux"},
		{"windows", 0, "needs Linux"},
		{"linux", 1000, "sudo hatchyard agent install"},
	} {
		s, unit := installFakeSystemd(t, tc.goos, tc.euid)
		dir := t.TempDir()
		writeK3sInstall(t, dir)
		code, _, errOut := run(t, "agent", "install", "--config-dir", dir)
		if code != 1 || !strings.Contains(errOut, tc.want) {
			t.Fatalf("%s/%d: exit %d stderr %q", tc.goos, tc.euid, code, errOut)
		}
		if len(s.argv) != 0 || fileExists(unit) {
			t.Fatalf("%s/%d: changed something: %v", tc.goos, tc.euid, s.argv)
		}
	}
}

func TestAgentInstallNeedsAnInstall(t *testing.T) {
	s, unit := installFakeSystemd(t, "linux", 0)
	code, _, errOut := run(t, "agent", "install", "--config-dir", t.TempDir())
	if code != 1 || !strings.Contains(errOut, "hatchyard up") || len(s.argv) != 0 || fileExists(unit) {
		t.Fatalf("exit %d stderr %q argv %v", code, errOut, s.argv)
	}
}

func TestAgentInstallSystemctlFailureSaysWhatToDo(t *testing.T) {
	s, _ := installFakeSystemd(t, "linux", 0)
	s.err = errors.New("Failed to connect to bus")
	dir := t.TempDir()
	writeK3sInstall(t, dir)
	code, _, errOut := run(t, "agent", "install", "--config-dir", dir)
	if code != 1 || !strings.Contains(errOut, "systemctl daemon-reload failed") || !strings.Contains(errOut, "run again") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
}

func TestSystemdArgQuotes(t *testing.T) {
	for in, want := range map[string]string{
		"/etc/hatchyard": "/etc/hatchyard",
		"/srv/my yard":   `"/srv/my yard"`,
		`C:\Temp\x`:      `"C:\\Temp\\x"`,
		"/srv/100%/a$b":  "/srv/100%%/a$$b",
		`/srv/say"hi"`:   `"/srv/say\"hi\""`,
	} {
		if got := systemdArg(in); got != want {
			t.Errorf("systemdArg(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLineTailKeepsLastLineAndScrubs(t *testing.T) {
	var sink bytes.Buffer
	var mu sync.Mutex
	c := newCapture(&mu, func(s string) string { return strings.ReplaceAll(s, "SECRET", "[redacted]") })
	w := c.writer(&sink)
	w.Write([]byte("one\ntwo SECRET"))
	if c.lastLine() != "one" {
		t.Fatalf("last %q", c.lastLine())
	}
	w.Write([]byte(" more\n"))
	c.flush()
	if c.lastLine() != "two [redacted] more" || sink.String() != "one\ntwo [redacted] more\n" {
		t.Fatalf("last %q sink %q", c.lastLine(), sink.String())
	}
}

func TestUpSavesInstallIDAndPrintsAgentLine(t *testing.T) {
	f := installFakeUp(t)
	dir := t.TempDir()
	code, out, errOut := run(t, upArgs(dir)...)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if f.installIDURL != "https://yard.example.com" || f.installIDKey != fakeOperatorKey {
		t.Fatalf("install id asked of %q with key %q", f.installIDURL, f.installIDKey)
	}
	in, err := config.LoadInstall(dir)
	if err != nil || in.Gateway.InstallID != "inst-from-up" {
		t.Fatalf("install id %+v, %v", in, err)
	}
	line := "To let the console install tools on this box, run: sudo hatchyard agent install"
	keyAt, lineAt := strings.Index(out, "This key is shown once."), strings.Index(out, line)
	if lineAt < 0 || keyAt < 0 || lineAt < keyAt {
		t.Fatalf("agent line missing or before the key block:\n%s", out)
	}
	assertNoKeyOnStderr(t, errOut)
}

func TestUpInstallIDFailureIsNotFatal(t *testing.T) {
	f := installFakeUp(t)
	f.installIDErr = errors.New("the gateway could not be reached: timeout")
	dir := t.TempDir()
	code, _, errOut := run(t, upArgs(dir)...)
	if code != 0 || !strings.Contains(errOut, "hatchyard agent fetches it when it starts") {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	in, _ := config.LoadInstall(dir)
	if in.Gateway.InstallID != "" {
		t.Fatalf("install id %q", in.Gateway.InstallID)
	}
}

func TestAgentUpgradeAtSameRevisionReappliesAChangedPolicy(t *testing.T) {
	h := newAgentHarness(t, map[string]config.Installed{"gitea": {Version: "1.22.6", Revision: 3, Rendered: "before-the-policy-changed"}})
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "upgrade", "gitea")}
	h.q.wantFinals = 1
	if code, _, errOut := h.run(t); code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if strings.Join(h.f.ops.calls, ",") != "add gitea" {
		t.Fatalf("calls %v", h.f.ops.calls)
	}
	if f := h.q.finalUpdates(); len(f) != 1 || f[0].State != "done" {
		t.Fatalf("finals %+v", f)
	}
	if got := loadBundles(t, h.dir)["gitea"].Rendered; got != fakeRender(bundles.Target{}) {
		t.Fatalf("recorded hash %q", got)
	}
}

func (q *fakeQueue) allUpdates() []queueUpdate {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]queueUpdate(nil), q.updates...)
}

// keepSlogDefault puts back the slog default logger obs.Setup replaces.
func keepSlogDefault(t *testing.T) {
	t.Helper()
	saved := slog.Default()
	t.Cleanup(func() { slog.SetDefault(saved) })
}

// jsonLogLines are the JSON log lines in out; the install's own output
// lines are plain text and skipped.
func jsonLogLines(t *testing.T, out string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, l := range strings.Split(out, "\n") {
		if !strings.HasPrefix(l, "{") {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("log line %q is not JSON: %v", l, err)
		}
		lines = append(lines, m)
	}
	return lines
}

// requestLines are the log lines about request id.
func requestLines(lines []map[string]any, id string) []map[string]any {
	var out []map[string]any
	for _, m := range lines {
		msg, _ := m["msg"].(string)
		if strings.Contains(msg, "request "+id) {
			out = append(out, m)
		}
	}
	return out
}

const (
	agentTrace     = "4bf92f3577b34da6a3ce929d0e0e4736"
	agentRequestID = "0123456789abcdef"
)

func TestAgentLogLinesCarryRequestAndTraceID(t *testing.T) {
	keepSlogDefault(t)
	t.Setenv("HATCHYARD_LOG_FORMAT", "json")
	h := newAgentHarness(t, nil)
	ops := &blockingOps{fakeOps: h.f.ops, started: make(chan struct{}), release: make(chan struct{})}
	installDeps.newInstaller = func(in *bundles.Installer) bundleOps {
		h.f.ops.in = in
		return ops
	}
	hb := make(chan gateway.InstallUpdate, 4)
	h.q.heartbeat = hb
	r := agentRequest("r1", "add", "gitea")
	r.TraceID = agentTrace
	r.RequestID = agentRequestID
	h.q.pending = []gateway.InstallRequest{r}
	h.q.wantFinals = 1
	done := make(chan struct{})
	var code int
	var errOut string
	go func() {
		code, _, errOut = run(t, "agent", "--config-dir", h.dir)
		close(done)
	}()
	select {
	case <-ops.started:
	case <-h.ctx.Done():
		t.Fatal("the add never started")
	}
	h.ticks <- time.Now()
	select {
	case <-hb:
	case <-h.ctx.Done():
		t.Fatal("no heartbeat")
	}
	close(ops.release)
	<-done
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}

	lines := jsonLogLines(t, errOut)
	if len(lines) == 0 {
		t.Fatalf("no JSON log lines in %q", errOut)
	}
	for _, m := range lines {
		if m["component"] != "agent" || m["version"] != Version {
			t.Fatalf("line without component and version: %v", m)
		}
		if m["install_id"] != testInstallID {
			t.Fatalf("line without the install id: %v", m)
		}
	}
	reqLines := requestLines(lines, "r1")
	if len(reqLines) < 2 {
		t.Fatalf("want the start and the result of r1 logged, got %v", reqLines)
	}
	for _, m := range reqLines {
		if m["install_request"] != "r1" || m["trace_id"] != agentTrace || m["request_id"] != agentRequestID || m["kind"] != "building_block_add" {
			t.Fatalf("request line without its IDs: %v", m)
		}
	}
	for _, m := range lines {
		if msg := m["msg"].(string); strings.HasPrefix(msg, "waiting for install requests") {
			if _, ok := m["install_request"]; ok {
				t.Fatalf("a line outside any request has an install_request: %v", m)
			}
			if _, ok := m["request_id"]; ok {
				t.Fatalf("a line outside any request has a request_id: %v", m)
			}
		}
	}

	var running, final int
	for _, u := range h.q.allUpdates() {
		trace, ok := obs.ParseTraceparent(u.traceparent)
		if !ok || trace != agentTrace {
			t.Fatalf("report %+v sent traceparent %q, want one for %s", u.InstallUpdate, u.traceparent, agentTrace)
		}
		if u.requestID != agentRequestID {
			t.Fatalf("report %+v sent X-Request-ID %q, want %s", u.InstallUpdate, u.requestID, agentRequestID)
		}
		if u.State == "running" {
			running++
		} else {
			final++
		}
	}
	if running == 0 || final != 1 {
		t.Fatalf("%d heartbeats and %d final reports", running, final)
	}
}

func TestAgentLogsARequestWithoutTraceID(t *testing.T) {
	keepSlogDefault(t)
	t.Setenv("HATCHYARD_LOG_FORMAT", "json")
	h := newAgentHarness(t, nil)
	h.q.pending = []gateway.InstallRequest{agentRequest("r1", "add", "gitea")}
	h.q.wantFinals = 1
	code, _, errOut := h.run(t)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	lines := jsonLogLines(t, errOut)
	reqLines := requestLines(lines, "r1")
	if len(reqLines) < 2 {
		t.Fatalf("want the start and the result of r1 logged, got %v", reqLines)
	}
	for _, m := range reqLines {
		if m["install_request"] != "r1" {
			t.Fatalf("request line without its ID: %v", m)
		}
		if _, ok := m["trace_id"]; ok {
			t.Fatalf("a request without a trace ID logged one: %v", m)
		}
		if _, ok := m["request_id"]; ok {
			t.Fatalf("a request without a request ID logged one: %v", m)
		}
	}
	for _, m := range lines {
		if m["level"] == "ERROR" && m["install_request"] == "r1" {
			t.Fatalf("error line for a request that went well: %v", m)
		}
	}
	if f := h.q.finalUpdates(); len(f) != 1 || f[0].State != "done" || f[0].traceparent != "" || f[0].requestID != "" {
		t.Fatalf("finals %+v", f)
	}
}

func TestAgentLogsAFailedRequestAsOneError(t *testing.T) {
	keepSlogDefault(t)
	t.Setenv("HATCHYARD_LOG_FORMAT", "json")
	h := newAgentHarness(t, nil)
	h.f.ops.addErr = errors.New("step 3 (install gitea with Helm) failed")
	r := agentRequest("r1", "add", "gitea")
	r.TraceID = agentTrace
	r.RequestID = agentRequestID
	h.q.pending = []gateway.InstallRequest{r}
	h.q.wantFinals = 1
	code, _, errOut := h.run(t)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	// Lines outside the request (the test's backup stub says backups do
	// not run) are not counted.
	var errs []map[string]any
	for _, m := range jsonLogLines(t, errOut) {
		if m["level"] == "ERROR" && m["install_request"] != nil {
			errs = append(errs, m)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("%d error lines, want 1: %v", len(errs), errs)
	}
	e := errs[0]
	if e["install_request"] != "r1" || e["trace_id"] != agentTrace || e["request_id"] != agentRequestID || !strings.Contains(e["msg"].(string), "failed") {
		t.Fatalf("error line %v", e)
	}
	// What failed, and why, is on the line.
	if e["kind"] != "building_block_add" || e["install"] != testInstallID || !strings.Contains(e["err"].(string), "install gitea with Helm") {
		t.Fatalf("error line without its context: %v", e)
	}
	recent := obs.Recent() // newest first
	if len(recent) == 0 || recent[0].TraceID != agentTrace || recent[0].Component != "agent" {
		t.Fatalf("the failure is not among the recent errors: %+v", recent)
	}
}

func TestAgentRequestContextDropsABadTraceID(t *testing.T) {
	for _, id := range []string{"", "NOT-A-TRACE", strings.ToUpper(agentTrace), strings.Repeat("0", 32), agentTrace + "\r\nX: y"} {
		ctx := requestContext(context.Background(), gateway.InstallRequest{ID: "r1", TraceID: id})
		if got := obs.TraceID(ctx); got != "" {
			t.Fatalf("trace ID %q was kept as %q", id, got)
		}
	}
	if got := obs.TraceID(requestContext(context.Background(), gateway.InstallRequest{ID: "r1", TraceID: agentTrace})); got != agentTrace {
		t.Fatalf("good trace ID kept as %q", got)
	}
}
