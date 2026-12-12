package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/datadisk"
	"github.com/hatch-work/hatchyard/internal/setuprecord"
)

// keepDisk is a fake server with a data disk, its files in folders of its
// own: root holds the host's files, mount is the disk.
type keepDisk struct {
	root, mount string
	calls       []string
	k3s         bool // k3s installed
	k3sUp       bool // k3s runs
	diskState   datadisk.State
	appsErr     error
	nodes       int // machines in the cluster; 0 is 1
}

func (k *keepDisk) call(s string) { k.calls = append(k.calls, s) }

func (k *keepDisk) called(s string) bool {
	for _, c := range k.calls {
		if c == s {
			return true
		}
	}
	return false
}

func installKeepDisk(t *testing.T) (*keepDisk, *fakeUpCluster, *fakeDisk) {
	t.Helper()
	up := installFakeUp(t)
	disk := installFakeDisk(t)
	k := &keepDisk{root: t.TempDir(), mount: t.TempDir(), diskState: datadisk.State{Mounted: true, Marker: true, Bound: true}}
	savedRec, savedRestore, savedPark, savedAgent, savedHangup := recordDeps, restoreDeps, parkDeps, agentDeps, ignoreHangup
	t.Cleanup(func() {
		recordDeps, restoreDeps, parkDeps, agentDeps, ignoreHangup = savedRec, savedRestore, savedPark, savedAgent, savedHangup
	})
	ignoreHangup = func() {}
	recordDeps.paths = func(dir string) setuprecord.Paths {
		p := setuprecord.DefaultPaths(dir)
		p.Root = k.root
		return p
	}
	// The disk's files are seen only while it is mounted.
	unmounted := t.TempDir()
	recordDeps.layout = func() datadisk.Layout {
		l := datadisk.DefaultLayout()
		l.MountPoint = k.mount
		if !k.diskState.Mounted {
			l.MountPoint = unmounted
		}
		return l
	}
	recordDeps.diskStatus = func() (datadisk.State, error) { return k.diskState, nil }
	recordDeps.facts = func(ctx context.Context, cfg *config.Install) (string, string, []cluster.VolumeFolder, error) {
		if !k.k3sUp {
			return "", "", nil, errors.New("k3s does not answer")
		}
		if k.nodes > 1 {
			return "", "", nil, fmt.Errorf("this cluster has %d machines: %w", k.nodes, cluster.ErrNotOneMachine)
		}
		return "old-node", "v1.37.2+k3s1", []cluster.VolumeFolder{{Namespace: "app-blog", Name: "data", Folder: "pvc-1_app-blog_data", Size: "1Gi"}}, nil
	}
	recordDeps.agentUnit = func() bool { return true }
	recordDeps.tmpDir = t.TempDir()
	recordDeps.hostname = func() (string, error) { return "new-machine", nil }
	recordDeps.now = func() time.Time { return time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC) }
	restoreDeps.terminal = func() bool { return false }
	restoreDeps.k3sInstalled = func() bool { return k.k3s }
	restoreDeps.k3sActive = func(context.Context) bool { return k.k3sUp }
	restoreDeps.startK3s = func(context.Context) error { k.call("startK3s"); k.k3sUp = true; return nil }
	restoreDeps.letAppsRun = func(context.Context, func(string)) error { k.call("letAppsRun"); return k.appsErr }
	restoreDeps.installAgent = func(dir string, io IO) error { k.call("installAgent"); return nil }
	restoreDeps.folderExists = func(string) bool { return true }
	restoreDeps.running = func(context.Context) bool { return k.k3sUp && k.diskState.Mounted }
	agentDeps.unitPath = filepath.Join(t.TempDir(), "hatchyard-agent.service")
	agentDeps.systemctl = func(args ...string) error { k.call("systemctl " + strings.Join(args, " ")); return nil }
	parkDeps.k3sActive = func(context.Context) bool { return k.k3sUp }
	parkDeps.stopApps = func(ctx context.Context, dir string, log func(string)) error {
		k.call("stopApps")
		k.k3sUp = false
		k.diskState.Bound = false // k3s-killall.sh takes the storage bind off
		return nil
	}
	parkDeps.stopAgent = func() error { k.call("stopAgent"); return nil }
	parkDeps.unmount = func(ctx context.Context, log func(string)) error {
		k.call("unmount")
		k.diskState = datadisk.State{}
		disk.state = k.diskState
		return nil
	}
	parkDeps.etcd = func(string) bool { return false }
	disk.state = k.diskState
	ensure := diskDeps.ensure
	diskDeps.ensure = func(ctx context.Context, spec, uuid string, log func(string)) (*config.DataDisk, error) {
		d, err := ensure(ctx, spec, uuid, log)
		if err == nil {
			k.diskState = datadisk.State{Mounted: true, Marker: true, Bound: true}
			disk.state = k.diskState
		}
		return d, err
	}
	// The disk can be looked at, read-only, before it is set up.
	diskDeps.peek = func(_ context.Context, spec string, look func(string) error) (bool, error) {
		disk.peeked = append(disk.peeked, spec)
		return true, look(k.mount)
	}
	upDeps.ensureK3s = func(ctx context.Context, log func(string)) (string, error) {
		k.call("ensureK3s")
		k.k3s, k.k3sUp = true, true
		return cluster.K3sKubeconfig, nil
	}
	return k, up, disk
}

// record is the setup record's path on the disk, mounted or not.
func (k *keepDisk) record() string { return filepath.Join(k.mount, "setup", "record") }

func (k *keepDisk) put(t *testing.T, name, data string) {
	t.Helper()
	p := filepath.Join(k.root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (k *keepDisk) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(k.root, filepath.FromSlash(name)))
	return string(b)
}

// oldServer makes a running server with a data disk, its k3s files and a
// datastore, in a new root, and returns its config folder.
func oldServer(t *testing.T, k *keepDisk) string {
	t.Helper()
	dir := t.TempDir()
	in := &config.Install{Domain: "example.com", Email: "me@example.com", Kubeconfig: cluster.K3sKubeconfig,
		Gateway:  config.GatewayConf{URL: "https://yard.example.com", Namespace: "hatchyard"},
		Bundles:  map[string]config.Installed{"gitea": {Version: "1.2.3", Revision: 4}},
		DataDisk: &config.DataDisk{Device: "/dev/disk/by-id/old-name", UUID: "disk-uuid"}}
	if err := config.SaveInstall(dir, in); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{operatorKeyFile: fakeOperatorKey + "\n", agentKeyFile: "hy_agentkey\n", policyFile: "audit:\n  retain_days: 7\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	k.put(t, "/var/lib/rancher/k3s/server/token", "K10token\n")
	k.put(t, "/var/lib/rancher/k3s/server/tls/server-ca.key", "ca key\n")
	k.put(t, "/etc/rancher/node/password", "nodepw\n")
	db := filepath.Join(k.root, "var", "lib", "rancher", "k3s", "server", "db", "state.db")
	if err := os.MkdirAll(filepath.Dir(db), 0o755); err != nil {
		t.Fatal(err)
	}
	conn, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Exec(`CREATE TABLE kine (name TEXT); INSERT INTO kine VALUES ('/registry/secrets/hatchyard/hatchyard-master-key')`); err != nil {
		t.Fatal(err)
	}
	k.k3s, k.k3sUp = true, true
	return dir
}

func saveKey(t *testing.T, dir string) setuprecord.Key {
	t.Helper()
	key, err := setuprecord.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := saveRecoveryKey(dir, key); err != nil {
		t.Fatal(err)
	}
	return key
}

func keyFile(t *testing.T, key setuprecord.Key) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "recovery.key")
	if err := os.WriteFile(p, []byte(key.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// newMachine is a fresh machine: an empty root, k3s not installed.
func (k *keepDisk) newMachine(t *testing.T) string {
	k.root = t.TempDir()
	k.k3s, k.k3sUp = false, false
	k.calls = nil
	return filepath.Join(t.TempDir(), "etc-hatchyard")
}

func TestParkStopsAppsWritesTheRecordThenUnmounts(t *testing.T) {
	k, _, _ := installKeepDisk(t)
	dir := oldServer(t, k)
	key := saveKey(t, dir)
	code, out, errOut := run(t, "park", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	if got := strings.Join(k.calls, ","); got != "stopAgent,stopApps,unmount" {
		t.Fatalf("calls %s", got)
	}
	if !strings.Contains(out, "safe to delete this server and keep the data disk") || !strings.Contains(out, "up --data-disk auto") {
		t.Fatalf("out:\n%s", out)
	}
	h, err := setuprecord.ReadHeader(k.record())
	if err != nil || !h.Parked || h.Domain != "example.com" {
		t.Fatalf("header %+v %v", h, err)
	}
	o, err := setuprecord.Open(k.record(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	// The node and volumes as the cluster said before it stopped.
	if o.Manifest.NodeName != "old-node" || len(o.Manifest.Volumes) != 1 || !o.Datastore || !o.Manifest.Agent {
		t.Fatalf("manifest %+v", o.Manifest)
	}
	for _, e := range o.Config {
		if e.Name == recoveryKeyFile || strings.HasSuffix(e.Name, ".lock") {
			t.Fatalf("the record holds %s", e.Name)
		}
	}
	// Again: already parked, nothing more is stopped.
	k.calls = nil
	code, out, _ = run(t, "park", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "already parked") || len(k.calls) != 0 {
		t.Fatalf("second park: %d %q %v", code, out, k.calls)
	}
}

func TestParkMakesAndShowsARecoveryKeyWhenThereIsNone(t *testing.T) {
	k, _, _ := installKeepDisk(t)
	dir := oldServer(t, k)
	code, out, errOut := run(t, "park", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	key, err := loadRecoveryKey(dir)
	if err != nil || !strings.Contains(out, "Recovery key: "+key.String()) {
		t.Fatalf("key not shown: %v\n%s", err, out)
	}
	if strings.Contains(errOut, key.String()) {
		t.Fatal("the recovery key went to stderr")
	}
}

func TestParkRefusals(t *testing.T) {
	k, _, _ := installKeepDisk(t)
	dir := oldServer(t, k)
	saveKey(t, dir)
	if err := updateInstall(dir, func(in *config.Install) { in.DataDisk = nil }); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, "park", "--config-dir", dir)
	if code == 0 || !strings.Contains(errOut, "move-data") || len(k.calls) != 0 {
		t.Fatalf("no disk: %d %s %v", code, errOut, k.calls)
	}
	if err := updateInstall(dir, func(in *config.Install) { in.DataDisk = &config.DataDisk{Device: "/dev/x", UUID: "u"} }); err != nil {
		t.Fatal(err)
	}
	parkDeps.etcd = func(string) bool { return true }
	if code, _, errOut := run(t, "park", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "etcd") || len(k.calls) != 0 {
		t.Fatalf("etcd: %d %s", code, errOut)
	}
	parkDeps.etcd = func(string) bool { return false }
	// A record that cannot be written leaves the disk mounted and says so.
	recordDeps.tmpDir = filepath.Join(dir, operatorKeyFile, "not-a-folder")
	code, _, errOut = run(t, "park", "--config-dir", dir)
	if code == 0 || k.called("unmount") || !strings.Contains(errOut, "do not delete it") {
		t.Fatalf("record failed: %d %s %v", code, errOut, k.calls)
	}
}

func TestUpBringsAParkedServerBackOnANewMachine(t *testing.T) {
	k, up, disk := installKeepDisk(t)
	old := oldServer(t, k)
	key := saveKey(t, old)
	if code, _, errOut := run(t, "park", "--config-dir", old); code != 0 {
		t.Fatal(errOut)
	}
	dir := k.newMachine(t)
	disk.state = datadisk.State{Mounted: true, Marker: true, Bound: true}
	k.diskState = disk.state
	code, out, errOut := run(t, "up", "--data-disk", "auto", "--config-dir", dir, "--recovery-key-file", keyFile(t, key))
	if code != 0 {
		t.Fatalf("exit %d:\n%s\n%s", code, out, errOut)
	}
	if strings.Contains(out+errOut, key.String()) {
		t.Fatal("the recovery key was printed")
	}
	// k3s's files and datastore are back, and the node keeps its name.
	if k.read("/var/lib/rancher/k3s/server/token") != "K10token\n" || k.read("/etc/rancher/node/password") != "nodepw\n" {
		t.Fatal("k3s's files are not back")
	}
	if !strings.Contains(k.read("/etc/rancher/k3s/config.yaml.d/50-hatchyard-node-name.yaml"), "node-name: old-node") {
		t.Fatal("the node name is not kept")
	}
	conn, err := sql.Open("sqlite", filepath.Join(k.root, "var", "lib", "rancher", "k3s", "server", "db", "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := conn.QueryRow(`SELECT count(*) FROM kine`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("datastore rows %d %v", n, err)
	}
	conn.Close()
	// Hatchyard's settings and keys, with the disk as found here.
	in, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	if in.Domain != "example.com" || in.Bundles["gitea"].Revision != 4 || in.DataDisk == nil || in.DataDisk.Device != "/dev/disk/by-id/scsi-0Example_Volume_data-1" {
		t.Fatalf("install %+v %+v", in, in.DataDisk)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, operatorKeyFile)); string(b) != fakeOperatorKey+"\n" {
		t.Fatal("operator key not back")
	}
	if got, err := loadRecoveryKey(dir); err != nil || got != key {
		t.Fatal("recovery key not saved")
	}
	if fileExists(filepath.Join(dir, restoreMarkerFile)) {
		t.Fatal("the restore marker is left")
	}
	for _, c := range []string{"ensureK3s", "letAppsRun", "installAgent"} {
		if !k.called(c) {
			t.Fatalf("%s not called: %v", c, k.calls)
		}
	}
	if up.waitedForURL != "https://yard.example.com" || !strings.Contains(out, "is back on this machine") {
		t.Fatalf("waited for %q; out:\n%s", up.waitedForURL, out)
	}
	// The record was written again on this machine, not parked.
	if h, err := setuprecord.ReadHeader(recordDeps.layout().SetupRecord()); err != nil || h.Parked {
		t.Fatalf("record after restore %+v %v", h, err)
	}
	// Running it again on the running server starts nothing again.
	k.calls = nil
	code, out, errOut = run(t, "up", "--data-disk", "auto", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "nothing to start") || len(k.calls) != 0 {
		t.Fatalf("again: %d %s %s %v", code, out, errOut, k.calls)
	}
}

func TestRestoreRefusals(t *testing.T) {
	k, _, disk := installKeepDisk(t)
	old := oldServer(t, k)
	key := saveKey(t, old)
	if code, _, errOut := run(t, "park", "--config-dir", old); code != 0 {
		t.Fatal(errOut)
	}
	fresh := func() string {
		dir := k.newMachine(t)
		disk.state = datadisk.State{Mounted: true, Marker: true, Bound: true}
		k.diskState = disk.state
		return dir
	}
	other, _ := setuprecord.NewKey()
	cases := []struct {
		name, want string
		args       func(dir string) []string
		setup      func()
	}{
		{"wrong key", "This is not this data disk's recovery key. Nothing on this server or its data disk was changed.", func(dir string) []string {
			return []string{"--recovery-key-file", keyFile(t, other)}
		}, nil},
		{"no key, no terminal", "--recovery-key-file", func(dir string) []string { return nil }, nil},
		{"other domain", "hatchyard move --domain example.org", func(dir string) []string {
			return []string{"--domain", "example.org", "--email", "me@example.com", "--gateway-image", "ghcr.io/hatch-work/hatchyard:v9.9.9", "--recovery-key-file", keyFile(t, key)}
		}, nil},
		{"k3s here", "already has Kubernetes", func(dir string) []string {
			return []string{"--recovery-key-file", keyFile(t, key)}
		}, func() { k.k3s = true }},
	}
	for _, c := range cases {
		dir := fresh()
		if c.setup != nil {
			c.setup()
		}
		ensured := len(disk.ensured)
		args := append([]string{"up", "--data-disk", "auto", "--config-dir", dir}, c.args(dir)...)
		code, _, errOut := run(t, args...)
		if code == 0 || !strings.Contains(errOut, c.want) {
			t.Errorf("%s: exit %d: %s", c.name, code, errOut)
		}
		// Refused on the read-only look: the disk was not set up
		// (mounted, written to fstab, guarded) and no folder was made.
		if len(disk.ensured) != ensured {
			t.Errorf("%s: the data disk was set up before the refusal: %v", c.name, disk.ensured[ensured:])
		}
		if fileExists(dir) {
			t.Errorf("%s: the config folder %s was made", c.name, dir)
		}
		if fileExists(filepath.Join(dir, installConfigFile)) || fileExists(filepath.Join(k.root, "var", "lib", "rancher", "k3s", "server", "db", "state.db")) {
			t.Errorf("%s: files were written", c.name)
		}
		if k.called("ensureK3s") {
			t.Errorf("%s: k3s was installed", c.name)
		}
	}
}

func TestRestoreRefusesARecordFromANewerHatchyard(t *testing.T) {
	k, _, disk := installKeepDisk(t)
	saved := Version
	t.Cleanup(func() { Version = saved })
	Version = "v9.0.0"
	old := oldServer(t, k)
	key := saveKey(t, old)
	if code, _, errOut := run(t, "park", "--config-dir", old); code != 0 {
		t.Fatal(errOut)
	}
	Version = "v0.3.0"
	dir := k.newMachine(t)
	disk.state = datadisk.State{Mounted: true, Marker: true, Bound: true}
	code, _, errOut := run(t, "up", "--data-disk", "auto", "--config-dir", dir, "--recovery-key-file", keyFile(t, key))
	if code == 0 || !strings.Contains(errOut, "v9.0.0, which is newer than this one (v0.3.0)") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}

func TestUpWithoutADomainNeedsARecord(t *testing.T) {
	_, _, disk := installKeepDisk(t)
	dir := filepath.Join(t.TempDir(), "etc")
	code, _, errOut := run(t, "up", "--data-disk", "auto", "--config-dir", dir)
	if code == 0 || !strings.Contains(errOut, "holds no setup record") || !strings.Contains(errOut, "Nothing was changed") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if len(disk.ensured) != 0 || fileExists(dir) {
		t.Fatalf("the disk was set up (%v) or the config folder made", disk.ensured)
	}
}

func TestUpStartsAParkedServerAgainOnTheSameMachine(t *testing.T) {
	k, up, disk := installKeepDisk(t)
	dir := oldServer(t, k)
	saveKey(t, dir)
	if code, _, errOut := run(t, "park", "--config-dir", dir); code != 0 {
		t.Fatal(errOut)
	}
	if err := os.WriteFile(agentDeps.unitPath, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	k.calls = nil
	disk.state = datadisk.State{Mounted: true, Marker: true, Bound: true}
	k.diskState = disk.state
	code, out, errOut := run(t, "up", "--data-disk", "auto", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := strings.Join(k.calls, ","); got != "startK3s,ensureK3s,letAppsRun,installAgent" {
		t.Fatalf("calls %s", got)
	}
	if len(disk.ensured) == 0 || disk.ensured[len(disk.ensured)-1] != "auto|disk-uuid" {
		t.Fatalf("ensured %v", disk.ensured)
	}
	if !strings.Contains(out, "runs again") || up.waitedForURL != "https://yard.example.com" {
		t.Fatalf("out %s", out)
	}
	// Apps that are slow to start do not fail it.
	k.appsErr = errors.New("app-blog/web has not started")
	k.k3sUp = false
	if code, _, errOut := run(t, "up", "--data-disk", "auto", "--config-dir", dir); code != 0 || !strings.Contains(errOut, "Not every app runs yet") {
		t.Fatalf("slow apps: %d %s", code, errOut)
	}
	// Another domain is refused on an installed server.
	if code, _, errOut := run(t, "up", "--data-disk", "auto", "--domain", "example.org", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "already installed here for example.com") {
		t.Fatalf("domain: %d %s", code, errOut)
	}
}

func TestUpNewInstallTakesTheGivenRecoveryKey(t *testing.T) {
	k, _, _ := installKeepDisk(t)
	_ = k
	key, _ := setuprecord.NewKey()
	dir := t.TempDir()
	code, out, errOut := run(t, upArgs(dir, "--data-disk", "auto", "--recovery-key-file", keyFile(t, key))...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got, err := loadRecoveryKey(dir); err != nil || got != key {
		t.Fatalf("key %v", err)
	}
	if strings.Contains(out+errOut, key.String()) || strings.Contains(out, "Recovery key:") {
		t.Fatal("a given key is not shown")
	}
	// Without one, a new key is made and shown once.
	dir2 := t.TempDir()
	code, out, errOut = run(t, upArgs(dir2, "--data-disk", "auto")...)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	made, err := loadRecoveryKey(dir2)
	if err != nil || strings.Count(out, made.String()) != 1 {
		t.Fatalf("made key not shown once: %v\n%s", err, out)
	}
	if code, _, errOut := run(t, upArgs(t.TempDir(), "--recovery-key-file", "x")...); code != 2 || !strings.Contains(errOut, "--data-disk") {
		t.Fatalf("key without disk: %d %s", code, errOut)
	}
}

func TestAgentWritesTheRecordAfterRequestsAndHourly(t *testing.T) {
	dir := t.TempDir()
	if err := config.SaveInstall(dir, &config.Install{Domain: "example.com", DataDisk: &config.DataDisk{UUID: "u"}}); err != nil {
		t.Fatal(err)
	}
	saved := writeRecordNow
	t.Cleanup(func() { writeRecordNow = saved })
	n := 0
	writeRecordNow = func(context.Context, string, *config.Install) error { n++; return nil }
	a := &agent{dir: dir}
	ctx := context.Background()
	a.maybeWriteRecord(ctx)
	a.maybeWriteRecord(ctx)
	if n != 1 {
		t.Fatalf("writes %d, want 1 (hourly)", n)
	}
	a.recordDue = true
	a.maybeWriteRecord(ctx)
	if n != 2 {
		t.Fatalf("writes %d after a request", n)
	}
	a.lastRecord = time.Now().Add(-2 * time.Hour)
	a.maybeWriteRecord(ctx)
	if n != 3 {
		t.Fatalf("writes %d after an hour", n)
	}
}

func TestReleaseCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"v0.3.21", "v0.3.20", true}, {"v0.3.20", "v0.3.21", false}, {"v1.0.0", "v0.9.9", true}, {"dev", "v0.1.0", false}, {"v0.1.0", "dev", false},
		{"v1.38.0+k3s1", "v1.37.2+k3s1", true}, {"v1.37.2+k3s1", "v1.37.2+k3s1", false}} {
		if got := newerRelease(c.a, c.b); got != c.want {
			t.Errorf("newerRelease(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

func TestParkDoesNotSaySafeWithoutItsNote(t *testing.T) {
	k, _, disk := installKeepDisk(t)
	dir := oldServer(t, k)
	saveKey(t, dir)
	// The disk did not mount at boot, so k3s is held stopped: not parked.
	k.k3sUp = false
	k.diskState = datadisk.State{}
	disk.state = k.diskState
	code, out, errOut := run(t, "park", "--config-dir", dir)
	if code == 0 || strings.Contains(out, "safe to delete") || !strings.Contains(errOut, "do not delete this server") {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
}

func TestParkRefusesAClusterOfManyMachines(t *testing.T) {
	k, _, _ := installKeepDisk(t)
	dir := oldServer(t, k)
	saveKey(t, dir)
	k.nodes = 2
	code, _, errOut := run(t, "park", "--config-dir", dir)
	if code == 0 || !strings.Contains(errOut, "one machine") || len(k.calls) != 0 {
		t.Fatalf("exit %d: %s %v", code, errOut, k.calls)
	}
	if fileExists(k.record()) {
		t.Fatal("a record was written")
	}
}

// parkedThenNew parks the old server and returns a new machine's config
// folder and a file with the recovery key.
func parkedThenNew(t *testing.T, k *keepDisk) (dir, keyPath string) {
	t.Helper()
	old := oldServer(t, k)
	key := saveKey(t, old)
	if code, _, errOut := run(t, "park", "--config-dir", old); code != 0 {
		t.Fatal(errOut)
	}
	return k.newMachine(t), keyFile(t, key)
}

func (k *keepDisk) assertNothingWritten(t *testing.T, dir, what string) {
	t.Helper()
	if fileExists(dir) {
		t.Errorf("%s: the config folder was made", what)
	}
	if fileExists(filepath.Join(dir, restoreMarkerFile)) || fileExists(filepath.Join(dir, installConfigFile)) {
		t.Errorf("%s: the config folder was written", what)
	}
	if fileExists(filepath.Join(k.root, "var", "lib", "rancher", "k3s", "server", "db", "state.db")) {
		t.Errorf("%s: a datastore was put back", what)
	}
	if k.called("ensureK3s") {
		t.Errorf("%s: k3s was installed", what)
	}
}

func TestRestoreRefusesANewerK3sBeforeWritingAnything(t *testing.T) {
	k, _, _ := installKeepDisk(t)
	facts := recordDeps.facts
	recordDeps.facts = func(ctx context.Context, cfg *config.Install) (string, string, []cluster.VolumeFolder, error) {
		n, _, v, err := facts(ctx, cfg)
		return n, "v1.99.0+k3s1", v, err
	}
	dir, kf := parkedThenNew(t, k)
	code, _, errOut := run(t, "up", "--data-disk", "auto", "--config-dir", dir, "--recovery-key-file", kf)
	if code == 0 || !strings.Contains(errOut, "newer than the k3s") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	k.assertNothingWritten(t, dir, "newer k3s")
}

func TestRestoreRefusesADamagedRecordBeforeWritingAnything(t *testing.T) {
	k, _, _ := installKeepDisk(t)
	dir, kf := parkedThenNew(t, k)
	b, err := os.ReadFile(k.record())
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-20] ^= 0xff
	if err := os.WriteFile(k.record(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, "up", "--data-disk", "auto", "--config-dir", dir, "--recovery-key-file", kf)
	if code == 0 || !strings.Contains(errOut, "backup") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	k.assertNothingWritten(t, dir, "damaged record")
}

func TestRestoreRefusesAMachineWithItsOwnK3sBeforeTheDisk(t *testing.T) {
	k, _, disk := installKeepDisk(t)
	dir, kf := parkedThenNew(t, k)
	k.k3s = true
	before := len(disk.ensured)
	code, _, errOut := run(t, "up", "--data-disk", "auto", "--config-dir", dir, "--recovery-key-file", kf)
	if code == 0 || !strings.Contains(errOut, "already has Kubernetes") || len(disk.ensured) != before {
		t.Fatalf("exit %d: %s; ensured %v", code, errOut, disk.ensured)
	}
	k.assertNothingWritten(t, dir, "own k3s")
}

func TestRestoreCutOffIsFinishedByRunningAgain(t *testing.T) {
	k, _, _ := installKeepDisk(t)
	dir, kf := parkedThenNew(t, k)
	// A run cut off after the marker: part of k3s's files are back.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, restoreMarkerFile), []byte("cut off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	k.put(t, "/var/lib/rancher/k3s/server/db/state.db", "half written")
	k.put(t, "/var/lib/rancher/k3s/server/token", "K10token\n")
	code, out, errOut := run(t, "up", "--data-disk", "auto", "--config-dir", dir, "--recovery-key-file", kf)
	if code != 0 || !strings.Contains(out, "is back on this machine") {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	if fileExists(filepath.Join(dir, restoreMarkerFile)) {
		t.Fatal("the marker is left")
	}
}

// boundHost is a machine whose app data already lives on the data disk:
// the disk mounted, k3s's storage bound to it, k3s running.
type boundHost struct{ datadisk.Host }

func (boundHost) Run(context.Context, string, ...string) ([]byte, error) { return nil, nil }
func (boundHost) ReadFile(name string) ([]byte, error) {
	if name == "/proc/self/mountinfo" {
		l := datadisk.DefaultLayout()
		return []byte("20 1 252:1 / / rw - ext4 /dev/vda1 rw\n" +
			"21 1 8:16 / " + l.MountPoint + " rw - ext4 /dev/sda rw\n" +
			"22 1 8:16 /storage " + l.StorageDir + " rw - ext4 /dev/sda rw\n"), nil
	}
	return nil, os.ErrNotExist
}
func (boundHost) Exists(string) bool                          { return false }
func (boundHost) Usage(string) (uint64, uint64, error)        { return 100, 10, nil }
func (boundHost) Entries(string) ([]string, error)            { return nil, nil }
func (boundHost) EvalSymlinks(n string) (string, error)       { return n, nil }
func (boundHost) Tree(string) (datadisk.TreeCount, error)     { return datadisk.TreeCount{}, nil }
func (boundHost) MkdirAll(string, os.FileMode) error          { return nil }
func (boundHost) Rename(string, string) error                 { return nil }
func (boundHost) Remove(string) error                         { return nil }
func (boundHost) WriteFile(string, []byte, os.FileMode) error { return nil }

func TestMoveDataGivesAMovedServerItsRecoveryKeyAndRecord(t *testing.T) {
	k, _, _ := installKeepDisk(t)
	dir := oldServer(t, k)
	saved := newMover
	t.Cleanup(func() { newMover = saved })
	newMover = func(dir string, log func(string)) (*datadisk.Mover, error) {
		m := &datadisk.Manager{Host: boundHost{}, Layout: datadisk.DefaultLayout(), Log: log}
		return &datadisk.Mover{Manager: m, StatePath: filepath.Join(dir, moveStateFile)}, nil
	}
	// A server moved by an older move-data: a data disk, no recovery key,
	// no setup record.
	code, out, errOut := run(t, "move-data", "--config-dir", dir, "--data-disk", "auto")
	if code != 0 || !strings.Contains(out, "nothing to move") {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	key, err := loadRecoveryKey(dir)
	if err != nil || strings.Count(out, key.String()) != 1 || !strings.Contains(out, "This key is shown once") {
		t.Fatalf("the key was not made and shown once: %v\n%s", err, out)
	}
	if _, err := setuprecord.Open(k.record(), key, ""); err != nil {
		t.Fatalf("no setup record that the key opens: %v", err)
	}
	// Again: the key is not shown again; the record is written again.
	code, out, _ = run(t, "move-data", "--config-dir", dir, "--data-disk", "auto")
	if code != 0 || strings.Contains(out, key.String()) {
		t.Fatalf("second run: %d\n%s", code, out)
	}
}

func TestParkDoesNotStopAnAgentServiceThatIsNotThere(t *testing.T) {
	k, _, _ := installKeepDisk(t)
	dir := oldServer(t, k)
	saveKey(t, dir)
	recordDeps.agentUnit = func() bool { return false }
	code, out, errOut := run(t, "park", "--config-dir", dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if k.called("stopAgent") || strings.Contains(out+errOut, "Stopping the installer agent") {
		t.Fatalf("calls %v; out:\n%s", k.calls, out)
	}
}

func TestAgentTakesItsOwnStopEndingSystemctlAsStopped(t *testing.T) {
	savedAgent, savedPark := agentDeps, agentParkDeps
	t.Cleanup(func() { agentDeps, agentParkDeps = savedAgent, savedPark })
	agentParkDeps.underSystemd = func() bool { return true }
	var logged strings.Builder
	a := &agent{parked: true, log: slog.New(slog.NewTextHandler(&logged, nil))}
	// systemctl ended with the service's cgroup: the stop is happening.
	agentDeps.systemctl = func(...string) error { return errors.New("signal: terminated") }
	a.afterLoop(context.Background())
	if strings.Contains(logged.String(), "could not be stopped") || !strings.Contains(logged.String(), "service is stopped") {
		t.Fatalf("logged:\n%s", logged.String())
	}
	// A stop that really failed still says so.
	logged.Reset()
	agentDeps.systemctl = func(...string) error { return errors.New("exit status 1: Access denied") }
	a.afterLoop(context.Background())
	if !strings.Contains(logged.String(), "could not be stopped") {
		t.Fatalf("logged:\n%s", logged.String())
	}
}

func TestStatusSaysWhenADataDiskServerCannotBeBroughtBack(t *testing.T) {
	k, _, _ := installKeepDisk(t)
	dir := oldServer(t, k)
	cfg, err := config.LoadInstall(dir)
	if err != nil {
		t.Fatal(err)
	}
	line, well := setupRecordLine(dir, cfg)
	if well || !strings.Contains(line, "no recovery key") || !strings.Contains(line, "sudo hatchyard upgrade") {
		t.Fatalf("no key: %v %q", well, line)
	}
	key := saveKey(t, dir)
	line, well = setupRecordLine(dir, cfg)
	if well || !strings.Contains(line, "holds no setup record") || !strings.Contains(line, "sudo hatchyard upgrade") {
		t.Fatalf("no record: %v %q", well, line)
	}
	refreshSetupRecord(context.Background(), dir, func(s string) { t.Log(s) })
	if _, err := setuprecord.Open(k.record(), key, ""); err != nil {
		t.Fatal(err)
	}
	if line, well = setupRecordLine(dir, cfg); !well || line != "" {
		t.Fatalf("with both: %v %q", well, line)
	}
	// A server without a data disk has nothing to say.
	cfg.DataDisk = nil
	if line, well = setupRecordLine(dir, cfg); !well || line != "" {
		t.Fatalf("no disk: %v %q", well, line)
	}
}
