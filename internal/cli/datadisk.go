package cli

// The data disk (internal/datadisk, docs/install.md "A data disk"): up and
// upgrade take --data-disk; move-data brings the data of a server set up
// without one onto it, and back (--undo); grow-data makes the file system
// fill a disk made bigger.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/hatch-work/hatchyard/internal/backup"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/datadisk"
)

func init() {
	Register(Command{Name: "move-data", Summary: "Move the apps' data to an attached data disk (move-data --data-disk auto), or back (--undo)", Run: runMoveData})
	Register(Command{Name: "grow-data", Summary: "Grow the data disk's file system after the disk was made bigger", Run: runGrowData})
}

// dataDiskUsage is the --data-disk flag's help.
const dataDiskUsage = "keep every app's data on this attached disk: auto (the one empty extra disk) or its path, such as /dev/disk/by-id/<name>. Hatchyard formats it only when it is empty (docs/install.md, A data disk)"

// moveStateFile keeps a move's progress in the config dir.
const moveStateFile = "data-move.json"

// diskDeps is what the data disk does to the machine. Tests replace it.
var diskDeps = struct {
	// ensure sets the disk up (spec: auto or a path) and returns it for
	// the settings; uuid, when set, is the disk the server already has.
	ensure func(ctx context.Context, spec, uuid string, log func(string)) (*config.DataDisk, error)
	grow   func(ctx context.Context, uuid string, log func(string)) error
	// peek lets look read the disk (spec) before anything on the machine
	// changes, at a read-only mount; found is false for a blank disk,
	// which is not looked at (datadisk.Manager.Peek).
	peek   func(ctx context.Context, spec string, look func(root string) error) (found bool, err error)
	status func() (datadisk.State, error)
	goos   func() string
	euid   func() int
}{
	ensure: func(ctx context.Context, spec, uuid string, log func(string)) (*config.DataDisk, error) {
		d, err := datadisk.New(log).Ensure(ctx, spec, uuid)
		if err != nil {
			return nil, err
		}
		return &config.DataDisk{Device: d.Name(), UUID: d.UUID}, nil
	},
	grow: func(ctx context.Context, uuid string, log func(string)) error {
		return datadisk.New(log).Grow(ctx, uuid)
	},
	peek: func(ctx context.Context, spec string, look func(root string) error) (bool, error) {
		return datadisk.New(nil).Peek(ctx, spec, look)
	},
	status: func() (datadisk.State, error) { return datadisk.New(nil).Status() },
	goos:   func() string { return upDeps.goos() },
	euid:   func() int { return upDeps.euid() },
}

// checkDataDiskFlag refuses --data-disk where it cannot work: anywhere but
// k3s on this Linux server, run as root.
func checkDataDiskFlag(spec string, onK3s bool) error {
	switch {
	case spec == "":
		return nil
	case !onK3s:
		return errors.New("--data-disk is for k3s on this server: it puts k3s's storage on the disk. With --kubeconfig, the cluster's storage is its own")
	case diskDeps.goos() != "linux":
		return errors.New("--data-disk needs Linux")
	case diskDeps.euid() != 0:
		return errors.New("--data-disk formats and mounts a disk, so it needs root (try: sudo hatchyard …)")
	case spec != datadisk.Auto && !strings.HasPrefix(spec, "/dev/"):
		return fmt.Errorf("--data-disk takes auto or a block device's path such as /dev/disk/by-id/<name>, not %q", spec)
	}
	return nil
}

// upgradeDataDisk is upgrade's part: the disk the server has is checked
// and set up again where something drifted (fstab, the drop-in, a mount),
// then grown to fill a disk made bigger. A disk named for a server that
// has none is move-data's.
func upgradeDataDisk(ctx context.Context, cfg *config.Install, dir, spec string, log func(string)) (*config.DataDisk, error) {
	onK3s := cfg.Kubeconfig == cluster.K3sKubeconfig
	if err := checkDataDiskFlag(spec, onK3s); err != nil {
		return nil, err
	}
	saved := cfg.DataDisk
	if saved == nil {
		if spec != "" {
			return nil, fmt.Errorf("This server's apps keep their data on the root disk. Moving it to the data disk stops every app for a few minutes; do it with: %s", moveDataCommand(dir, spec))
		}
		return nil, nil
	}
	if !onK3s || diskDeps.goos() != "linux" {
		return saved, nil
	}
	if diskDeps.euid() != 0 {
		log("Not checking the data disk: that needs root (sudo hatchyard upgrade).")
		return saved, nil
	}
	if spec == "" || spec == datadisk.Auto {
		spec = saved.Device
	}
	d, err := diskDeps.ensure(ctx, spec, saved.UUID, log)
	if err != nil {
		return nil, fmt.Errorf("The data disk is not right: %s", sentence(err))
	}
	if err := diskDeps.grow(ctx, d.UUID, log); err != nil {
		log("Could not grow the data disk (" + sentence(err) + "); grow it later with: sudo hatchyard grow-data")
	}
	return d, nil
}

// moveDataCommand is the move-data command for this config dir.
func moveDataCommand(dir, spec string) string {
	cmd := "sudo hatchyard move-data --data-disk " + shellWord(spec)
	if dir != systemConfigDir {
		cmd += " --config-dir " + shellWord(dir)
	}
	return cmd
}

// undoCommand is the exact command that undoes a move.
func undoCommand(dir string) string {
	cmd := "sudo hatchyard move-data --undo"
	if dir != systemConfigDir {
		cmd += " --config-dir " + shellWord(dir)
	}
	return cmd
}

// ignoreHangup makes this process, and the programs it starts, carry on
// when the session that started it ends. Tests replace it.
// SIGPIPE too: output piped through a program that ended with the session
// (| tee) must not end the move on its next line.
var ignoreHangup = func() { signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE) }

// unfinishedMoveLine is status's line about a move-data run that started
// and has neither finished nor been undone, whether or not the settings
// name a data disk yet; "" when there is none.
func unfinishedMoveLine(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, moveStateFile))
	if err != nil || !datadisk.MoveUnfinished(data) {
		return ""
	}
	return fmt.Sprintf("Moving the apps' data to the data disk has not finished (it was cut off, or it is running now). To finish it: %s. To put everything back as it was: %s", moveDataCommand(dir, datadisk.Auto), undoCommand(dir))
}

// dataDiskLine is status's line about the data disk, and whether it is
// well.
func dataDiskLine(cfg *config.Install) (string, bool) {
	if cfg.DataDisk == nil || diskDeps.goos() != "linux" {
		return "", true
	}
	st, err := diskDeps.status()
	if err != nil {
		return "Data disk: could not look at it (" + sentence(err) + ")", false
	}
	if p := st.Problem(datadisk.DefaultLayout()); p != "" {
		return "Data disk: " + p, false
	}
	line := fmt.Sprintf("Data disk: %s, %d%% used of %s.", cfg.DataDisk.Device, st.Percent(), datadisk.HumanBytes(int64(st.Size)))
	if st.Percent() > datadisk.FullPercent {
		return line + " Make the disk bigger at your server provider, then run: sudo hatchyard grow-data", false
	}
	return line, true
}

// newMover is what move-data does: the disk's steps, with the backup
// and the cluster around them. Tests replace it.
var newMover = func(dir string, log func(string)) (*datadisk.Mover, error) {
	m := datadisk.New(log)
	mv := &datadisk.Mover{Manager: m, StatePath: filepath.Join(dir, moveStateFile), UndoCommand: undoCommand(dir)}
	mv.Snapshot = func(ctx context.Context) error {
		env, err := newBackupEnv(dir, log)
		if err != nil {
			return err
		}
		if err := env.backupNow(ctx, "", false, log); err != nil {
			return fmt.Errorf("%s Nothing was moved", sentence(err))
		}
		return nil
	}
	mv.Drain = func(ctx context.Context) error {
		node, err := soleNode(ctx)
		if err != nil {
			return err
		}
		_, err = m.Host.Run(ctx, "k3s", "kubectl", "--kubeconfig", cluster.K3sKubeconfig, "drain", node,
			"--ignore-daemonsets", "--delete-emptydir-data", "--force", "--disable-eviction", "--timeout=15m")
		if err != nil {
			return fmt.Errorf("could not stop the apps on node %s: %w", node, err)
		}
		return nil
	}
	mv.Uncordon = func(ctx context.Context) error {
		k, err := waitForKube(ctx)
		if err != nil {
			return err
		}
		names, err := k.NodeNames(ctx)
		if err != nil {
			return err
		}
		for _, n := range names {
			if err := k.Uncordon(ctx, n); err != nil {
				return err
			}
		}
		return nil
	}
	mv.WaitApps = func(ctx context.Context) error { return waitAppsRunning(ctx, log) }
	mv.Saved = func(d datadisk.Disk) error {
		return updateInstall(dir, func(in *config.Install) { in.DataDisk = &config.DataDisk{Device: d.Name(), UUID: d.UUID} })
	}
	mv.Forgot = func() error {
		return updateInstall(dir, func(in *config.Install) { in.DataDisk = nil })
	}
	return mv, nil
}

func updateInstall(dir string, change func(*config.Install)) error {
	in, err := config.LoadInstall(dir)
	if err != nil {
		return err
	}
	change(in)
	return config.SaveInstall(dir, in)
}

// nodeNameRe is a node name kubectl may be given.
var nodeNameRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)

// soleNode is the cluster's one node. move-data works on a server of one
// machine: on several, each machine's data is its own.
func soleNode(ctx context.Context) (string, error) {
	k, _, err := cluster.Connect(cluster.K3sKubeconfig)
	if err != nil {
		return "", err
	}
	names, err := k.NodeNames(ctx)
	if err != nil {
		return "", err
	}
	if len(names) != 1 {
		return "", fmt.Errorf("this cluster has %d machines; move-data moves the data of a server of one machine only", len(names))
	}
	if !nodeNameRe.MatchString(names[0]) {
		return "", fmt.Errorf("the node's name %q is not one Hatchyard passes to kubectl", names[0])
	}
	return names[0], nil
}

// kubeWait bounds the wait for k3s to answer after it starts, and appsWait
// the wait for every app to run again.
const (
	kubeWait = 5 * time.Minute
	appsWait = 20 * time.Minute
)

// waitForKube connects to k3s once it answers.
func waitForKube(ctx context.Context) (*cluster.Kube, error) {
	deadline := time.Now().Add(kubeWait)
	for {
		k, _, err := cluster.Connect(cluster.K3sKubeconfig)
		if err == nil {
			if _, err = k.NodeNames(ctx); err == nil {
				return k, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("k3s did not answer within %s (%s). See why with: hatchyard status, and: journalctl -u k3s -n 50", kubeWait, sentence(err))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// waitAppsRunning waits until every workload that should run does.
func waitAppsRunning(ctx context.Context, log func(string)) error {
	k, err := waitForKube(ctx)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(appsWait)
	lastSaid := time.Now()
	for {
		left, err := k.NotRunning(ctx)
		if err == nil && len(left) == 0 {
			log("Every app runs again.")
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("k3s runs, but these have not started within %s: %s. Look at them with: sudo k3s kubectl get pods -A", appsWait, strings.Join(left, ", "))
		}
		if time.Since(lastSaid) >= 30*time.Second && len(left) > 0 {
			lastSaid = time.Now()
			log(fmt.Sprintf("Still starting: %s", strings.Join(left, ", ")))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// copySpeed is what move-data counts on to say how long the apps stop: a
// cloud block disk copies about this much a second. Many small files go
// slower; the copy prints how fast it went.
const copySpeed = 100 << 20

// downtime estimates how long the apps stop for data bytes: the copy, and
// about two minutes to stop and start them.
func downtime(data int64) time.Duration {
	return time.Duration(data/copySpeed)*time.Second + 2*time.Minute
}

func runMoveData(args []string, io IO) int {
	fs := newFlagSet("move-data", io)
	var f installFlags
	f.bind(fs)
	spec := fs.String("data-disk", "", dataDiskUsage)
	undo := fs.Bool("undo", false, "put the data back on the root disk, where it was before the move")
	skipBackup := fs.Bool("skip-backup", false, "move without a backup first (when backups are not set up); the data from before stays on the root disk either way")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail2(io, fmt.Sprintf("move-data does not take %q; run: sudo hatchyard move-data --data-disk auto", fs.Arg(0)))
	}
	if *undo && (*spec != "" || *skipBackup) {
		return fail2(io, "--undo takes no other flag: run sudo hatchyard move-data --undo")
	}
	dir := f.dir
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		return fail(io, err)
	}
	if err := checkDataDiskFlag(datadisk.Auto, cfg.Kubeconfig == cluster.K3sKubeconfig); err != nil {
		return fail2(io, strings.Replace(err.Error(), "--data-disk", "move-data", 1))
	}
	// A lost session does not cut the move off: with the apps stopped, a
	// move that goes on to the end is better than one stopped part way
	// (rsync and kubectl inherit this). Ctrl-C still stops it, and a kill
	// ends rsync with hatchyard (datadisk's procAttr).
	ignoreHangup()
	unlock, err := fileLock(dir)(bundles.InstallLock)
	if err != nil {
		return fail(io, err)
	}
	defer unlock()
	ctx, stop := installContext()
	defer stop()
	log := stepLogger(io.Stdout)
	mv, err := newMover(dir, log)
	if err != nil {
		return fail(io, err)
	}
	o, err := mv.Observe(ctx)
	if err != nil {
		return fail(io, err)
	}
	if *undo {
		steps, err := mv.PlanUndo(o)
		if err != nil {
			return fail(io, err)
		}
		log("Putting the apps' data back on the root disk. The apps stop for a minute or two.")
		if err := mv.Undo(ctx, steps); err != nil {
			return fail(io, fmt.Errorf("%s Then run again: %s", sentence(err), undoCommand(dir)))
		}
		fmt.Fprintf(io.Stdout, "\nDone: the apps' data is on the root disk again, as it was before the move. The data disk is unmounted and left as it was; what the apps wrote after the move is only on it.\n")
		return 0
	}
	if o.OldExists || o.Bound {
		if *spec == "" {
			*spec = datadisk.Auto
		}
	} else if *spec == "" {
		return fail2(io, "move-data needs the disk: sudo hatchyard move-data --data-disk auto, or --data-disk /dev/disk/by-id/<name>")
	}
	if err := checkDataDiskFlag(*spec, true); err != nil {
		return fail2(io, err.Error())
	}
	o.SkipBackup = *skipBackup
	o.Saved = cfg.DataDisk != nil
	steps, err := datadisk.PlanMove(o)
	if errors.Is(err, datadisk.ErrAlreadyMoved) {
		fmt.Fprintln(io.Stdout, err.Error())
		// A server moved by an older move-data has no recovery key and
		// no setup record yet.
		if cfg.DataDisk != nil {
			recordAfterMove(ctx, io, dir, log)
		}
		return 0
	}
	if err != nil {
		return fail(io, err)
	}
	d, err := mv.Choose(ctx, *spec)
	if err != nil {
		return fail(io, err)
	}
	if hasStep(steps, datadisk.StepCopy) {
		if err := moveChecks(ctx, mv, d, steps, dir, o.K3sActive); err != nil {
			return fail(io, err)
		}
	}
	if err := mv.Move(ctx, d, steps); err != nil {
		if datadisk.Complete(err) {
			return fail(io, err)
		}
		return fail(io, fmt.Errorf("%s When it is fixed, run the same command again: it picks up where it stopped. To put everything back as it was: %s", sentence(err), undoCommand(dir)))
	}
	recordAfterMove(ctx, io, dir, log)
	fmt.Fprintf(io.Stdout, "\nDone: every app's data now lives on the data disk (%s).\n", d.Name())
	fmt.Fprintf(io.Stdout, "The data from before is kept, untouched, in %s.\n", mv.Layout.OldStorage())
	fmt.Fprintf(io.Stdout, "To undo the move: %s\n", undoCommand(dir))
	fmt.Fprintf(io.Stdout, "Once you are sure you will not undo it, free the room on the root disk with: sudo rm -rf %s\n", mv.Layout.OldStorage())
	return 0
}

// recordAfterMove gives a server that now keeps its data on a data disk
// what up gives one set up with it: the recovery key (made and shown once
// when there is none) and the setup record on the disk, so the server can
// be parked, or brought back on a new machine if it is lost.
func recordAfterMove(ctx context.Context, io IO, dir string, log func(string)) {
	if _, err := ensureRecoveryKey(io, dir); err != nil {
		log("Could not make the recovery key (" + sentence(err) + "), so no setup record was written to the data disk, and this server could not be brought back from the disk alone. Run again: sudo hatchyard upgrade")
		return
	}
	log("Writing the setup record to the data disk…")
	refreshSetupRecord(ctx, dir, log)
}

func hasStep(steps []datadisk.Step, s datadisk.Step) bool {
	for _, x := range steps {
		if x == s {
			return true
		}
	}
	return false
}

// moveChecks refuses a move before anything changes: a disk too small, no
// rsync, no backups (unless skipped), more than one machine.
func moveChecks(ctx context.Context, mv *datadisk.Mover, d datadisk.Disk, steps []datadisk.Step, dir string, k3sActive bool) error {
	data, err := mv.Host.Tree(mv.Layout.StorageDir)
	if err != nil {
		return fmt.Errorf("could not count the apps' data in %s: %v", mv.Layout.StorageDir, err)
	}
	if err := datadisk.RoomFor(d, data.Bytes); err != nil {
		return err
	}
	if _, err := mv.Host.Run(ctx, "rsync", "--version"); err != nil {
		return errors.New("move-data copies the data with rsync, which is not installed. Install it with: sudo apt-get install rsync")
	}
	if hasStep(steps, datadisk.StepSnapshot) {
		env, err := newBackupEnv(dir, func(string) {})
		if err != nil {
			return err
		}
		if err := env.runner.Load(ctx); errors.Is(err, backup.ErrNotConfigured) {
			return errors.New("Backups are not set up on this server, so move-data cannot take one first. Set them up (hatchyard backup setup --target <file>), or move without one by adding --skip-backup: the data from before the move stays on the root disk either way, untouched, so the move can be undone")
		} else if err != nil {
			return err
		}
	}
	if k3sActive {
		if _, err := soleNode(ctx); err != nil {
			return err
		}
	}
	mv.Log(fmt.Sprintf("Moving %s of app data (%d files) to %s (%s). Every app stops while it is copied: about %s.",
		datadisk.HumanBytes(data.Bytes), data.Files, d.Name(), datadisk.HumanBytes(d.Size), downtime(data.Bytes).Round(time.Minute)))
	return nil
}

func runGrowData(args []string, io IO) int {
	fs := newFlagSet("grow-data", io)
	var f installFlags
	f.bind(fs)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		return fail2(io, fmt.Sprintf("grow-data does not take %q; run: sudo hatchyard grow-data", fs.Arg(0)))
	}
	cfg, err := config.LoadInstall(f.dir)
	if err != nil {
		return fail(io, err)
	}
	if cfg.DataDisk == nil {
		return fail2(io, "This server has no data disk; its apps keep their data on the root disk. To move it to one: sudo hatchyard move-data --data-disk auto")
	}
	if err := checkDataDiskFlag(datadisk.Auto, true); err != nil {
		return fail2(io, strings.Replace(err.Error(), "--data-disk", "grow-data", 1))
	}
	ctx, stop := installContext()
	defer stop()
	if err := diskDeps.grow(ctx, cfg.DataDisk.UUID, stepLogger(io.Stdout)); err != nil {
		return fail(io, err)
	}
	if line, _ := dataDiskLine(cfg); line != "" {
		fmt.Fprintln(io.Stdout, line)
	}
	return 0
}
