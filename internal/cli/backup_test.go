package cli

import (
	"bytes"
	"context"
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

// backupFakeCluster runs "restic" in memory for the CLI tests.
type backupFakeCluster struct {
	mu      sync.Mutex
	secrets map[string]map[string][]byte
	n       int
	args    [][]string
	stdin   []byte
	inited  bool
}

func (c *backupFakeCluster) EnsureNamespace(context.Context, string) error { return nil }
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
func (c *backupFakeCluster) PodFor(context.Context, string, string) (string, error) {
	return "pod", nil
}
func (c *backupFakeCluster) Exec(_ context.Context, _, _, _ string, _ []string, stdin io.Reader, stdout io.Writer) error {
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		c.mu.Lock()
		c.stdin = b
		c.mu.Unlock()
		return nil
	}
	_, err := stdout.Write([]byte("DUMP"))
	return err
}
func (c *backupFakeCluster) RunPod(_ context.Context, p *corev1.Pod, stdin io.Reader, stdout io.Writer) error {
	if stdin != nil {
		io.Copy(io.Discard, stdin)
	}
	args := p.Spec.Containers[0].Args
	c.mu.Lock()
	c.args = append(c.args, args)
	c.n++
	n := c.n
	c.mu.Unlock()
	switch args[0] {
	case "cat":
		if !c.inited {
			return fmt.Errorf("restic stopped with exit code 10: repository does not exist")
		}
	case "init":
		c.inited = true
	case "backup":
		fmt.Fprintf(stdout, `{"message_type":"summary","snapshot_id":"%064x","total_bytes_processed":4}`+"\n", n)
	case "snapshots":
		fmt.Fprintf(stdout, `[{"id":"%064x","time":"2026-12-05T10:00:00Z","tags":["reason=scheduled"],"summary":{"total_bytes_processed":4}}]`, 1)
	case "dump":
		stdout.Write([]byte("DUMP"))
	}
	return nil
}
func (c *backupFakeCluster) ScaleDown(context.Context, string, string) (map[string]int32, error) {
	return map[string]int32{"Deployment/x": 1}, nil
}
func (c *backupFakeCluster) ScaleTo(context.Context, string, map[string]int32) error { return nil }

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
	oldEnv, oldProbe := newBackupEnv, probeTarget
	newBackupEnv = func(d string, log func(string)) (*backupEnv, error) {
		return &backupEnv{dir: d, gw: g, sched: backup.Schedule{Minute: 30, PruneEvery: 24 * time.Hour, VerifyEvery: 7 * 24 * time.Hour},
			now: func() time.Time { return time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC) },
			runner: &backup.Runner{Cluster: c, Host: "install-1", Log: log, Gateway: fakeDB{}, TempDir: t.TempDir(),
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
	if code, _, errOut := run(t, "backup", "restore", "app:0123456789abcdef0123456789abcdef", "--config-dir", dir); code == 0 || !strings.Contains(errOut, "--yes") {
		t.Fatalf("restore without --yes: %d %s", code, errOut)
	}
	code, out, errOut = run(t, "backup", "restore", "app:0123456789abcdef0123456789abcdef", "--yes", "--config-dir", dir)
	if code != 0 || !strings.Contains(out, "To undo it") || string(c.stdin) != "DUMP" {
		t.Fatalf("restore: %d %s %s stdin %q", code, out, errOut, c.stdin)
	}
	file := filepath.Join(dir, "gitea.tar")
	code, out, errOut = run(t, "backup", "restore", "gitea", "--to-file", file, "--config-dir", dir)
	if b, _ := os.ReadFile(file); code != 0 || string(b) != "DUMP" {
		t.Fatalf("to-file: %d %s %s", code, out, errOut)
	}
	if code, _, _ := run(t, "backup", "restore", "gitea", "--to-file", file, "--config-dir", dir); code == 0 {
		t.Error("--to-file overwrote a file")
	}
}

func TestAgentBackupRoundAndRequests(t *testing.T) {
	dir, _, g := withFakeBackups(t)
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
	ok := gateway.InstallRequest{Kind: "backup", Action: "restore", Bundle: gateway.BackupBundle, Set: map[string]string{"item": "app:0123456789abcdef0123456789abcdef"}}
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
