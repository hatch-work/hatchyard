package cli

// After hatchyard upgrade has updated the gateway, the installer agent
// service is restarted, so it runs the new program and not the old one it
// still holds in memory.

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/bundles"
)

const (
	// agentRestartWait is how long hatchyard upgrade waits for a running
	// install to finish before it restarts the agent.
	agentRestartWait = 10 * time.Minute
	// agentRestartPoll is how often it looks again while it waits.
	agentRestartPoll = 5 * time.Second
)

// agentUnitState is what systemd says about the agent's service.
type agentUnitState struct {
	// Systemd is false when this machine does not run systemd.
	Systemd bool
	// Present is false when there is no hatchyard-agent unit.
	Present bool
	Active  bool
	// PID is the agent's process, when it runs.
	PID int
}

// agentService is the agent's systemd service, as hatchyard upgrade sees it.
// Tests replace it.
type agentService interface {
	Status() (agentUnitState, error)
	// Stale reports whether the program the process pid runs was replaced
	// on disk since it started.
	Stale(pid int) (bool, error)
	Restart() error
}

// agentRestartDeps is what the agent restart does to the outside world.
var agentRestartDeps = struct {
	service agentService
	// tryLock takes the installer lock once, without waiting.
	tryLock func(dir string) (func(), error)
	sleep   func(d time.Duration)
	now     func() time.Time
	wait    time.Duration
	poll    time.Duration
	// ppid is this process's parent: the agent, when an upgrade request
	// runs this upgrade.
	ppid func() int
	// getenv reads agentSwappedVar, which the agent sets for the upgrade
	// it runs.
	getenv func(string) string
}{
	service: systemdAgent{},
	tryLock: func(dir string) (func(), error) { return fileLock(dir)(bundles.InstallLock) },
	sleep:   time.Sleep,
	now:     time.Now,
	wait:    agentRestartWait,
	poll:    agentRestartPoll,
	ppid:    os.Getppid,
	getenv:  os.Getenv,
}

// restartAgentAfterUpgrade restarts the installer agent service when it
// runs and its program file was replaced since it started, or its unit was
// rewritten (unitChanged: refreshAgentUnit). The agent takes the installer
// lock for every install it runs, so the restart waits until the lock is
// free (up to agentRestartWait) and happens while holding it: an install is
// never cut in half. Nothing here fails the upgrade; when the agent cannot
// be restarted, it says what to run instead.
func restartAgentAfterUpgrade(io IO, dir string, log func(string), unitChanged bool) {
	d := agentRestartDeps
	later := "sudo systemctl restart " + agentUnitName
	st, err := d.service.Status()
	switch {
	case err != nil:
		fmt.Fprintf(io.Stdout, "Could not ask systemd about the installer agent: %s If it runs as a service, restart it so it runs %s: %s\n", sentence(err), Version, later)
		return
	case !st.Systemd:
		fmt.Fprintf(io.Stdout, "This machine does not run systemd, so the installer agent was not restarted. If you run it yourself (hatchyard agent), stop it and start it again so it runs %s.\n", Version)
		return
	case !st.Present:
		fmt.Fprintf(io.Stdout, "The installer agent is not set up as a service here, so it was not restarted. If you run it yourself (hatchyard agent), stop it and start it again so it runs %s.\n", Version)
		return
	case !st.Active || st.PID <= 0:
		fmt.Fprintf(io.Stdout, "The installer agent service is not running; it runs %s when it next starts.\n", Version)
		return
	case d.ppid != nil && st.PID == d.ppid():
		// An upgrade request: the agent waits for this run and reports it.
		// Restarting it from here would stop this run with it. It restarts
		// itself only when it put a new program in place first.
		if agentSwappedProgram(d.service, st.PID) {
			fmt.Fprintf(io.Stdout, "The installer agent started this upgrade; it restarts itself into %s once it has reported it.\n", Version)
			return
		}
		msg := "The installer agent started this upgrade with the program it already runs, so it keeps running and is not restarted."
		if unitChanged {
			msg += " Its service settings changed; to use them, once the upgrade has been reported run: " + later
		}
		fmt.Fprintln(io.Stdout, msg)
		return
	}
	stale, err := d.service.Stale(st.PID)
	if err != nil {
		fmt.Fprintf(io.Stdout, "Could not check which program the installer agent runs: %s To be sure it runs %s, run: %s\n", sentence(err), Version, later)
		return
	}
	if !stale && !unitChanged {
		fmt.Fprintln(io.Stdout, "The installer agent already runs this program; it was not restarted.")
		return
	}

	deadline := d.now().Add(d.wait)
	waited := false
	var unlock func()
	for {
		unlock, err = d.tryLock(dir)
		if err == nil {
			break
		}
		if !errors.Is(err, bundles.ErrLocked) {
			fmt.Fprintf(io.Stdout, "The installer agent was not restarted: %s When nothing else runs, run: %s\n", sentence(err), later)
			return
		}
		if !d.now().Before(deadline) {
			fmt.Fprintf(io.Stdout, "The installer agent was not restarted, because an install was still running after %d minutes. When it has finished, run: %s\n", int(d.wait.Minutes()), later)
			return
		}
		if !waited {
			log(fmt.Sprintf("Waiting for the install that is running now to finish before restarting the installer agent (up to %d minutes)…", int(d.wait.Minutes())))
			waited = true
		}
		d.sleep(d.poll)
	}
	defer unlock()
	if err := d.service.Restart(); err != nil {
		fmt.Fprintf(io.Stdout, "Could not restart the installer agent: %s It still runs the old program; run: %s\n", sentence(err), later)
		return
	}
	if !stale {
		fmt.Fprintln(io.Stdout, "Restarted the installer agent so it runs with its new service settings.")
		return
	}
	fmt.Fprintf(io.Stdout, "Restarted the installer agent so it runs %s.\n", Version)
}

// systemdAgent is the real agent service. Every systemctl call has a fixed
// argv; nothing a person typed is passed to it.
type systemdAgent struct{}

func (systemdAgent) Status() (agentUnitState, error) {
	// The check sd_booted(3) makes: systemd runs when this folder exists.
	if runtime.GOOS != "linux" {
		return agentUnitState{}, nil
	}
	if fi, err := os.Stat("/run/systemd/system"); err != nil || !fi.IsDir() {
		return agentUnitState{}, nil
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return agentUnitState{}, nil
	}
	out, err := exec.Command("systemctl", "show", "--property=LoadState,ActiveState,MainPID", agentUnitName+".service").Output()
	if err != nil {
		return agentUnitState{}, fmt.Errorf("systemctl show %s failed: %v", agentUnitName, err)
	}
	return parseAgentUnitState(string(out)), nil
}

// parseAgentUnitState reads systemctl show's KEY=value lines.
func parseAgentUnitState(out string) agentUnitState {
	st := agentUnitState{Systemd: true}
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "LoadState":
			st.Present = v != "" && v != "not-found"
		case "ActiveState":
			st.Active = v == "active"
		case "MainPID":
			st.PID, _ = strconv.Atoi(v)
		}
	}
	return st
}

// Stale compares the file the process runs (/proc/<pid>/exe, which still
// points at the old file after it was replaced) with the file now at that
// path. Installing a new hatchyard puts a new file there, so the two differ.
func (systemdAgent) Stale(pid int) (bool, error) {
	exe := filepath.Join("/proc", strconv.Itoa(pid), "exe")
	link, err := os.Readlink(exe)
	if err != nil {
		return false, fmt.Errorf("could not read %s: %v; run hatchyard upgrade with sudo", exe, err)
	}
	running, err := os.Stat(exe)
	if err != nil {
		return false, fmt.Errorf("could not read %s: %v", exe, err)
	}
	path := strings.TrimSuffix(link, " (deleted)")
	onDisk, err := os.Stat(path)
	if err != nil {
		return false, fmt.Errorf("the agent's program %s is gone: %v", path, err)
	}
	return !os.SameFile(running, onDisk), nil
}

func (systemdAgent) Restart() error {
	out, err := exec.Command("systemctl", "restart", agentUnitName).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%v: %s", err, msg)
		}
		return err
	}
	return nil
}

// agentSwappedVar is set by the installer agent for the hatchyard upgrade
// an upgrade request runs: "1" when the agent put a new hatchyard in place
// first and restarts into it once it has reported the request, "0" when
// the program stayed as it was and the agent keeps running.
const agentSwappedVar = "HATCHYARD_AGENT_SWAPPED"

// agentSwappedProgram reports whether the agent with pid, which runs this
// upgrade, put a new program in place first and so restarts itself. An
// agent from before agentSwappedVar does not set it; then the agent swapped
// its program if it no longer runs the file on disk.
func agentSwappedProgram(svc agentService, pid int) bool {
	getenv := agentRestartDeps.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	switch getenv(agentSwappedVar) {
	case "1":
		return true
	case "0":
		return false
	}
	stale, err := svc.Stale(pid)
	return err == nil && stale
}

// upgradeStartedByAgent says the installer agent runs this upgrade: the
// agent's service runs and its process is this one's parent.
func upgradeStartedByAgent() bool {
	d := agentRestartDeps
	if d.ppid == nil {
		return false
	}
	st, err := d.service.Status()
	return err == nil && st.Systemd && st.Present && st.Active && st.PID > 0 && st.PID == d.ppid()
}
