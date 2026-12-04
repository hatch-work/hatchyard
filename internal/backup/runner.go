package backup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
)

// Cluster is what backups do to the cluster. *cluster.Kube is one.
type Cluster interface {
	EnsureNamespace(ctx context.Context, ns string) error
	// SecretData is a Secret's data, or nil (and no error) when there is
	// no such Secret.
	SecretData(ctx context.Context, ns, name string) (map[string][]byte, error)
	PutSecret(ctx context.Context, ns, name string, data map[string][]byte) error
	DeleteSecret(ctx context.Context, ns, name string) error
	ApplyNetworkPolicy(ctx context.Context, np *networkingv1.NetworkPolicy) error
	// PodFor is a running pod in ns matching selector (key=value).
	PodFor(ctx context.Context, ns, selector string) (string, error)
	// Exec runs cmd (an argument list, no shell) in a container of pod,
	// with stdin (nil: none) and stdout.
	Exec(ctx context.Context, ns, pod, container string, cmd []string, stdin io.Reader, stdout io.Writer) error
	// RunPod creates pod, feeds it stdin (nil: none), copies its output
	// to stdout, waits for it to end and deletes it. A non-zero exit is
	// an error that carries the end of its error output.
	RunPod(ctx context.Context, pod *corev1.Pod, stdin io.Reader, stdout io.Writer) error
	// ScaleDown scales the workloads matching selector in ns to zero and
	// waits for their pods to go; it returns their replicas before.
	ScaleDown(ctx context.Context, ns, selector string) (map[string]int32, error)
	// ScaleTo puts the replicas ScaleDown returned back.
	ScaleTo(ctx context.Context, ns string, replicas map[string]int32) error
}

// GatewayDB streams an online copy of the gateway's database (the agent's
// gateway client is one).
type GatewayDB interface {
	BackupDB(ctx context.Context, w io.Writer) error
}

// The gateway's master key Secret (internal/cluster/gateway.go).
const (
	gatewayNS        = "hatchyard"
	gatewayMasterKey = "hatchyard-master-key"
	gatewayMasterVal = "key"
)

// ErrNotConfigured is a stack without a backup target.
var ErrNotConfigured = errors.New("backups are not set up on this stack")

// snapshotIDRe is a restic snapshot id, long or short.
var snapshotIDRe = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// ValidSnapshotID reports whether s is shaped like a snapshot id.
func ValidSnapshotID(s string) bool { return snapshotIDRe.MatchString(s) }

// maxTestRestore is the largest files snapshot test-restored into scratch
// space on the box; a bigger one has its stored data checked instead.
const maxTestRestore = 10 << 30

// Snapshot is one saved copy of one item.
type Snapshot struct {
	ID     string    `json:"id"`
	Time   time.Time `json:"time"`
	Reason string    `json:"reason"`
	Bytes  int64     `json:"bytes"`
}

// Runner backs items up and puts them back.
type Runner struct {
	Cluster Cluster
	Gateway GatewayDB
	// Host is the stack's install id: restic's host name for its snapshots.
	Host      string
	Retention Retention
	// Lookup resolves the target's endpoint for the network policy;
	// nil means the system resolver.
	Lookup func(ctx context.Context, host string) ([]net.IP, error)
	Log    func(string)
	// TempDir holds the gateway's database copy while it is sent; "" is
	// the system's.
	TempDir string

	target Target
	key    string
	loaded bool
}

func (r *Runner) logf(format string, args ...any) {
	if r.Log != nil {
		r.Log(fmt.Sprintf(format, args...))
	}
}

// Target is the loaded target, after Load or Setup.
func (r *Runner) Target() Target { return r.target }

// KeyFingerprint is the loaded repository key's fingerprint.
func (r *Runner) KeyFingerprint() string { return Fingerprint(r.key) }

// Load reads the target and key from the box's backup Secret.
// ErrNotConfigured means there is none.
func (r *Runner) Load(ctx context.Context) error {
	if r.loaded {
		return nil
	}
	data, err := r.Cluster.SecretData(ctx, Namespace, SecretName)
	if err != nil {
		return fmt.Errorf("could not read the backup settings on this box: %w", err)
	}
	if data == nil {
		return ErrNotConfigured
	}
	t, key, err := TargetFromSecret(data)
	if err != nil {
		return err
	}
	r.target, r.key, r.loaded = t, key, true
	return nil
}

// Setup saves the target and key on the box and opens the repository,
// making it when there is none. With an existing repository, key must be
// the one that opens it.
func (r *Runner) Setup(ctx context.Context, t Target, key string) (created bool, err error) {
	if err := t.Check(); err != nil {
		return false, err
	}
	if !ValidRepoKey(key) {
		return false, errors.New("the repository key is not a key: it is 43 or more letters, digits, '-' and '_'")
	}
	if err := r.Cluster.EnsureNamespace(ctx, Namespace); err != nil {
		return false, err
	}
	if err := r.Cluster.PutSecret(ctx, Namespace, SecretName, t.SecretData(key)); err != nil {
		return false, fmt.Errorf("could not save the backup settings on this box: %w", err)
	}
	r.target, r.key, r.loaded = t, key, true
	if err := r.prepare(ctx, Namespace); err != nil {
		return false, err
	}
	if _, err := r.restic(ctx, Namespace, []string{"cat", "config"}); err == nil {
		return false, nil
	}
	if _, err := r.restic(ctx, Namespace, []string{"init"}); err != nil {
		return false, fmt.Errorf("could not open or make the backup repository in %s. If backups are already there, this key does not open them: %w", t, err)
	}
	return true, nil
}

// prepare lets backup pods in ns reach the target, and only the target.
func (r *Runner) prepare(ctx context.Context, ns string) error {
	host, port := r.target.Endpoint, 443
	if h, p, err := net.SplitHostPort(r.target.Endpoint); err == nil {
		host = h
		port, _ = strconv.Atoi(p)
	} else if r.target.insecure {
		port = 80
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		lookup := r.Lookup
		if lookup == nil {
			lookup = func(ctx context.Context, h string) ([]net.IP, error) {
				return net.DefaultResolver.LookupIP(ctx, "ip", h)
			}
		}
		var err error
		if ips, err = lookup(ctx, host); err != nil || len(ips) == 0 {
			return fmt.Errorf("could not look up the backup endpoint %s: %v", host, err)
		}
	}
	if err := r.Cluster.ApplyNetworkPolicy(ctx, egressPolicy(ns, ips, port)); err != nil {
		return fmt.Errorf("could not limit the backup pods' network in namespace %s: %w", ns, err)
	}
	return nil
}

// restic runs one restic command in a pod in ns that reads no volume and
// returns its output.
func (r *Runner) restic(ctx context.Context, ns string, args []string) ([]byte, error) {
	var out bytes.Buffer
	err := r.Cluster.RunPod(ctx, podSpec{ns: ns, args: args, secret: SecretName, user: resticUser}.pod(), nil, &out)
	return out.Bytes(), err
}

// withRunSecret copies the backup Secret into ns for one files run and
// deletes it after.
func (r *Runner) withRunSecret(ctx context.Context, ns string, f func() error) error {
	if err := r.prepare(ctx, ns); err != nil {
		return err
	}
	if err := r.Cluster.PutSecret(ctx, ns, RunSecretName, r.target.SecretData(r.key)); err != nil {
		return fmt.Errorf("could not hand the backup settings to namespace %s: %w", ns, err)
	}
	defer func() {
		// The run's copy goes even when ctx has ended.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := r.Cluster.DeleteSecret(dctx, ns, RunSecretName); err != nil {
			r.logf("could not delete the backup settings' copy in namespace %s: %v", ns, err)
		}
	}()
	return f()
}

func (r *Runner) backupArgs(it Item, reason string) []string {
	return []string{"backup", "--json", "--host", r.Host, "--tag", it.tag(), "--tag", "reason=" + reason}
}

// reasonRe is a snapshot's reason tag.
var reasonRe = regexp.MustCompile(`^[a-z][a-z-]{0,30}$`)

// Backup takes one snapshot of it, tagged with reason (scheduled,
// pre-upgrade, pre-remove, pre-restore, manual).
func (r *Runner) Backup(ctx context.Context, it Item, reason string) (Snapshot, error) {
	if err := r.Load(ctx); err != nil {
		return Snapshot{}, err
	}
	if !reasonRe.MatchString(reason) {
		return Snapshot{}, fmt.Errorf("%q is not a backup reason", reason)
	}
	if !ValidItemID(it.ID) {
		return Snapshot{}, fmt.Errorf("%q is not an item id", it.ID)
	}
	var out bytes.Buffer
	var err error
	switch it.Kind {
	case KindHook:
		err = r.backupHook(ctx, it, reason, &out)
	case KindFiles:
		err = r.withRunSecret(ctx, it.Namespace, func() error {
			args := r.backupArgs(it, reason)
			for _, ex := range it.Exclude {
				for _, c := range it.Claims {
					args = append(args, "--exclude", dataDir+"/"+c.Name+"/"+ex)
				}
			}
			args = append(args, "--")
			var mounts []mount
			for _, c := range it.Claims {
				mounts = append(mounts, mount{claim: c.Name, readOnly: true})
				if len(c.Paths) == 0 {
					args = append(args, dataDir+"/"+c.Name)
				}
				for _, p := range c.Paths {
					args = append(args, dataDir+"/"+c.Name+"/"+p)
				}
			}
			return r.Cluster.RunPod(ctx, podSpec{ns: it.Namespace, args: args, secret: RunSecretName, user: it.User, mounts: mounts}.pod(), nil, &out)
		})
	case KindGateway:
		err = r.backupGateway(ctx, it, reason, &out)
	default:
		err = fmt.Errorf("item %s has no way to be backed up", it.ID)
	}
	snap, perr := parseSummary(out.Bytes())
	if err != nil {
		if perr == nil && snap.ID != "" {
			// A dump that failed half way must not be kept as if it
			// were whole.
			if _, ferr := r.restic(ctx, Namespace, []string{"forget", "--prune", snap.ID}); ferr != nil {
				r.logf("could not delete the incomplete snapshot %s of %s: %v", snap.ID, it.ID, ferr)
			}
		}
		return Snapshot{}, err
	}
	if perr != nil {
		return Snapshot{}, perr
	}
	snap.Reason = reason
	return snap, nil
}

// backupHook streams the hook's dump from the item's pod into restic.
func (r *Runner) backupHook(ctx context.Context, it Item, reason string, out io.Writer) error {
	if err := r.prepare(ctx, Namespace); err != nil {
		return err
	}
	pod, err := r.Cluster.PodFor(ctx, it.Namespace, it.Selector)
	if err != nil {
		return fmt.Errorf("could not find a running pod of %s to take the dump from: %w", it.Title, err)
	}
	args := append(r.backupArgs(it, reason), "--stdin", "--stdin-filename", it.Name)
	return r.pipe(ctx,
		func(w io.Writer) error {
			if err := r.Cluster.Exec(ctx, it.Namespace, pod, it.Container, it.Command, nil, w); err != nil {
				return fmt.Errorf("the dump of %s failed: %w", it.Title, err)
			}
			return nil
		},
		func(rd io.Reader) error {
			return r.Cluster.RunPod(ctx, podSpec{ns: Namespace, args: args, secret: SecretName, user: resticUser, stdin: true}.pod(), rd, out)
		})
}

// backupGateway sends the gateway's database copy and master key, in one
// tar, into restic.
func (r *Runner) backupGateway(ctx context.Context, it Item, reason string, out io.Writer) error {
	if r.Gateway == nil {
		return errors.New("the gateway's database cannot be read without the agent key")
	}
	if err := r.prepare(ctx, Namespace); err != nil {
		return err
	}
	f, err := os.CreateTemp(r.TempDir, "hatchyard-gateway-*.db")
	if err != nil {
		return fmt.Errorf("could not make room for the gateway's database copy: %w", err)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err := r.Gateway.BackupDB(ctx, f); err != nil {
		return fmt.Errorf("could not copy the gateway's database: %w", err)
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	sec, err := r.Cluster.SecretData(ctx, gatewayNS, gatewayMasterKey)
	if err != nil || len(sec[gatewayMasterVal]) == 0 {
		return fmt.Errorf("could not read the gateway's master key: %v", err)
	}
	master := sec[gatewayMasterVal]
	args := append(r.backupArgs(it, reason), "--stdin", "--stdin-filename", it.Name)
	return r.pipe(ctx,
		func(w io.Writer) error {
			tw := tar.NewWriter(w)
			now := time.Now().UTC()
			if err := tw.WriteHeader(&tar.Header{Name: "gateway.db", Mode: 0o600, Size: size, ModTime: now}); err != nil {
				return err
			}
			if _, err := io.CopyN(tw, f, size); err != nil {
				return err
			}
			if err := tw.WriteHeader(&tar.Header{Name: "master.key", Mode: 0o600, Size: int64(len(master)), ModTime: now}); err != nil {
				return err
			}
			if _, err := tw.Write(master); err != nil {
				return err
			}
			return tw.Close()
		},
		func(rd io.Reader) error {
			return r.Cluster.RunPod(ctx, podSpec{ns: Namespace, args: args, secret: SecretName, user: resticUser, stdin: true}.pod(), rd, out)
		})
}

// pipe runs produce and consume together, joined by a pipe. A producer
// that fails closes the pipe with its error, so the consumer stops too;
// the producer's error wins, since it is the cause.
func (r *Runner) pipe(ctx context.Context, produce func(io.Writer) error, consume func(io.Reader) error) error {
	pr, pw := io.Pipe()
	perr := make(chan error, 1)
	go func() {
		err := produce(pw)
		pw.CloseWithError(err)
		perr <- err
	}()
	cerr := consume(pr)
	pr.CloseWithError(errors.New("the receiving side stopped"))
	if err := <-perr; err != nil {
		return err
	}
	return cerr
}

// parseSummary finds the snapshot restic backup --json made.
func parseSummary(out []byte) (Snapshot, error) {
	var snap Snapshot
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var m struct {
			Type       string `json:"message_type"`
			SnapshotID string `json:"snapshot_id"`
			Bytes      int64  `json:"total_bytes_processed"`
		}
		if json.Unmarshal(sc.Bytes(), &m) == nil && m.Type == "summary" {
			snap = Snapshot{ID: m.SnapshotID, Bytes: m.Bytes, Time: time.Now().UTC()}
		}
	}
	if !ValidSnapshotID(snap.ID) {
		return Snapshot{}, errors.New("restic did not say which snapshot it made")
	}
	return snap, nil
}

// Snapshots lists the item's snapshots, newest first.
func (r *Runner) Snapshots(ctx context.Context, it Item) ([]Snapshot, error) {
	if err := r.Load(ctx); err != nil {
		return nil, err
	}
	if err := r.prepare(ctx, Namespace); err != nil {
		return nil, err
	}
	out, err := r.restic(ctx, Namespace, []string{"snapshots", "--json", "--host", r.Host, "--tag", it.tag()})
	if err != nil {
		return nil, fmt.Errorf("could not list the snapshots of %s: %w", it.Title, err)
	}
	return parseSnapshots(out)
}

func parseSnapshots(out []byte) ([]Snapshot, error) {
	var raw []struct {
		ID      string    `json:"id"`
		Time    time.Time `json:"time"`
		Tags    []string  `json:"tags"`
		Summary *struct {
			Bytes int64 `json:"total_bytes_processed"`
		} `json:"summary"`
	}
	// restic may print a line of its own before the JSON.
	if i := bytes.IndexByte(out, '['); i > 0 {
		out = out[i:]
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &raw); err != nil {
		return nil, errors.New("restic's list of snapshots could not be read")
	}
	var snaps []Snapshot
	for _, s := range raw {
		if !ValidSnapshotID(s.ID) {
			continue
		}
		sn := Snapshot{ID: s.ID, Time: s.Time.UTC()}
		for _, t := range s.Tags {
			if v, ok := strings.CutPrefix(t, "reason="); ok {
				sn.Reason = v
			}
		}
		if s.Summary != nil {
			sn.Bytes = s.Summary.Bytes
		}
		snaps = append(snaps, sn)
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].Time.After(snaps[j].Time) })
	return snaps, nil
}

// resolveSnapshot is the item's snapshot with this id (or prefix), or its
// newest when id is "".
func (r *Runner) resolveSnapshot(ctx context.Context, it Item, id string) (Snapshot, error) {
	if id != "" && !ValidSnapshotID(id) {
		return Snapshot{}, fmt.Errorf("%q is not a snapshot id", id)
	}
	snaps, err := r.Snapshots(ctx, it)
	if err != nil {
		return Snapshot{}, err
	}
	for _, s := range snaps {
		if id == "" || strings.HasPrefix(s.ID, id) {
			return s, nil
		}
	}
	if id == "" {
		return Snapshot{}, fmt.Errorf("%s has no snapshot yet", it.Title)
	}
	return Snapshot{}, fmt.Errorf("%s has no snapshot %s", it.Title, id)
}

// Restore puts the item back from a snapshot (its newest when id is ""),
// after taking a pre-restore snapshot so the restore can be undone.
func (r *Runner) Restore(ctx context.Context, it Item, id string) (Snapshot, error) {
	if !it.Restorable() {
		return Snapshot{}, fmt.Errorf("Hatchyard cannot put %s back by itself yet; save the snapshot to a file on the box with --to-file instead", it.Title)
	}
	snap, err := r.resolveSnapshot(ctx, it, id)
	if err != nil {
		return Snapshot{}, err
	}
	r.logf("Taking a snapshot of %s as it is now, so this restore can be undone…", it.Title)
	undo, err := r.Backup(ctx, it, "pre-restore")
	if err != nil {
		return Snapshot{}, fmt.Errorf("nothing was restored, because the snapshot of %s as it is now failed: %w", it.Title, err)
	}
	r.logf("Saved as snapshot %s. Restoring %s from snapshot %s of %s…", short(undo.ID), it.Title, short(snap.ID), snap.Time.Format("2006-01-02 15:04 MST"))
	switch it.Kind {
	case KindHook:
		pod, err := r.Cluster.PodFor(ctx, it.Namespace, it.Selector)
		if err != nil {
			return Snapshot{}, fmt.Errorf("could not find a running pod of %s to restore into: %w", it.Title, err)
		}
		err = r.pipe(ctx,
			func(w io.Writer) error {
				return r.Cluster.RunPod(ctx, podSpec{ns: Namespace, args: []string{"dump", snap.ID, "/" + it.Name}, secret: SecretName, user: resticUser}.pod(), nil, w)
			},
			func(rd io.Reader) error {
				if err := r.Cluster.Exec(ctx, it.Namespace, pod, it.Container, it.Restore, rd, io.Discard); err != nil {
					return fmt.Errorf("%s did not take the dump back: %w", it.Title, err)
				}
				return nil
			})
		if err != nil {
			return Snapshot{}, fmt.Errorf("%w. Snapshot %s holds %s as it was before this restore", err, short(undo.ID), it.Title)
		}
	case KindFiles:
		err = r.withRunSecret(ctx, it.Namespace, func() error {
			prev, err := r.Cluster.ScaleDown(ctx, it.Namespace, it.Selector)
			if err != nil {
				return fmt.Errorf("could not stop %s for the restore: %w", it.Title, err)
			}
			defer func() {
				sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
				defer cancel()
				if err := r.Cluster.ScaleTo(sctx, it.Namespace, prev); err != nil {
					r.logf("could not start %s again after the restore: %v; start it by hand", it.Title, err)
				}
			}()
			for _, c := range it.Claims {
				args := []string{"restore", snap.ID + ":" + dataDir + "/" + c.Name, "--target", restoreDir + "/" + c.Name}
				if len(c.Paths) == 0 {
					// The whole volume: files the snapshot does not have go.
					args = append(args, "--delete")
				}
				for _, p := range c.Paths {
					args = append(args, "--include", "/"+p)
				}
				spec := podSpec{ns: it.Namespace, args: args, secret: RunSecretName, user: it.User, mounts: []mount{{claim: c.Name}}}
				if err := r.Cluster.RunPod(ctx, spec.pod(), nil, io.Discard); err != nil {
					return fmt.Errorf("could not restore volume %s: %w", c.Name, err)
				}
			}
			return nil
		})
		if err != nil {
			return Snapshot{}, fmt.Errorf("%w. Snapshot %s holds %s as it was before this restore", err, short(undo.ID), it.Title)
		}
	}
	return undo, nil
}

// SaveTo writes a snapshot of the item (its newest when id is "") to w:
// the dump itself, or a tar of the files.
func (r *Runner) SaveTo(ctx context.Context, it Item, id string, w io.Writer) (Snapshot, error) {
	snap, err := r.resolveSnapshot(ctx, it, id)
	if err != nil {
		return Snapshot{}, err
	}
	args := []string{"dump", snap.ID, "/" + it.Name}
	if it.Kind == KindFiles {
		args = []string{"dump", "--archive", "tar", snap.ID, dataDir}
	}
	return snap, r.Cluster.RunPod(ctx, podSpec{ns: Namespace, args: args, secret: SecretName, user: resticUser}.pod(), nil, w)
}

// Forget drops snapshots the retention no longer keeps and frees their space.
func (r *Runner) Forget(ctx context.Context) error {
	if err := r.Load(ctx); err != nil {
		return err
	}
	if err := r.prepare(ctx, Namespace); err != nil {
		return err
	}
	ret := r.Retention
	if ret == (Retention{}) {
		ret = DefaultRetention
	}
	if _, err := r.restic(ctx, Namespace, ret.forgetArgs(r.Host)); err != nil {
		return fmt.Errorf("could not drop old snapshots: %w", err)
	}
	return nil
}

// Check reads back a twentieth of the stored data and checks it.
func (r *Runner) Check(ctx context.Context) error {
	if err := r.Load(ctx); err != nil {
		return err
	}
	if err := r.prepare(ctx, Namespace); err != nil {
		return err
	}
	if _, err := r.restic(ctx, Namespace, []string{"check", "--read-data-subset", "5%"}); err != nil {
		return fmt.Errorf("the stored backups did not pass their check: %w", err)
	}
	return nil
}

// ErrTooBig is a snapshot too big to test-restore on the box.
var ErrTooBig = errors.New("too big to test-restore on this box; the stored data is checked instead")

// Verify restores the item's newest snapshot into scratch space and checks
// it (Ruling B10): a dump must come back whole, byte for byte as long as
// it went in; files are restored with restic's own read-back check.
func (r *Runner) Verify(ctx context.Context, it Item) (Snapshot, error) {
	snap, err := r.resolveSnapshot(ctx, it, "")
	if err != nil {
		return Snapshot{}, err
	}
	switch it.Kind {
	case KindHook, KindGateway:
		var n countWriter
		err := r.Cluster.RunPod(ctx, podSpec{ns: Namespace, args: []string{"dump", snap.ID, "/" + it.Name}, secret: SecretName, user: resticUser}.pod(), nil, &n)
		if err != nil {
			return snap, fmt.Errorf("the test restore of %s failed: %w", it.Title, err)
		}
		if n == 0 || (snap.Bytes > 0 && int64(n) != snap.Bytes) {
			return snap, fmt.Errorf("the test restore of %s gave %d bytes, but %d went in", it.Title, n, snap.Bytes)
		}
	case KindFiles:
		if snap.Bytes > maxTestRestore {
			return snap, ErrTooBig
		}
		room := max(snap.Bytes+snap.Bytes/10, 64<<20)
		spec := podSpec{ns: Namespace, args: []string{"restore", snap.ID, "--target", scratchDir, "--verify"}, secret: SecretName, user: resticUser,
			scratch: strconv.FormatInt(room, 10)}
		if err := r.Cluster.RunPod(ctx, spec.pod(), nil, io.Discard); err != nil {
			return snap, fmt.Errorf("the test restore of %s failed: %w", it.Title, err)
		}
	}
	return snap, nil
}

type countWriter int64

func (c *countWriter) Write(p []byte) (int, error) {
	*c += countWriter(len(p))
	return len(p), nil
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}
