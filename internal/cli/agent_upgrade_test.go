package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

const (
	testUpgradeTo  = "v0.3.12"
	testOldProgram = "hatchyard v0.3.10\nthe old program\n"
	testNewProgram = "hatchyard v0.3.12\nthe new program\n"
	testAsset      = "hatchyard_v0.3.12_linux_amd64"
)

// upgradeRequest is a {kind: upgrade} request as the gateway hands it out.
func upgradeRequest(id, version string) gateway.InstallRequest {
	r := agentRequest(id, gateway.UpgradeAction, gateway.UpgradeBundle)
	r.Kind, r.Version = "upgrade", version
	r.Set = map[string]string{gateway.UpgradeVersionKey: version}
	return r
}

// upgradeHarness is the agent harness with a release server on
// 127.0.0.1, a hatchyard program in a folder of its own, and fake
// programs: a "binary" is a text file whose first line is what its
// version prints.
type upgradeHarness struct {
	*agentHarness
	bin, exe string
	// served is what the release server answers for each file; a missing
	// one is a 404.
	served map[string]string
	// upgradeErr is what the new hatchyard's upgrade returns.
	upgradeErr error
	mu         sync.Mutex
	runs       []string
	// upgradeEnv is the environment the new hatchyard's upgrade got.
	upgradeEnv []string
	// reexecs records each restart: the program and its arguments, and
	// the final reports sent before it.
	reexecs      [][]string
	finalsAtExec []queueUpdate
}

func newUpgradeHarness(t *testing.T) *upgradeHarness {
	t.Helper()
	h := &upgradeHarness{agentHarness: newAgentHarness(t, nil)}
	h.bin = t.TempDir()
	h.exe = filepath.Join(h.bin, "hatchyard")
	if err := os.WriteFile(h.exe, []byte(testOldProgram), 0o755); err != nil {
		t.Fatal(err)
	}
	h.served = map[string]string{
		testUpgradeTo + "/" + testAsset: testNewProgram,
		testUpgradeTo + "/SHA256SUMS": sha256Hex("arm64 program") + "  hatchyard_v0.3.12_linux_arm64\n" +
			sha256Hex(testNewProgram) + "  " + testAsset + "\n" +
			sha256Hex("install.sh") + "  install.sh\n",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := h.served[strings.TrimPrefix(r.URL.Path, "/releases/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)

	savedVersion := Version
	Version = "v0.3.10"
	t.Cleanup(func() { Version = savedVersion })
	saved := agentUpgradeDeps
	t.Cleanup(func() { agentUpgradeDeps = saved })
	agentDeps.goos = func() string { return "linux" }
	agentDeps.executable = func() (string, error) { return h.exe, nil }
	agentUpgradeDeps.baseURL = srv.URL + "/releases"
	agentUpgradeDeps.client = srv.Client()
	agentUpgradeDeps.goarch = func() string { return "amd64" }
	agentUpgradeDeps.run = func(ctx context.Context, path string, args, env []string, stdout, stderr io.Writer) error {
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		h.mu.Lock()
		h.runs = append(h.runs, filepath.Base(path)+" "+strings.Join(args, " "))
		h.mu.Unlock()
		switch {
		case slices.Equal(args, []string{"version"}):
			first, _, _ := strings.Cut(string(b), "\n")
			fmt.Fprintln(stdout, first)
			return nil
		case len(args) > 0 && args[0] == "upgrade":
			if path != h.exe || string(b) != testNewProgram {
				t.Errorf("upgrade ran %s holding %q", path, b)
			}
			h.mu.Lock()
			h.upgradeEnv = env
			h.mu.Unlock()
			fmt.Fprintln(stdout, "Updating the Hatchyard gateway…")
			if h.upgradeErr != nil {
				fmt.Fprintln(stderr, "hatchyard: the gateway does not answer at https://yard.example.com")
			}
			return h.upgradeErr
		}
		return fmt.Errorf("unexpected run %v", args)
	}
	agentUpgradeDeps.reexec = func(path string, args, env []string) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.reexecs = append(h.reexecs, append([]string{path}, args...))
		h.finalsAtExec = h.q.finalUpdates()
		return nil
	}
	// An agent run by hand, unless a test says otherwise.
	agentUpgradeDeps.underSystemd = func() bool { return false }
	return h
}

func (h *upgradeHarness) program(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(h.exe)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// binFiles lists the program's folder: no temporary file is left there.
func (h *upgradeHarness) binFiles(t *testing.T) []string {
	t.Helper()
	ents, err := os.ReadDir(h.bin)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func (h *upgradeHarness) runOne(t *testing.T, req gateway.InstallRequest) queueUpdate {
	t.Helper()
	// A context of its own for each run: the queue cancels it at the
	// report.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	h.ctx = ctx
	h.q.mu.Lock()
	h.q.cancel = cancel
	h.q.pending = []gateway.InstallRequest{req}
	h.q.wantFinals = h.q.finals + 1
	h.q.mu.Unlock()
	agentDeps.signalContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	code, _, errOut := h.run(t)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	finals := h.q.finalUpdates()
	if len(finals) == 0 {
		t.Fatal("no final report")
	}
	return finals[len(finals)-1]
}

// The release is downloaded, checked, put in place with the old program
// kept, and its upgrade run with the saved config only; the request is
// reported done before the agent restarts into the new program, so it is
// never left running.
func TestAgentUpgradeSucceeds(t *testing.T) {
	h := newUpgradeHarness(t)
	t.Setenv("HATCHYARD_SENTRY_DSN", "https://agent@o1.ingest.example.com/7")
	h.q.pending = []gateway.InstallRequest{upgradeRequest("u1", testUpgradeTo)}
	// The queue would stop the agent at the second final report: the
	// agent stops by itself, to restart.
	h.q.wantFinals = 2
	code, out, errOut := h.run(t)
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if h.q.nextCalls != 1 {
		t.Fatalf("the agent asked for %d requests: it kept taking them after the upgrade instead of restarting", h.q.nextCalls)
	}
	finals := h.q.finalUpdates()
	want := "Hatchyard on this server is now v0.3.12. The one before is kept as " + h.exe + ".before-v0.3.12. The installer agent restarts into v0.3.12 now."
	if len(finals) != 1 || finals[0].id != "u1" || finals[0].State != "done" || finals[0].Message != want {
		t.Fatalf("finals %+v", finals)
	}
	if got := h.program(t); got != testNewProgram {
		t.Fatalf("program now %q", got)
	}
	if b, err := os.ReadFile(h.exe + ".before-v0.3.12"); err != nil || string(b) != testOldProgram {
		t.Fatalf("kept program %q, %v", b, err)
	}
	if names := h.binFiles(t); strings.Join(names, ",") != "hatchyard,hatchyard.before-v0.3.12" {
		t.Fatalf("program folder holds %v", names)
	}
	if len(h.runs) != 2 || !strings.HasPrefix(h.runs[0], ".hatchyard-v0.3.12-") || !strings.HasSuffix(h.runs[0], " version") ||
		h.runs[1] != "hatchyard upgrade --config-dir "+h.dir {
		t.Fatalf("runs %v", h.runs)
	}
	for _, kv := range h.upgradeEnv {
		if strings.HasPrefix(kv, "HATCHYARD_SENTRY_DSN=") {
			t.Fatal("the upgrade got the agent's error reporting address")
		}
	}
	// Reported done first, then restarted into the new program with the
	// agent's own arguments.
	if len(h.reexecs) != 1 || strings.Join(h.reexecs[0], " ") != h.exe+" "+h.exe+" agent --config-dir "+h.dir {
		t.Fatalf("restarts %v", h.reexecs)
	}
	if len(h.finalsAtExec) != 1 || h.finalsAtExec[0].State != "done" {
		t.Fatalf("reports before the restart %+v", h.finalsAtExec)
	}
	if b, _ := os.ReadFile(filepath.Join(h.dir, agentDoneFile)); !strings.Contains(string(b), `"id": "u1"`) || !strings.Contains(string(b), `"state": "done"`) {
		t.Fatalf("agent-done.json %s", b)
	}
	if !strings.Contains(out+errOut, "Running hatchyard upgrade with v0.3.12") {
		t.Fatalf("output %q %q", out, errOut)
	}

	// The restarted agent is handed the request again (its report was
	// lost): it is acknowledged done, not run again.
	got := h.runOne(t, upgradeRequest("u1", testUpgradeTo))
	if got.id != "u1" || got.State != "done" || !strings.Contains(got.Message, "already handled") {
		t.Fatalf("replayed request %+v", got)
	}
	if len(h.runs) != 2 || len(h.reexecs) != 1 {
		t.Fatalf("the replay ran something: runs %v restarts %v", h.runs, h.reexecs)
	}
}

// A download that does not match its SHA256SUMS line replaces nothing
// and runs nothing.
func TestAgentUpgradeChecksumMismatch(t *testing.T) {
	h := newUpgradeHarness(t)
	h.served[testUpgradeTo+"/"+testAsset] = "hatchyard v0.3.12\nsomething else\n"
	got := h.runOne(t, upgradeRequest("u1", testUpgradeTo))
	want := "The downloaded hatchyard_v0.3.12_linux_amd64 does not match its checksum in the release's SHA256SUMS, so nothing was changed. Send the upgrade again; if it keeps failing, report it."
	if got.State != "failed" || got.Message != want {
		t.Fatalf("final %+v", got)
	}
	h.assertNothingChanged(t)
	if len(h.runs) != 0 {
		t.Fatalf("ran %v", h.runs)
	}
}

func (h *upgradeHarness) assertNothingChanged(t *testing.T) {
	t.Helper()
	if got := h.program(t); got != testOldProgram {
		t.Fatalf("program now %q", got)
	}
	if names := h.binFiles(t); strings.Join(names, ",") != "hatchyard" {
		t.Fatalf("program folder holds %v", names)
	}
	if len(h.reexecs) != 0 {
		t.Fatalf("restarted %v", h.reexecs)
	}
}

// A release with no line for this machine's file, or no SHA256SUMS at
// all, replaces nothing.
func TestAgentUpgradeNoChecksum(t *testing.T) {
	h := newUpgradeHarness(t)
	h.served[testUpgradeTo+"/SHA256SUMS"] = sha256Hex(testNewProgram) + "  hatchyard_v0.3.12_linux_amd64.tar.gz\n"
	got := h.runOne(t, upgradeRequest("u1", testUpgradeTo))
	if got.State != "failed" || got.Message != "the SHA256SUMS of Hatchyard v0.3.12 has no checksum for hatchyard_v0.3.12_linux_amd64. Nothing was changed." {
		t.Fatalf("final %+v", got)
	}
	delete(h.served, testUpgradeTo+"/SHA256SUMS")
	got = h.runOne(t, upgradeRequest("u2", testUpgradeTo))
	if got.State != "failed" || got.Message != "Hatchyard v0.3.12 has no SHA256SUMS to download: check that the release exists. Nothing was changed." {
		t.Fatalf("final %+v", got)
	}
	h.assertNothingChanged(t)
}

// A download whose version does not print the version asked for replaces
// nothing.
func TestAgentUpgradeVersionMismatch(t *testing.T) {
	h := newUpgradeHarness(t)
	wrong := "hatchyard v0.3.11\nan older build\n"
	h.served[testUpgradeTo+"/"+testAsset] = wrong
	h.served[testUpgradeTo+"/SHA256SUMS"] = sha256Hex(wrong) + " *" + testAsset + "\n"
	got := h.runOne(t, upgradeRequest("u1", testUpgradeTo))
	want := `The downloaded hatchyard says it is "hatchyard v0.3.11", not "hatchyard v0.3.12", so nothing was changed.`
	if got.State != "failed" || got.Message != want {
		t.Fatalf("final %+v", got)
	}
	h.assertNothingChanged(t)
	if len(h.runs) != 1 || !strings.HasSuffix(h.runs[0], " version") {
		t.Fatalf("runs %v", h.runs)
	}
}

// When the new hatchyard's upgrade fails, the old program is put back and
// the failure says so, with the end of the output; the agent does not
// restart.
func TestAgentUpgradeChildFailsRestoresOldProgram(t *testing.T) {
	h := newUpgradeHarness(t)
	h.upgradeErr = errors.New("exit status 1")
	got := h.runOne(t, upgradeRequest("u1", testUpgradeTo))
	want := "hatchyard upgrade with v0.3.12 failed (exit status 1), so the hatchyard from before was put back in " + h.exe + ". The gateway may have been partly upgraded: run on the server: sudo hatchyard upgrade."
	if got.State != "failed" || !strings.HasPrefix(got.Message, want+"\n\nThe end of the output:\n") ||
		!strings.Contains(got.Message, "hatchyard: the gateway does not answer at https://yard.example.com") ||
		strings.Count(got.Message, "failed (exit status 1)") != 1 {
		t.Fatalf("final %+v", got)
	}
	h.assertNothingChanged(t)
	if b, _ := os.ReadFile(filepath.Join(h.dir, agentDoneFile)); !strings.Contains(string(b), `"state": "failed"`) {
		t.Fatalf("agent-done.json %s", b)
	}
}

// The tail never pushes the message out of a report.
func TestWithOutputTailKeepsTheMessage(t *testing.T) {
	msg := "hatchyard upgrade failed."
	got := withOutputTail(msg, strings.Repeat("line of output\n", 1000)+"last line")
	if len(got) > agentMaxMessage || !strings.HasPrefix(got, msg+"\n\nThe end of the output:\n") || !strings.HasSuffix(got, "last line") {
		t.Fatalf("%d bytes: %q…", len(got), got[:80])
	}
	if withOutputTail(msg, "") != msg {
		t.Fatal("an empty tail was added")
	}
}

// Requests the agent must not run are refused and change nothing.
func TestAgentUpgradeRefusals(t *testing.T) {
	h := newUpgradeHarness(t)
	older := upgradeRequest("u1", "v0.3.9")
	got := h.runOne(t, older)
	if got.State != "failed" || got.Message != "v0.3.9 is older than v0.3.10, which the installer agent on this server runs. Hatchyard is not moved back to an older release, so nothing was run." {
		t.Fatalf("older: %+v", got)
	}
	bad := upgradeRequest("u2", "v0.3.12; rm -rf /")
	if got := h.runOne(t, bad); got.State != "failed" || got.Message != "The upgrade request's version is not a Hatchyard release such as v0.3.12, so nothing was run." {
		t.Fatalf("bad version: %+v", got)
	}
	extra := upgradeRequest("u3", testUpgradeTo)
	extra.Set["image"] = "x"
	if got := h.runOne(t, extra); got.State != "failed" || got.Message != "An upgrade request names a Hatchyard release and nothing else; nothing was run." {
		t.Fatalf("extra: %+v", got)
	}
	action := upgradeRequest("u4", testUpgradeTo)
	action.Action = "add"
	if got := h.runOne(t, action); got.State != "failed" || !strings.Contains(got.Message, `The action "add" is not one an upgrade request has (run)`) {
		t.Fatalf("action: %+v", got)
	}
	agentDeps.goos = func() string { return "darwin" }
	if got := h.runOne(t, upgradeRequest("u5", testUpgradeTo)); got.State != "failed" || got.Message != "Hatchyard releases are built for Linux, and this agent runs on darwin, so nothing was run. Upgrade it by hand." {
		t.Fatalf("darwin: %+v", got)
	}
	agentDeps.goos = func() string { return "linux" }
	agentUpgradeDeps.goarch = func() string { return "riscv64" }
	if got := h.runOne(t, upgradeRequest("u6", testUpgradeTo)); got.State != "failed" || got.Message != "Hatchyard releases are built for amd64 and arm64, and this server is riscv64, so nothing was run." {
		t.Fatalf("riscv64: %+v", got)
	}
	h.assertNothingChanged(t)
	if len(h.runs) != 0 {
		t.Fatalf("ran %v", h.runs)
	}
}

// A read-only program, or one that is not a plain file, is not replaced.
func TestAgentUpgradeRefusesAProgramItCannotReplace(t *testing.T) {
	h := newUpgradeHarness(t)
	if err := os.Chmod(h.exe, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(h.exe, 0o755) })
	got := h.runOne(t, upgradeRequest("u1", testUpgradeTo))
	if got.State != "failed" || got.Message != "The installer agent's program "+h.exe+" is read-only, so it is not replaced and nothing was changed. Upgrade this server by hand." {
		t.Fatalf("read-only: %+v", got)
	}
	os.Chmod(h.exe, 0o755)
	agentDeps.executable = func() (string, error) { return h.bin, nil }
	got = h.runOne(t, upgradeRequest("u2", testUpgradeTo))
	if got.State != "failed" || got.Message != "The installer agent's program "+h.bin+" is not a plain file, so it is not replaced and nothing was changed. Upgrade this server by hand." {
		t.Fatalf("folder: %+v", got)
	}
	h.assertNothingChanged(t)
}

// Another hatchyard command holding the installer lock fails the request
// plainly and changes nothing.
func TestAgentUpgradeLockBusy(t *testing.T) {
	h := newUpgradeHarness(t)
	unlock, err := fileLock(h.dir)(bundles.InstallLock)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	got := h.runOne(t, upgradeRequest("u1", testUpgradeTo))
	if got.State != "failed" || !strings.Contains(got.Message, "another hatchyard command is running") {
		t.Fatalf("final %+v", got)
	}
	h.assertNothingChanged(t)
}

// When the agent cannot restart in place, it exits with an error, so
// systemd starts the new program.
func TestAgentUpgradeRestartFailureExits(t *testing.T) {
	h := newUpgradeHarness(t)
	agentUpgradeDeps.reexec = func(string, []string, []string) error { return errors.New("exec format error") }
	h.q.pending = []gateway.InstallRequest{upgradeRequest("u1", testUpgradeTo)}
	h.q.wantFinals = 2
	code, _, errOut := h.run(t)
	if code != 1 || !strings.Contains(errOut, "could not restart into the new hatchyard at "+h.exe+" (exec format error)") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if finals := h.q.finalUpdates(); len(finals) != 1 || finals[0].State != "done" {
		t.Fatalf("finals %+v", finals)
	}
}

// The checksum list is read strictly: the exact file name, one sum.
func TestChecksumFor(t *testing.T) {
	sum := sha256Hex("x")
	for name, c := range map[string]struct {
		list, want, err string
	}{
		"plain":       {list: sum + "  a\n", want: sum},
		"binary mark": {list: sum + " *a\n", want: sum},
		"upper case":  {list: strings.ToUpper(sum) + "  a\n", want: sum},
		"same twice":  {list: sum + "  a\n" + sum + "  a\n", want: sum},
		"other name":  {list: sum + "  a.sig\n" + sum + "  b\n", err: "has no checksum for a"},
		"two sums":    {list: sum + "  a\n" + sha256Hex("y") + "  a\n", err: "two different checksums"},
		"short":       {list: "abc  a\n", err: "damaged line"},
		"not hex":     {list: strings.Repeat("z", 64) + "  a\n", err: "damaged line"},
		"empty":       {list: "", err: "has no checksum"},
	} {
		got, err := checksumFor([]byte(c.list), "a", "v1.0.0")
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: %q, %v", name, got, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

// The upgrade an upgrade request runs does not restart the agent itself:
// the agent is its parent and restarts once it has reported.
func TestAgentRestartLeftToTheAgentThatAskedForTheUpgrade(t *testing.T) {
	svc := &fakeAgentService{state: runningAgent(), stale: true}
	saved := agentRestartDeps
	t.Cleanup(func() { agentRestartDeps = saved })
	savedVersion := Version
	Version = "v0.3.12"
	t.Cleanup(func() { Version = savedVersion })
	agentRestartDeps.service = svc
	agentRestartDeps.ppid = func() int { return 4242 }
	agentRestartDeps.tryLock = func(string) (func(), error) {
		t.Fatal("the lock was taken")
		return nil, nil
	}
	var stdout bytes.Buffer
	restartAgentAfterUpgrade(IO{Stdout: &stdout, Stderr: io.Discard}, t.TempDir(), func(string) {}, false)
	if svc.restarts != 0 || stdout.String() != "The installer agent started this upgrade; it restarts itself into v0.3.12 once it has reported it.\n" {
		t.Fatalf("restarts %d stdout %q", svc.restarts, stdout.String())
	}
}

// Under systemd the agent does not replace itself, which would keep the
// old unit's sandbox: once the request is reported done, it exits with an
// error so systemd starts the new program under the unit as it is now.
func TestAgentUpgradeUnderSystemdExitsForAFreshStart(t *testing.T) {
	h := newUpgradeHarness(t)
	agentUpgradeDeps.underSystemd = func() bool { return true }
	h.q.pending = []gateway.InstallRequest{upgradeRequest("u1", testUpgradeTo)}
	h.q.wantFinals = 2
	code, _, errOut := h.run(t)
	if code != 1 || !strings.Contains(errOut, "hatchyard agent: stopping, so systemd starts the new hatchyard at "+h.exe+".") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if len(h.reexecs) != 0 {
		t.Fatalf("replaced itself under systemd: %v", h.reexecs)
	}
	if finals := h.q.finalUpdates(); len(finals) != 1 || finals[0].State != "done" || h.q.nextCalls != 1 {
		t.Fatalf("finals %+v, next calls %d", finals, h.q.nextCalls)
	}
	if b, _ := os.ReadFile(filepath.Join(h.dir, agentDoneFile)); !strings.Contains(string(b), `"state": "done"`) {
		t.Fatalf("agent-done.json %s", b)
	}
}

// When the agent started the upgrade and its unit was rewritten, the
// upgrade says the new settings take effect at the agent's own restart.
func TestAgentRestartLeftToTheAgentWithNewUnit(t *testing.T) {
	svc := &fakeAgentService{state: runningAgent(), stale: true}
	saved := agentRestartDeps
	t.Cleanup(func() { agentRestartDeps = saved })
	savedVersion := Version
	Version = "v0.3.12"
	t.Cleanup(func() { Version = savedVersion })
	agentRestartDeps.service = svc
	agentRestartDeps.ppid = func() int { return 4242 }
	var stdout bytes.Buffer
	restartAgentAfterUpgrade(IO{Stdout: &stdout, Stderr: io.Discard}, t.TempDir(), func(string) {}, true)
	if svc.restarts != 0 || stdout.String() != "The installer agent started this upgrade; it restarts itself into v0.3.12 once it has reported it. The new service settings take effect at that restart.\n" {
		t.Fatalf("restarts %d stdout %q", svc.restarts, stdout.String())
	}
}
