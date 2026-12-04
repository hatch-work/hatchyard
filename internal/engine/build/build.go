package build

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

const (
	// fieldManager names Hatchyard as the writer of the build objects.
	fieldManager = "hatchyard"
	// defaultPoll is how often a running build is checked.
	defaultPoll = 2 * time.Second
	// startGrace is how much longer than a Job's own deadline the builder
	// waits, for the pod to be scheduled and its result read.
	startGrace = 2 * time.Minute
	// cleanupTimeout bounds deleting a build's objects.
	cleanupTimeout = 30 * time.Second
	// logTail is how many lines of each container's log are kept.
	logTail = 200
	// logBytes caps each container's log.
	logBytes = 256 << 10
	// scanTimeout bounds the image scan.
	scanTimeout = 15 * time.Minute
	// MaxDiskUsage is the share of the registry volume's file system above
	// which no build starts. local-path does not enforce the claim's size,
	// so this check is what keeps builds from filling the node's disk.
	MaxDiskUsage = 0.80
	// StopDiskUsage is the share above which a running Job is stopped.
	StopDiskUsage = 0.90
	// defaultGuardEvery is how often a running Job's disk use is checked.
	defaultGuardEvery = 15 * time.Second
	// registryStatefulSet and registryClaim name the registry's workload
	// and its volume claim (bundles/registry).
	registryStatefulSet = "registry"
	registryClaim       = "data-registry-0"
)

var (
	// ErrTimeout is returned, wrapped, when a build does not finish in time.
	ErrTimeout = errors.New("the build did not finish in time")
	// ErrNoRegistry is returned, wrapped, when the registry is not ready
	// to take or serve images.
	ErrNoRegistry = errors.New("add the registry first: run hatchyard add registry")
	// ErrBlocked is returned, wrapped, when the scan found what the policy
	// blocks.
	ErrBlocked = errors.New("the image scan found what the policy blocks")
	// ErrDiskFull is returned, wrapped, when the registry's disk is too full,
	// before a build or while it runs.
	ErrDiskFull = errors.New("the registry's disk is too full to build")
	// ErrNoNodeIPs is returned when the node's addresses are not known.
	ErrNoNodeIPs = errors.New("could not find this server's addresses, so no build starts (a build must not reach the server itself)")
)

// Tokens mints registry tokens; the gateway client is one.
type Tokens interface {
	RegistryToken(ctx context.Context, repository string, actions []string, ttl time.Duration) (string, error)
}

// Builder runs builds on one cluster.
type Builder struct {
	// Client is the cluster.
	Client kubernetes.Interface
	// Tokens mints the build's push token and the scan's pull token, each
	// for the build's own repository and the Job's deadline.
	Tokens Tokens
	// NodeIPs are the node's own addresses; the build's egress policy
	// blocks them, as an app's does.
	NodeIPs []string
	// BlockOn is the install policy's scans.block_on: critical (the
	// default), high or none.
	BlockOn string
	// Resolve looks up the repository's host; nil uses the system resolver.
	Resolve Resolver
	// Mirror checks that the node pulls from the registry at clusterIP; nil
	// reads k3s's registries.yaml on this machine.
	Mirror func(ctx context.Context, clusterIP string) error
	// DiskUsage is the used share of the registry volume's file system;
	// nil reads it from the volume's path on this machine.
	DiskUsage func(ctx context.Context) (float64, error)
	// EphemeralUse is the build namespace's scratch space in use, as a
	// share of its quota; nil reads the kubelets' summaries.
	EphemeralUse func(ctx context.Context) (float64, error)
	// Poll is how often a running Job is checked; 0 is two seconds.
	Poll time.Duration
	// GuardEvery is how often a running Job's disk use is checked; 0 is
	// fifteen seconds.
	GuardEvery time.Duration
}

// Build builds req, pushes the image and scans it. It returns the pushed
// image's digest ("sha256:<64 hex>"), the clone, kaniko and trivy logs
// with every secret value taken out, and an error when the build was
// refused, failed, ran out of time or was blocked by the scan. Each Job,
// with the Secret it owns, is deleted before Build returns.
func (b *Builder) Build(ctx context.Context, req Request) (digest string, logs string, err error) {
	r, err := Validate(req)
	if err != nil {
		return "", "", err
	}
	if b.Client == nil || b.Tokens == nil {
		return "", "", errors.New("the builder has no cluster connection or no token issuer")
	}
	// Without the node's addresses a build could reach its Traefik: fail
	// closed.
	if len(b.NodeIPs) == 0 {
		return "", "", ErrNoNodeIPs
	}
	if _, _, err := exceptLists(b.NodeIPs); err != nil {
		return "", "", err
	}
	if err := CheckResolved(ctx, r.Repo, b.Resolve); err != nil {
		return "", "", err
	}
	if err := b.CheckRegistry(ctx); err != nil {
		return "", "", err
	}
	if err := b.checkDisk(ctx); err != nil {
		return "", "", err
	}
	if err := b.prepare(ctx); err != nil {
		return "", "", err
	}
	name, err := newBuildName()
	if err != nil {
		return "", "", err
	}
	repo := repository(r.Image)
	scrub := scrubber(r.GitToken, base64.StdEncoding.EncodeToString([]byte(gitUser+":"+r.GitToken)))

	push, err := b.Tokens.RegistryToken(ctx, repo, []string{"pull", "push"}, r.Timeout+startGrace)
	if err != nil {
		return "", "", fmt.Errorf("could not get a registry token for the build: %w", err)
	}
	scrub = scrub.with(push)
	withToken := r.GitToken != ""
	pod, failed, reason, err := b.run(ctx, Job(r, name, withToken), push, r.GitToken, r.Timeout)
	if pod != nil {
		logs = scrub.do(b.logs(ctx, pod, "clone", "kaniko"))
	}
	if err = b.outcome(failed, reason, err, r.Timeout, "the build", scrub); err != nil {
		return "", logs, err
	}
	if pod == nil {
		return "", logs, errors.New("the build finished, but its pod could not be read")
	}
	digest, err = digestOf(pod)
	if err != nil {
		return "", logs, err
	}

	// The scan pulls the image by digest with a pull-only token for its
	// own repository, so it also proves the digest is in that repository.
	pull, err := b.Tokens.RegistryToken(ctx, repo, []string{"pull"}, scanTimeout+startGrace)
	if err != nil {
		return "", logs, fmt.Errorf("could not get a registry token for the scan: %w", err)
	}
	scrub = scrub.with(pull)
	ref := cluster.RegistryHost + "/" + repo + "@" + digest
	spod, failed, reason, err := b.run(ctx, ScanJob(scanName(name), ref, b.BlockOn, int64(scanTimeout.Seconds())), pull, "", scanTimeout)
	if spod != nil {
		logs += scrub.do(b.logs(ctx, spod, "trivy"))
	}
	if failed && reason != "DeadlineExceeded" {
		if _, block := Severities(b.BlockOn); block {
			return "", logs, fmt.Errorf("%w (scans.block_on: %s), or the scan could not run; see the log", ErrBlocked, blockOnWord(b.BlockOn))
		}
	}
	if err = b.outcome(failed, reason, err, scanTimeout, "the scan", scrub); err != nil {
		return "", logs, err
	}
	return digest, logs, nil
}

func blockOnWord(s string) string {
	if s == "" {
		return "critical"
	}
	return s
}

// outcome turns a Job's end into an error, or nil when it completed.
func (b *Builder) outcome(failed bool, reason string, err error, timeout time.Duration, what string, scrub scrubFunc) error {
	switch {
	case err != nil && (errors.Is(err, ErrTimeout) || errors.Is(err, ErrDiskFull)):
		return err
	case err != nil:
		return fmt.Errorf("could not run %s: %s", what, scrub.do(err.Error()))
	case failed && reason == "DeadlineExceeded":
		return fmt.Errorf("%w: %s ran longer than %s", ErrTimeout, what, timeout)
	case failed:
		return fmt.Errorf("%s failed (%s); see its log", what, scrub.do(reason))
	}
	return nil
}

// run creates job suspended, adds its credential Secret (owned by the Job,
// so it is deleted with it, also when the agent stops in between), starts
// it and follows it to the end. It deletes the Job before it returns and
// gives back the Job's pod for its logs and termination messages.
func (b *Builder) run(ctx context.Context, job *batchv1.Job, registryToken, gitToken string, timeout time.Duration) (pod *corev1.Pod, failed bool, reason string, err error) {
	wctx, cancel := context.WithTimeout(ctx, timeout+startGrace)
	defer cancel()
	jobs := b.Client.BatchV1().Jobs(Namespace)
	created, err := jobs.Create(wctx, job, metav1.CreateOptions{FieldManager: fieldManager})
	if err != nil {
		return nil, false, "", fmt.Errorf("could not create Job %s: %w", job.Name, err)
	}
	defer func() {
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer ccancel()
		bg := metav1.DeletePropagationBackground
		_ = jobs.Delete(cctx, job.Name, metav1.DeleteOptions{PropagationPolicy: &bg})
	}()
	if _, err := b.Client.CoreV1().Secrets(Namespace).Create(wctx, CredsSecret(created, registryToken, gitToken), metav1.CreateOptions{FieldManager: fieldManager}); err != nil {
		return nil, false, "", fmt.Errorf("could not store the credentials of Job %s: %w", job.Name, err)
	}
	patch := []byte(`{"spec":{"suspend":false}}`)
	if _, err := jobs.Patch(wctx, job.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
		return nil, false, "", fmt.Errorf("could not start Job %s: %w", job.Name, err)
	}
	failed, reason, err = b.wait(wctx, job.Name)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		err = fmt.Errorf("%w: it ran longer than %s", ErrTimeout, timeout+startGrace)
	}
	if p, perr := b.pod(context.WithoutCancel(ctx), job.Name); perr == nil {
		pod = p
	}
	return pod, failed, reason, err
}

// CheckRegistry refuses, with ErrNoRegistry, unless the registry is
// installed and ready and the node pulls from it (the mirror in k3s's
// registries.yaml points at its current cluster IP). The engine calls it
// before a build and before it deploys a built image.
func (b *Builder) CheckRegistry(ctx context.Context) error {
	sts, err := b.Client.AppsV1().StatefulSets(cluster.RegistryNamespace).Get(ctx, registryStatefulSet, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("%w (it is not installed)", ErrNoRegistry)
	}
	if err != nil {
		return fmt.Errorf("could not check the registry: %w", err)
	}
	if sts.Status.ReadyReplicas < 1 {
		return fmt.Errorf("%w (it is installed but not ready)", ErrNoRegistry)
	}
	svc, err := b.Client.CoreV1().Services(cluster.RegistryNamespace).Get(ctx, cluster.RegistryService, metav1.GetOptions{})
	if err != nil || svc.Spec.ClusterIP == "" || svc.Spec.ClusterIP == corev1.ClusterIPNone {
		return fmt.Errorf("%w (its Service is missing)", ErrNoRegistry)
	}
	mirror := b.Mirror
	if mirror == nil {
		mirror = k3sMirror
	}
	if err := mirror(ctx, svc.Spec.ClusterIP); err != nil {
		return fmt.Errorf("%w (the node does not pull from it: %v)", ErrNoRegistry, err)
	}
	return nil
}

// k3sMirror reads registries.yaml on this machine.
func k3sMirror(_ context.Context, clusterIP string) error {
	content, err := os.ReadFile(cluster.K3sRegistriesFile)
	if err != nil {
		return fmt.Errorf("could not read %s", cluster.K3sRegistriesFile)
	}
	if !cluster.MirrorConfigured(content, clusterIP) {
		return fmt.Errorf("%s has no mirror to %s", cluster.K3sRegistriesFile, clusterIP)
	}
	return nil
}

// checkDisk refuses a build while the registry volume's file system is
// more than MaxDiskUsage full.
func (b *Builder) checkDisk(ctx context.Context) error {
	usage := b.DiskUsage
	if usage == nil {
		usage = b.volumeUsage
	}
	u, err := usage(ctx)
	if err != nil {
		return fmt.Errorf("could not check the registry's disk, so no build starts: %w", err)
	}
	if u > MaxDiskUsage {
		return fmt.Errorf("%w: %.0f%% used, the limit is %.0f%%. Free space on the node, then build again", ErrDiskFull, u*100, MaxDiskUsage*100)
	}
	return nil
}

// volumeUsage finds the registry volume's path on this machine (local-path
// and hostPath volumes) and reads its file system's usage.
func (b *Builder) volumeUsage(ctx context.Context) (float64, error) {
	pvc, err := b.Client.CoreV1().PersistentVolumeClaims(cluster.RegistryNamespace).Get(ctx, registryClaim, metav1.GetOptions{})
	if err != nil {
		return 0, fmt.Errorf("could not read the registry's volume claim: %w", err)
	}
	pv, err := b.Client.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return 0, fmt.Errorf("could not read the registry's volume: %w", err)
	}
	var path string
	switch {
	case pv.Spec.Local != nil:
		path = pv.Spec.Local.Path
	case pv.Spec.HostPath != nil:
		path = pv.Spec.HostPath.Path
	default:
		return 0, errors.New("the registry's volume is not on this machine's disk")
	}
	return fsUsage(path)
}

// prepare makes the build namespace, its NetworkPolicy and quota, or
// brings them up to date.
func (b *Builder) prepare(ctx context.Context) error {
	nss := b.Client.CoreV1().Namespaces()
	want := NamespaceObject()
	got, err := nss.Get(ctx, Namespace, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		if _, err := nss.Create(ctx, want, metav1.CreateOptions{FieldManager: fieldManager}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("could not create namespace %s: %w", Namespace, err)
		}
	case err != nil:
		return fmt.Errorf("could not read namespace %s: %w", Namespace, err)
	default:
		if got.Status.Phase == corev1.NamespaceTerminating {
			return fmt.Errorf("namespace %s is being deleted; try again in a minute", Namespace)
		}
		changed := false
		if got.Labels == nil {
			got.Labels = map[string]string{}
		}
		for k, v := range want.Labels {
			if got.Labels[k] != v {
				got.Labels[k], changed = v, true
			}
		}
		if changed {
			if _, err := nss.Update(ctx, got, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
				return fmt.Errorf("could not label namespace %s: %w", Namespace, err)
			}
		}
	}

	np, err := NetworkPolicy(b.NodeIPs)
	if err != nil {
		return err
	}
	nps := b.Client.NetworkingV1().NetworkPolicies(Namespace)
	if _, err := nps.Create(ctx, np, metav1.CreateOptions{FieldManager: fieldManager}); apierrors.IsAlreadyExists(err) {
		cur, gerr := nps.Get(ctx, np.Name, metav1.GetOptions{})
		if gerr != nil {
			return fmt.Errorf("could not read the build NetworkPolicy: %w", gerr)
		}
		np.ResourceVersion = cur.ResourceVersion
		if _, err := nps.Update(ctx, np, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not update the build NetworkPolicy: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("could not create the build NetworkPolicy: %w", err)
	}

	quotas := b.Client.CoreV1().ResourceQuotas(Namespace)
	q := Quota()
	if _, err := quotas.Create(ctx, q, metav1.CreateOptions{FieldManager: fieldManager}); apierrors.IsAlreadyExists(err) {
		cur, gerr := quotas.Get(ctx, q.Name, metav1.GetOptions{})
		if gerr != nil {
			return fmt.Errorf("could not read the build quota: %w", gerr)
		}
		q.ResourceVersion = cur.ResourceVersion
		if _, err := quotas.Update(ctx, q, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
			return fmt.Errorf("could not update the build quota: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("could not create the build quota: %w", err)
	}
	return nil
}

// wait follows the Job until it completes or fails. An error reading the
// Job (the API restarting, a timeout) is retried until ctx ends.
func (b *Builder) wait(ctx context.Context, name string) (failed bool, reason string, err error) {
	poll := b.Poll
	if poll <= 0 {
		poll = defaultPoll
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	jobs := b.Client.BatchV1().Jobs(Namespace)
	every := b.GuardEvery
	if every <= 0 {
		every = defaultGuardEvery
	}
	var lastGuard time.Time
	for {
		if time.Since(lastGuard) >= every {
			lastGuard = time.Now()
			if why := b.overFull(ctx); why != "" {
				cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
				bg := metav1.DeletePropagationBackground
				_ = jobs.Delete(cctx, name, metav1.DeleteOptions{PropagationPolicy: &bg})
				cancel()
				return false, "", fmt.Errorf("%w: stopped %s because %s", ErrDiskFull, name, why)
			}
		}
		j, err := jobs.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, "", fmt.Errorf("Job %s disappeared", name)
		}
		if err == nil {
			for _, c := range j.Status.Conditions {
				if c.Status != corev1.ConditionTrue {
					continue
				}
				switch c.Type {
				case batchv1.JobComplete, batchv1.JobSuccessCriteriaMet:
					return false, "", nil
				case batchv1.JobFailed, batchv1.JobFailureTarget:
					why := c.Reason
					if why == "" {
						why = c.Message
					}
					return true, why, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return false, "", ctx.Err()
		case <-t.C:
		}
	}
}

// overFull says why a running Job must stop, or "": the registry volume's
// file system (which local-path does not bound, and a build can fill
// through its push token) or the build namespace's scratch space is above
// StopDiskUsage. A reading that fails does not stop the Job; the next one
// is taken a GuardEvery later.
func (b *Builder) overFull(ctx context.Context) string {
	usage := b.DiskUsage
	if usage == nil {
		usage = b.volumeUsage
	}
	if u, err := usage(ctx); err == nil && u > StopDiskUsage {
		return fmt.Sprintf("the registry's disk is %.0f%% full (the limit while building is %.0f%%)", u*100, StopDiskUsage*100)
	}
	eph := b.EphemeralUse
	if eph == nil {
		eph = b.ephemeralUse
	}
	if u, err := eph(ctx); err == nil && u > StopDiskUsage {
		return fmt.Sprintf("the builds use %.0f%% of their scratch space (the limit is %.0f%%)", u*100, StopDiskUsage*100)
	}
	return ""
}

// ephemeralUse is the build namespace's pods' ephemeral storage use, from
// each node's kubelet summary, as a share of the namespace quota's
// limits.ephemeral-storage.
func (b *Builder) ephemeralUse(ctx context.Context) (float64, error) {
	limit := Quota().Spec.Hard[corev1.ResourceLimitsEphemeralStorage]
	nodes, err := b.Client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, err
	}
	var used uint64
	for _, n := range nodes.Items {
		raw, err := b.Client.CoreV1().RESTClient().Get().AbsPath("/api/v1/nodes", n.Name, "proxy/stats/summary").DoRaw(ctx)
		if err != nil {
			return 0, err
		}
		var s struct {
			Pods []struct {
				PodRef struct {
					Namespace string `json:"namespace"`
				} `json:"podRef"`
				Ephemeral *struct {
					UsedBytes *uint64 `json:"usedBytes"`
				} `json:"ephemeral-storage"`
			} `json:"pods"`
		}
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, err
		}
		for _, p := range s.Pods {
			if p.PodRef.Namespace == Namespace && p.Ephemeral != nil && p.Ephemeral.UsedBytes != nil {
				used += *p.Ephemeral.UsedBytes
			}
		}
	}
	return float64(used) / float64(limit.Value()), nil
}

// NodeAddresses are the cluster nodes' own IP addresses (InternalIP and
// ExternalIP; on a single-server stack, the server's public addresses),
// for Builder.NodeIPs. It fails when it finds none: a build without them
// could reach the node's Traefik.
func NodeAddresses(ctx context.Context, c kubernetes.Interface) ([]string, error) {
	nodes, err := c.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNoNodeIPs, err)
	}
	var out []string
	for _, n := range nodes.Items {
		for _, a := range n.Status.Addresses {
			if a.Type != corev1.NodeInternalIP && a.Type != corev1.NodeExternalIP {
				continue
			}
			ip, err := netip.ParseAddr(a.Address)
			if err != nil || slices.Contains(out, ip.Unmap().String()) {
				continue
			}
			out = append(out, ip.Unmap().String())
		}
	}
	if len(out) == 0 {
		return nil, ErrNoNodeIPs
	}
	return out, nil
}

// NewBuilder is a Builder with the node's addresses found (NodeAddresses).
func NewBuilder(ctx context.Context, c kubernetes.Interface, tokens Tokens, blockOn string) (*Builder, error) {
	ips, err := NodeAddresses(ctx, c)
	if err != nil {
		return nil, err
	}
	return &Builder{Client: c, Tokens: tokens, BlockOn: blockOn, NodeIPs: ips}, nil
}

// pod is the Job's pod: the newest one with its label.
func (b *Builder) pod(ctx context.Context, name string) (*corev1.Pod, error) {
	ctx, cancel := context.WithTimeout(ctx, cleanupTimeout)
	defer cancel()
	list, err := b.Client.CoreV1().Pods(Namespace).List(ctx, metav1.ListOptions{LabelSelector: labelBuild + "=" + name})
	if err != nil {
		return nil, err
	}
	if len(list.Items) == 0 {
		return nil, errors.New("the Job made no pod")
	}
	pods := list.Items
	sort.Slice(pods, func(i, j int) bool { return pods[j].CreationTimestamp.Before(&pods[i].CreationTimestamp) })
	return &pods[0], nil
}

// logs is the tail of the named containers' logs.
func (b *Builder) logs(ctx context.Context, pod *corev1.Pod, containers ...string) string {
	var out strings.Builder
	for _, c := range containers {
		fmt.Fprintf(&out, "== %s ==\n", c)
		text, err := b.containerLog(ctx, pod.Name, c)
		if err != nil {
			fmt.Fprintf(&out, "(no log: %v)\n", err)
			continue
		}
		out.WriteString(text)
		if !strings.HasSuffix(text, "\n") {
			out.WriteString("\n")
		}
	}
	return out.String()
}

func (b *Builder) containerLog(ctx context.Context, pod, container string) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	tail, limit := int64(logTail), int64(logBytes)
	rc, err := b.Client.CoreV1().Pods(Namespace).GetLogs(pod, &corev1.PodLogOptions{
		Container: container, TailLines: &tail, LimitBytes: &limit,
	}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	raw, err := io.ReadAll(io.LimitReader(rc, logBytes))
	if err != nil {
		return "", err
	}
	return cluster.ScrubLog(string(raw)), nil
}

// digestOf reads the digest kaniko wrote to its termination message.
func digestOf(pod *corev1.Pod) (string, error) {
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name != "kaniko" {
			continue
		}
		if s.State.Terminated == nil {
			return "", errors.New("the build finished, but kaniko has not stopped")
		}
		return ParseDigest(s.State.Terminated.Message)
	}
	return "", errors.New("the build finished, but its pod has no kaniko container")
}

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// ParseDigest reads the digest kaniko writes with --digest-file:
// "sha256:" and 64 lowercase hex characters, with surrounding space
// ignored. Anything else is an error.
func ParseDigest(s string) (string, error) {
	d := strings.TrimSpace(s)
	if !digestRe.MatchString(d) {
		if d == "" {
			return "", errors.New("the build finished without reporting an image digest")
		}
		return "", fmt.Errorf("the build reported %q, which is not an image digest", truncate(d, 80))
	}
	return d, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// repository is the <team>/<app> part of a checked image name.
func repository(image string) string {
	rest := strings.TrimPrefix(image, cluster.RegistryHost+"/")
	repo, _, _ := strings.Cut(rest, ":")
	return repo
}

// newBuildName is build-<12 random hex characters>.
func newBuildName() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("could not name the build: %w", err)
	}
	return "build-" + hex.EncodeToString(b[:]), nil
}

// scrubFunc replaces each secret value, and each base64 form a log could
// show, with [secret].
type scrubFunc []string

func scrubber(values ...string) scrubFunc { return scrubFunc(nil).with(values...) }

func (s scrubFunc) with(values ...string) scrubFunc {
	out := append(scrubFunc(nil), s...)
	for _, v := range values {
		if v != "" && v != base64.StdEncoding.EncodeToString([]byte(gitUser+":")) {
			out = append(out, v)
		}
	}
	return out
}

func (s scrubFunc) do(text string) string {
	vals := append([]string(nil), s...)
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	for _, v := range vals {
		text = strings.ReplaceAll(text, v, "[secret]")
	}
	return text
}
