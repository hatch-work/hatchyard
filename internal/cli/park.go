package cli

// hatchyard park: stop this server and keep its data disk
// (docs/specs/2026-12-11-hatchyard-keep-disk.md). Every app stops gently,
// then k3s; the setup record on the disk is written with k3s stopped; the
// disk is flushed and unmounted. Nothing is deleted. The server can then be
// deleted and the disk kept; up --data-disk auto brings it back, on this
// machine or a new one.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/datadisk"
	"github.com/hatch-work/hatchyard/internal/setuprecord"
)

func init() {
	Register(Command{Name: "park", Summary: "Stop this server and keep its data disk, so the server can be deleted and brought back later", Run: runPark})
}

// parkDeps is what park does to the machine. Tests replace it.
var parkDeps = struct {
	// k3sActive says k3s runs.
	k3sActive func(ctx context.Context) bool
	// stopApps stops every app gently, then k3s and its containers.
	stopApps func(ctx context.Context, dir string, log func(string)) error
	// stopAgent stops the installer agent's service, when it runs.
	stopAgent func() error
	// unmount flushes and unmounts k3s's storage and the data disk.
	unmount func(ctx context.Context, log func(string)) error
	// etcd says k3s keeps its state in embedded etcd.
	etcd func(dir string) bool
}{
	k3sActive: func(ctx context.Context) bool { return datadisk.New(nil).K3sActive(ctx) },
	stopApps: func(ctx context.Context, dir string, log func(string)) error {
		mv, err := newMover(dir, log)
		if err != nil {
			return err
		}
		return mv.Stop(ctx)
	},
	stopAgent: func() error {
		if !fileExists(agentDeps.unitPath) {
			return nil
		}
		return agentDeps.systemctl("stop", agentUnitName)
	},
	unmount: func(ctx context.Context, log func(string)) error { return datadisk.New(log).Unmount(ctx) },
	etcd:    func(dir string) bool { return recordDeps.paths(dir).Etcd() },
}

// startAgainLine says how to bring a parked server back.
const startAgainLine = "To start it again, on this machine or a new one with this disk attached: sudo hatchyard up --data-disk auto (a new machine asks for the recovery key)."

func runPark(args []string, io IO) int {
	fs := newFlagSet("park", io)
	var f installFlags
	f.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail2(io, fmt.Sprintf("park does not take %q; run: sudo hatchyard park", fs.Arg(0)))
	}
	dir := f.dir
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		return fail(io, err)
	}
	if cfg.DataDisk == nil {
		return fail2(io, "This server keeps its apps' data on the root disk, so parking it would not keep the data. Move it to a data disk first: "+moveDataCommand(dir, datadisk.Auto))
	}
	if err := checkDataDiskFlag(datadisk.Auto, cfg.Kubeconfig == cluster.K3sKubeconfig); err != nil {
		return fail2(io, "park: "+err.Error())
	}
	if parkDeps.etcd(dir) {
		return fail2(io, "k3s on this server keeps its state in etcd; park keeps k3s's SQLite datastore only, so this server cannot be parked. Nothing was changed.")
	}
	ctx, stop := installContext()
	defer stop()
	log := stepLogger(io.Stdout)

	// Already parked: k3s stopped and the disk unmounted.
	st, err := diskDeps.status()
	if err != nil {
		return fail(io, err)
	}
	if !st.Mounted && !parkDeps.k3sActive(ctx) {
		if h, err := setuprecord.ReadHeader(recordDeps.layout().SetupRecord()); err == nil && h.Parked {
			fmt.Fprintln(io.Stdout, "This server is already parked.")
		}
		fmt.Fprintln(io.Stdout, "Every app and k3s are stopped and the data disk is unmounted. It is safe to delete this server and keep the disk. "+startAgainLine)
		return 0
	}
	if !st.Mounted || !st.Marker {
		return fail(io, fmt.Errorf("%s Nothing was changed; park stops the apps only once their disk is there", st.Problem(datadisk.DefaultLayout())))
	}
	if _, err := ensureRecoveryKey(io, dir); err != nil {
		return fail(io, err)
	}
	// A lost session does not cut park off half way.
	ignoreHangup()
	unlock, err := fileLock(dir)(bundles.InstallLock)
	if err != nil {
		return fail(io, err)
	}
	defer unlock()
	again := "sudo hatchyard park"
	if dir != systemConfigDir {
		again += " --config-dir " + shellWord(dir)
	}
	startLine := "The apps stay stopped; to start them here again: sudo hatchyard up --data-disk auto"

	// What the cluster says, while it still answers.
	facts := gatherFacts(ctx, dir, cfg)
	log("Stopping the installer agent, so it takes no request while the server parks…")
	if err := parkDeps.stopAgent(); err != nil {
		return fail(io, fmt.Errorf("could not stop the installer agent (%s). Nothing else was changed; run again: %s", sentence(err), again))
	}
	if err := parkDeps.stopApps(ctx, dir, log); err != nil {
		return fail(io, fmt.Errorf("%s Run again: %s. %s", sentence(err), again, startLine))
	}
	log("Writing the setup record to the data disk…")
	if err := writeSetupRecord(ctx, dir, cfg, true, &facts); err != nil {
		if errors.Is(err, errNoRecoveryKey) {
			err = errors.New("this server has no recovery key")
		}
		return fail(io, fmt.Errorf("%s The setup record was not written, so the server is not parked: do not delete it. Fix this, then run again: %s. %s", sentence(err), again, startLine))
	}
	log("Unmounting the data disk…")
	if err := parkDeps.unmount(ctx, log); err != nil {
		return fail(io, fmt.Errorf("%s The setup record is written and every app is stopped, but the disk is still mounted: do not delete the server yet. Run again: %s", sentence(err), again))
	}
	fmt.Fprintf(io.Stdout, "\nThis server is parked: every app and k3s are stopped, the setup record on the data disk is up to date, and the disk is unmounted. Nothing was deleted.\n")
	fmt.Fprintln(io.Stdout, "It is now safe to delete this server and keep the data disk: while the server is gone, only the disk costs anything.")
	fmt.Fprintln(io.Stdout, startAgainLine)
	return 0
}
