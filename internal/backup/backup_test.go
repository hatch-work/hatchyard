package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/recipes"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

// The example from AWS's Signature Version 4 documentation for S3
// ("GET Object", header-based auth), so the signer is checked against a
// value we did not compute ourselves.
func TestSignV4KnownVector(t *testing.T) {
	req, _ := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	tg := Target{AccessKeyID: "AKIAIOSFODNN7EXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", Region: "us-east-1"}
	signV4(req, tg, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Errorf("Authorization\n got %s\nwant %s", got, want)
	}
}

func TestProbeAgainstFakeS3(t *testing.T) {
	f := newFakeS3(t)
	if err := Probe(context.Background(), f.target(), nil); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if len(f.objects) != 0 {
		t.Errorf("the probe left objects behind: %v", f.objects)
	}

	bad := f.target()
	bad.SecretAccessKey = "wrong-secret-key-zzzzzz"
	err := Probe(context.Background(), bad, nil)
	if err == nil || !strings.Contains(err.Error(), "refused the access key") {
		t.Fatalf("wrong key: %v", err)
	}
	if strings.Contains(err.Error(), bad.SecretAccessKey) || strings.Contains(err.Error(), f.secret) {
		t.Error("an error quoted a secret key")
	}

	nob := f.target()
	nob.Bucket = "nope-bucket"
	if err := Probe(context.Background(), nob, nil); err == nil || !strings.Contains(err.Error(), "no bucket nope-bucket") {
		t.Errorf("missing bucket: %v", err)
	}
}

func TestTargetParseAndRedaction(t *testing.T) {
	good := "endpoint: fra1.digitaloceanspaces.com\nbucket: hatchyard-backups\npath: stacks/abc\nregion: fra1\naccess_key_id: DO00EXAMPLEKEY1234\nsecret_access_key: s3cr3t-very-long-value\n"
	tg, err := ParseTarget([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if tg.Repository() != "s3:https://fra1.digitaloceanspaces.com/hatchyard-backups/stacks/abc" {
		t.Errorf("repository %s", tg.Repository())
	}
	for _, s := range []string{tg.String(), fmt.Sprintf("%v", tg), fmt.Sprintf("%+v", tg), fmt.Sprintf("%#v", tg)} {
		if strings.Contains(s, "s3cr3t") || strings.Contains(s, "DO00EXAMPLE") {
			t.Errorf("printing the target shows a key: %s", s)
		}
	}
	back, key, err := TargetFromSecret(tg.SecretData(strings.Repeat("k", 43)))
	if err != nil || back != tg || key != strings.Repeat("k", 43) {
		t.Errorf("round trip: %v %v", back, err)
	}

	for name, text := range map[string]string{
		"scheme":     strings.Replace(good, "endpoint: ", "endpoint: https://", 1),
		"bucket":     strings.Replace(good, "hatchyard-backups", "Bad_Bucket", 1),
		"path dots":  strings.Replace(good, "stacks/abc", "stacks/../x", 1),
		"path slash": strings.Replace(good, "stacks/abc", "/stacks", 1),
		"no secret":  strings.Replace(good, "secret_access_key: s3cr3t-very-long-value\n", "", 1),
		"unknown":    good + "extra: 1\n",
		"not yaml":   "endpoint: [",
	} {
		_, err := ParseTarget([]byte(text))
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("%s: the error quotes the secret: %v", name, err)
		}
	}
}

func TestReadTargetFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not checked on Windows")
	}
	p := filepath.Join(t.TempDir(), "target.yaml")
	os.WriteFile(p, []byte("endpoint: x.example.com\nbucket: bkt\nregion: r1\naccess_key_id: AKEXAMPLE1\nsecret_access_key: secretsecret\n"), 0o644)
	if _, err := ReadTargetFile(p); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("a world-readable target file was accepted: %v", err)
	}
	os.Chmod(p, 0o600)
	if _, err := ReadTargetFile(p); err != nil {
		t.Error(err)
	}
}

func TestKeyAndSchedule(t *testing.T) {
	k, err := NewRepoKey()
	if err != nil || !ValidRepoKey(k) || len(k) != 43 {
		t.Fatalf("key %q %v", k, err)
	}
	k2, _ := NewRepoKey()
	if k == k2 || Fingerprint(k) == Fingerprint(k2) || Fingerprint(k) != Fingerprint(k) {
		t.Error("keys or fingerprints repeat")
	}
	if strings.Contains(Fingerprint(k), k[:12]) {
		t.Error("the fingerprint shows the key")
	}
	s := NewSchedule("install-1")
	if s != NewSchedule("install-1") || s.Minute < 0 || s.Minute > 59 {
		t.Errorf("schedule %+v", s)
	}
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	s.Minute = 20
	if got := s.Next(now); !got.Equal(now.Add(20 * time.Minute)) {
		t.Errorf("next %v", got)
	}
	if got := s.Next(now.Add(20 * time.Minute)); !got.Equal(now.Add(80 * time.Minute)) {
		t.Errorf("next at the minute %v", got)
	}
	args := DefaultRetention.forgetArgs("h1")
	for _, want := range []string{"--keep-hourly 48", "--keep-daily 30", "--keep-weekly 12", "--group-by host,tags", "--prune", "--host h1"} {
		if !strings.Contains(strings.Join(args, " "), want) {
			t.Errorf("forget args %v lack %s", args, want)
		}
	}
}

func shipped(t *testing.T) map[string]*recipes.Recipe {
	t.Helper()
	all, err := recipes.LoadAll(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

const appID = "0123456789abcdef0123456789abcdef"

func TestPlan(t *testing.T) {
	all := shipped(t)
	items, err := AppItems(model.App{ID: appID, Name: "db", Recipe: "postgres", Namespace: "app-db"}, all)
	if err != nil || len(items) != 1 {
		t.Fatalf("postgres items %v %v", items, err)
	}
	pg := items[0]
	if pg.Kind != KindHook || pg.ID != "app:"+appID || pg.Name != "postgres.dump" || !pg.Restorable() || !pg.MustSnapshot ||
		pg.Selector != "hatchyard.dev/app=db" || pg.Container != "app" || pg.How() != "database dump" {
		t.Errorf("postgres item %+v", pg)
	}

	items, err = AppItems(model.App{ID: appID, Name: "status", Recipe: "uptime-kuma", Namespace: "app-status"}, all)
	if err != nil || len(items) != 1 {
		t.Fatalf("uptime-kuma items %v %v", items, err)
	}
	uk := items[0]
	if uk.Kind != KindFiles || len(uk.Claims) != 1 || !strings.HasPrefix(uk.Claims[0].Name, "status-v-") || uk.User != 0 || !uk.baseStatus().RunsAsRoot {
		t.Errorf("uptime-kuma item %+v", uk)
	}

	cat, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	for name, kind := range map[string]Kind{"gitea": KindHook, "jenkins": KindFiles, "registry": KindFiles} {
		m, _, err := cat.Get(name)
		if err != nil {
			t.Fatal(err)
		}
		it, ok := ToolItem(m)
		if !ok || it.Kind != kind || it.Namespace != name || it.Restorable() != (kind == KindFiles) {
			t.Errorf("%s item %+v", name, it)
		}
	}
	for _, id := range []string{"app:" + appID, "app:" + appID + "/db", "gitea", "gateway"} {
		if !ValidItemID(id) {
			t.Errorf("%s refused", id)
		}
	}
	for _, id := range []string{"app:xyz", "Gitea", "a b", "gitea;rm", "../x"} {
		if ValidItemID(id) {
			t.Errorf("%s accepted", id)
		}
	}
}

func newTestRunner(t *testing.T, c *fakeCluster) *Runner {
	t.Helper()
	r := &Runner{Cluster: c, Host: "install-1", Gateway: fakeGatewayDB{data: []byte("SQLite format 3\x00 fake")},
		Lookup: func(ctx context.Context, host string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("203.0.113.7")}, nil
		},
		TempDir: t.TempDir()}
	tg := Target{Endpoint: "fra1.digitaloceanspaces.com", Bucket: "bkt", Region: "fra1", AccessKeyID: "AKEXAMPLE123", SecretAccessKey: "secretsecret"}
	if _, err := r.Setup(context.Background(), tg, strings.Repeat("a", 43)); err != nil {
		t.Fatal(err)
	}
	return r
}

func pgItem(t *testing.T) Item {
	items, err := AppItems(model.App{ID: appID, Name: "db", Recipe: "postgres", Namespace: "app-db"}, shipped(t))
	if err != nil {
		t.Fatal(err)
	}
	return items[0]
}

func checkPodHardened(t *testing.T, c *fakeCluster, verb string, wantUser int64) {
	t.Helper()
	p := c.lastPod(t, verb)
	ct := p.Spec.Containers[0]
	if ct.Image != ResticImage || !strings.Contains(ct.Image, "@sha256:") {
		t.Errorf("image %s", ct.Image)
	}
	sc := ct.SecurityContext
	if !*sc.ReadOnlyRootFilesystem || *sc.AllowPrivilegeEscalation || len(sc.Capabilities.Drop) != 1 || *p.Spec.AutomountServiceAccountToken {
		t.Errorf("pod not hardened: %+v", sc)
	}
	if *sc.RunAsUser != wantUser || (wantUser != 0 && !*sc.RunAsNonRoot) {
		t.Errorf("user %d, want %d", *sc.RunAsUser, wantUser)
	}
	if p.Labels[RoleLabel] != RoleValue {
		t.Error("backup pods carry the role label the network policy selects")
	}
	for _, e := range ct.Env {
		if e.Value != "" && (strings.Contains(e.Value, "secretsecret") || strings.Contains(e.Value, strings.Repeat("a", 43))) {
			t.Errorf("a secret is in the pod spec as a plain value: %s", e.Name)
		}
	}
}

func TestBackupHook(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	it := pgItem(t)
	snap, err := r.Backup(context.Background(), it, "scheduled")
	if err != nil {
		t.Fatal(err)
	}
	if snap.Bytes != int64(len(c.dump)) || c.snaps[len(c.snaps)-1].item != it.ID || string(c.snaps[len(c.snaps)-1].data) != string(c.dump) {
		t.Errorf("snapshot %+v, kept %+v", snap, c.snaps)
	}
	if !slices.Equal(c.execs[0], it.Command) {
		t.Errorf("exec %v", c.execs[0])
	}
	p := c.lastPod(t, "backup")
	args := strings.Join(p.Spec.Containers[0].Args, " ")
	for _, want := range []string{"--stdin --stdin-filename postgres.dump", "--tag item=app:" + appID, "--tag reason=scheduled", "--host install-1"} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q lack %q", args, want)
		}
	}
	if p.Namespace != Namespace || !p.Spec.Containers[0].Stdin {
		t.Errorf("pod in %s, stdin %v", p.Namespace, p.Spec.Containers[0].Stdin)
	}
	checkPodHardened(t, c, "backup", resticUser)
	np := c.policies[len(c.policies)-1]
	if np.Namespace != Namespace || np.Spec.Egress[1].To[0].IPBlock.CIDR != "203.0.113.7/32" || np.Spec.Egress[1].Ports[0].Port.IntVal != 443 {
		t.Errorf("network policy %+v", np.Spec)
	}

	// A dump that fails half way: the error is the dump's, and the
	// half snapshot is forgotten.
	c.execErr = errors.New("pg_dump: connection lost")
	_, err = r.Backup(context.Background(), it, "scheduled")
	if err == nil || !strings.Contains(err.Error(), "dump of db failed") {
		t.Fatalf("failed dump: %v", err)
	}
	if len(c.forgotten) != 1 || c.forgotten[0] != c.snaps[len(c.snaps)-1].id {
		t.Errorf("the half snapshot was not forgotten: %v", c.forgotten)
	}
}

func TestBackupFilesAndGateway(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	it := Item{ID: "jenkins", Title: "Jenkins", Namespace: "jenkins", Kind: KindFiles, User: 1000, Claims: []Claim{{Name: "jenkins"}}, Exclude: []string{"workspace"}}
	if _, err := r.Backup(context.Background(), it, "manual"); err != nil {
		t.Fatal(err)
	}
	p := c.lastPod(t, "backup")
	args := strings.Join(p.Spec.Containers[0].Args, " ")
	if p.Namespace != "jenkins" || !strings.Contains(args, "--exclude /data/jenkins/workspace") || !strings.HasSuffix(args, "-- /data/jenkins") {
		t.Errorf("files pod in %s with %q", p.Namespace, args)
	}
	if !p.Spec.Volumes[2].PersistentVolumeClaim.ReadOnly || !p.Spec.Containers[0].VolumeMounts[2].ReadOnly {
		t.Error("a backup reads volumes read-only")
	}
	if p.Spec.Containers[0].Env[2].ValueFrom.SecretKeyRef.Name != RunSecretName {
		t.Error("a files pod reads the run's copy of the settings")
	}
	if _, left := c.secrets["jenkins/"+RunSecretName]; left {
		t.Error("the run's copy of the settings was left in the namespace")
	}
	checkPodHardened(t, c, "backup", 1000)

	gw := GatewayItem()
	if _, err := r.Backup(context.Background(), gw, "scheduled"); err == nil || !strings.Contains(err.Error(), "master key") {
		t.Fatalf("no master key: %v", err)
	}
	c.secrets["hatchyard/hatchyard-master-key"] = map[string][]byte{"key": []byte("0123456789abcdef0123456789abcdef")}
	if _, err := r.Backup(context.Background(), gw, "scheduled"); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(c.snaps[len(c.snaps)-1].data))
	var names []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(tr)
		names = append(names, h.Name+"="+string(b))
	}
	if len(names) != 2 || !strings.HasPrefix(names[0], "gateway.db=SQLite") || names[1] != "master.key=0123456789abcdef0123456789abcdef" {
		t.Errorf("gateway tar %v", names)
	}
}

func TestRestore(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	it := pgItem(t)
	first, err := r.Backup(context.Background(), it, "scheduled")
	if err != nil {
		t.Fatal(err)
	}
	c.dump = []byte("PGDMP newer")
	undo, err := r.Restore(context.Background(), it, first.ID[:12])
	if err != nil {
		t.Fatal(err)
	}
	if string(c.execStdin) != "PGDMP fake dump" {
		t.Errorf("the restore command got %q", c.execStdin)
	}
	if !slices.Equal(c.execs[len(c.execs)-1], it.Restore) {
		t.Errorf("restore exec %v", c.execs[len(c.execs)-1])
	}
	if c.snaps[len(c.snaps)-1].reason != "pre-restore" || undo.ID != c.snaps[len(c.snaps)-1].id {
		t.Error("no pre-restore snapshot was taken first")
	}
	if _, err := r.Restore(context.Background(), it, "zz;rm"); err == nil {
		t.Error("a malformed snapshot id was accepted")
	}

	files := Item{ID: "app:" + appID, Title: "status", Namespace: "app-status", Kind: KindFiles, Selector: "hatchyard.dev/app=status", Claims: []Claim{{Name: "status-v-data"}}}
	if _, err := r.Backup(context.Background(), files, "scheduled"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Restore(context.Background(), files, ""); err != nil {
		t.Fatal(err)
	}
	if len(c.scaled) != 2 || !strings.HasPrefix(c.scaled[0], "down app-status") || !strings.HasPrefix(c.scaled[1], "up app-status") {
		t.Errorf("scaling %v", c.scaled)
	}
	p := c.lastPod(t, "restore")
	args := strings.Join(p.Spec.Containers[0].Args, " ")
	if !strings.Contains(args, ":/data/status-v-data --target /restore/status-v-data --delete") || p.Spec.Volumes[2].PersistentVolumeClaim.ReadOnly {
		t.Errorf("restore pod %q", args)
	}

	gitea := Item{ID: "gitea", Title: "Gitea", Kind: KindHook, Command: []string{"gitea", "dump"}, Name: "gitea-dump.tar"}
	if _, err := r.Restore(context.Background(), gitea, ""); err == nil || !strings.Contains(err.Error(), "--to-file") {
		t.Errorf("gitea restore: %v", err)
	}
	var saved bytes.Buffer
	if _, err := r.SaveTo(context.Background(), it, first.ID, &saved); err != nil || saved.String() != "PGDMP fake dump" {
		t.Errorf("save to file: %q %v", saved.String(), err)
	}
}

func TestScheduledAndVerify(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	c.secrets["hatchyard/hatchyard-master-key"] = map[string][]byte{"key": []byte("k")}
	items := []Item{pgItem(t), GatewayItem()}
	var st model.BackupStatus
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	sched := Schedule{Minute: 7, PruneEvery: 24 * time.Hour, VerifyEvery: 7 * 24 * time.Hour}
	if failed := r.Scheduled(context.Background(), items, &st, sched, func() time.Time { return now }); failed != 0 {
		t.Fatalf("failed %d: %+v", failed, st)
	}
	if !st.Configured || st.Target != "bucket bkt at fra1.digitaloceanspaces.com" || len(st.Items) != 2 || st.Items[0].LastGood.IsZero() ||
		st.Items[0].LastVerified.IsZero() || st.LastPrune.IsZero() || !st.NextRun.Equal(now.Add(7*time.Minute)) {
		t.Errorf("status %+v", st)
	}
	if strings.Contains(fmt.Sprintf("%+v", st), "secretsecret") || strings.Contains(fmt.Sprintf("%+v", st), strings.Repeat("a", 43)) {
		t.Error("the status holds a secret")
	}

	// A test restore that gives back fewer bytes than went in fails.
	c.sizeLie = 5
	r.Backup(context.Background(), items[0], "scheduled")
	if _, err := r.Verify(context.Background(), items[0]); err == nil || !strings.Contains(err.Error(), "went in") {
		t.Errorf("verify: %v", err)
	}

	// The status file round-trips, privately.
	dir := t.TempDir()
	if err := SaveStatus(dir, st); err != nil {
		t.Fatal(err)
	}
	back, err := LoadStatus(dir)
	if err != nil || len(back.Items) != 2 || back.Items[0].ID != st.Items[0].ID {
		t.Errorf("status file: %+v %v", back, err)
	}
}

func TestNotConfigured(t *testing.T) {
	r := &Runner{Cluster: newFakeCluster(), Host: "h"}
	if _, err := r.Backup(context.Background(), GatewayItem(), "manual"); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("got %v", err)
	}
}
