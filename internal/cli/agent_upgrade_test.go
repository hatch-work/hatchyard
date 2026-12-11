package cli

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/hatch-work/hatchyard/internal/release"
)

const (
	testUpgradeTo  = "v0.3.12"
	testOldProgram = "hatchyard v0.3.10\nthe old program\n"
	testNewProgram = "hatchyard v0.3.12\nthe new program\n"
	testAsset      = "hatchyard_v0.3.12_linux_amd64"
	testBundle     = `{"a":"sigstore bundle"}`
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
// version prints. The signature check and the folder check are fakes
// unless a test says otherwise.
type upgradeHarness struct {
	*agentHarness
	bin, exe, previous string
	// served is what the release server answers for each file; a missing
	// one is a 404.
	served map[string]string
	// upgradeErr is what the new hatchyard's upgrade returns.
	upgradeErr error
	// blockReport, when set, is what the new hatchyard's upgrade writes
	// in blockUpgradeFile, as a platform upgrade does.
	blockReport []gateway.BlockUpgrade
	// sigErr is what the signature check returns.
	sigErr error
	mu     sync.Mutex
	runs   []string
	// verified records each signature check: version, sums, bundle.
	verified [][3]string
	// upgradeEnv and versionEnv are the environments the programs got.
	upgradeEnv, versionEnv []string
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
	h.previous = filepath.Join(h.bin, "hatchyard-previous")
	if err := os.WriteFile(h.exe, []byte(testOldProgram), 0o755); err != nil {
		t.Fatal(err)
	}
	h.served = map[string]string{
		testUpgradeTo + "/" + testAsset: testNewProgram,
		testUpgradeTo + "/SHA256SUMS": sha256Hex("arm64 program") + "  hatchyard_v0.3.12_linux_arm64\n" +
			sha256Hex(testNewProgram) + "  " + testAsset + "\n" +
			sha256Hex("install.sh") + "  install.sh\n",
		testUpgradeTo + "/SHA256SUMS.sigstore.json": testBundle,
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
	t.Setenv("HATCHYARD_SENTRY_DSN", "https://agent@o1.ingest.example.com/7")
	agentDeps.goos = func() string { return "linux" }
	agentDeps.executable = func() (string, error) { return h.exe, nil }
	agentUpgradeDeps.baseURL = srv.URL + "/releases"
	agentUpgradeDeps.client = srv.Client()
	agentUpgradeDeps.goarch = func() string { return "amd64" }
	agentUpgradeDeps.checkFolder = func(string) error { return nil }
	agentUpgradeDeps.verifySums = func(sums, bundle []byte, version string) error {
		h.mu.Lock()
		h.verified = append(h.verified, [3]string{version, string(sums), string(bundle)})
		h.mu.Unlock()
		return h.sigErr
	}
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
			h.versionEnv = env
			first, _, _ := strings.Cut(string(b), "\n")
			fmt.Fprintln(stdout, first)
			return nil
		case len(args) > 0 && args[0] == "upgrade":
			h.mu.Lock()
			h.upgradeEnv = env
			h.mu.Unlock()
			fmt.Fprintln(stdout, "Updating the Hatchyard gateway…")
			if h.blockReport != nil {
				b, _ := json.Marshal(h.blockReport)
				if err := os.WriteFile(filepath.Join(args[len(args)-1], blockUpgradeFile), b, 0o600); err != nil {
					return err
				}
			}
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

func readText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// binFiles lists the program's folder: no temporary file is left there.
func (h *upgradeHarness) binFiles(t *testing.T) string {
	t.Helper()
	ents, err := os.ReadDir(h.bin)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return strings.Join(names, ",")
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

// runToRestart runs one request that ends in a restart: the agent stops
// by itself, so the queue is not asked to stop it.
func (h *upgradeHarness) runToRestart(t *testing.T, req gateway.InstallRequest) (int, string, string) {
	t.Helper()
	h.q.pending = []gateway.InstallRequest{req}
	h.q.wantFinals = h.q.finals + 2
	return h.run(t)
}

func (h *upgradeHarness) assertNothingChanged(t *testing.T) {
	t.Helper()
	if got := readText(t, h.exe); got != testOldProgram {
		t.Fatalf("program now %q", got)
	}
	if names := h.binFiles(t); names != "hatchyard" {
		t.Fatalf("program folder holds %v", names)
	}
	if len(h.reexecs) != 0 {
		t.Fatalf("restarted %v", h.reexecs)
	}
}

// swappedSays is the agentSwappedVar values env carries.
func swappedSays(env []string) []string {
	var got []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, agentSwappedVar+"="); ok {
			got = append(got, v)
		}
	}
	return got
}

func noDSN(t *testing.T, what string, env []string) {
	t.Helper()
	for _, kv := range env {
		if strings.HasPrefix(kv, "HATCHYARD_SENTRY_DSN=") {
			t.Fatalf("%s got the agent's error reporting address", what)
		}
	}
}

// The release's signed checksums are checked, the download is checked
// against them and put in place with the old program kept as
// hatchyard-previous, and its upgrade run with the saved config only; the
// request is reported done before the agent restarts into the new
// program, so it is never left running.
func TestAgentUpgradeSucceeds(t *testing.T) {
	h := newUpgradeHarness(t)
	code, out, errOut := h.runToRestart(t, upgradeRequest("u1", testUpgradeTo))
	if code != 0 {
		t.Fatalf("exit %d; stderr %q", code, errOut)
	}
	if h.q.nextCalls != 1 {
		t.Fatalf("the agent asked for %d requests: it kept taking them after the upgrade instead of restarting", h.q.nextCalls)
	}
	finals := h.q.finalUpdates()
	want := "Hatchyard on this server is now v0.3.12. The one before (v0.3.10) is kept as " + h.previous + ". The installer agent restarts into v0.3.12 now."
	if len(finals) != 1 || finals[0].id != "u1" || finals[0].State != "done" || finals[0].Message != want {
		t.Fatalf("finals %+v", finals)
	}
	if got := readText(t, h.exe); got != testNewProgram {
		t.Fatalf("program now %q", got)
	}
	if got := readText(t, h.previous); got != testOldProgram {
		t.Fatalf("kept program %q", got)
	}
	if names := h.binFiles(t); names != "hatchyard,hatchyard-previous" {
		t.Fatalf("program folder holds %v", names)
	}
	if len(h.verified) != 1 || h.verified[0][0] != testUpgradeTo || h.verified[0][1] != h.served[testUpgradeTo+"/SHA256SUMS"] || h.verified[0][2] != testBundle {
		t.Fatalf("signature checks %v", h.verified)
	}
	if len(h.runs) != 2 || !strings.HasPrefix(h.runs[0], ".hatchyard-v0.3.12-") || !strings.HasSuffix(h.runs[0], " version") ||
		h.runs[1] != "hatchyard upgrade --config-dir "+h.dir {
		t.Fatalf("runs %v", h.runs)
	}
	noDSN(t, "the upgrade", h.upgradeEnv)
	noDSN(t, "version", h.versionEnv)
	// The upgrade is told the agent swapped its program and restarts.
	if got := swappedSays(h.upgradeEnv); !slices.Equal(got, []string{"1"}) {
		t.Fatalf("the upgrade got %s=%v", agentSwappedVar, got)
	}
	// Reported done first, then restarted into the new program with the
	// agent's own arguments. Run by hand, no start check is set up.
	if len(h.reexecs) != 1 || strings.Join(h.reexecs[0], " ") != h.exe+" "+h.exe+" agent --config-dir "+h.dir {
		t.Fatalf("restarts %v", h.reexecs)
	}
	if len(h.finalsAtExec) != 1 || h.finalsAtExec[0].State != "done" {
		t.Fatalf("reports before the restart %+v", h.finalsAtExec)
	}
	if fileExists(filepath.Join(h.dir, upgradeMarkerFile)) {
		t.Fatal("an agent run by hand wrote the start check's marker")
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

// A request for the release that runs downloads and replaces nothing: the
// program kept from the upgrade before stays the real old one, and only
// the upgrade runs again. The agent does not restart.
func TestAgentUpgradeSameVersionOnlyRunsTheUpgradeAgain(t *testing.T) {
	h := newUpgradeHarness(t)
	t.Setenv(agentSwappedVar, "1")
	Version = testUpgradeTo
	if err := os.WriteFile(h.exe, []byte(testNewProgram), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.previous, []byte(testOldProgram), 0o755); err != nil {
		t.Fatal(err)
	}
	got := h.runOne(t, upgradeRequest("u1", testUpgradeTo))
	if got.State != "done" || got.Message != "Hatchyard on this server runs v0.3.12; its hatchyard upgrade ran again." {
		t.Fatalf("final %+v", got)
	}
	if readText(t, h.exe) != testNewProgram || readText(t, h.previous) != testOldProgram || h.binFiles(t) != "hatchyard,hatchyard-previous" {
		t.Fatalf("programs changed: %s", h.binFiles(t))
	}
	if len(h.runs) != 1 || h.runs[0] != "hatchyard upgrade --config-dir "+h.dir || len(h.verified) != 0 || len(h.reexecs) != 0 {
		t.Fatalf("runs %v signature checks %d restarts %v", h.runs, len(h.verified), h.reexecs)
	}
	// The upgrade is told the program was not swapped, even when the
	// agent itself was started with the variable set.
	if got := swappedSays(h.upgradeEnv); !slices.Equal(got, []string{"0"}) {
		t.Fatalf("the upgrade got %s=%v", agentSwappedVar, got)
	}

	// When that upgrade fails, the program stays as it is.
	h.upgradeErr = errors.New("exit status 1")
	got = h.runOne(t, upgradeRequest("u2", testUpgradeTo))
	if got.State != "failed" || !strings.HasPrefix(got.Message, "hatchyard upgrade with v0.3.12 failed (exit status 1). The program was not changed. Fix the cause shown below, then send the upgrade again.\n\nThe end of the output:\n") {
		t.Fatalf("final %+v", got)
	}
	if readText(t, h.exe) != testNewProgram || readText(t, h.previous) != testOldProgram {
		t.Fatal("programs changed")
	}
}

// Checksums whose signature does not check, or with no signature, are not
// used: nothing is downloaded or replaced.
func TestAgentUpgradeSignatureRefused(t *testing.T) {
	h := newUpgradeHarness(t)
	h.sigErr = errors.New("no matching certificate identity")
	got := h.runOne(t, upgradeRequest("u1", testUpgradeTo))
	want := "the signature on the SHA256SUMS of Hatchyard v0.3.12 does not show that this project's release workflow made it for v0.3.12 (no matching certificate identity). Nothing was changed."
	if got.State != "failed" || got.Message != want {
		t.Fatalf("final %+v", got)
	}
	h.sigErr = nil
	delete(h.served, testUpgradeTo+"/SHA256SUMS.sigstore.json")
	got = h.runOne(t, upgradeRequest("u2", testUpgradeTo))
	if got.State != "failed" || got.Message != "Hatchyard v0.3.12 has no SHA256SUMS.sigstore.json to download: check that the release exists. Nothing was changed." {
		t.Fatalf("final %+v", got)
	}
	h.assertNothingChanged(t)
	if len(h.runs) != 0 {
		t.Fatalf("ran %v", h.runs)
	}
}

// With the real signature check: a real release's SHA256SUMS and bundle
// (v0.3.13, recorded) pass, and the download is then checked against
// them; changed checksums do not pass.
func TestAgentUpgradeRealSignature(t *testing.T) {
	h := newUpgradeHarness(t)
	agentUpgradeDeps.verifySums = release.VerifySums
	sums := readText(t, filepath.Join("..", "release", "testdata", "v0.3.13", "SHA256SUMS"))
	bundle := readText(t, filepath.Join("..", "release", "testdata", "v0.3.13", "SHA256SUMS.sigstore.json"))
	h.served = map[string]string{
		"v0.3.13/SHA256SUMS":                    sums,
		"v0.3.13/SHA256SUMS.sigstore.json":      bundle,
		"v0.3.13/hatchyard_v0.3.13_linux_amd64": "hatchyard v0.3.13\nnot the real program\n",
	}
	got := h.runOne(t, upgradeRequest("u1", "v0.3.13"))
	if got.State != "failed" || got.Message != "The downloaded hatchyard_v0.3.13_linux_amd64 does not match its checksum in the release's SHA256SUMS, so nothing was changed. Send the upgrade again; if it keeps failing, report it." {
		t.Fatalf("real signature, fake program: %+v", got)
	}
	h.served["v0.3.13/SHA256SUMS"] = strings.Replace(sums, "e42e8d", "000000", 1)
	got = h.runOne(t, upgradeRequest("u2", "v0.3.13"))
	if got.State != "failed" || !strings.HasPrefix(got.Message, "the signature on the SHA256SUMS of Hatchyard v0.3.13 does not show") {
		t.Fatalf("changed checksums: %+v", got)
	}
	h.assertNothingChanged(t)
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
	want := "hatchyard upgrade with v0.3.12 failed (exit status 1), so the hatchyard from before (v0.3.10) was put back in " + h.exe + ". The gateway may have been partly upgraded. Fix the cause shown below, then send the upgrade again."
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
	got := h.runOne(t, upgradeRequest("u1", "v0.3.9"))
	if got.State != "failed" || got.Message != "v0.3.9 is older than v0.3.10, which the installer agent on this server runs. Hatchyard is not moved back to an older release, so nothing was run." {
		t.Fatalf("older: %+v", got)
	}
	if got := h.runOne(t, upgradeRequest("u2", "v0.3.12; rm -rf /")); got.State != "failed" || got.Message != "The upgrade request's version is not a Hatchyard release such as v0.3.12, so nothing was run." {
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

// A read-only program, one that is not a plain file, or one in a folder
// others may change, is not replaced.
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
	agentUpgradeDeps.checkFolder = func(dir string) error {
		if dir != h.bin {
			t.Errorf("checked %s", dir)
		}
		return errors.New(dir + " may be changed by users other than root (mode 777)")
	}
	got = h.runOne(t, upgradeRequest("u2", testUpgradeTo))
	if got.State != "failed" || got.Message != "The folder of the installer agent's program is not safe to replace it in: "+h.bin+" may be changed by users other than root (mode 777). So nothing was changed. Upgrade this server by hand." {
		t.Fatalf("folder others may change: %+v", got)
	}
	agentUpgradeDeps.checkFolder = func(string) error { return nil }
	agentDeps.executable = func() (string, error) { return h.bin, nil }
	got = h.runOne(t, upgradeRequest("u3", testUpgradeTo))
	if got.State != "failed" || got.Message != "The installer agent's program "+h.bin+" is not a plain file, so it is not replaced and nothing was changed. Upgrade this server by hand." {
		t.Fatalf("folder: %+v", got)
	}
	h.assertNothingChanged(t)
	if len(h.verified) != 0 {
		t.Fatal("downloaded for a program it cannot replace")
	}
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

// When an agent run by hand cannot restart in place, it exits with an
// error.
func TestAgentUpgradeRestartFailureExits(t *testing.T) {
	h := newUpgradeHarness(t)
	agentUpgradeDeps.reexec = func(string, []string, []string) error { return errors.New("exec format error") }
	code, _, errOut := h.runToRestart(t, upgradeRequest("u1", testUpgradeTo))
	if code != 1 || !strings.Contains(errOut, "could not restart into the new hatchyard at "+h.exe+" (exec format error)") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if finals := h.q.finalUpdates(); len(finals) != 1 || finals[0].State != "done" {
		t.Fatalf("finals %+v", finals)
	}
}

// Under systemd the agent does not replace itself: once the request is
// reported done, it writes the start check's marker and exits with an
// error so systemd starts the new program. The new agent removes the
// marker once it reached the gateway.
func TestAgentUpgradeUnderSystemdExitsForAFreshStart(t *testing.T) {
	h := newUpgradeHarness(t)
	agentUpgradeDeps.underSystemd = func() bool { return true }
	code, _, errOut := h.runToRestart(t, upgradeRequest("u1", testUpgradeTo))
	if code != 1 || !strings.Contains(errOut, "hatchyard agent: stopping, so systemd starts the new hatchyard at "+h.exe+".") {
		t.Fatalf("exit %d stderr %q", code, errOut)
	}
	if len(h.reexecs) != 0 {
		t.Fatalf("replaced itself under systemd: %v", h.reexecs)
	}
	if finals := h.q.finalUpdates(); len(finals) != 1 || finals[0].State != "done" || h.q.nextCalls != 1 {
		t.Fatalf("finals %+v, next calls %d", finals, h.q.nextCalls)
	}
	m, err := loadUpgradeMarker(h.dir)
	if err != nil || m == nil || *m != (upgradeMarker{Version: testUpgradeTo, Backup: h.previous}) {
		t.Fatalf("marker %+v, %v", m, err)
	}

	// The new agent reaches the gateway: the marker goes.
	Version = testUpgradeTo
	got := h.runOne(t, upgradeRequest("u2", testUpgradeTo))
	if got.State != "done" || fileExists(filepath.Join(h.dir, upgradeMarkerFile)) {
		t.Fatalf("final %+v; marker left: %v", got, fileExists(filepath.Join(h.dir, upgradeMarkerFile)))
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
		"long line":   {list: strings.Repeat("x", 70000) + "\n", err: "could not be read"},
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
// the agent is its parent. It says the agent restarts only when the agent
// swapped its program first (agentSwappedVar=1); on a same-version upgrade
// (agentSwappedVar=0) the agent keeps running, and it says so. An older
// agent sets no variable: then a stale agent has swapped its program.
func TestAgentRestartLeftToTheAgentThatAskedForTheUpgrade(t *testing.T) {
	const restarts = "The installer agent started this upgrade; it restarts itself into v0.3.12 once it has reported it.\n"
	const keeps = "The installer agent started this upgrade with the program it already runs, so it keeps running and is not restarted.\n"
	const keepsUnit = "The installer agent started this upgrade with the program it already runs, so it keeps running and is not restarted. Its service settings changed; to use them, once the upgrade has been reported run: sudo systemctl restart " + agentUnitName + "\n"
	saved := agentRestartDeps
	t.Cleanup(func() { agentRestartDeps = saved })
	savedVersion := Version
	Version = "v0.3.12"
	t.Cleanup(func() { Version = savedVersion })
	for _, c := range []struct {
		name        string
		swapped     string
		stale       bool
		unitChanged bool
		want        string
	}{
		{"swapped", "1", false, false, restarts},
		{"same version", "0", true, false, keeps},
		{"same version, unit changed", "0", false, true, keepsUnit},
		{"older agent, swapped", "", true, false, restarts},
		{"older agent, same version", "", false, false, keeps},
	} {
		t.Run(c.name, func(t *testing.T) {
			svc := &fakeAgentService{state: runningAgent(), stale: c.stale}
			agentRestartDeps.service = svc
			agentRestartDeps.ppid = func() int { return 4242 }
			agentRestartDeps.getenv = func(k string) string {
				if k == agentSwappedVar {
					return c.swapped
				}
				return ""
			}
			agentRestartDeps.tryLock = func(string) (func(), error) {
				t.Fatal("the lock was taken")
				return nil, nil
			}
			if !upgradeStartedByAgent() {
				t.Fatal("not seen as started by the agent")
			}
			var stdout bytes.Buffer
			restartAgentAfterUpgrade(IO{Stdout: &stdout, Stderr: io.Discard}, t.TempDir(), func(string) {}, c.unitChanged)
			if svc.restarts != 0 || stdout.String() != c.want {
				t.Fatalf("restarts %d stdout %q", svc.restarts, stdout.String())
			}
		})
	}
	agentRestartDeps.service = &fakeAgentService{state: runningAgent()}
	agentRestartDeps.ppid = func() int { return 1 }
	if upgradeStartedByAgent() {
		t.Fatal("an upgrade run by hand was seen as started by the agent")
	}
}

// The upgrade request reports what the platform upgrade did to each
// building block with a newer version, in its blocks and in its message.
// What an earlier upgrade left in the file is never reported again.
func TestAgentUpgradeReportsBuildingBlocks(t *testing.T) {
	h := newUpgradeHarness(t)
	Version = testUpgradeTo
	if err := os.WriteFile(h.exe, []byte(testNewProgram), 0o755); err != nil {
		t.Fatal(err)
	}
	h.blockReport = []gateway.BlockUpgrade{
		{Bundle: "gitea", From: "1.22.6 revision 5", To: "1.22.6 revision 6", State: "upgraded"},
		{Bundle: "jenkins", From: "2.580.3 revision 5", To: "2.580.3 revision 6", State: "failed", Message: "The chart did not install. It keeps running 2.580.3 revision 5. Fix the cause, then run: hatchyard upgrade jenkins"},
	}
	got := h.runOne(t, upgradeRequest("u1", testUpgradeTo))
	if got.State != "done" || len(got.Blocks) != 2 || got.Blocks[1].State != "failed" || got.Blocks[1].Bundle != "jenkins" ||
		!strings.Contains(got.Message, "Building blocks upgraded: gitea to 1.22.6 revision 6.") ||
		!strings.Contains(got.Message, "Building blocks NOT upgraded, still on their old version: jenkins;") {
		t.Fatalf("final %+v", got)
	}

	// The next upgrade writes nothing: the old file is not reported.
	h.blockReport = nil
	got = h.runOne(t, upgradeRequest("u2", testUpgradeTo))
	if got.State != "done" || len(got.Blocks) != 0 || got.Message != "Hatchyard on this server runs v0.3.12; its hatchyard upgrade ran again." {
		t.Fatalf("final %+v", got)
	}
}
