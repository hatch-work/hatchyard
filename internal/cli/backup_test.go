package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"

	"github.com/hatch-work/hatchyard/internal/backup"
	"github.com/hatch-work/hatchyard/internal/gateway"
)

type cliSnap struct {
	id, host, item, reason, file string
	data                         []byte
}

type cliExit int

func (e cliExit) Error() string   { return fmt.Sprintf("command terminated with exit code %d", int(e)) }
func (e cliExit) ExitStatus() int { return int(e) }

// backupFakeCluster runs "restic" in memory for the CLI tests.
type backupFakeCluster struct {
	mu      sync.Mutex
	secrets map[string]map[string][]byte
	snaps   []cliSnap
	stdin   []byte
	inited  bool
	reach   []string
}

func (c *backupFakeCluster) SecretData(_ context.Context, ns, name string) (map[string][]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.secrets[ns+"/"+name], nil
}
func (c *backupFakeCluster) PutSecret(_ context.Context, ns, name string, d map[string][]byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.secrets[ns+"/"+name] = d
	return nil
}
func (c *backupFakeCluster) DeleteSecret(_ context.Context, ns, name string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.secrets, ns+"/"+name)
	return nil
}
func (c *backupFakeCluster) ApplyNetworkPolicy(context.Context, *networkingv1.NetworkPolicy) error {
	return nil
}
func (c *backupFakeCluster) DeleteNetworkPolicy(context.Context, string, string) error { return nil }
func (c *backupFakeCluster) FenceNamespace(context.Context, string) error              { return nil }
func (c *backupFakeCluster) WhoCanReach(context.Context, string, []string) ([]string, error) {
	return c.reach, nil
}
func (c *backupFakeCluster) PodFor(context.Context, string, string) (string, error) {
	return "pod", nil
}
func (c *backupFakeCluster) StartPod(_ context.Context, p *corev1.Pod) (string, error) {
	return p.Name, nil
}
func (c *backupFakeCluster) DeletePod(context.Context, string, string) error { return nil }

func argAfter(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func tagOf(args []string, prefix string) string {
	for i, a := range args {
		if a == "--tag" && i+1 < len(args) && strings.HasPrefix(args[i+1], prefix) {
			return strings.TrimPrefix(args[i+1], prefix)
		}
	}
	return ""
}

func (c *backupFakeCluster) Exec(_ context.Context, ns, _, container string, cmd []string, stdin io.Reader, stdout io.Writer) error {
	var in []byte
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	if container != "restic" {
		if stdin != nil {
			c.mu.Lock()
			c.stdin = in
			c.mu.Unlock()
			return nil
		}
		_, err := stdout.Write([]byte("DUMP"))
		return err
	}
	args := cmd[1:]
	for len(args) > 1 && args[0] == "-o" {
		args = args[2:]
	}
	var out bytes.Buffer
	c.mu.Lock()
	switch args[0] {
	case "cat":
		if !c.inited {
			c.mu.Unlock()
			return cliExit(10)
		}
	case "init":
		c.inited = true
	case "backup":
		id := fmt.Sprintf("%064x", len(c.snaps)+1)
		c.snaps = append(c.snaps, cliSnap{id: id, host: argAfter(args, "--host"), item: tagOf(args, "item="), reason: tagOf(args, "reason="), file: argAfter(args, "--stdin-filename"), data: in})
		fmt.Fprintf(&out, `{"message_type":"summary","snapshot_id":%q,"total_bytes_processed":%d}`+"\n", id, len(in))
	case "snapshots":
		list := []map[string]any{}
		for i, s := range c.snaps {
			if s.host == argAfter(args, "--host") && (tagOf(args, "item=") == "" || tagOf(args, "item=") == s.item) {
				list = append(list, map[string]any{"id": s.id, "time": time.Date(2026, 12, 5, 10, i, 0, 0, time.UTC), "paths": []string{"/" + s.file},
					"tags": []string{"item=" + s.item, "reason=" + s.reason}, "summary": map[string]any{"total_bytes_processed": len(s.data)}})
			}
		}
		b, _ := json.Marshal(list)
		out.Write(b)
	case "dump":
		for _, s := range c.snaps {
			if s.id == args[1] {
				out.Write(s.data)
			}
		}
	}
	c.mu.Unlock()
	_, err := stdout.Write(out.Bytes())
	return err
}
func (c *backupFakeCluster) ScaleDown(context.Context, string, string) (map[string]int32, error) {
	return map[string]int32{"Deployment/x": 1}, nil
}
func (c *backupFakeCluster) ScaleTo(context.Context, string, map[string]int32) error { return nil }
func (c *backupFakeCluster) PauseSync(context.Context, string) (func(context.Context) error, error) {
	return nil, nil
}

func (c *backupFakeCluster) snapOf(item string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.snaps) - 1; i >= 0; i-- {
		if c.snaps[i].item == item && c.snaps[i].reason != "pre-restore" {
			return c.snaps[i].id
		}
	}
	return ""
}

type backupFakeGateway struct {
	mu      sync.Mutex
	apps    []gateway.App
	reports []gateway.BackupStatus
	keys    []gateway.BackupKey
}

func (g *backupFakeGateway) ListApps(context.Context) ([]gateway.App, error) { return g.apps, nil }
func (g *backupFakeGateway) ListBundles(context.Context) ([]gateway.Bundle, error) {
	return []gateway.Bundle{{Name: "gitea"}, {Name: "apps"}}, nil
}
func (g *backupFakeGateway) ReportBackups(_ context.Context, st gateway.BackupStatus) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reports = append(g.reports, st)
	return nil
}
func (g *backupFakeGateway) PutBackupKey(_ context.Context, k gateway.BackupKey) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.keys = append(g.keys, k)
	return nil
}

func withFakeBackups(t *testing.T) (dir string, c *backupFakeCluster, g *backupFakeGateway) {
	t.Helper()
	dir = t.TempDir()
	c = &backupFakeCluster{secrets: map[string]map[string][]byte{"hatchyard/hatchyard-master-key": {"key": []byte("k")}}}
	g = &backupFakeGateway{apps: []gateway.App{{ID: "0123456789abcdef0123456789abcdef", Name: "db", Recipe: "postgres", Namespace: "app-db", Placed: true, State: "running"}}}
	settings := backup.SettingsFile(filepath.Join(dir, "backup-settings.json"))
	oldEnv, oldProbe := newBackupEnv, probeTarget
	newBackupEnv = func(d string, log func(string)) (*backupEnv, error) {
		return &backupEnv{dir: d, gw: g, sched: backup.Schedule{Minute: 30, PruneEvery: 24 * time.Hour, VerifyEvery: 7 * 24 * time.Hour},
			now: func() time.Time { return time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC) },
			runner: &backup.Runner{Cluster: c, Host: "install-1", Log: log, Gateway: fakeDB{}, TempDir: t.TempDir(), Settings: settings,
				Lookup: func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("203.0.113.9")}, nil }}}, nil
	}
	probeTarget = func(context.Context, backup.Target) error { return nil }
	t.Cleanup(func() { newBackupEnv, probeTarget = oldEnv, oldProbe })
	return dir, c, g
}

type fakeDB struct{}

func (fakeDB) BackupDB(_ context.Context, w io.Writer) error {
	_, err := w.Write([]byte("SQLite format 3\x00"))
	return err
}

func writeTarget(t *testing.T, dir string) string {
	t.Helper()
	p := filepath.Join(dir, "target.yaml")
	os.WriteFile(p, []byte("endpoint: fra1.digitaloceanspaces.com\nbucket: hatchyard-backups\nregion: fra1\naccess_key_id: DO00EXAMPLEKEY12\nsecret_access_key: the-secret-access-key\n"), 0o600)
	return p
}

func TestBackupSetupNowStatus(t *testing.T) {
	dir, c, g := withFakeBackups(t)
	code, out, errOut := run(t, "backup", "now", "--config-dir", dir)
	if code == 0 || !strings.Contains(errOut, "not set up") {
		t.Fatalf("now before setup: %d %s %s", code, out, errOut)
	}
	code, out, errOut = run(t, "backup", "setup", "--config-dir", dir, "--target", writeTarget(t, dir))
	if code != 0 {
		t.Fatalf("setup: %d %s %s", code, out, errOut)
	}
	if len(g.keys) != 1 || !strings.Contains(out, g.keys[0].Key) || !strings.Contains(out, "shown only this once") || !strings.Contains(out, g.keys[0].Fingerprint) {
		t.Fatalf("setup output:\n%s", out)
	}
	if strings.Contains(out+errOut, "the-secret-access-key") || strings.Contains(out+errOut, "DO00EXAMPLEKEY12") {
		t.Fatal("setup printed a credential")
	}
	st, _ := backup.LoadStatus(dir)
	if !st.Configured || len(st.Items) != 3 || st.Items[0].ID != "gateway" || st.Items[1].ID != "gitea" || st.Items[2].ID != "app:0123456789abcdef0123456789abcdef" {
		t.Fatalf("status after setup %+v", st)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, backup.StatusFile))
	if bytes.Contains(raw, []byte(g.keys[0].Key)) || bytes.Contains(raw, []byte("the-secret-access-key")) {
		t.Fatal("the status file holds a secret")
	}

	code, out, errOut = run(t, "backup", "now", "--config-dir", dir)
	if code != 0 || strings.Count(out, "Backed up") != 3 {
		t.Fatalf("now: %d\n%s\n%s", code, out, errOut)
	}
	st, _ = backup.LoadStatus(dir)
	for _, it := range st.Items {
		if it.LastGood.IsZero() || it.LastSnapshot == "" {
			t.Errorf("item %s not recorded: %+v", it.ID, it)
		}
	}
	if last := g.reports[len(g.reports)-1]; len(last.Items) != 3 {
		t.Errorf("report %+v", last)
	}
	if code, _, errOut := run(t, "backup", "now", "gitea;rm", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "not a backup item") {
		t.Errorf("bad item: %d %s", code, errOut)
	}

	code, out, _ = run(t, "backup", "status", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "bucket hatchyard-backups at fra1.digitaloceanspaces.com") || !strings.Contains(out, "database dump") {
		t.Fatalf("status:\n%s", out)
	}

	// Restore needs --yes, and takes a snapshot first.
	if code, _, errOut := run(t, "backup", "restore", "app:0123456789abcdef0123456789abcdef", "--snapshot", "deadbeef", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "--yes") {
		t.Fatalf("restore without --yes: %d %s", code, errOut)
	}
	// It never picks a snapshot by itself.
	if code, _, errOut := run(t, "backup", "restore", "app:0123456789abcdef0123456789abcdef", "--yes", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "--snapshot") {
		t.Fatalf("restore without a snapshot: %d %s", code, errOut)
	}
	pg := c.snapOf("app:0123456789abcdef0123456789abcdef")
	code, out, errOut = run(t, "backup", "restore", "app:0123456789abcdef0123456789abcdef", "--snapshot", pg[:12], "--yes", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "To undo it") || string(c.stdin) != "DUMP" {
		t.Fatalf("restore: %d %s %s stdin %q", code, out, errOut, c.stdin)
	}
	code, out, _ = run(t, "backup", "list", "app:0123456789abcdef0123456789abcdef", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "pre-restore copy") || !strings.Contains(out, pg[:8]) {
		t.Fatalf("list:\n%s", out)
	}
	file := filepath.Join(dir, "gitea.tar")
	gs := c.snapOf("gitea")
	code, out, errOut = run(t, "backup", "restore", "gitea", "--snapshot", gs, "--to-file", file, "--config-dir", dir)
	if b, _ := os.ReadFile(file); code != 0 || string(b) != "DUMP" {
		t.Fatalf("to-file: %d %s %s", code, out, errOut)
	}
	if code, _, _ := run(t, "backup", "restore", "gitea", "--snapshot", gs, "--to-file", file, "--config-dir", dir); code == 0 {
		t.Error("--to-file overwrote a file")
	}

	// Setting up again without the key would start over with a new key:
	// it is refused unless asked for.
	if code, _, errOut := run(t, "backup", "setup", "--config-dir", dir, "--target", writeTarget(t, dir)); code == 0 || !strings.Contains(errOut, "--replace") {
		t.Fatalf("setup again: %d %s", code, errOut)
	}
	keyFile := filepath.Join(dir, "key")
	os.WriteFile(keyFile, []byte(g.keys[0].Key+"\n"), 0o600)
	code, out, errOut = run(t, "backup", "setup", "--config-dir", dir, "--target", writeTarget(t, dir), "--key-file", keyFile)
	if code != 0 || !strings.Contains(out, "Opened the backups already in") || strings.Contains(out, "shown only this once") {
		t.Fatalf("setup with the key: %d %s %s", code, out, errOut)
	}
	if g.keys[1].StackID != "install-1" {
		t.Errorf("the console gets no stack id: %+v", g.keys[1])
	}
}

func TestPurgeRefusedWhenBackupsCannotBeChecked(t *testing.T) {
	dir := t.TempDir()
	var logs []string
	log := func(s string) { logs = append(logs, s) }
	err := realSnapshotTool(context.Background(), dir, "jenkins", "pre-remove", true, log)
	if err == nil || !strings.Contains(err.Error(), "nothing was deleted") || !strings.Contains(err.Error(), "--no-backup") {
		t.Fatalf("purge: %v", err)
	}
	if err := realSnapshotTool(context.Background(), dir, "jenkins", "pre-upgrade", false, log); err != nil {
		t.Fatalf("an upgrade is not stopped: %v", err)
	}
}

func TestAgentBackupRoundAndRequests(t *testing.T) {
	dir, c, g := withFakeBackups(t)
	a := &agent{dir: dir, out: io.Discard, errOut: io.Discard}

	// Not set up: the agent says so to the gateway and looks again in an hour.
	a.maybeBackup(context.Background())
	if len(g.reports) != 1 || g.reports[0].Configured || g.reports[0].NextRun.IsZero() {
		t.Fatalf("reports %+v", g.reports)
	}
	if code, _, errOut := run(t, "backup", "setup", "--config-dir", dir, "--target", writeTarget(t, dir)); code != 0 {
		t.Fatal(errOut)
	}
	st, _ := backup.LoadStatus(dir)
	st.NextRun = time.Time{}
	backup.SaveStatus(dir, st)
	a.nextBackupLook = time.Time{}
	a.maybeBackup(context.Background())
	st, _ = backup.LoadStatus(dir)
	if st.LastPrune.IsZero() || st.LastCheck.IsZero() || st.Items[2].LastGood.IsZero() || st.Items[2].LastVerified.IsZero() {
		t.Fatalf("after the round %+v", st)
	}

	for name, req := range map[string]gateway.InstallRequest{
		"bad action":  {Kind: "backup", Action: "add", Bundle: gateway.BackupBundle},
		"bad item":    {Kind: "backup", Action: "restore", Bundle: gateway.BackupBundle, Set: map[string]string{"item": "x y"}},
		"no item":     {Kind: "backup", Action: "restore", Bundle: gateway.BackupBundle},
		"bad snap":    {Kind: "backup", Action: "restore", Bundle: gateway.BackupBundle, Set: map[string]string{"item": "gitea", "snapshot": "-x"}},
		"extra":       {Kind: "backup", Action: "now", Bundle: gateway.BackupBundle, Set: map[string]string{"cmd": "sh"}},
		"wrong queue": {Kind: "backup", Action: "now", Bundle: "gitea"},
	} {
		if a.check(req) == "" {
			t.Errorf("%s: accepted", name)
		}
	}
	if a.check(gateway.InstallRequest{Kind: "backup", Action: "restore", Bundle: gateway.BackupBundle, Set: map[string]string{"item": "app:0123456789abcdef0123456789abcdef"}}) == "" {
		t.Error("a restore without a snapshot was accepted")
	}
	ok := gateway.InstallRequest{Kind: "backup", Action: "restore", Bundle: gateway.BackupBundle,
		Set: map[string]string{"item": "app:0123456789abcdef0123456789abcdef", "snapshot": c.snapOf("app:0123456789abcdef0123456789abcdef")}}
	if r := a.check(ok); r != "" {
		t.Fatalf("a good restore was refused: %s", r)
	}
	var out bytes.Buffer
	if err := a.runBackupRequest(context.Background(), IO{Stdout: &out, Stderr: &out}, ok); err != nil || !strings.Contains(out.String(), "Restored db") {
		t.Fatalf("restore request: %v\n%s", err, out.String())
	}
}

func TestEngineSnapshotsNotConfigured(t *testing.T) {
	dir, _, _ := withFakeBackups(t)
	s := engineSnapshots{dir: dir, log: func(string) {}}
	app := gateway.App{ID: "0123456789abcdef0123456789abcdef", Name: "db", Recipe: "postgres", Namespace: "app-db"}
	if taken, err := s.Snapshot(context.Background(), app, "pre-upgrade"); taken || err != nil {
		t.Fatalf("not set up: %v %v", taken, err)
	}
	if code, _, errOut := run(t, "backup", "setup", "--config-dir", dir, "--target", writeTarget(t, dir)); code != 0 {
		t.Fatal(errOut)
	}
	if taken, err := s.Snapshot(context.Background(), app, "pre-upgrade"); !taken || err != nil {
		t.Fatalf("set up: %v %v", taken, err)
	}
}

// An app whose recipe was taken out of the catalog does not stop the
// backups of the rest of the stack, and the output says it is not backed up.
func TestBackupSkipsAppNotInCatalog(t *testing.T) {
	dir, _, g := withFakeBackups(t)
	g.apps = append(g.apps, gateway.App{ID: "fedcba9876543210fedcba9876543210", Name: "flows", Recipe: "gone-recipe", Namespace: "app-flows", Placed: true, State: "running"})
	if code, out, errOut := run(t, "backup", "setup", "--config-dir", dir, "--target", writeTarget(t, dir)); code != 0 {
		t.Fatalf("setup: %d %s %s", code, out, errOut)
	}
	code, out, errOut := run(t, "backup", "now", "--config-dir", dir)
	if code != 0 || strings.Count(out, "Backed up") != 3 {
		t.Fatalf("now: %d\n%s\n%s", code, out, errOut)
	}
	if !strings.Contains(out+errOut, "flows (recipe gone-recipe) is not backed up") || !strings.Contains(out+errOut, "you can remove it or keep it") {
		t.Fatalf("no note about the app:\n%s\n%s", out, errOut)
	}
}

// The backup before removing an app not in the catalog fails plainly,
// saying how to delete its data anyway.
func TestEngineSnapshotAppNotInCatalog(t *testing.T) {
	dir, _, _ := withFakeBackups(t)
	if code, _, errOut := run(t, "backup", "setup", "--config-dir", dir, "--target", writeTarget(t, dir)); code != 0 {
		t.Fatal(errOut)
	}
	s := engineSnapshots{dir: dir, log: func(string) {}}
	app := gateway.App{ID: "fedcba9876543210fedcba9876543210", Name: "flows", Recipe: "gone-recipe", Namespace: "app-flows"}
	if _, err := s.Snapshot(context.Background(), app, "pre-remove"); err == nil || !strings.Contains(err.Error(), "no longer in the catalog") || !strings.Contains(err.Error(), "remove it without deleting the data first") {
		t.Fatalf("%v", err)
	}
}

// A stopped app's own database: a dump or a restore run by hand on the box
// is refused plainly (the gateway would stop the database under it), and
// a skipped dump is no failed backup. Under a request (the agent's backup
// request, the backup before a remove) its database is started for the
// work only, and stopped again after while the app is still stopped.
func TestStoppedAppOwnDatabaseBackups(t *testing.T) {
	dir, _, g := withFakeBackups(t)
	if code, _, errOut := run(t, "backup", "setup", "--config-dir", dir, "--target", writeTarget(t, dir)); code != 0 {
		t.Fatal(errOut)
	}
	if code, out, errOut := run(t, "backup", "now", "--config-dir", dir); code != 0 {
		t.Fatalf("now: %d %s %s", code, out, errOut)
	}
	id := g.apps[0].ID
	g.apps[0].State = "stopped"

	code, out, errOut := run(t, "backup", "now", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "Skipped db: db is stopped, and the backup of db runs in its own pod") || strings.Contains(out+errOut, "failed") {
		t.Fatalf("now by hand: %d\n%s\n%s", code, out, errOut)
	}
	st, _ := backup.LoadStatus(dir)
	for _, it := range st.Items {
		if it.LastError != "" {
			t.Fatalf("a skipped dump counts as failed: %+v", it)
		}
	}
	a := &agent{dir: dir, out: io.Discard, errOut: io.Discard}
	snap := ""
	for _, it := range st.Items {
		if it.ID == "app:"+id {
			snap = it.LastSnapshot
		}
	}
	code, out, errOut = run(t, "backup", "restore", "app:"+id, "--snapshot", snap, "--yes", "--config-dir", dir)
	if code == 0 || !strings.Contains(errOut, "db is stopped") || !strings.Contains(errOut, "from the console") {
		t.Fatalf("restore by hand: %d\n%s\n%s", code, out, errOut)
	}

	var buf bytes.Buffer
	req := gateway.InstallRequest{Kind: "backup", Action: "restore", Bundle: gateway.BackupBundle, Set: map[string]string{"item": "app:" + id, "snapshot": snap}}
	if err := a.runBackupRequest(context.Background(), IO{Stdout: &buf, Stderr: &buf}, req); err != nil ||
		!strings.Contains(buf.String(), "starting db for the restore only") || !strings.Contains(buf.String(), "Restored db") || !strings.Contains(buf.String(), "db is stopped again") {
		t.Fatalf("restore request: %v\n%s", err, buf.String())
	}
	buf.Reset()
	now := gateway.InstallRequest{Kind: "backup", Action: "now", Bundle: gateway.BackupBundle, Set: map[string]string{"item": "app:" + id}}
	if err := a.runBackupRequest(context.Background(), IO{Stdout: &buf, Stderr: &buf}, now); err != nil ||
		!strings.Contains(buf.String(), "starting db for the backup only") || !strings.Contains(buf.String(), "Backed up db") {
		t.Fatalf("backup request: %v\n%s", err, buf.String())
	}

	var logs []string
	s := engineSnapshots{dir: dir, log: func(l string) { logs = append(logs, l) }}
	if taken, err := s.Snapshot(context.Background(), g.apps[0], "pre-remove"); !taken || err != nil ||
		!strings.Contains(strings.Join(logs, "\n"), "starting db for the backup only") {
		t.Fatalf("the backup before a purge: %v %v %q", taken, err, logs)
	}
}
