package cli

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/bundles"
)

// fakeAgentService is the agent's systemd service in tests. The zero value
// is a machine without systemd.
type fakeAgentService struct {
	state    agentUnitState
	stale    bool
	restarts int
	// lockedAtRestart is whether the installer lock was held at the restart.
	lockedAtRestart bool
	held            *bool
}

func (f *fakeAgentService) Status() (agentUnitState, error) { return f.state, nil }
func (f *fakeAgentService) Stale(int) (bool, error)         { return f.stale, nil }
func (f *fakeAgentService) Restart() error {
	f.restarts++
	if f.held != nil {
		f.lockedAtRestart = *f.held
	}
	return nil
}

// agentRestartCase runs restartAgentAfterUpgrade with svc and an agent that
// holds the installer lock for its first busyTries tries.
func agentRestartCase(t *testing.T, svc *fakeAgentService, busyTries int) (out, logs string, tries int) {
	t.Helper()
	saved := agentRestartDeps
	t.Cleanup(func() { agentRestartDeps = saved })
	savedVersion := Version
	Version = "v0.3.7"
	t.Cleanup(func() { Version = savedVersion })

	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	held := false
	svc.held = &held
	agentRestartDeps.service = svc
	agentRestartDeps.ppid = func() int { return 1 }
	agentRestartDeps.now = func() time.Time { return now }
	agentRestartDeps.sleep = func(d time.Duration) { now = now.Add(d) }
	agentRestartDeps.wait = 10 * time.Minute
	agentRestartDeps.poll = 5 * time.Second
	agentRestartDeps.tryLock = func(string) (func(), error) {
		tries++
		if tries <= busyTries {
			return nil, &lockBusyError{path: "hatchyard.lock"}
		}
		held = true
		return func() { held = false }, nil
	}
	var stdout, stderr bytes.Buffer
	restartAgentAfterUpgrade(IO{Stdout: &stdout, Stderr: &stderr}, t.TempDir(), func(s string) { logs += s + "\n" }, false)
	if held {
		t.Fatal("the installer lock was left held")
	}
	return stdout.String(), logs, tries
}

func runningAgent() agentUnitState {
	return agentUnitState{Systemd: true, Present: true, Active: true, PID: 4242}
}

func TestAgentRestartWhenIdle(t *testing.T) {
	svc := &fakeAgentService{state: runningAgent(), stale: true}
	out, logs, _ := agentRestartCase(t, svc, 0)
	if svc.restarts != 1 || !svc.lockedAtRestart {
		t.Fatalf("restarts %d, lock held %v", svc.restarts, svc.lockedAtRestart)
	}
	if out != "Restarted the installer agent so it runs v0.3.7.\n" || logs != "" {
		t.Fatalf("stdout %q logs %q", out, logs)
	}
}

func TestAgentRestartWaitsForInstall(t *testing.T) {
	svc := &fakeAgentService{state: runningAgent(), stale: true}
	out, logs, tries := agentRestartCase(t, svc, 3)
	if svc.restarts != 1 || !svc.lockedAtRestart || tries != 4 {
		t.Fatalf("restarts %d, lock held %v, tries %d", svc.restarts, svc.lockedAtRestart, tries)
	}
	if strings.Count(logs, "Waiting for the install") != 1 || !strings.Contains(logs, "up to 10 minutes") {
		t.Fatalf("logs %q", logs)
	}
	if !strings.Contains(out, "Restarted the installer agent so it runs v0.3.7.") {
		t.Fatalf("stdout %q", out)
	}
}

func TestAgentRestartGivesUpWhenStillBusy(t *testing.T) {
	svc := &fakeAgentService{state: runningAgent(), stale: true}
	out, logs, tries := agentRestartCase(t, svc, 1<<30)
	if svc.restarts != 0 {
		t.Fatalf("restarted %d times during an install", svc.restarts)
	}
	// 10 minutes of 5-second looks, and the first one.
	if tries != 121 {
		t.Fatalf("tried the lock %d times", tries)
	}
	if !strings.Contains(logs, "Waiting for the install") ||
		!strings.Contains(out, "an install was still running after 10 minutes") ||
		!strings.Contains(out, "run: sudo systemctl restart hatchyard-agent") {
		t.Fatalf("stdout %q logs %q", out, logs)
	}
}

func TestAgentRestartNoUnit(t *testing.T) {
	svc := &fakeAgentService{state: agentUnitState{Systemd: true}, stale: true}
	out, _, tries := agentRestartCase(t, svc, 0)
	if svc.restarts != 0 || tries != 0 {
		t.Fatalf("restarts %d, lock tries %d", svc.restarts, tries)
	}
	if !strings.Contains(out, "not set up as a service here") || !strings.Contains(out, "so it runs v0.3.7") {
		t.Fatalf("stdout %q", out)
	}
}

func TestAgentRestartSameProgram(t *testing.T) {
	svc := &fakeAgentService{state: runningAgent(), stale: false}
	out, _, tries := agentRestartCase(t, svc, 0)
	if svc.restarts != 0 || tries != 0 {
		t.Fatalf("restarts %d, lock tries %d", svc.restarts, tries)
	}
	if !strings.Contains(out, "already runs this program") {
		t.Fatalf("stdout %q", out)
	}
}

func TestAgentRestartNoSystemd(t *testing.T) {
	svc := &fakeAgentService{}
	out, _, tries := agentRestartCase(t, svc, 0)
	if svc.restarts != 0 || tries != 0 {
		t.Fatalf("restarts %d, lock tries %d", svc.restarts, tries)
	}
	if !strings.Contains(out, "does not run systemd") || !strings.Contains(out, "hatchyard agent") {
		t.Fatalf("stdout %q", out)
	}
}

func TestAgentRestartServiceStopped(t *testing.T) {
	svc := &fakeAgentService{state: agentUnitState{Systemd: true, Present: true}, stale: true}
	out, _, _ := agentRestartCase(t, svc, 0)
	if svc.restarts != 0 || !strings.Contains(out, "not running; it runs v0.3.7 when it next starts") {
		t.Fatalf("restarts %d stdout %q", svc.restarts, out)
	}
}

func TestAgentRestartLockError(t *testing.T) {
	svc := &fakeAgentService{state: runningAgent(), stale: true}
	saved := agentRestartDeps
	t.Cleanup(func() { agentRestartDeps = saved })
	agentRestartDeps.service = svc
	agentRestartDeps.ppid = func() int { return 1 }
	agentRestartDeps.tryLock = func(string) (func(), error) { return nil, errors.New("could not open hatchyard.lock") }
	var stdout bytes.Buffer
	restartAgentAfterUpgrade(IO{Stdout: &stdout, Stderr: &stdout}, t.TempDir(), func(string) {}, false)
	if svc.restarts != 0 || !strings.Contains(stdout.String(), "was not restarted: could not open hatchyard.lock.") {
		t.Fatalf("restarts %d stdout %q", svc.restarts, stdout.String())
	}
}

func TestParseAgentUnitState(t *testing.T) {
	got := parseAgentUnitState("LoadState=loaded\nActiveState=active\nMainPID=812\n")
	if got != (agentUnitState{Systemd: true, Present: true, Active: true, PID: 812}) {
		t.Fatalf("%+v", got)
	}
	got = parseAgentUnitState("LoadState=not-found\nActiveState=inactive\nMainPID=0\n")
	if got != (agentUnitState{Systemd: true}) {
		t.Fatalf("%+v", got)
	}
}

// hatchyard upgrade restarts the agent after the gateway, with the
// installer lock free again for it to take.
func TestUpgradeGatewayRestartsAgent(t *testing.T) {
	installFakes(t)
	dir := t.TempDir()
	writeInstall(t, dir, nil)
	svc := &fakeAgentService{state: runningAgent(), stale: true}
	saved := agentRestartDeps
	t.Cleanup(func() { agentRestartDeps = saved })
	agentRestartDeps.service = svc
	agentRestartDeps.ppid = func() int { return 1 }
	agentRestartDeps.sleep = func(time.Duration) { t.Fatal("waited for a lock that hatchyard upgrade itself held") }
	code, out, errOut := run(t, "upgrade", "--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--config-dir", dir)
	if code != 0 || svc.restarts != 1 || !strings.Contains(out, "Restarted the installer agent so it runs ") {
		t.Fatalf("exit %d restarts %d stdout %q stderr %q", code, svc.restarts, out, errOut)
	}
	// The lock is free again afterwards.
	unlock, err := fileLock(dir)(bundles.InstallLock)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

// A rewritten unit restarts an agent that already runs this program, so
// it runs under the new unit.
func TestAgentRestartWhenOnlyTheUnitChanged(t *testing.T) {
	svc := &fakeAgentService{state: runningAgent(), stale: false}
	saved := agentRestartDeps
	t.Cleanup(func() { agentRestartDeps = saved })
	agentRestartDeps.service = svc
	agentRestartDeps.ppid = func() int { return 1 }
	agentRestartDeps.tryLock = func(string) (func(), error) { return func() {}, nil }
	var stdout bytes.Buffer
	restartAgentAfterUpgrade(IO{Stdout: &stdout, Stderr: &stdout}, t.TempDir(), func(string) {}, true)
	if svc.restarts != 1 || stdout.String() != "Restarted the installer agent so it runs with its new service settings.\n" {
		t.Fatalf("restarts %d stdout %q", svc.restarts, stdout.String())
	}
}
