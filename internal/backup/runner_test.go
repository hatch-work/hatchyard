package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

var testTarget = Target{Endpoint: "fra1.digitaloceanspaces.com", Bucket: "bkt", Region: "fra1", AccessKeyID: "AKEXAMPLE123", SecretAccessKey: "secretsecret"}

var testKey = strings.Repeat("a", 43)

func newRunnerOn(c *fakeCluster, host string) *Runner {
	return &Runner{Cluster: c, Host: host, Gateway: fakeGatewayDB{data: []byte(sqliteHeader + " fake")}, Settings: &c.settings,
		Lookup: func(ctx context.Context, h string) ([]net.IP, error) {
			return []net.IP{net.ParseIP("203.0.113.7")}, nil
		}}
}

func newTestRunner(t *testing.T, c *fakeCluster) *Runner {
	t.Helper()
	r := newRunnerOn(c, "install-1")
	r.TempDir = t.TempDir()
	created, err := r.Setup(context.Background(), testTarget, testKey, "")
	if err != nil || !created {
		t.Fatalf("setup: %v %v", created, err)
	}
	return r
}

func pgItem(t *testing.T) Item {
	return pgItemFor(t, appID, "db")
}

func pgItemFor(t *testing.T, id, name string) Item {
	items, err := AppItems(model.App{ID: id, Name: name, Recipe: "postgres", Namespace: "app-" + name}, shipped(t))
	if err != nil {
		t.Fatal(err)
	}
	return items[0]
}

func jenkinsItem() Item {
	return Item{ID: "jenkins", Title: "Jenkins", Namespace: "jenkins", Kind: KindFiles, Selector: "app.kubernetes.io/component=jenkins-controller", User: 1000,
		Claims: []Claim{{Name: "jenkins", Dir: "jenkins"}}, Exclude: []string{"workspace", "jobs/*/builds"}}
}

// noCredentialsOutside checks that only pods in the backup namespace ever
// carried the backup Secret, and that no Secret was put anywhere else.
func noCredentialsOutside(t *testing.T, c *fakeCluster) {
	t.Helper()
	for k := range c.secrets {
		if !strings.HasPrefix(k, Namespace+"/") && !strings.HasPrefix(k, "hatchyard/") {
			t.Errorf("a Secret was put outside the backup namespace: %s", k)
		}
	}
	for _, p := range c.pods {
		ct := p.Spec.Containers[0]
		if *p.Spec.AutomountServiceAccountToken || ct.Image != ResticImage || !*ct.SecurityContext.ReadOnlyRootFilesystem ||
			*ct.SecurityContext.AllowPrivilegeEscalation || ct.SecurityContext.Capabilities.Drop[0] != "ALL" || p.Labels[RoleLabel] != RoleValue {
			t.Errorf("pod %s/%s is not hardened", p.Namespace, p.Name)
		}
		for _, e := range ct.Env {
			if e.ValueFrom != nil && p.Namespace != Namespace {
				t.Errorf("pod %s/%s outside the backup namespace reads %s from a Secret", p.Namespace, p.Name, e.Name)
			}
			if strings.Contains(e.Value, "secretsecret") || strings.Contains(e.Value, testKey) {
				t.Errorf("a secret is in pod %s as a plain value", p.Name)
			}
		}
	}
	if len(c.live) != 0 {
		t.Errorf("pods were left running: %v", c.live)
	}
	if c.livePols[Namespace+"/"+PolicyName] {
		t.Error("the bucket stayed open to the backup namespace after the run")
	}
}

func TestSetupChecksTheKeyBeforeSavingIt(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	if !slices.Contains(c.fences, Namespace) {
		t.Error("setup did not fence the backup namespace")
	}
	saved := string(c.settings.data[envPassword])

	// Another key against the same repository: refused, nothing changed.
	other := newRunnerOn(c, "install-1")
	_, err := other.Setup(context.Background(), testTarget, strings.Repeat("b", 43), "")
	if !errors.Is(err, ErrWrongKey) || !strings.Contains(err.Error(), "Nothing was changed") {
		t.Fatalf("wrong key: %v", err)
	}
	if got := string(c.settings.data[envPassword]); got != saved {
		t.Fatal("a wrong key replaced the working settings")
	}
	if _, left := c.secrets[Namespace+"/"+SetupSecretName]; left {
		t.Error("the settings setup tried were left behind")
	}
	// The same key opens it again, and makes nothing new.
	again := newRunnerOn(c, "install-1")
	if created, err := again.Setup(context.Background(), testTarget, testKey, ""); err != nil || created {
		t.Fatalf("same key: %v %v", created, err)
	}
	if string(c.settings.data[keyStack]) != "install-1" {
		t.Error("the stack id was not saved")
	}
	_ = r
	noCredentialsOutside(t, c)
}

func TestFenceStopsBackups(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	c.reach = []string{"jenkins/jenkins"}
	r2 := newRunnerOn(c, "install-1")
	_, err := r2.Backup(context.Background(), pgItem(t), "manual")
	if err == nil || !strings.Contains(err.Error(), "jenkins/jenkins could read the backup key") {
		t.Fatalf("got %v", err)
	}
	_ = r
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
	if !slices.ContainsFunc(c.execs, func(e []string) bool { return slices.Equal(e, it.Command) }) {
		t.Errorf("the dump command did not run: %v", c.execs)
	}
	args := strings.Join(c.lastExec(t, "backup"), " ")
	for _, want := range []string{"--stdin --stdin-filename postgres.dump", "--tag item=app:" + appID, "--tag reason=scheduled", "--host install-1"} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q lack %q", args, want)
		}
	}
	p := c.lastPod(t, Namespace)
	if len(p.Spec.HostAliases) != 1 || p.Spec.HostAliases[0].IP != "203.0.113.7" || p.Spec.HostAliases[0].Hostnames[0] != "fra1.digitaloceanspaces.com" {
		t.Errorf("the restic pod does not have the bucket pinned: %+v", p.Spec.HostAliases)
	}
	if *p.Spec.Containers[0].SecurityContext.RunAsUser != resticUser {
		t.Error("restic runs as root")
	}
	var run *[]string
	for _, np := range c.policies {
		if np.Namespace == Namespace && np.Name == PolicyName {
			if len(np.Spec.Egress) != 1 || len(np.Spec.Egress[0].To) != 1 || np.Spec.Egress[0].To[0].IPBlock.CIDR != "203.0.113.7/32" ||
				np.Spec.Egress[0].Ports[0].Port.IntVal != 443 {
				t.Errorf("run policy %+v", np.Spec)
			}
			run = &[]string{}
		}
	}
	if run == nil {
		t.Fatal("no run policy")
	}
	noCredentialsOutside(t, c)

	// A dump that fails half way: the error is the dump's, and the half
	// snapshot is forgotten.
	c.execErr = errors.New("pg_dump: connection lost")
	_, err = r.Backup(context.Background(), it, "scheduled")
	if err == nil || !strings.Contains(err.Error(), "dump of db failed") || len(c.forgotten) != 1 {
		t.Fatalf("failed dump: %v, forgotten %v", err, c.forgotten)
	}
	// When the forget fails too, the snapshot is listed as incomplete
	// and never offered for a restore.
	c.forgetErr = errors.New("repository locked")
	_, err = r.Backup(context.Background(), it, "scheduled")
	var inc *IncompleteError
	if !errors.As(err, &inc) {
		t.Fatalf("got %v", err)
	}
	st := model.BackupStatus{}
	Sync(&st, []Item{it})
	Record(&st, it.ID, Snapshot{}, err, time.Now(), false)
	if !slices.Contains(st.Incomplete, inc.ID) {
		t.Fatalf("incomplete %v", st.Incomplete)
	}
	snaps, _ := r.StackSnapshots(context.Background(), "")
	SetSnapshots(&st, snaps)
	for _, s := range st.Items[0].Snapshots {
		if s.ID == inc.ID {
			t.Error("an incomplete snapshot is offered for a restore")
		}
	}
	c.forgetErr = nil
	if err := r.ForgetIncomplete(context.Background(), st.Incomplete); err != nil {
		t.Fatal(err)
	}
}

func TestEndpointOnPrivateNetworkRefused(t *testing.T) {
	c := newFakeCluster()
	r := newRunnerOn(c, "install-1")
	for _, ip := range []string{"10.0.0.5", "169.254.169.254", "127.0.0.1", "100.64.1.1", "fd00::1"} {
		r.Lookup = func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP(ip)}, nil }
		_, err := r.Setup(context.Background(), testTarget, testKey, "")
		if err == nil || !strings.Contains(err.Error(), "not on the internet") {
			t.Errorf("%s: %v", ip, err)
		}
	}
	if c.repoKey != "" || c.settings.data != nil {
		t.Error("a refused endpoint changed something")
	}
}

func TestFilesBackupKeepsCredentialsInTheBackupNamespace(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	c.files["jenkins/config.xml"] = "v1"
	c.files["jenkins/workspace/x"] = "scratch"
	c.files["jenkins/jobs/a/config.xml"] = "job"
	c.files["jenkins/jobs/a/builds/1/log"] = "build one"
	it := jenkinsItem()
	if _, err := r.Backup(context.Background(), it, "manual"); err != nil {
		t.Fatal(err)
	}
	io := c.lastPod(t, "jenkins")
	if *io.Spec.Containers[0].SecurityContext.RunAsUser != 1000 || !io.Spec.Volumes[1].PersistentVolumeClaim.ReadOnly || !io.Spec.Containers[0].VolumeMounts[1].ReadOnly {
		t.Errorf("the reading pod %+v", io.Spec)
	}
	var names []string
	tr := tar.NewReader(bytes.NewReader(c.snaps[len(c.snaps)-1].data))
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if !slices.Equal(names, []string{"jenkins/config.xml", "jenkins/jobs/a/config.xml"}) {
		t.Errorf("tar holds %v", names)
	}
	for _, np := range c.policies {
		if np.Namespace == "jenkins" && (len(np.Spec.Egress) != 0 || len(np.Spec.Ingress) != 0 || len(np.Spec.PolicyTypes) != 2) {
			t.Errorf("the reading pod has a network: %+v", np.Spec)
		}
	}
	noCredentialsOutside(t, c)
}

func TestFilesRestoreKeepsWhatTheBackupLeftOut(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	c.files["jenkins/config.xml"] = "v1"
	c.files["jenkins/jobs/a/config.xml"] = "job"
	c.files["jenkins/jobs/a/builds/1/log"] = "build one"
	c.files["jenkins/workspace/x"] = "scratch"
	it := jenkinsItem()
	snap, err := r.Backup(context.Background(), it, "scheduled")
	if err != nil {
		t.Fatal(err)
	}
	c.files["jenkins/config.xml"] = "v2"
	c.files["jenkins/jobs/a/builds/2/log"] = "build two"
	if _, err := r.Restore(context.Background(), it, "", Source{}); !errors.Is(err, ErrNoSnapshot) {
		t.Fatalf("a restore without a snapshot: %v", err)
	}
	if _, err := r.Restore(context.Background(), it, snap.ID, Source{}); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"jenkins/config.xml": "v1", "jenkins/jobs/a/config.xml": "job", "jenkins/jobs/a/builds/1/log": "build one",
		"jenkins/jobs/a/builds/2/log": "build two", "jenkins/workspace/x": "scratch"}
	for k, v := range want {
		if c.files[k] != v {
			t.Errorf("%s = %q, want %q (files %v)", k, c.files[k], v, c.files)
		}
	}
	x := strings.Join(c.lastExec(t, "tar"), " ")
	if !strings.Contains(x, "tar -x") || strings.Contains(x, "delete") || !strings.HasSuffix(x, "-o jenkins") {
		t.Errorf("extract %q", x)
	}
	// ArgoCD's sync is paused before the app is stopped and turned back
	// on after it is started again.
	if len(c.scaled) != 4 || c.scaled[0] != "pause jenkins" || !strings.HasPrefix(c.scaled[1], "down jenkins") || !strings.HasPrefix(c.scaled[2], "up jenkins") || c.scaled[3] != "resume jenkins" {
		t.Errorf("scaling %v", c.scaled)
	}
	noCredentialsOutside(t, c)
}

func TestScaleDownFailureRestoresNothingAndStartsTheAppAgain(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	c.files["jenkins/config.xml"] = "v1"
	it := jenkinsItem()
	snap, _ := r.Backup(context.Background(), it, "scheduled")
	c.files["jenkins/config.xml"] = "v2"
	c.scaleErr = errors.New("its pods did not stop within 5 minutes")
	_, err := r.Restore(context.Background(), it, snap.ID, Source{})
	if err == nil || !strings.Contains(err.Error(), "nothing was restored and it is started again") {
		t.Fatalf("got %v", err)
	}
	if c.files["jenkins/config.xml"] != "v2" {
		t.Error("files were restored although the app did not stop")
	}
	if len(c.scaled) != 4 || c.scaled[2] != "up jenkins map[Deployment/app:1]" || c.scaled[3] != "resume jenkins" {
		t.Errorf("the app was not started again: %v", c.scaled)
	}

	// ArgoCD's sync cannot be paused: nothing is stopped or restored.
	c.scaled, c.scaleErr = nil, nil
	c.pauseErr = errors.New("forbidden")
	_, err = r.Restore(context.Background(), it, snap.ID, Source{})
	if err == nil || !strings.Contains(err.Error(), "could not pause ArgoCD") || c.files["jenkins/config.xml"] != "v2" || len(c.scaled) != 0 {
		t.Fatalf("pause failure: %v, files %v, scaled %v", err, c.files["jenkins/config.xml"], c.scaled)
	}
}

// The keys are in the cluster only while a run lasts: between runs they
// are in the box's settings file alone.
func TestKeysLeaveTheClusterBetweenRuns(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	if _, err := r.Backup(context.Background(), pgItem(t), "scheduled"); err != nil {
		t.Fatal(err)
	}
	for name := range c.secrets {
		if strings.HasPrefix(name, Namespace+"/") {
			t.Errorf("Secret %s stayed in the cluster after the run", name)
		}
	}
	if string(c.settings.data[envPassword]) != testKey {
		t.Error("the settings file does not hold the key")
	}
	// Each session took its settings from a Secret made for the run.
	if !slices.ContainsFunc(c.pods, func(p *corev1.Pod) bool {
		return p.Namespace == Namespace && slices.ContainsFunc(p.Spec.Containers[0].Env, func(e corev1.EnvVar) bool {
			return e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil && e.ValueFrom.SecretKeyRef.Name == SecretName
		})
	}) {
		t.Error("no session pod took the run's Secret")
	}

	// Settings an older Hatchyard kept in a Secret are moved to the file.
	c2 := newFakeCluster()
	c2.secrets[Namespace+"/"+SecretName] = testTarget.secretWithStack(testKey, "old-stack")
	r2 := newRunnerOn(c2, "install-2")
	if err := r2.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r2.StackID() != "old-stack" || string(c2.settings.data[envPassword]) != testKey || c2.secrets[Namespace+"/"+SecretName] != nil {
		t.Errorf("not moved: stack %s, file %v, secret %v", r2.StackID(), c2.settings.data != nil, c2.secrets[Namespace+"/"+SecretName] != nil)
	}
}

// restic names the bucket in the URL path unless the target says dns, so
// the one host name pinned in the pod is the one it connects to.
func TestBucketLookupMatchesThePinnedHost(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	if _, err := r.Backup(context.Background(), pgItem(t), "scheduled"); err != nil {
		t.Fatal(err)
	}
	x := c.lastExec(t, "backup")
	if len(x) < 3 || x[1] != "-o" || x[2] != "s3.bucket-lookup=path" {
		t.Errorf("restic ran without the bucket lookup: %v", x)
	}
	p := c.lastPod(t, Namespace)
	if len(p.Spec.HostAliases) != 1 || p.Spec.HostAliases[0].Hostnames[0] != "fra1.digitaloceanspaces.com" {
		t.Errorf("hosts %v", p.Spec.HostAliases)
	}

	// dns: the bucket's own name is the one looked up and pinned.
	c2 := newFakeCluster()
	r2 := newRunnerOn(c2, "install-1")
	var asked []string
	r2.Lookup = func(_ context.Context, h string) ([]net.IP, error) {
		asked = append(asked, h)
		return []net.IP{net.ParseIP("203.0.113.8")}, nil
	}
	dns := testTarget
	dns.BucketLookup = "dns"
	if _, err := r2.Setup(context.Background(), dns, testKey, ""); err != nil {
		t.Fatal(err)
	}
	if x := c2.lastExec(t, "init"); x[2] != "s3.bucket-lookup=dns" {
		t.Errorf("dns lookup flag %v", x)
	}
	if len(asked) == 0 || asked[0] != "bkt.fra1.digitaloceanspaces.com" {
		t.Errorf("looked up %v", asked)
	}
	if p := c2.lastPod(t, Namespace); p.Spec.HostAliases[0].Hostnames[0] != "bkt.fra1.digitaloceanspaces.com" {
		t.Errorf("hosts %v", p.Spec.HostAliases)
	}
	bad := testTarget
	bad.BucketLookup = "virtual"
	if bad.Check() == nil {
		t.Error("an unknown bucket_lookup was accepted")
	}
}

func TestRestoreHookAndSave(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	it := pgItem(t)
	first, err := r.Backup(context.Background(), it, "scheduled")
	if err != nil {
		t.Fatal(err)
	}
	c.dump = []byte("PGDMP newer")
	undo, err := r.Restore(context.Background(), it, first.ID[:12], Source{})
	if err != nil {
		t.Fatal(err)
	}
	if string(c.execStdin) != "PGDMP fake dump" || !slices.ContainsFunc(c.execs, func(e []string) bool { return slices.Equal(e, it.Restore) }) {
		t.Errorf("the restore command got %q", c.execStdin)
	}
	if c.snaps[len(c.snaps)-1].reason != "pre-restore" || undo.ID != c.snaps[len(c.snaps)-1].id {
		t.Error("no pre-restore snapshot was taken first")
	}
	if _, err := r.Restore(context.Background(), it, "zz;rm", Source{}); err == nil {
		t.Error("a malformed snapshot id was accepted")
	}
	gitea := Item{ID: "gitea", Title: "Gitea", Kind: KindHook, Command: []string{"gitea", "dump"}, Name: "gitea-dump.tar"}
	if _, err := r.Restore(context.Background(), gitea, first.ID, Source{}); err == nil || !strings.Contains(err.Error(), "--to-file") {
		t.Errorf("gitea restore: %v", err)
	}
	var saved bytes.Buffer
	if _, err := r.SaveTo(context.Background(), it, first.ID, Source{}, &saved); err != nil || saved.String() != "PGDMP fake dump" {
		t.Errorf("save to file: %q %v", saved.String(), err)
	}
	if _, err := r.SaveTo(context.Background(), it, "", Source{}, io.Discard); !errors.Is(err, ErrNoSnapshot) {
		t.Errorf("save without a snapshot: %v", err)
	}
	// A files snapshot does not go into a database.
	c.files["jenkins/config.xml"] = "v1"
	js, _ := r.Backup(context.Background(), jenkinsItem(), "manual")
	if _, err := r.Restore(context.Background(), it, js.ID, Source{Item: "jenkins"}); err == nil || !strings.Contains(err.Error(), "not made the way") {
		t.Errorf("a files snapshot into a database: %v", err)
	}
	noCredentialsOutside(t, c)
}

func TestRestoreFromAStackThatMoved(t *testing.T) {
	c := newFakeCluster()
	old := newRunnerOn(c, "stack-old")
	old.TempDir = t.TempDir()
	if _, err := old.Setup(context.Background(), testTarget, testKey, ""); err != nil {
		t.Fatal(err)
	}
	snap, err := old.Backup(context.Background(), pgItem(t), "scheduled")
	if err != nil {
		t.Fatal(err)
	}
	// The new box: another install id and another app id, the same
	// repository and key.
	c.settings.Write(nil)
	nb := newRunnerOn(c, "stack-new")
	if created, err := nb.Setup(context.Background(), testTarget, testKey, ""); err != nil || created {
		t.Fatalf("new box setup: %v %v", created, err)
	}
	own, _ := nb.StackSnapshots(context.Background(), "")
	if len(own) != 0 {
		t.Errorf("the new stack sees snapshots of its own: %v", own)
	}
	moved, err := nb.StackSnapshots(context.Background(), "stack-old")
	if err != nil || len(moved) != 1 || moved[0].Item != "app:"+appID {
		t.Fatalf("old stack's snapshots %v %v", moved, err)
	}
	target := pgItemFor(t, "fedcba9876543210fedcba9876543210", "db")
	if _, err := nb.Restore(context.Background(), target, snap.ID, Source{Stack: "stack-old", Item: "app:" + appID}); err != nil {
		t.Fatal(err)
	}
	if string(c.execStdin) != "PGDMP fake dump" {
		t.Errorf("restored %q", c.execStdin)
	}
	if c.snaps[len(c.snaps)-1].host != "stack-new" {
		t.Error("the pre-restore copy is not under the new stack")
	}
}

func TestGatewayBackup(t *testing.T) {
	c := newFakeCluster()
	r := newTestRunner(t, c)
	gw := GatewayItem()
	if _, err := r.Backup(context.Background(), gw, "scheduled"); err == nil || !strings.Contains(err.Error(), "master key") {
		t.Fatalf("no master key: %v", err)
	}
	c.secrets["hatchyard/hatchyard-master-key"] = map[string][]byte{"key": []byte("0123456789abcdef0123456789abcdef")}
	snap, err := r.Backup(context.Background(), gw, "scheduled")
	if err != nil {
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
	if _, err := r.Verify(context.Background(), gw, snap.ID); err != nil {
		t.Errorf("verify the gateway: %v", err)
	}
	r.Gateway = fakeGatewayDB{data: []byte("<html>proxy error</html>")}
	if _, err := r.Backup(context.Background(), gw, "scheduled"); err == nil || !strings.Contains(err.Error(), "not a database") {
		t.Errorf("a copy that is not a database: %v", err)
	}
}

func TestRecordCountsOnlyRealBackupsAsGood(t *testing.T) {
	st := model.BackupStatus{}
	Sync(&st, []Item{pgItem(t)})
	id := st.Items[0].ID
	now := time.Now()
	if err := Record(&st, id, Snapshot{ID: strings.Repeat("1", 64), Bytes: 0}, nil, now, false); !errors.Is(err, ErrSuspiciouslySmall) || !st.Items[0].LastGood.IsZero() {
		t.Fatalf("empty: %v", err)
	}
	if err := Record(&st, id, Snapshot{ID: strings.Repeat("2", 64), Bytes: 1000}, nil, now, false); err != nil {
		t.Fatal(err)
	}
	if err := Record(&st, id, Snapshot{ID: strings.Repeat("3", 64), Bytes: 99}, nil, now, false); !errors.Is(err, ErrSuspiciouslySmall) || st.Items[0].LastSnapshot != strings.Repeat("2", 64) {
		t.Fatalf("a tenth: %v", err)
	}
	if err := Record(&st, id, Snapshot{ID: strings.Repeat("3", 64), Bytes: 99}, nil, now, true); err != nil || st.Items[0].LastSnapshot != strings.Repeat("3", 64) {
		t.Fatalf("accepted: %v", err)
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
	if !st.Configured || st.StackID != "install-1" || st.Target != "bucket bkt at fra1.digitaloceanspaces.com" || len(st.Items) != 2 || st.Items[0].LastGood.IsZero() ||
		st.Items[0].LastVerified.IsZero() || st.Items[0].VerifyError != "" || st.LastPrune.IsZero() || !st.NextRun.Equal(now.Add(7*time.Minute)) {
		t.Errorf("status %+v", st)
	}
	if len(st.Items[0].Snapshots) != 1 || st.Items[0].Snapshots[0].Reason != "scheduled" || len(st.Items[1].Snapshots) != 1 {
		t.Errorf("snapshot lists %+v", st.Items)
	}
	if s := fmt.Sprintf("%+v", st); strings.Contains(s, "secretsecret") || strings.Contains(s, testKey) {
		t.Error("the status holds a secret")
	}

	// A test restore that gives back fewer bytes than went in fails.
	c.sizeLie = 5
	snap, _ := r.Backup(context.Background(), items[0], "scheduled")
	if _, err := r.Verify(context.Background(), items[0], snap.ID); err == nil || !strings.Contains(err.Error(), "went in") {
		t.Errorf("verify: %v", err)
	}
	if _, err := r.Verify(context.Background(), items[0], ""); err == nil {
		t.Error("verify without a good backup passed")
	}

	dir := t.TempDir()
	if err := SaveStatus(dir, st); err != nil {
		t.Fatal(err)
	}
	back, err := LoadStatus(dir)
	if err != nil || len(back.Items) != 2 || back.Items[0].ID != st.Items[0].ID {
		t.Errorf("status file: %+v %v", back, err)
	}
	noCredentialsOutside(t, c)
}

func TestNotConfigured(t *testing.T) {
	c0 := newFakeCluster()
	r := &Runner{Cluster: c0, Host: "h", Settings: &c0.settings}
	if _, err := r.Backup(context.Background(), GatewayItem(), "manual"); !errors.Is(err, ErrNotConfigured) {
		t.Errorf("got %v", err)
	}
}
