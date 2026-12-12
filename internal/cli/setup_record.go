package cli

// The setup record on the data disk (internal/setuprecord,
// docs/specs/2026-12-11-hatchyard-keep-disk.md): what a new server needs,
// with this server's data disk attached, to come back as this server. It
// is sealed with the recovery key, which is kept on the root disk
// (recovery.key in the config folder) and shown to the operator once, never
// on the data disk.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/datadisk"
	"github.com/hatch-work/hatchyard/internal/setuprecord"
)

// recoveryKeyFile holds the recovery key in the config folder, root only.
const recoveryKeyFile = "recovery.key"

// recordLockFile keeps two writers of the setup record apart.
const recordLockFile = "setup-record.lock"

// errNoRecoveryKey is a server with a data disk and no recovery key yet.
var errNoRecoveryKey = errors.New("this server has no recovery key yet, so no setup record is written to its data disk. Make one with: sudo hatchyard upgrade")

// recordDeps is what the setup record reads of the machine. Tests replace
// it.
var recordDeps = struct {
	// paths is where the record's files are, for the config folder dir.
	paths func(dir string) setuprecord.Paths
	// layout is where the data disk is.
	layout func() datadisk.Layout
	// diskStatus reads how the data disk stands.
	diskStatus func() (datadisk.State, error)
	// facts reads the cluster's node, version and volumes.
	facts func(ctx context.Context, cfg *config.Install) (node, version string, vols []cluster.VolumeFolder, err error)
	// agentUnit says whether the installer agent runs as a service here.
	agentUnit func() bool
	// tmpDir holds the datastore's copy while the record is written: on
	// the root disk, never the data disk.
	tmpDir   string
	hostname func() (string, error)
	now      func() time.Time
}{
	paths:      setuprecord.DefaultPaths,
	layout:     datadisk.DefaultLayout,
	diskStatus: func() (datadisk.State, error) { return datadisk.New(nil).Status() },
	facts: func(ctx context.Context, cfg *config.Install) (string, string, []cluster.VolumeFolder, error) {
		k, _, err := cluster.Connect(cfg.Kubeconfig)
		if err != nil {
			return "", "", nil, err
		}
		return k.SetupFacts(ctx)
	},
	agentUnit: func() bool { return fileExists(agentDeps.unitPath) },
	tmpDir:    "/var/lib/hatchyard/.setup-record",
	hostname:  os.Hostname,
	now:       time.Now,
}

// skipConfigFile leaves out of the record what is not the install's: the
// recovery key itself, locks, temporary files and a move's progress.
func skipConfigFile(name string) bool {
	switch {
	case name == recoveryKeyFile, name == moveStateFile, name == upgradeMarkerFile, name == parkedFile, name == restoreMarkerFile, name == parkResultFile:
		return true
	case strings.HasPrefix(name, "."), strings.HasSuffix(name, ".lock"), strings.HasSuffix(name, ".tmp"):
		return true
	}
	return false
}

// loadRecoveryKey reads the server's recovery key; errNoRecoveryKey when
// there is none.
func loadRecoveryKey(dir string) (setuprecord.Key, error) {
	raw, err := os.ReadFile(filepath.Join(dir, recoveryKeyFile))
	if errors.Is(err, os.ErrNotExist) {
		return setuprecord.Key{}, errNoRecoveryKey
	}
	if err != nil {
		return setuprecord.Key{}, fmt.Errorf("could not read the recovery key: %v", err)
	}
	k, err := setuprecord.ParseKey(string(raw))
	if err != nil {
		return k, fmt.Errorf("%s does not hold a recovery key (%v)", filepath.Join(dir, recoveryKeyFile), err)
	}
	return k, nil
}

// saveRecoveryKey saves key as the server's recovery key, root only. A key
// already saved is never replaced: a different one is refused.
func saveRecoveryKey(dir string, key setuprecord.Key) error {
	if old, err := loadRecoveryKey(dir); err == nil {
		if old != key {
			return fmt.Errorf("this server already has another recovery key (%s), so the one given was not saved", filepath.Join(dir, recoveryKeyFile))
		}
		return nil
	} else if !errors.Is(err, errNoRecoveryKey) {
		return err
	}
	return writeSecretFile(filepath.Join(dir, recoveryKeyFile), key.String()+"\n")
}

// ensureRecoveryKey returns the server's recovery key, making and showing
// one when there is none.
func ensureRecoveryKey(io IO, dir string) (setuprecord.Key, error) {
	k, err := loadRecoveryKey(dir)
	if !errors.Is(err, errNoRecoveryKey) {
		return k, err
	}
	if k, err = setuprecord.NewKey(); err != nil {
		return k, err
	}
	if err := saveRecoveryKey(dir, k); err != nil {
		return k, err
	}
	printRecoveryKey(io, k, filepath.Join(dir, recoveryKeyFile))
	return k, nil
}

// printRecoveryKey shows a new recovery key once.
func printRecoveryKey(io IO, k setuprecord.Key, path string) {
	fmt.Fprintf(io.Stdout, "\nRecovery key: %s\n\n", k)
	fmt.Fprintln(io.Stdout, "This key is shown once. A new server needs it to come back with this server's apps and data from its data disk, after this server is parked or lost. Keep a copy somewhere other than this server; the data disk alone cannot be opened without it.")
	fmt.Fprintf(io.Stdout, "It is also saved, readable only by %s, at %s.\n\n", owner(), path)
}

// readRecoveryKeyFile reads a recovery key from a file, or from standard
// input when path is "-".
func readRecoveryKeyFile(path string) (setuprecord.Key, error) {
	var raw []byte
	var err error
	if path == "-" {
		raw, err = io.ReadAll(io.LimitReader(restoreDeps.stdin, 4096))
	} else {
		raw, err = os.ReadFile(path)
	}
	if err != nil {
		return setuprecord.Key{}, fmt.Errorf("could not read the recovery key from %s: %v", keySource(path), err)
	}
	k, err := setuprecord.ParseKey(string(raw))
	if err != nil {
		return k, fmt.Errorf("%s: %v", keySource(path), err)
	}
	return k, nil
}

func keySource(path string) string {
	if path == "-" {
		return "standard input"
	}
	return path
}

// manifestFor is what the record says about this server. node, version and
// vols come from the cluster when it answers (gatherFacts).
func manifestFor(cfg *config.Install, f facts) setuprecord.Manifest {
	m := setuprecord.Manifest{NodeName: f.node, K3sVersion: f.version, Agent: recordDeps.agentUnit()}
	for name, b := range cfg.Bundles {
		m.Blocks = append(m.Blocks, setuprecord.Block{Name: name, Version: b.Version, Revision: b.Revision})
	}
	sort.Slice(m.Blocks, func(i, j int) bool { return m.Blocks[i].Name < m.Blocks[j].Name })
	for _, v := range f.vols {
		m.Volumes = append(m.Volumes, setuprecord.Volume{Namespace: v.Namespace, Name: v.Name, Folder: v.Folder, Size: v.Size})
	}
	return m
}

// facts is what the cluster says about itself for the record.
type facts struct {
	node, version string
	vols          []cluster.VolumeFolder
}

// gatherFacts asks the cluster. When it does not answer (k3s stopped), the
// node keeps the name of the record before, or the machine's hostname,
// which is k3s's node name unless it was set. A cluster of more than one
// machine is refused (cluster.ErrNotOneMachine).
func gatherFacts(ctx context.Context, dir string, cfg *config.Install) (facts, error) {
	node, version, vols, err := recordDeps.facts(ctx, cfg)
	if errors.Is(err, cluster.ErrNotOneMachine) {
		return facts{}, err
	}
	if err == nil && node != "" {
		return facts{node: node, version: version, vols: vols}, nil
	}
	if key, kerr := loadRecoveryKey(dir); kerr == nil {
		if o, oerr := setuprecord.Open(recordDeps.layout().SetupRecord(), key, ""); oerr == nil && o.Manifest.NodeName != "" {
			return facts{node: o.Manifest.NodeName, version: o.Manifest.K3sVersion, vols: volsOf(o.Manifest)}, nil
		}
	}
	h, _ := recordDeps.hostname()
	return facts{node: strings.ToLower(h)}, nil
}

func volsOf(m setuprecord.Manifest) []cluster.VolumeFolder {
	var out []cluster.VolumeFolder
	for _, v := range m.Volumes {
		out = append(out, cluster.VolumeFolder{Namespace: v.Namespace, Name: v.Name, Folder: v.Folder, Size: v.Size})
	}
	return out
}

// dnsTokenPaths is the DNS token file the install names, which the record
// keeps and puts back.
func dnsTokenPaths(cfg *config.Install) []string {
	if cfg.Certificates == nil || !strings.HasPrefix(cfg.Certificates.TokenFile, "/") {
		return nil
	}
	return []string{filepath.ToSlash(filepath.Clean(cfg.Certificates.TokenFile))}
}

// writeSetupRecord writes this server's setup record to its data disk. A
// server without a data disk has none, and nil is returned. f, when not
// nil, is what the cluster said earlier (park asks before it stops k3s).
func writeSetupRecord(ctx context.Context, dir string, cfg *config.Install, parked bool, f *facts) error {
	if cfg.DataDisk == nil {
		return nil
	}
	key, err := loadRecoveryKey(dir)
	if err != nil {
		return err
	}
	st, err := recordDeps.diskStatus()
	if err != nil {
		return err
	}
	if !st.Mounted || !st.Marker {
		return errors.New("the data disk is not mounted with Hatchyard's marker, so the setup record was not written. " + st.Problem(recordDeps.layout()))
	}
	unlock, err := lockPath(filepath.Join(dir, recordLockFile))
	if err != nil {
		return err
	}
	defer unlock()
	p := recordDeps.paths(dir)
	if p.Etcd() {
		return errors.New("k3s on this server keeps its state in etcd, and a setup record holds k3s's SQLite datastore only, so none was written")
	}
	extra := dnsTokenPaths(cfg)
	conf, host, err := p.Gather(skipConfigFile, extra)
	if err != nil {
		return fmt.Errorf("could not gather the setup record's files: %v", err)
	}
	if err := os.MkdirAll(recordDeps.tmpDir, 0o700); err != nil {
		return fmt.Errorf("could not make %s: %v", recordDeps.tmpDir, err)
	}
	snap := filepath.Join(recordDeps.tmpDir, "state.db")
	defer os.Remove(snap)
	if err := setuprecord.SnapshotSQLite(ctx, p.Datastore(), snap); err != nil {
		return err
	}
	if f == nil {
		got, err := gatherFacts(ctx, dir, cfg)
		if err != nil {
			return err
		}
		f = &got
	}
	h := setuprecord.Header{WrittenBy: Version, WrittenAt: recordDeps.now().UTC(), Domain: cfg.Domain, IPMode: cfg.IPMode(), Parked: parked}
	c := setuprecord.Contents{Manifest: manifestFor(cfg, *f), Config: conf, Host: host, Datastore: snap}
	return setuprecord.Write(recordDeps.layout().SetupRecord(), key, h, c)
}

// refreshSetupRecord writes the record after a change, and only says so
// when it cannot: a failed write never fails the command that changed
// something. Without a recovery key it says how to make one.
func refreshSetupRecord(ctx context.Context, dir string, log func(string)) {
	cfg, err := config.LoadInstall(dir)
	if err != nil || cfg.DataDisk == nil {
		return
	}
	if err := writeSetupRecord(ctx, dir, cfg, false, nil); err != nil {
		log("Could not update the setup record on the data disk: " + sentence(err))
	}
}

// setupRecordLine is status's line about a server with a data disk that
// could not be brought back from it: no recovery key, or no setup record
// on the disk; "" when both are there, or when status cannot tell (it
// runs without root, or the disk is away, which dataDiskLine says).
func setupRecordLine(dir string, cfg *config.Install) (string, bool) {
	if cfg.DataDisk == nil || diskDeps.goos() != "linux" {
		return "", true
	}
	if _, err := os.Stat(filepath.Join(dir, recoveryKeyFile)); errors.Is(err, os.ErrNotExist) {
		return "Recovery: this server has a data disk but no recovery key, so no setup record is kept on the disk, and the server could not be brought back from the disk if it were lost. Make the key (it is shown once; keep a copy off this server) and the record with: sudo hatchyard upgrade", false
	} else if err != nil {
		return "", true
	}
	st, err := diskDeps.status()
	if err != nil || !st.Mounted || !st.Marker {
		return "", true
	}
	if _, err := setuprecord.ReadHeader(recordDeps.layout().SetupRecord()); errors.Is(err, setuprecord.ErrNoRecord) {
		return "Recovery: the data disk holds no setup record yet, so this server could not be brought back from the disk if it were lost. The installer agent writes it every hour; to write it now, run: sudo hatchyard upgrade", false
	}
	return "", true
}
