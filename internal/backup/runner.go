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
	// SecretData is a Secret's data, or nil (and no error) when there is
	// no such Secret.
	SecretData(ctx context.Context, ns, name string) (map[string][]byte, error)
	PutSecret(ctx context.Context, ns, name string, data map[string][]byte) error
	DeleteSecret(ctx context.Context, ns, name string) error
	ApplyNetworkPolicy(ctx context.Context, np *networkingv1.NetworkPolicy) error
	DeleteNetworkPolicy(ctx context.Context, ns, name string) error
	// FenceNamespace makes ns the backup namespace, or puts its fence
	// back: Pod Security restricted, no Roles or RoleBindings in it, and
	// the policy FencePolicyName denying every pod all traffic.
	FenceNamespace(ctx context.Context, ns string) error
	// WhoCanReach lists the service accounts ("ns/name") outside trusted
	// namespaces that may read Secrets, start pods or exec into pods in ns.
	WhoCanReach(ctx context.Context, ns string, trusted []string) ([]string, error)
	// PodFor is a running pod in ns matching selector (key=value).
	PodFor(ctx context.Context, ns, selector string) (string, error)
	// Exec runs cmd (an argument list, no shell) in a container of pod,
	// with stdin (nil: none) and stdout. A command that exits non-zero is
	// an error with an ExitStatus() int method.
	Exec(ctx context.Context, ns, pod, container string, cmd []string, stdin io.Reader, stdout io.Writer) error
	// StartPod creates pod and waits until it runs; it returns its name.
	StartPod(ctx context.Context, pod *corev1.Pod) (string, error)
	DeletePod(ctx context.Context, ns, name string) error
	// ScaleDown scales the workloads matching selector in ns to zero and
	// waits for their pods to go. It returns their replicas before, also
	// with an error once it has scaled any of them.
	ScaleDown(ctx context.Context, ns, selector string) (map[string]int32, error)
	// ScaleTo puts the replicas ScaleDown returned back.
	ScaleTo(ctx context.Context, ns string, replicas map[string]int32) error
	// PauseSync turns off ArgoCD's automatic sync of whatever deploys
	// into ns; resume (nil when there was nothing to pause) turns it back
	// on as it was.
	PauseSync(ctx context.Context, ns string) (resume func(context.Context) error, err error)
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

// restic's exit codes (restic 0.17 and later).
const (
	resticNoRepo   = 10
	resticWrongKey = 12
)

var (
	// ErrNotConfigured is a stack without a backup target.
	ErrNotConfigured = errors.New("backups are not set up on this stack")
	// ErrWrongKey is a key that does not open the backups already there.
	ErrWrongKey = errors.New("backups are already there, and this key does not open them")
	// ErrNoSnapshot is a restore that named no snapshot.
	ErrNoSnapshot = errors.New("a restore names the snapshot to put back; see hatchyard backup list <item>")
)

// snapshotIDRe is a restic snapshot id, long or short.
var snapshotIDRe = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

// ValidSnapshotID reports whether s is shaped like a snapshot id.
func ValidSnapshotID(s string) bool { return snapshotIDRe.MatchString(s) }

// maxTestRestore is the largest snapshot test-restored through the agent;
// a bigger one has its stored data checked instead.
const maxTestRestore = 10 << 30

// Snapshot is one saved copy of one item.
type Snapshot struct {
	ID     string    `json:"id"`
	Time   time.Time `json:"time"`
	Reason string    `json:"reason"`
	Bytes  int64     `json:"bytes"`
	// Item is the item id it was tagged with; Paths the names in it.
	Item  string   `json:"item,omitempty"`
	Paths []string `json:"paths,omitempty"`
}

// IncompleteError is a backup that failed after restic had made its
// snapshot, which could not be deleted: it must never be offered for a
// restore, and is deleted at the next run.
type IncompleteError struct {
	ID  string
	Err error
}

func (e *IncompleteError) Error() string { return e.Err.Error() }
func (e *IncompleteError) Unwrap() error { return e.Err }

// Source is where a restore takes its snapshot from: another stack's
// backups in the same repository (a stack moved to this box), and the item
// id it had there. Empty fields mean this stack and this item.
type Source struct {
	Stack string
	Item  string
}

// Runner backs items up and puts them back.
type Runner struct {
	Cluster Cluster
	Gateway GatewayDB
	// Host is the stack's id: restic's host name for its snapshots. Load
	// replaces it with the stack id the backups were set up with.
	Host      string
	Retention Retention
	// Lookup resolves the target's endpoint; nil means the system
	// resolver.
	Lookup func(ctx context.Context, host string) ([]net.IP, error)
	Log    func(string)
	// TempDir holds the gateway's database copy while it is sent; "" is
	// the system's.
	TempDir string
	// Settings keeps the target, key and stack id between runs, off the
	// cluster; nil means the root-only file DefaultSettingsFile.
	Settings Settings
	// Before, when set, runs before each item of a scheduled round, with
	// the item's last good backup. It may make the item ready (start a
	// sleeping app), or skip it this round: its status stays as it was.
	Before func(ctx context.Context, it Item, lastGood time.Time) (skip bool)

	target Target
	key    string
	loaded bool
	fenced bool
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

// StackID is the stack id snapshots are kept under.
func (r *Runner) StackID() string { return r.Host }

func (r *Runner) settings() Settings {
	if r.Settings == nil {
		return SettingsFile(DefaultSettingsFile)
	}
	return r.Settings
}

// Load reads the target, key and stack id from the box's settings file.
// ErrNotConfigured means there is none. Settings an older Hatchyard kept
// in a Secret are moved to the file once, and the Secret deleted.
func (r *Runner) Load(ctx context.Context) error {
	if r.loaded {
		return nil
	}
	data, err := r.settings().Read()
	if err != nil {
		return fmt.Errorf("could not read the backup settings on this box: %w", err)
	}
	if data == nil {
		old, err := r.Cluster.SecretData(ctx, Namespace, SecretName)
		if err != nil {
			return fmt.Errorf("could not read the backup settings on this box: %w", err)
		}
		if old == nil {
			return ErrNotConfigured
		}
		if _, _, err := TargetFromSecret(old); err != nil {
			return err
		}
		if err := r.settings().Write(old); err != nil {
			return fmt.Errorf("could not move the backup settings out of the cluster: %w", err)
		}
		if err := r.Cluster.DeleteSecret(ctx, Namespace, SecretName); err != nil {
			r.logf("could not delete the old backup Secret after moving it: %v", err)
		}
		data = old
	}
	t, key, err := TargetFromSecret(data)
	if err != nil {
		return err
	}
	if s := string(data[keyStack]); ValidStackID(s) {
		r.Host = s
	}
	r.target, r.key, r.loaded = t, key, true
	return nil
}

// Setup checks that key opens the repository at t, or makes the
// repository when there is none, and only then saves the target, key and
// stack id on the box. A key that does not open backups already there is
// ErrWrongKey, and nothing on the box changes.
func (r *Runner) Setup(ctx context.Context, t Target, key, stackID string) (created bool, err error) {
	if err := t.Check(); err != nil {
		return false, err
	}
	if !ValidRepoKey(key) {
		return false, errors.New("the repository key is not a key: it is 43 or more letters, digits, '-' and '_'")
	}
	if stackID == "" {
		stackID = r.Host
	}
	if !ValidStackID(stackID) {
		return false, fmt.Errorf("%q is not a stack id", stackID)
	}
	if err := r.fence(ctx); err != nil {
		return false, err
	}
	// Try the new settings under their own name first, so a mistake
	// leaves the working ones alone.
	data := t.secretWithStack(key, stackID)
	prev := r.target
	r.target = t
	s, err := r.open(ctx, SetupSecretName, data)
	if err != nil {
		r.target = prev
		return false, err
	}
	defer s.close()
	_, err = s.output(ctx, []string{"cat", "config"})
	switch code, _ := exitStatus(err); {
	case err == nil:
	case code == resticWrongKey:
		r.target = prev
		return false, fmt.Errorf("%w. Nothing was changed. Give the key the backups in %s were made with (--key-file), or set up a new folder", ErrWrongKey, t)
	case code == resticNoRepo:
		if _, err := s.output(ctx, []string{"init"}); err != nil {
			r.target = prev
			return false, fmt.Errorf("could not make the backup repository in %s, and nothing was changed: %w", t, err)
		}
		created = true
	default:
		r.target = prev
		return false, fmt.Errorf("could not open the backup repository in %s, and nothing was changed: %w", t, err)
	}
	if err := r.settings().Write(data); err != nil {
		r.target = prev
		return false, fmt.Errorf("could not save the backup settings on this box: %w", err)
	}
	// Settings an older Hatchyard kept in the cluster go.
	if err := r.Cluster.DeleteSecret(ctx, Namespace, SecretName); err != nil {
		r.logf("could not delete the old backup Secret: %v", err)
	}
	r.key, r.Host, r.loaded = key, stackID, true
	return created, nil
}

// exitStatus is the exit code err carries, if any.
func exitStatus(err error) (int, bool) {
	var ec interface{ ExitStatus() int }
	if errors.As(err, &ec) {
		return ec.ExitStatus(), true
	}
	return 0, false
}

// fence puts the backup namespace's fence back and checks that no
// workload can reach in, once per runner.
func (r *Runner) fence(ctx context.Context) error {
	if r.fenced {
		return nil
	}
	if err := r.Cluster.FenceNamespace(ctx, Namespace); err != nil {
		return fmt.Errorf("could not fence the backup namespace %s: %w", Namespace, err)
	}
	who, err := r.Cluster.WhoCanReach(ctx, Namespace, TrustedNamespaces)
	if err != nil {
		return fmt.Errorf("could not check who can reach the backup namespace: %w", err)
	}
	if len(who) > 0 {
		sort.Strings(who)
		return fmt.Errorf("backups did not run: %s could read the backup key or start pods in namespace %s, because of permissions given to it. Take that access away, then run again", strings.Join(who, ", "), Namespace)
	}
	r.fenced = true
	return nil
}

// isPublic reports whether ip is an address on the internet, not on the
// box, its network or the cloud's metadata service.
func isPublic(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, c := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4"} {
		_, n, _ := net.ParseCIDR(c)
		if n.Contains(ip) {
			return false
		}
	}
	return true
}

// resolve looks the host name restic connects to up again for this run:
// the endpoint, or with bucket_lookup: dns the bucket's own name under
// it. It returns the pod's hosts entries pinning that name, the addresses
// the run policy allows, and the port.
func (r *Runner) resolve(ctx context.Context) ([]corev1.HostAlias, []net.IP, int, error) {
	host, port := r.target.Endpoint, 443
	if h, p, err := net.SplitHostPort(r.target.Endpoint); err == nil {
		host = h
		port, _ = strconv.Atoi(p)
	} else if r.target.insecure {
		port = 80
	}
	name := host
	if r.target.lookup() == "dns" {
		name = r.target.Bucket + "." + host
	}
	var ips []net.IP
	pin := net.ParseIP(host) == nil
	if !pin {
		ips = []net.IP{net.ParseIP(host)}
	} else {
		lookup := r.Lookup
		if lookup == nil {
			lookup = func(ctx context.Context, h string) ([]net.IP, error) {
				return net.DefaultResolver.LookupIP(ctx, "ip", h)
			}
		}
		var err error
		if ips, err = lookup(ctx, name); err != nil || len(ips) == 0 {
			return nil, nil, 0, fmt.Errorf("could not look up the backup endpoint %s: %v", name, err)
		}
	}
	var hosts []corev1.HostAlias
	for _, ip := range ips {
		if !isPublic(ip) && !r.target.insecure {
			return nil, nil, 0, fmt.Errorf("the backup endpoint %s points at %s, an address on this box or its own network, not on the internet, so backups did not run. Check the endpoint in the target file and its DNS", name, ip)
		}
		if pin {
			hosts = append(hosts, corev1.HostAlias{IP: ip.String(), Hostnames: []string{name}})
		}
	}
	return hosts, ips, port, nil
}

// session is one run's restic pod in the backup namespace, and the
// Secret it took its settings from.
type session struct {
	r            *Runner
	name, secret string
}

// openRun opens a session with the loaded settings.
func (r *Runner) openRun(ctx context.Context) (*session, error) {
	return r.open(ctx, SecretName, r.target.secretWithStack(r.key, r.Host))
}

// open lets the backup namespace reach the bucket's addresses as resolved
// now, puts the settings in data into Secret secret for the run only, and
// starts the run's restic pod with them. close deletes all three.
func (r *Runner) open(ctx context.Context, secret string, data map[string][]byte) (*session, error) {
	if err := r.fence(ctx); err != nil {
		return nil, err
	}
	hosts, ips, port, err := r.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if err := r.Cluster.ApplyNetworkPolicy(ctx, runPolicy(ips, port)); err != nil {
		return nil, fmt.Errorf("could not open the backup namespace's network to the bucket: %w", err)
	}
	s := &session{r: r, secret: secret}
	if err := r.Cluster.PutSecret(ctx, Namespace, secret, data); err != nil {
		s.close()
		return nil, fmt.Errorf("could not hand the backup settings to the backup namespace: %w", err)
	}
	name, err := r.Cluster.StartPod(ctx, sessionPod(secret, hosts))
	if err != nil {
		s.close()
		return nil, fmt.Errorf("could not start the backup pod: %w", err)
	}
	s.name = name
	return s, nil
}

func (r *Runner) closeNetwork(ctx context.Context) {
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := r.Cluster.DeleteNetworkPolicy(dctx, Namespace, PolicyName); err != nil {
		r.logf("could not close the backup namespace's network after the run: %v", err)
	}
}

// close deletes the run's pod and its Secret, and closes the network
// again.
func (s *session) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if s.name != "" {
		if err := s.r.Cluster.DeletePod(ctx, Namespace, s.name); err != nil {
			s.r.logf("could not delete the backup pod %s: %v", s.name, err)
		}
	}
	if err := s.r.Cluster.DeleteSecret(ctx, Namespace, s.secret); err != nil {
		s.r.logf("could not delete the backup settings from the backup namespace after the run: %v", err)
	}
	s.r.closeNetwork(ctx)
}

// restic runs one restic command in the run's pod. The bucket is always
// named the way the pinned host names allow (s3.bucket-lookup), so restic
// never needs a host name the pod cannot resolve.
func (s *session) restic(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	cmd := append([]string{resticBin, "-o", "s3.bucket-lookup=" + s.r.target.lookup()}, args...)
	return s.r.Cluster.Exec(ctx, Namespace, s.name, "restic", cmd, stdin, stdout)
}

func (s *session) output(ctx context.Context, args []string) ([]byte, error) {
	var out bytes.Buffer
	err := s.restic(ctx, args, nil, &out)
	return out.Bytes(), err
}

// openIO starts the I/O pod of a files item in its namespace: its volumes
// read-only, or writable for a restore. It has no credential and no
// network.
func (r *Runner) openIO(ctx context.Context, it Item, write bool) (string, func(), error) {
	if err := r.Cluster.ApplyNetworkPolicy(ctx, ioPolicy(it.Namespace)); err != nil {
		return "", nil, fmt.Errorf("could not hold the backup pods in namespace %s to no network: %w", it.Namespace, err)
	}
	var mounts []mount
	for _, c := range it.Claims {
		mounts = append(mounts, mount{claim: c.Name, dir: claimDir(c)})
	}
	name, err := r.Cluster.StartPod(ctx, ioPod(it.Namespace, it.User, mounts, write))
	if err != nil {
		return "", nil, fmt.Errorf("could not start the pod that reads %s's files: %w", it.Title, err)
	}
	return name, func() {
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := r.Cluster.DeletePod(dctx, it.Namespace, name); err != nil {
			r.logf("could not delete the backup pod %s in %s: %v", name, it.Namespace, err)
		}
	}, nil
}

func claimDir(c Claim) string {
	if c.Dir != "" {
		return c.Dir
	}
	return c.Name
}

// tarCreate is the tar command that reads a files item's paths, leaving
// out its excludes. Names in the tar start with the volume's dir.
func tarCreate(it Item) []string {
	cmd := []string{"tar", "-c", "-f", "-", "-C", dataDir}
	for _, c := range it.Claims {
		for _, ex := range it.Exclude {
			cmd = append(cmd, "--exclude", claimDir(c)+"/"+ex)
		}
	}
	return append(cmd, tarPaths(it)...)
}

// tarExtract is the tar command that writes a files item's paths back,
// and only those: what the backup left out (its excludes) is not in the
// tar, and nothing is deleted.
func tarExtract(it Item) []string {
	cmd := []string{"tar", "-x", "-f", "-", "-C", dataDir}
	if it.User != 0 {
		cmd = append(cmd, "-o") // no owner change as a non-root user
	}
	return append(cmd, tarPaths(it)...)
}

func tarPaths(it Item) []string {
	var paths []string
	for _, c := range it.Claims {
		if len(c.Paths) == 0 {
			paths = append(paths, claimDir(c))
		}
		for _, p := range c.Paths {
			paths = append(paths, claimDir(c)+"/"+p)
		}
	}
	return paths
}

func (r *Runner) backupArgs(it Item, reason string) []string {
	return []string{"backup", "--json", "--host", r.Host, "--tag", it.tag(), "--tag", "reason=" + reason}
}

// fileName is the item's file in its snapshots.
func (it Item) fileName() string {
	if it.Kind == KindFiles {
		return filesName
	}
	return it.Name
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
	var produce func(io.Writer) error
	switch it.Kind {
	case KindHook:
		pod, err := r.Cluster.PodFor(ctx, it.Namespace, it.Selector)
		if err != nil {
			return Snapshot{}, fmt.Errorf("could not find a running pod of %s to take the dump from: %w", it.Title, err)
		}
		produce = func(w io.Writer) error {
			if err := r.Cluster.Exec(ctx, it.Namespace, pod, it.Container, it.Command, nil, w); err != nil {
				return fmt.Errorf("the dump of %s failed: %w", it.Title, err)
			}
			return nil
		}
	case KindFiles:
		pod, done, err := r.openIO(ctx, it, false)
		if err != nil {
			return Snapshot{}, err
		}
		defer done()
		produce = func(w io.Writer) error {
			if err := r.Cluster.Exec(ctx, it.Namespace, pod, "io", tarCreate(it), nil, w); err != nil {
				return fmt.Errorf("reading %s's files failed: %w", it.Title, err)
			}
			return nil
		}
	case KindGateway:
		f, size, master, err := r.gatewayCopy(ctx)
		if err != nil {
			return Snapshot{}, err
		}
		defer os.Remove(f.Name())
		defer f.Close()
		produce = func(w io.Writer) error { return gatewayTar(w, f, size, master) }
	default:
		return Snapshot{}, fmt.Errorf("item %s has no way to be backed up", it.ID)
	}
	s, err := r.openRun(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	defer s.close()
	var out bytes.Buffer
	args := append(r.backupArgs(it, reason), "--stdin", "--stdin-filename", it.fileName())
	err = r.pipe(produce, func(rd io.Reader) error { return s.restic(ctx, args, rd, &out) })
	snap, perr := parseSummary(out.Bytes())
	if err != nil {
		if perr == nil && snap.ID != "" {
			// A dump that failed half way must not be kept as if it
			// were whole.
			if _, ferr := s.output(ctx, []string{"forget", "--prune", snap.ID}); ferr != nil {
				r.logf("could not delete the incomplete snapshot %s of %s yet: %v", short(snap.ID), it.ID, ferr)
				return Snapshot{}, &IncompleteError{ID: snap.ID, Err: err}
			}
		}
		return Snapshot{}, err
	}
	if perr != nil {
		return Snapshot{}, perr
	}
	snap.Reason, snap.Item = reason, it.ID
	return snap, nil
}

// gatewayCopy copies the gateway's database to a private file and reads
// its master key.
func (r *Runner) gatewayCopy(ctx context.Context) (*os.File, int64, []byte, error) {
	if r.Gateway == nil {
		return nil, 0, nil, errors.New("the gateway's database cannot be read without the agent key")
	}
	f, err := os.CreateTemp(r.TempDir, "hatchyard-gateway-*.db")
	if err != nil {
		return nil, 0, nil, fmt.Errorf("could not make room for the gateway's database copy: %w", err)
	}
	fail := func(err error) (*os.File, int64, []byte, error) {
		f.Close()
		os.Remove(f.Name())
		return nil, 0, nil, err
	}
	if err := r.Gateway.BackupDB(ctx, f); err != nil {
		return fail(fmt.Errorf("could not copy the gateway's database: %w", err))
	}
	size, err := f.Seek(0, io.SeekCurrent)
	if err != nil {
		return fail(err)
	}
	head := make([]byte, len(sqliteHeader))
	if _, err := f.ReadAt(head, 0); err != nil || string(head) != sqliteHeader {
		return fail(errors.New("the gateway's database copy is not a database; nothing was backed up"))
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fail(err)
	}
	sec, err := r.Cluster.SecretData(ctx, gatewayNS, gatewayMasterKey)
	if err != nil || len(sec[gatewayMasterVal]) == 0 {
		return fail(fmt.Errorf("could not read the gateway's master key: %v", err))
	}
	return f, size, sec[gatewayMasterVal], nil
}

const sqliteHeader = "SQLite format 3\x00"

func gatewayTar(w io.Writer, f io.Reader, size int64, master []byte) error {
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
}

// pipe runs produce and consume together, joined by a pipe. A producer
// that fails closes the pipe with its error, so the consumer stops too;
// the producer's error wins, since it is the cause.
func (r *Runner) pipe(produce func(io.Writer) error, consume func(io.Reader) error) error {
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

// list lists the snapshots of stack (and of one item when item is not
// ""), newest first.
func (r *Runner) list(ctx context.Context, s *session, stack, item string) ([]Snapshot, error) {
	if !ValidStackID(stack) {
		return nil, fmt.Errorf("%q is not a stack id", stack)
	}
	args := []string{"snapshots", "--json", "--host", stack}
	if item != "" {
		if !ValidItemID(item) {
			return nil, fmt.Errorf("%q is not an item id", item)
		}
		args = append(args, "--tag", "item="+item)
	}
	out, err := s.output(ctx, args)
	if err != nil {
		return nil, fmt.Errorf("could not list the snapshots: %w", err)
	}
	return parseSnapshots(out)
}

// Snapshots lists the item's snapshots on this stack, newest first.
func (r *Runner) Snapshots(ctx context.Context, it Item) ([]Snapshot, error) {
	return r.SnapshotsOf(ctx, Source{}, it)
}

// SnapshotsOf lists the snapshots of src (another stack's item, or this
// stack's it), newest first.
func (r *Runner) SnapshotsOf(ctx context.Context, src Source, it Item) ([]Snapshot, error) {
	if err := r.Load(ctx); err != nil {
		return nil, err
	}
	s, err := r.openRun(ctx)
	if err != nil {
		return nil, err
	}
	defer s.close()
	stack, item := r.source(src, it)
	return r.list(ctx, s, stack, item)
}

// StackSnapshots lists every snapshot of a stack, newest first, with the
// item each belongs to: what this stack ("" ) or a stack that moved here
// left in the repository.
func (r *Runner) StackSnapshots(ctx context.Context, stack string) ([]Snapshot, error) {
	if err := r.Load(ctx); err != nil {
		return nil, err
	}
	if stack == "" {
		stack = r.Host
	}
	s, err := r.openRun(ctx)
	if err != nil {
		return nil, err
	}
	defer s.close()
	return r.list(ctx, s, stack, "")
}

func (r *Runner) source(src Source, it Item) (string, string) {
	stack, item := src.Stack, src.Item
	if stack == "" {
		stack = r.Host
	}
	if item == "" {
		item = it.ID
	}
	return stack, item
}

func parseSnapshots(out []byte) ([]Snapshot, error) {
	var raw []struct {
		ID      string    `json:"id"`
		Time    time.Time `json:"time"`
		Tags    []string  `json:"tags"`
		Paths   []string  `json:"paths"`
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
		sn := Snapshot{ID: s.ID, Time: s.Time.UTC(), Paths: s.Paths}
		for _, t := range s.Tags {
			if v, ok := strings.CutPrefix(t, "reason="); ok {
				sn.Reason = v
			}
			if v, ok := strings.CutPrefix(t, "item="); ok {
				sn.Item = v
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

// resolveSnapshot is the snapshot of src with this id (or a prefix of
// it that names only one). There is no default: the caller names it.
func (r *Runner) resolveSnapshot(ctx context.Context, s *session, src Source, it Item, id string) (Snapshot, error) {
	if id == "" {
		return Snapshot{}, ErrNoSnapshot
	}
	if !ValidSnapshotID(id) {
		return Snapshot{}, fmt.Errorf("%q is not a snapshot id", id)
	}
	stack, item := r.source(src, it)
	snaps, err := r.list(ctx, s, stack, item)
	if err != nil {
		return Snapshot{}, err
	}
	var found []Snapshot
	for _, sn := range snaps {
		if strings.HasPrefix(sn.ID, id) {
			found = append(found, sn)
		}
	}
	switch len(found) {
	case 0:
		return Snapshot{}, fmt.Errorf("%s has no snapshot %s", it.Title, id)
	case 1:
	default:
		return Snapshot{}, fmt.Errorf("more than one snapshot of %s starts with %s; give more of its id", it.Title, id)
	}
	sn := found[0]
	// The snapshot must hold what this item's restore reads.
	want := "/" + it.fileName()
	if len(sn.Paths) > 0 && !(len(sn.Paths) == 1 && sn.Paths[0] == want) {
		return Snapshot{}, fmt.Errorf("snapshot %s was not made the way %s is backed up (it holds %s), so it cannot be put back into it", short(sn.ID), it.Title, strings.Join(sn.Paths, ", "))
	}
	return sn, nil
}

// Restore puts the item back from the snapshot id of src (this stack's
// item when src is empty), after taking a pre-restore snapshot so the
// restore can be undone. A files item is stopped while its files are put
// back, and started again whatever happens.
func (r *Runner) Restore(ctx context.Context, it Item, id string, src Source) (Snapshot, error) {
	if !it.Restorable() {
		return Snapshot{}, fmt.Errorf("Hatchyard cannot put %s back by itself yet; save the snapshot to a file on the box with --to-file instead", it.Title)
	}
	if err := r.Load(ctx); err != nil {
		return Snapshot{}, err
	}
	s, err := r.openRun(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	snap, err := r.resolveSnapshot(ctx, s, src, it, id)
	s.close()
	if err != nil {
		return Snapshot{}, err
	}
	r.logf("Taking a snapshot of %s as it is now, so this restore can be undone…", it.Title)
	undo, err := r.Backup(ctx, it, "pre-restore")
	if err != nil {
		return Snapshot{}, fmt.Errorf("nothing was restored, because the snapshot of %s as it is now failed: %w", it.Title, err)
	}
	r.logf("Saved as snapshot %s. Restoring %s from snapshot %s of %s…", short(undo.ID), it.Title, short(snap.ID), snap.Time.Format("2006-01-02 15:04 MST"))
	if err := r.restoreInto(ctx, it, snap); err != nil {
		return Snapshot{}, fmt.Errorf("%w. Snapshot %s holds %s as it was before this restore", err, short(undo.ID), it.Title)
	}
	return undo, nil
}

func (r *Runner) restoreInto(ctx context.Context, it Item, snap Snapshot) (err error) {
	var consume func(io.Reader) error
	switch it.Kind {
	case KindHook:
		pod, err := r.Cluster.PodFor(ctx, it.Namespace, it.Selector)
		if err != nil {
			return fmt.Errorf("could not find a running pod of %s to restore into: %w", it.Title, err)
		}
		consume = func(rd io.Reader) error {
			if err := r.Cluster.Exec(ctx, it.Namespace, pod, it.Container, it.Restore, rd, io.Discard); err != nil {
				return fmt.Errorf("%s did not take the dump back: %w", it.Title, err)
			}
			return nil
		}
	case KindFiles:
		// ArgoCD would start the app again (self-heal) or sync over it
		// in the middle, so its automatic sync is paused first and put
		// back last, whatever happens.
		resume, perr := r.Cluster.PauseSync(ctx, it.Namespace)
		if perr != nil {
			return fmt.Errorf("could not pause ArgoCD's automatic sync of %s, so nothing was restored: %w", it.Title, perr)
		}
		if resume != nil {
			defer func() {
				sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
				defer cancel()
				if uerr := resume(sctx); uerr != nil {
					r.logf("%v; turn it back on in ArgoCD", uerr)
					err = errors.Join(err, fmt.Errorf("%v; turn it back on in ArgoCD", uerr))
				}
			}()
		}
		prev, serr := r.Cluster.ScaleDown(ctx, it.Namespace, it.Selector)
		if prev != nil {
			// Started again whatever happens below.
			defer func() {
				sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
				defer cancel()
				if uerr := r.Cluster.ScaleTo(sctx, it.Namespace, prev); uerr != nil {
					r.logf("could not start %s again: %v; start it by hand", it.Title, uerr)
					err = errors.Join(err, fmt.Errorf("%s could not be started again (%v); start it by hand", it.Title, uerr))
				}
			}()
		}
		if serr != nil {
			return fmt.Errorf("could not stop %s for the restore, so nothing was restored and it is started again: %w", it.Title, serr)
		}
		pod, done, oerr := r.openIO(ctx, it, true)
		if oerr != nil {
			return oerr
		}
		defer done()
		consume = func(rd io.Reader) error {
			if err := r.Cluster.Exec(ctx, it.Namespace, pod, "io", tarExtract(it), rd, io.Discard); err != nil {
				return fmt.Errorf("writing %s's files back failed: %w", it.Title, err)
			}
			return nil
		}
	default:
		return fmt.Errorf("Hatchyard cannot put %s back by itself", it.Title)
	}
	s, err := r.openRun(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	return r.pipe(func(w io.Writer) error {
		return s.restic(ctx, []string{"dump", snap.ID, "/" + it.fileName()}, nil, w)
	}, consume)
}

// SaveTo writes snapshot id of src (this stack's item when empty) to w:
// the dump itself, or the tar of the files.
func (r *Runner) SaveTo(ctx context.Context, it Item, id string, src Source, w io.Writer) (Snapshot, error) {
	if err := r.Load(ctx); err != nil {
		return Snapshot{}, err
	}
	s, err := r.openRun(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	defer s.close()
	snap, err := r.resolveSnapshot(ctx, s, src, it, id)
	if err != nil {
		return Snapshot{}, err
	}
	return snap, s.restic(ctx, []string{"dump", snap.ID, "/" + it.fileName()}, nil, w)
}

// Forget drops snapshots the retention no longer keeps and frees their
// space.
func (r *Runner) Forget(ctx context.Context) error {
	if err := r.Load(ctx); err != nil {
		return err
	}
	s, err := r.openRun(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	ret := r.Retention
	if ret == (Retention{}) {
		ret = DefaultRetention
	}
	if _, err := s.output(ctx, ret.forgetArgs(r.Host)); err != nil {
		return fmt.Errorf("could not drop old snapshots: %w", err)
	}
	return nil
}

// ForgetIncomplete deletes the incomplete snapshots listed.
func (r *Runner) ForgetIncomplete(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if err := r.Load(ctx); err != nil {
		return err
	}
	s, err := r.openRun(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	args := []string{"forget", "--prune"}
	for _, id := range ids {
		if ValidSnapshotID(id) {
			args = append(args, id)
		}
	}
	if _, err := s.output(ctx, args); err != nil {
		return fmt.Errorf("could not delete the incomplete snapshots: %w", err)
	}
	return nil
}

// Check reads back a twentieth of the stored data and checks it.
func (r *Runner) Check(ctx context.Context) error {
	if err := r.Load(ctx); err != nil {
		return err
	}
	s, err := r.openRun(ctx)
	if err != nil {
		return err
	}
	defer s.close()
	if _, err := s.output(ctx, []string{"check", "--read-data-subset", "5%"}); err != nil {
		return fmt.Errorf("the stored backups did not pass their check: %w", err)
	}
	return nil
}

// ErrTooBig is a snapshot too big to test-restore through the agent.
var ErrTooBig = errors.New("too big to test-restore through this box; the stored data is checked instead")

// Verify restores snapshot id (the item's last good one) through the
// agent and checks it (Ruling B10): every byte comes back, as many as went
// in; a files snapshot or the gateway's must be a whole tar, and the
// gateway's must hold a database and its master key.
func (r *Runner) Verify(ctx context.Context, it Item, id string) (Snapshot, error) {
	if id == "" {
		return Snapshot{}, fmt.Errorf("%s has no good backup to test-restore yet", it.Title)
	}
	if err := r.Load(ctx); err != nil {
		return Snapshot{}, err
	}
	s, err := r.openRun(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	defer s.close()
	snap, err := r.resolveSnapshot(ctx, s, Source{}, it, id)
	if err != nil {
		return Snapshot{}, err
	}
	if snap.Bytes > maxTestRestore {
		return snap, ErrTooBig
	}
	var n countWriter
	check := func(rd io.Reader) error {
		rd = io.TeeReader(rd, &n)
		if it.Kind == KindHook {
			_, err := io.Copy(io.Discard, rd)
			return err
		}
		return checkTar(rd, it.Kind == KindGateway)
	}
	err = r.pipe(func(w io.Writer) error {
		return s.restic(ctx, []string{"dump", snap.ID, "/" + it.fileName()}, nil, w)
	}, check)
	if err != nil {
		return snap, fmt.Errorf("the test restore of %s failed: %w", it.Title, err)
	}
	if n == 0 || (snap.Bytes > 0 && int64(n) != snap.Bytes) {
		return snap, fmt.Errorf("the test restore of %s gave %d bytes, but %d went in", it.Title, n, snap.Bytes)
	}
	return snap, nil
}

// checkTar reads a whole tar; for the gateway, it must hold a database
// and its master key.
func checkTar(rd io.Reader, gateway bool) error {
	tr := tar.NewReader(rd)
	seen := map[string]bool{}
	entries := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("the saved files are not a whole archive: %w", err)
		}
		entries++
		if gateway && h.Name == "gateway.db" {
			head := make([]byte, len(sqliteHeader))
			if _, err := io.ReadFull(tr, head); err != nil || string(head) != sqliteHeader {
				return errors.New("the saved gateway database is not a database")
			}
		}
		seen[h.Name] = true
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return fmt.Errorf("the saved files are not a whole archive: %w", err)
		}
	}
	// Whatever follows the archive's end is read too, so the byte count
	// matches what went in.
	if _, err := io.Copy(io.Discard, rd); err != nil {
		return err
	}
	if entries == 0 {
		return errors.New("the saved archive is empty")
	}
	if gateway && !(seen["gateway.db"] && seen["master.key"]) {
		return errors.New("the saved gateway backup lacks its database or its master key")
	}
	return nil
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
