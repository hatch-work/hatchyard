package cli

// up --data-disk on a server whose data disk holds a setup record: start
// a parked server again, or bring a lost or parked server back on a new
// machine (docs/specs/2026-12-11-hatchyard-keep-disk.md). k3s's own
// datastore, token and certificates come back from the record, so every
// object comes back as it was, and every claim is bound to its old folder
// on the disk again.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/term"
	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/datadisk"
	"github.com/hatch-work/hatchyard/internal/setuprecord"
)

// restoreMarkerFile is in the config folder while a restore puts files
// back; a run cut off then may put them back again.
const restoreMarkerFile = "restore-in-progress"

// restoreDeps is what a restore and a start do to the machine. Tests
// replace it.
var restoreDeps = struct {
	stdin io.Reader
	// terminal says standard input is a terminal; readSecret reads a line
	// from it without showing it.
	terminal   func() bool
	readSecret func() (string, error)
	// k3sInstalled says k3s is installed; k3sActive that it runs.
	k3sInstalled func() bool
	k3sActive    func(ctx context.Context) bool
	// startK3s starts the installed k3s.
	startK3s func(ctx context.Context) error
	// letAppsRun lets the apps run on the node again and waits for them.
	letAppsRun func(ctx context.Context, log func(string)) error
	// installAgent sets the installer agent up as a service and starts it.
	installAgent func(dir string, io IO) error
	// folderExists says a volume's folder is on the disk.
	folderExists func(folder string) bool
	// running says k3s runs and the data disk is mounted and bound.
	running func(ctx context.Context) bool
}{
	stdin:        os.Stdin,
	terminal:     func() bool { return term.IsTerminal(int(os.Stdin.Fd())) },
	readSecret:   func() (string, error) { b, err := term.ReadPassword(int(os.Stdin.Fd())); return string(b), err },
	k3sInstalled: cluster.K3sInstalled,
	k3sActive: func(ctx context.Context) bool {
		return datadisk.New(nil).K3sActive(ctx)
	},
	startK3s: func(ctx context.Context) error {
		if _, err := datadisk.RealHost().Run(ctx, "systemctl", "start", "k3s"); err != nil {
			return fmt.Errorf("could not start k3s (%w). See why with: hatchyard status, and: journalctl -u k3s -n 50", err)
		}
		return nil
	},
	letAppsRun: func(ctx context.Context, log func(string)) error {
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
		log("Waiting for every app to run again…")
		return waitAppsRunning(ctx, log)
	},
	installAgent: func(dir string, io IO) error {
		if code := agentInstall([]string{"--config-dir", dir}, io); code != 0 {
			return errors.New("the installer agent could not be set up as a service (see above). Set it up with: sudo hatchyard agent install")
		}
		return nil
	},
	folderExists: func(folder string) bool {
		return fileExists(filepath.Join(datadisk.DefaultLayout().DiskStorage(), folder))
	},
	running: func(ctx context.Context) bool {
		st, err := diskDeps.status()
		return err == nil && st.Mounted && st.Bound && datadisk.New(nil).K3sActive(ctx)
	},
}

// fromDisk is what up --data-disk was given.
type fromDisk struct {
	spec, domain, ip, keyFile string
	dir                       string
	allowUntestedOS           bool
	// key is the recovery key, when up has read it already.
	key *setuprecord.Key
	// checked: checkDiskFirst has checked the record and the key.
	checked bool
}

// upFromDisk is up --data-disk's part on a server Hatchyard knows, or
// whose disk holds a setup record. handled is false when up goes on as a
// new install: Hatchyard is not installed and the disk holds no record.
func upFromDisk(io IO, f fromDisk) (code int, handled bool) {
	in, err := config.LoadInstall(f.dir)
	restoring := fileExists(filepath.Join(f.dir, restoreMarkerFile))
	switch {
	case err == nil && !restoring:
		if in.DataDisk == nil {
			return 0, false // up says to use move-data
		}
		if f.domain != "" && f.domain != in.Domain {
			return fail2(io, fmt.Sprintf("Hatchyard is already installed here for %s, so up does not change its domain. To move it to %s, run: sudo hatchyard move --domain %s", in.Domain, f.domain, f.domain)), true
		}
		if restoreDeps.running(context.Background()) && !fileExists(filepath.Join(f.dir, parkedFile)) {
			if f.domain != "" {
				return 0, false // up says what it says to an installed server
			}
			fmt.Fprintf(io.Stdout, "The server of %s runs, with its data disk mounted; there is nothing to start. To change its settings, run: sudo hatchyard upgrade\n", in.Domain)
			return 0, true
		}
		return startFromDisk(io, f, in, nil, nil), true
	case err != nil && !errors.Is(err, config.ErrNotInstalled) && !restoring:
		return fail(io, err), true
	}
	if f.ip != "" || (f.domain != "" && !restoring) {
		// A new install: up sets the disk up, then looks for a record
		// on it (restoreOnto).
		return 0, false
	}
	// A new server, or a restore that was cut off: the disk first. A
	// machine with a k3s of its own is refused before the disk is mounted.
	if !restoring && hasOwnK3s(f.dir) {
		return fail2(io, ownK3sRefusal+" Nothing was changed"), true
	}
	if err := checkDataDiskFlag(f.spec, true); err != nil {
		return fail2(io, err.Error()), true
	}
	if upDeps.goos() != "linux" {
		return fail2(io, "Installing Kubernetes needs Linux."), true
	}
	p := checkHost(upDeps.host, f.allowUntestedOS, false)
	for _, w := range p.warnings {
		fmt.Fprintln(io.Stderr, "Warning: "+w)
	}
	if len(p.problems) > 0 {
		for _, m := range p.problems {
			fmt.Fprintln(io.Stderr, "hatchyard: "+m)
		}
		fmt.Fprintln(io.Stderr, "hatchyard: Nothing was installed.")
		return 1, true
	}
	ctx, stop := installContext()
	defer stop()
	log := stepLogger(io.Stderr)
	log("Looking at the data disk…")
	if !restoring {
		// Before anything on this machine changes: what the disk holds,
		// and every check of its record, the recovery key's included.
		found, key, err := checkDiskFirst(ctx, io, f, log)
		if err != nil {
			return fail(io, err), true
		}
		if !found {
			return fail2(io, "The data disk holds no setup record, so there is no server to bring back from it. Nothing was changed. To install a new server on it, run: sudo hatchyard up --domain example.com --email you@example.com --data-disk "+shellWord(f.spec)), true
		}
		f.key, f.checked = &key, true
	}
	disk, err := diskDeps.ensure(ctx, f.spec, "", log)
	if err != nil {
		return fail(io, fmt.Errorf("%s Nothing else was installed.", sentence(err))), true
	}
	h, err := setuprecord.ReadHeader(recordDeps.layout().SetupRecord())
	if errors.Is(err, setuprecord.ErrNoRecord) {
		if f.domain == "" {
			return fail2(io, "The data disk holds no setup record, so there is no server to bring back from it. To install a new server on it, run: sudo hatchyard up --domain example.com --email you@example.com --data-disk "+shellWord(f.spec)), true
		}
		return 0, false
	}
	if err != nil {
		return fail(io, fmt.Errorf("%s Nothing else was installed.", sentence(err))), true
	}
	return restoreOnto(ctx, io, f, h, disk, log), true
}

// checkDiskFirst looks at the data disk before anything on this machine is
// changed (no format, mount, fstab line or drop-in; a disk not mounted yet
// is read through a temporary read-only mount). When it holds a setup
// record, every check a restore makes runs now, the recovery key's
// included, so a refusal leaves the server and the disk as they were.
// found is false when the disk holds no record; key is the recovery key
// that opens it.
func checkDiskFirst(ctx context.Context, io IO, f fromDisk, log func(string)) (found bool, key setuprecord.Key, err error) {
	_, err = diskDeps.peek(ctx, f.spec, func(root string) error {
		rec := datadisk.Layout{MountPoint: root}.SetupRecord()
		h, err := setuprecord.ReadHeader(rec)
		if errors.Is(err, setuprecord.ErrNoRecord) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		c, err := checkRecord(io, f, h, rec, log)
		key = c.key
		return err
	})
	if err != nil && !strings.HasSuffix(err.Error(), restoreUnchanged) {
		err = fmt.Errorf("%s%s", sentence(err), restoreUnchanged)
	}
	return found, key, err
}

// restoreOnto brings the server whose record h is on the mounted data disk
// back on this machine: its files, then the start.
func restoreOnto(ctx context.Context, io IO, f fromDisk, h setuprecord.Header, disk *config.DataDisk, log func(string)) int {
	m, err := restoreFiles(ctx, io, f, h, disk, log)
	if err != nil {
		return fail(io, err)
	}
	in, err := config.LoadInstall(f.dir)
	if err != nil {
		return fail(io, err)
	}
	return startFromDisk(io, f, in, &h, &m)
}

// recordOnDisk reads the header of the setup record on the mounted data
// disk; found is false when there is none.
func recordOnDisk() (h setuprecord.Header, found bool, err error) {
	h, err = setuprecord.ReadHeader(recordDeps.layout().SetupRecord())
	if errors.Is(err, setuprecord.ErrNoRecord) {
		return h, false, nil
	}
	return h, err == nil, err
}

// recordRefusal refuses a record this machine cannot restore, before
// anything is written.
func recordRefusal(f fromDisk, h setuprecord.Header) error {
	if err := h.Check(); err != nil {
		return fmt.Errorf("%s Nothing on this server or its data disk was changed.", sentence(err))
	}
	if newerRelease(h.WrittenBy, Version) {
		return fmt.Errorf("The setup record on the data disk was written by Hatchyard %s, which is newer than this one (%s). Install Hatchyard %s or newer on this server, then run the same command again. Nothing on this server or its data disk was changed.", h.WrittenBy, Version, h.WrittenBy)
	}
	if f.ip != "" {
		return fmt.Errorf("The data disk holds the server of %s, which comes back on its domain, not on an IP address: leave out --ip. Nothing on this server or its data disk was changed.", h.Domain)
	}
	if h.IPMode {
		return errors.New("The setup record on the data disk is of a server with no domain (IP mode), which Hatchyard cannot bring back yet. Nothing on this server or its data disk was changed.")
	}
	if f.domain != "" && f.domain != h.Domain {
		return fmt.Errorf("The data disk holds the server of %s, not %s. Bring it back on its own domain first (leave out --domain, or use --domain %s), then move it with: sudo hatchyard move --domain %s. Nothing on this server or its data disk was changed.", h.Domain, f.domain, h.Domain, f.domain)
	}
	return nil
}

// ownK3sRefusal refuses a machine that has a k3s of its own.
const ownK3sRefusal = "This server already has Kubernetes (k3s) with a datastore of its own, which bringing a server back from its disk would overwrite. Use a new server, with only the data disk attached."

// hasOwnK3s says this machine has a k3s or a k3s datastore of its own.
func hasOwnK3s(dir string) bool {
	return restoreDeps.k3sInstalled() || recordDeps.paths(dir).HasDatastore()
}

// restoreUnchanged ends a refusal made before anything was written.
const restoreUnchanged = " Nothing on this server or its data disk was changed."

// checkedRecord is what checkRecord found in a setup record: the key that
// opens it, the install config it holds, and its other config files.
type checkedRecord struct {
	key   setuprecord.Key
	saved config.Install
	rest  []setuprecord.Entry
}

// checkRecord runs every check of the setup record at path that a restore
// makes before it writes anything: the record and this machine, the
// recovery key, and what the record holds. Nothing is written.
func checkRecord(io IO, f fromDisk, h setuprecord.Header, path string, log func(string)) (checkedRecord, error) {
	var c checkedRecord
	if err := recordRefusal(f, h); err != nil {
		return c, err
	}
	unchanged := restoreUnchanged
	if fileExists(filepath.Join(f.dir, restoreMarkerFile)) {
		// A restore cut off earlier put some files back already.
		unchanged = " Nothing more was put back; once this is fixed, run the same command again to finish the restore."
	} else if hasOwnK3s(f.dir) {
		return c, errors.New(ownK3sRefusal + unchanged)
	}
	when := h.WrittenAt.Local().Format("2006-01-02 15:04")
	state := "while it ran (its last copy)"
	if h.Parked {
		state = "when it was parked"
	}
	log(fmt.Sprintf("The data disk holds the server of %s, as it was %s on %s.", h.Domain, state, when))
	key, err := recoveryKeyFor(io, f)
	if err != nil {
		return c, err
	}
	if h.KeyID != key.ID() {
		return c, errors.New("This is not this data disk's recovery key." + unchanged)
	}
	// A read with nothing written, to check what the record holds.
	log("Opening the setup record…")
	o, err := setuprecord.Open(path, key, "")
	switch {
	case errors.Is(err, setuprecord.ErrWrongKey):
		return c, errors.New("This is not this data disk's recovery key." + unchanged)
	case errors.Is(err, setuprecord.ErrDamaged):
		return c, fmt.Errorf("%s It cannot be used to bring the server back; restore the apps from a backup instead (hatchyard backup restore).%s", sentence(err), unchanged)
	case err != nil:
		return c, err
	}
	if !o.Datastore {
		return c, errors.New("The setup record holds no k3s datastore, so the server cannot be brought back from it." + unchanged)
	}
	if newerK3s(o.Manifest.K3sVersion, cluster.K3sVersion) {
		return c, fmt.Errorf("The server ran k3s %s, newer than the k3s %s this Hatchyard installs, and a datastore cannot go back to an older k3s. Install the Hatchyard that wrote the record (%s) or newer, then run again.%s", o.Manifest.K3sVersion, cluster.K3sVersion, h.WrittenBy, unchanged)
	}
	if err := checkNodeName(o.Manifest.NodeName); err != nil {
		return c, fmt.Errorf("%s%s", sentence(err), unchanged)
	}
	cfgBytes, rest, err := splitInstallConfig(o.Config)
	if err != nil {
		return c, fmt.Errorf("%s%s", sentence(err), unchanged)
	}
	if err := yaml.Unmarshal(cfgBytes, &c.saved); err != nil {
		return c, fmt.Errorf("The setup record's install config is not valid: %v.%s", err, unchanged)
	}
	c.key, c.rest = key, rest
	return c, nil
}

// restoreFiles puts the record's files back on a new server: k3s's
// datastore, token, certificates and settings, the node's password and
// name, then Hatchyard's config folder with the install config last.
// Every check runs before anything is written (checkRecord, which up has
// run already on a read-only look at the disk when f.checked); from the
// restore marker on, a run cut off is finished by the same command.
func restoreFiles(ctx context.Context, io IO, f fromDisk, h setuprecord.Header, disk *config.DataDisk, log func(string)) (setuprecord.Manifest, error) {
	var none setuprecord.Manifest
	checkLog := log
	if f.checked {
		checkLog = func(string) {}
	}
	c, err := checkRecord(io, f, h, recordDeps.layout().SetupRecord(), checkLog)
	if err != nil {
		return none, err
	}
	key, saved, rest := c.key, c.saved, c.rest
	marker := filepath.Join(f.dir, restoreMarkerFile)
	p := recordDeps.paths(f.dir)

	// Now the files: from here a run cut off is finished by running again.
	if err := prepareConfigDir(f.dir); err != nil {
		return none, err
	}
	if err := writeFile0600(marker, []byte("A restore from the data disk is putting files back. Run the same hatchyard up command again to finish it.\n")); err != nil {
		return none, err
	}
	if err := p.ClearDatastoreJournal(); err != nil {
		return none, fmt.Errorf("could not clear k3s's old datastore journal: %v", err)
	}
	log("Putting k3s's datastore back…")
	o, err := setuprecord.Open(recordDeps.layout().SetupRecord(), key, p.Datastore())
	if err != nil {
		return none, err
	}
	extra := dnsTokenPaths(&saved)
	log("Putting k3s's token, certificates and settings back…")
	if err := p.PutHost(o, extra); err != nil {
		return none, err
	}
	if err := keepNodeName(p, o.Manifest.NodeName, log); err != nil {
		return none, err
	}
	if err := saveRecoveryKey(f.dir, key); err != nil {
		return none, err
	}
	log("Putting Hatchyard's settings and keys back in " + f.dir + "…")
	if err := p.PutConfig(rest); err != nil {
		return none, err
	}
	// The install config last: from now on this server is installed.
	if saved.Bundles == nil {
		saved.Bundles = map[string]config.Installed{}
	}
	saved.DataDisk = disk
	if err := config.SaveInstall(f.dir, &saved); err != nil {
		return none, err
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return none, err
	}
	return o.Manifest, nil
}

// splitInstallConfig takes the install config out of the record's config
// files.
func splitInstallConfig(entries []setuprecord.Entry) ([]byte, []setuprecord.Entry, error) {
	var cfg []byte
	var rest []setuprecord.Entry
	for _, e := range entries {
		if e.Name == installConfigFile {
			cfg = e.Data
			continue
		}
		if skipConfigFile(e.Name) || e.Name == restoreMarkerFile {
			continue
		}
		rest = append(rest, e)
	}
	if cfg == nil {
		return nil, nil, errors.New("the setup record holds no install config (hatchyard.yaml), so the server cannot be brought back from it")
	}
	return cfg, rest, nil
}

// installConfigFile is the install config's name in the config folder.
const installConfigFile = "hatchyard.yaml"

// keepNodeName makes k3s on this machine keep the old node's name, which
// its volumes are pinned to, when the hostname is another one.
func keepNodeName(p setuprecord.Paths, node string, log func(string)) error {
	if err := checkNodeName(node); err != nil {
		return err
	}
	h, _ := recordDeps.hostname()
	if strings.ToLower(h) == node {
		return nil
	}
	log(fmt.Sprintf("This machine is named %s; k3s keeps the old node name %s, which the volumes are tied to (%s).", h, node, p.NodeNameFile()))
	return p.PutNodeName(node)
}

// checkNodeName checks the record's node name, which k3s is given.
func checkNodeName(node string) error {
	if node == "" {
		return errors.New("the setup record does not name the server's node, so its volumes could not be found again")
	}
	if !nodeNameRe.MatchString(node) {
		return fmt.Errorf("the setup record names the node %q, which is not a name k3s takes", node)
	}
	return nil
}

// recoveryKeyFor reads the recovery key: from --recovery-key-file, or
// asked for on the terminal without showing it. Never from the command
// line.
func recoveryKeyFor(io IO, f fromDisk) (setuprecord.Key, error) {
	if f.key != nil {
		return *f.key, nil
	}
	keyFile := f.keyFile
	if keyFile != "" {
		return readRecoveryKeyFile(keyFile)
	}
	if !restoreDeps.terminal() {
		return setuprecord.Key{}, errors.New("The setup record is sealed with this server's recovery key. Give it with --recovery-key-file <file> (or --recovery-key-file - to read it from standard input)." + restoreUnchanged)
	}
	fmt.Fprint(io.Stderr, "Recovery key (it starts with "+setuprecord.KeyPrefix+"; it is not shown as you type): ")
	s, err := restoreDeps.readSecret()
	fmt.Fprintln(io.Stderr)
	if err != nil {
		return setuprecord.Key{}, fmt.Errorf("could not read the recovery key: %v", err)
	}
	return setuprecord.ParseKey(s)
}

// startFromDisk brings an installed server with a data disk up: the disk
// mounted and bound, k3s started (installed on a restore), the apps let
// run, the agent started, the gateway's answer waited for, and the setup
// record written again. restored and m are the record's header and
// manifest after a restore.
func startFromDisk(io IO, f fromDisk, in *config.Install, restored *setuprecord.Header, m *setuprecord.Manifest) int {
	if err := checkDataDiskFlag(f.spec, in.Kubeconfig == cluster.K3sKubeconfig); err != nil {
		return fail2(io, err.Error())
	}
	ignoreHangup()
	ctx, stop := installContext()
	defer stop()
	log := stepLogger(io.Stderr)
	again := "sudo hatchyard up --data-disk " + shellWord(f.spec)
	if f.dir != systemConfigDir {
		again += " --config-dir " + shellWord(f.dir)
	}
	spec := f.spec
	if spec == datadisk.Auto && in.DataDisk.Device != "" && fileExists(in.DataDisk.Device) {
		spec = in.DataDisk.Device
	}
	log("Mounting the data disk…")
	disk, err := diskDeps.ensure(ctx, spec, in.DataDisk.UUID, log)
	if err != nil {
		return fail(io, fmt.Errorf("The data disk is not right: %s", sentence(err)))
	}
	if err := os.Remove(filepath.Join(f.dir, parkedFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fail(io, err)
	}
	if *disk != *in.DataDisk {
		if err := updateInstall(f.dir, func(c *config.Install) { c.DataDisk = disk }); err != nil {
			return fail(io, err)
		}
	}
	if restoreDeps.k3sInstalled() && !restoreDeps.k3sActive(ctx) {
		log("Starting k3s…")
		if err := restoreDeps.startK3s(ctx); err != nil {
			return fail(io, fmt.Errorf("%s Then run again: %s", sentence(err), again))
		}
	}
	if _, err := upDeps.ensureK3s(ctx, log); err != nil {
		return fail(io, withNextStep(err, again))
	}
	// A new server needs the firewall too: the record does not carry
	// /etc/systemd, so put the rules and their units in place here.
	if err := closeControlPorts(ctx, io, f.dir, in, log); err != nil {
		return fail(io, withNextStep(err, again))
	}
	if err := restoreDeps.letAppsRun(ctx, log); err != nil {
		if ctx.Err() != nil {
			return fail(io, ctx.Err())
		}
		log("Not every app runs yet: " + sentence(err) + " They keep starting on their own; check with: hatchyard status")
	}
	if m != nil {
		checkFolders(*m, log)
	}
	if fileExists(agentDeps.unitPath) || (m != nil && m.Agent) {
		log("Starting the installer agent…")
		if err := restoreDeps.installAgent(f.dir, io); err != nil {
			log(sentence(err))
		}
	}
	url := in.Gateway.URL
	log(fmt.Sprintf("Waiting for the gateway to answer at %s (up to %d minutes)…", url, int(gatewayHealthTimeout.Minutes())))
	if err := upDeps.waitHealthy(ctx, url, gatewayHealthTimeout); err != nil {
		refreshSetupRecord(ctx, f.dir, log)
		return fail(io, fmt.Errorf("%s The server is back on this machine, but its gateway cannot be reached yet. Point the DNS names of %s (yard.%s, and the apps' names) at this server's public address, wait a few minutes, then run again: %s", sentence(err), in.Domain, in.Domain, again))
	}
	refreshSetupRecord(ctx, f.dir, log)
	if restored != nil {
		fmt.Fprintf(io.Stdout, "\nThe server of %s is back on this machine, with its apps and their data, as it was on %s. The gateway answers at %s.\n", in.Domain, restored.WrittenAt.Local().Format("2006-01-02 15:04"), url)
		if restored.WrittenBy != Version && Version != "dev" {
			fmt.Fprintf(io.Stdout, "It runs the setup of Hatchyard %s. To bring it to this version (%s), run: sudo hatchyard upgrade\n", restored.WrittenBy, Version)
		}
		return 0
	}
	fmt.Fprintf(io.Stdout, "\nThe server of %s runs again, with its apps and their data. The gateway answers at %s.\n", in.Domain, url)
	return 0
}

// checkFolders says which volumes in the record have no folder on the
// disk. Nothing is made or deleted.
func checkFolders(m setuprecord.Manifest, log func(string)) {
	var missing []string
	for _, v := range m.Volumes {
		if !restoreDeps.folderExists(v.Folder) {
			missing = append(missing, v.Namespace+"/"+v.Name)
		}
	}
	if len(missing) > 0 {
		log(fmt.Sprintf("These volumes have no folder on the data disk, so they start empty: %s. Restore them from a backup if they held data (hatchyard backup restore).", strings.Join(missing, ", ")))
	}
}

// releaseParts reads v1.2.3 (with or without v, anything after - or +
// left out).
func releaseParts(v string) ([3]int, bool) {
	var out [3]int
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, s := range parts {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// newerRelease says release a is newer than b; a version that is not a
// release (dev) is never newer, nor older.
func newerRelease(a, b string) bool {
	x, ok1 := releaseParts(a)
	y, ok2 := releaseParts(b)
	if !ok1 || !ok2 {
		return false
	}
	for i := range x {
		if x[i] != y[i] {
			return x[i] > y[i]
		}
	}
	return false
}

// newerK3s says k3s version a (v1.37.2+k3s1) is newer than b.
func newerK3s(a, b string) bool { return newerRelease(a, b) }
