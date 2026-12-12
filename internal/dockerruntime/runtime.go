// Package dockerruntime runs apps on the local Docker daemon: the Docker
// edition's runtime (section 6.2 of docs/specs/2026-12-12-docker-edition.md).
// It turns a plan into running containers with internal/dockerrender (what
// to make), internal/dockerapi (the daemon), internal/caddyadmin (the
// routes) and internal/subnets (the networks' ranges).
//
// A deploy (section 3.6):
//
//  1. render the plan, and pull every image by digest;
//  2. read each image's own VOLUME lines and cover the ones the recipe does
//     not mount with a size-capped tmpfs, so Docker makes no anonymous,
//     unlabelled volume (a VOLUME inside a recipe volume is refused);
//  3. make the app's network (a /27 of the app range) and its volumes, and
//     give non-root apps their volumes (volume-prepare);
//  4. join the app's shared database instances to its network;
//  5. for each container, dependencies first: when its spec changed, stop
//     the old one and rename it <name>-prev, create and start the new one
//     and wait for it to be healthy;
//  6. put the app's routes in Caddy;
//  7. remove every -prev. When a container is not healthy, or a route
//     cannot be put, the new containers go and each -prev is put back.
//
// It is the counterpart of the engine's Kubernetes code; the engine core
// is not wired to it yet (the Runtime interface of section 6.2 comes with
// the engine's split). There is no general exec: the one call of
// dockerapi.ExecAllowed is in exec.go.
package dockerruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/hatch-work/hatchyard/internal/caddyadmin"
	"github.com/hatch-work/hatchyard/internal/dockerapi"
	"github.com/hatch-work/hatchyard/internal/dockerguard"
	"github.com/hatch-work/hatchyard/internal/dockerrender"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
	"github.com/hatch-work/hatchyard/internal/subnets"
)

// LabelSpec is the hash of the spec a container was made from. A deploy
// replaces a container only when it differs.
const LabelSpec = "work.hatch.spec"

// Defaults.
const (
	DefaultProxyContainer = "hatchyard-caddy-1"
	DefaultPullGrace      = 60 * time.Second
	DefaultStopGrace      = 10 * time.Second
	// LogLines is how much of a failed container's output an error carries.
	LogLines = 50
	// prepareTimeout bounds a volume-prepare run.
	prepareTimeout = 2 * time.Minute
)

// Docker is the part of *dockerapi.Client the runtime uses.
type Docker interface {
	PullImage(ctx context.Context, ref string, progress func(dockerapi.PullProgress)) error
	InspectImage(ctx context.Context, ref string) (dockerapi.Image, error)
	CreateNetwork(ctx context.Context, s dockerapi.NetworkSpec) (string, error)
	InspectNetwork(ctx context.Context, id string) (dockerapi.Network, error)
	ConnectNetwork(ctx context.Context, network, container string, aliases []string) error
	DisconnectNetwork(ctx context.Context, network, container string) error
	RemoveNetwork(ctx context.Context, id string) error
	CreateVolume(ctx context.Context, s dockerapi.VolumeSpec) (dockerapi.Volume, error)
	ListVolumes(ctx context.Context, labels map[string]string) ([]dockerapi.Volume, error)
	RemoveVolume(ctx context.Context, name string) error
	CreateContainer(ctx context.Context, spec dockerguard.ContainerSpec, p dockerguard.Profile) (string, error)
	InspectContainer(ctx context.Context, id string) (dockerapi.Container, error)
	StartContainer(ctx context.Context, id string) error
	StopContainer(ctx context.Context, id string, grace time.Duration) error
	RestartContainer(ctx context.Context, id string, grace time.Duration) error
	RenameContainer(ctx context.Context, id, name string) error
	RemoveContainer(ctx context.Context, id string, force bool) error
	ListContainers(ctx context.Context, labels map[string]string) ([]dockerapi.ContainerSummary, error)
	LogTail(ctx context.Context, id string, lines int) (string, error)
	WaitHealthy(ctx context.Context, id string, timeout, poll time.Duration) error
	ExecAllowed(ctx context.Context, container string, argv []string, stdin io.Reader, stdout io.Writer) (int, string, error)
}

// Proxy is the part of *caddyadmin.Client the runtime uses.
type Proxy interface {
	PutRoute(ctx context.Context, r caddyadmin.Route) error
	RemoveRoute(ctx context.Context, app, host string) error
	RemoveApp(ctx context.Context, app string) error
	Routes(ctx context.Context) ([]caddyadmin.Route, error)
}

// Subnets is the part of *subnets.Allocator the runtime uses.
type Subnets interface {
	Allocate(ctx context.Context, owner string) (netip.Prefix, error)
	Release(ctx context.Context, owner string) error
}

// Runtime deploys and removes apps on one Docker daemon.
type Runtime struct {
	Docker  Docker
	Proxy   Proxy
	Subnets Subnets
	// OwnImage is Hatchyard's own image, pinned by digest: volume-prepare
	// runs from it.
	OwnImage string
	// ProxyContainer is Caddy's container, which joins every app network
	// that has routes. Empty is DefaultProxyContainer.
	ProxyContainer string
	// ProxyAliases are names Caddy answers to on every app network: in
	// local mode console.localhost and yard.localhost (section 3.4).
	ProxyAliases []string
	// NetworkRanges, when set, lists the ranges of Docker's networks
	// (hy-front's among them). With subnets.ServerSources they are the
	// sources a restricted app refuses before its list is read.
	NetworkRanges func(ctx context.Context) ([]string, error)
	// PullGrace is added to a container's start time when waiting for it.
	PullGrace time.Duration
	// StopGrace is how long a container may take to stop.
	StopGrace time.Duration
	// Poll is how often a wait reads a container's state; 0 is a second.
	Poll time.Duration
	// Logf, when set, is told what the runtime does.
	Logf func(format string, args ...any)
	// Admins keeps each shared instance's administrator values
	// (*FileState).
	Admins interface {
		SharedAdmin(ctx context.Context, instance string) (shareddb.Admin, error)
	}
	// OnNetwork, when set, is called once a new app network is made and
	// before anything joins it: the runner puts the egress rules in place
	// for it there. An error stops the deploy.
	OnNetwork func(ctx context.Context) error
	// Desired, when set, keeps each app's hosts and whether it should run
	// (*FileState); Resume starts from it.
	Desired Desired

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	// netguardMu keeps netguard runs one at a time: they share one
	// container name, and a check must not read rules half applied.
	netguardMu sync.Mutex
}

func (r *Runtime) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
	}
}

func (r *Runtime) proxyContainer() string {
	if r.ProxyContainer == "" {
		return DefaultProxyContainer
	}
	return r.ProxyContainer
}

func (r *Runtime) pullGrace() time.Duration {
	if r.PullGrace == 0 {
		return DefaultPullGrace
	}
	return r.PullGrace
}

func (r *Runtime) stopGrace() time.Duration {
	if r.StopGrace == 0 {
		return DefaultStopGrace
	}
	return r.StopGrace
}

// lock holds owner's lock: one deploy or remove of an app at a time.
func (r *Runtime) lock(owner string) func() {
	r.mu.Lock()
	if r.locks == nil {
		r.locks = map[string]*sync.Mutex{}
	}
	l, ok := r.locks[owner]
	if !ok {
		l = &sync.Mutex{}
		r.locks[owner] = l
	}
	r.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// ProbeLabels are the probe volume's labels.
func ProbeLabels() map[string]string {
	return map[string]string{
		dockerguard.LabelManaged: dockerguard.ManagedValue,
		dockerguard.LabelApp:     dockerguard.AppHatchyard,
		dockerguard.LabelRole:    dockerguard.RoleProbe,
	}
}

// EnsureProbe makes the probe volume when it is not there (compose makes
// it on a real box). The runner fills it with FillProbe.
func (r *Runtime) EnsureProbe(ctx context.Context) error {
	_, err := r.Docker.CreateVolume(ctx, dockerapi.VolumeSpec{Name: dockerguard.ProbeVolume, Labels: ProbeLabels()})
	return err
}

// FillProbe copies the hy-probe program at src into dir (the probe
// volume, mounted in the runner) as dir/hy-probe, mode 0755, in one step:
// an app's health check never sees half a file. A copy that is already
// the same is left alone.
func FillProbe(dir, src string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("could not read hy-probe: %w", err)
	}
	dst := filepath.Join(dir, "hy-probe")
	if have, err := os.ReadFile(dst); err == nil && string(have) == string(b) {
		return nil
	}
	tmp := filepath.Join(dir, ".hy-probe.new")
	if err := os.WriteFile(tmp, b, 0o755); err != nil {
		return fmt.Errorf("could not fill the probe volume: %w", err)
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("could not fill the probe volume: %w", err)
	}
	return nil
}

// target is what one deploy makes: a rendered set and where it came from.
type target struct {
	owner    string // app id, or shared-<instance>
	set      *dockerrender.Set
	nodes    map[string]*recipes.Resolved
	internal bool // the network has no way out (a shared instance's home)
	routes   bool
	secrets  []string
}

func newTarget(owner string, set *dockerrender.Set, nodes []*recipes.Resolved) target {
	t := target{owner: owner, set: set, nodes: map[string]*recipes.Resolved{}}
	for _, n := range nodes {
		t.nodes[n.App] = n
		for _, e := range n.Env {
			if e.Secret && len(e.Value) >= 6 {
				t.secrets = append(t.secrets, e.Value)
			}
		}
		for _, v := range n.Secrets {
			if len(v) >= 6 {
				t.secrets = append(t.secrets, v)
			}
		}
	}
	// Longest first, so a secret that holds another is hidden whole.
	sort.Slice(t.secrets, func(i, j int) bool { return len(t.secrets[i]) > len(t.secrets[j]) })
	return t
}

// scrub hides the target's secret values in s.
func (t target) scrub(s string) string {
	for _, v := range t.secrets {
		s = strings.ReplaceAll(s, v, "[hidden]")
	}
	return s
}

// Deploy makes app p run as rendered, replacing what changed. The shared
// database instances p names must be there already (EnsureShared), with
// the app's database made on them (SharedSQL).
func (r *Runtime) Deploy(ctx context.Context, p dockerrender.Plan) error {
	set, err := dockerrender.Render(p)
	if err != nil {
		return err
	}
	unlock := r.lock(p.AppID)
	defer unlock()
	// Its hosts are the app's from now on, routed or not.
	hosts := planHosts(p)
	if err := r.record(ctx, p.AppID, func(a *AppRecord) { a.Hosts = hosts }); err != nil {
		return err
	}
	t := newTarget(p.AppID, set, p.Nodes)
	t.routes = true
	if err := r.apply(ctx, t); err != nil {
		return err
	}
	return r.record(ctx, p.AppID, func(a *AppRecord) { a.Running = true })
}

// PlaceNetwork makes app p's network when it is not there (with its
// egress rules, through OnNetwork), so the app has a place on the box
// before any of its containers is made. Deploy does it too.
func (r *Runtime) PlaceNetwork(ctx context.Context, p dockerrender.Plan) error {
	set, err := dockerrender.Render(p)
	if err != nil {
		return err
	}
	unlock := r.lock(p.AppID)
	defer unlock()
	t := newTarget(p.AppID, set, p.Nodes)
	return r.ensureNetwork(ctx, set.Network, t.owner, t.internal)
}

func (r *Runtime) apply(ctx context.Context, t target) error {
	set := t.set
	probe := false
	for _, c := range set.Containers {
		for _, m := range c.Spec.HostConfig.Mounts {
			probe = probe || m.Source == dockerguard.ProbeVolume
		}
	}
	if probe {
		if err := r.EnsureProbe(ctx); err != nil {
			return err
		}
	}

	// 1, 2: images, and their own volumes.
	specs := make([]dockerguard.ContainerSpec, len(set.Containers))
	for i, c := range set.Containers {
		img, err := r.pull(ctx, c.Spec.Image)
		if err != nil {
			return err
		}
		spec, err := r.coverImageVolumes(c.Spec, img, t.nodes[c.Node])
		if err != nil {
			return err
		}
		specs[i] = spec
	}

	// 3: network, volumes, volume-prepare.
	if err := r.ensureNetwork(ctx, set.Network, t.owner, t.internal); err != nil {
		return err
	}
	for _, v := range set.Volumes {
		if _, err := r.Docker.CreateVolume(ctx, dockerapi.VolumeSpec{Name: v.Name, Labels: v.Labels}); err != nil {
			return err
		}
	}
	for _, pr := range set.Prepare {
		if err := r.prepare(ctx, t.owner, pr); err != nil {
			return err
		}
	}

	// 4: shared database instances join the app's network.
	for _, su := range set.Shared {
		if err := r.join(ctx, set.Network.Name, su.Container, su.Aliases); err != nil {
			return fmt.Errorf("the shared database %s could not join the app's network: %w", su.Instance, err)
		}
	}

	// 5: containers, in order.
	var done []swap
	for i, c := range set.Containers {
		s, err := r.replace(ctx, t, c, specs[i])
		if err != nil {
			r.rollback(ctx, done)
			return err
		}
		done = append(done, s)
	}

	// 6: routes.
	if t.routes {
		if err := r.putRoutes(ctx, t.owner, set); err != nil {
			r.rollback(ctx, done)
			return err
		}
	}

	// 7: the old containers go.
	for _, s := range done {
		if s.prev {
			if err := r.Docker.RemoveContainer(ctx, s.name+"-prev", true); err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
				r.logf("could not remove %s-prev: %v", s.name, err)
			}
		}
	}
	return nil
}

// pull pulls ref unless the daemon holds it already, and reads it.
func (r *Runtime) pull(ctx context.Context, ref string) (dockerapi.Image, error) {
	img, err := r.Docker.InspectImage(ctx, ref)
	if err == nil {
		return img, nil
	}
	if !errors.Is(err, dockerapi.ErrNotFound) {
		return img, err
	}
	r.logf("pulling %s", ref)
	if err := r.Docker.PullImage(ctx, ref, nil); err != nil {
		return img, err
	}
	return r.Docker.InspectImage(ctx, ref)
}

// coverImageVolumes returns spec with a tmpfs over each of the image's own
// VOLUME paths that no mount of the spec covers. Docker would make an
// anonymous, unlabelled volume there, which Hatchyard can neither list nor
// back up; on Kubernetes the path is part of the container's own files,
// gone when the container goes, as a tmpfs is. A VOLUME inside one of the
// recipe's volumes is refused: a tmpfs there would hide the app's data.
func (r *Runtime) coverImageVolumes(spec dockerguard.ContainerSpec, img dockerapi.Image, node *recipes.Resolved) (dockerguard.ContainerSpec, error) {
	if len(img.Config.Volumes) == 0 {
		return spec, nil
	}
	covered := map[string]bool{}
	var vols []string
	for _, m := range spec.HostConfig.Mounts {
		covered[m.Target] = true
		if m.Type == "volume" {
			vols = append(vols, m.Target)
		}
	}
	for p := range spec.HostConfig.Tmpfs {
		covered[p] = true
	}
	size := int64(1 << 30)
	if node != nil {
		if q, err := resource.ParseQuantity(node.Ephemeral); err == nil && q.Value() > 0 {
			size = q.Value()
		}
	}
	paths := slices.Sorted(maps.Keys(img.Config.Volumes))
	tmpfs := maps.Clone(spec.HostConfig.Tmpfs)
	for _, p := range paths {
		clean := path.Clean(p)
		if !path.IsAbs(clean) || clean == "/" {
			return spec, fmt.Errorf("the image of %s declares the volume %q, which Hatchyard cannot cover", spec.Name, p)
		}
		if covered[clean] {
			continue
		}
		for _, v := range vols {
			if strings.HasPrefix(clean, v+"/") {
				return spec, fmt.Errorf("the image of %s keeps a volume at %s, inside its recipe's volume at %s; Docker would hide the recipe volume's %s folder, so Hatchyard does not run it", spec.Name, clean, v, strings.TrimPrefix(clean, v+"/"))
			}
		}
		if tmpfs == nil {
			tmpfs = map[string]string{}
		}
		tmpfs[clean] = fmt.Sprintf("rw,exec,nosuid,nodev,size=%d,mode=1777", size)
		r.logf("%s: the image's volume %s is a tmpfs (the recipe keeps no data there)", spec.Name, clean)
	}
	spec.HostConfig.Tmpfs = tmpfs
	return spec, nil
}

// ensureNetwork makes the network when it is not there, in a /27 of the
// app range.
func (r *Runtime) ensureNetwork(ctx context.Context, n dockerrender.Network, owner string, internal bool) error {
	_, err := r.Docker.InspectNetwork(ctx, n.Name)
	if err == nil {
		return nil
	}
	if !errors.Is(err, dockerapi.ErrNotFound) {
		return err
	}
	sub, err := r.Subnets.Allocate(ctx, owner)
	if err != nil {
		return err
	}
	if _, err := r.Docker.CreateNetwork(ctx, dockerapi.NetworkSpec{Name: n.Name, Subnet: sub.String(), Internal: internal, Labels: n.Labels}); err != nil {
		return err
	}
	if r.OnNetwork != nil {
		if err := r.OnNetwork(ctx); err != nil {
			return fmt.Errorf("the network %s is made, but its egress rules are not in place: %w", n.Name, err)
		}
	}
	return nil
}

// join connects container to network with aliases, unless it is on it.
func (r *Runtime) join(ctx context.Context, network, container string, aliases []string) error {
	ct, err := r.Docker.InspectContainer(ctx, container)
	if err != nil {
		return err
	}
	if _, ok := ct.NetworkSettings.Networks[network]; ok {
		return nil
	}
	return r.Docker.ConnectNetwork(ctx, network, container, aliases)
}

// prepare runs one volume-prepare container to its end.
func (r *Runtime) prepare(ctx context.Context, owner string, pr dockerrender.Prepare) error {
	if r.OwnImage == "" {
		return errors.New("Hatchyard's own image is not set, so its volumes cannot be prepared")
	}
	c, err := dockerrender.PrepareContainer(owner, pr, r.OwnImage)
	if err != nil {
		return err
	}
	_, err = r.runOnce(ctx, c, "preparing the volumes of "+pr.Node)
	return err
}

// Netguard runs "hatchyard netguard <args>" in the one-shot netguard
// container (host network, NET_ADMIN only) and returns what it wrote. A
// check that finds the rules missing is an error holding its findings.
func (r *Runtime) Netguard(ctx context.Context, args ...string) (string, error) {
	if r.OwnImage == "" {
		return "", errors.New("Hatchyard's own image is not set, so the egress rules cannot be applied")
	}
	c, err := dockerrender.NetguardContainer(r.OwnImage, args)
	r.netguardMu.Lock()
	defer r.netguardMu.Unlock()
	if err != nil {
		return "", err
	}
	return r.runOnce(ctx, c, "netguard "+args[0])
}

// runOnce runs one one-shot container to its end and returns its log. A
// non-zero exit is an error holding the log.
func (r *Runtime) runOnce(ctx context.Context, c dockerrender.Container, what string) (string, error) {
	if _, err := r.pull(ctx, c.Spec.Image); err != nil {
		return "", err
	}
	// One left from a run that stopped half way.
	if err := r.Docker.RemoveContainer(ctx, c.Name, true); err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
		return "", err
	}
	id, err := r.Docker.CreateContainer(ctx, c.Spec, c.Profile)
	if err != nil {
		return "", err
	}
	defer func() {
		if err := r.Docker.RemoveContainer(context.WithoutCancel(ctx), id, true); err != nil {
			r.logf("could not remove %s: %v", c.Name, err)
		}
	}()
	if err := r.Docker.StartContainer(ctx, id); err != nil {
		return "", err
	}
	wctx, cancel := context.WithTimeout(ctx, prepareTimeout)
	defer cancel()
	for {
		ct, err := r.Docker.InspectContainer(wctx, id)
		if err != nil {
			return "", err
		}
		if st := ct.State; st.Status == "exited" || st.Status == "dead" {
			logs, _ := r.Docker.LogTail(ctx, id, LogLines)
			logs = strings.TrimSpace(logs)
			if st.ExitCode != 0 {
				return logs, fmt.Errorf("%s failed (exit code %d): %s", what, st.ExitCode, logs)
			}
			return logs, nil
		}
		select {
		case <-wctx.Done():
			return "", fmt.Errorf("%s took longer than %s", what, prepareTimeout)
		case <-time.After(r.poll()):
		}
	}
}

func (r *Runtime) poll() time.Duration {
	if r.Poll <= 0 {
		return time.Second
	}
	return r.Poll
}

// swap is one container a deploy replaced or kept.
type swap struct {
	name string
	// made is a new container this deploy made; prev says <name>-prev is
	// the one it replaced.
	made bool
	prev bool
}

// specHash is a hash of what a container is made from.
func specHash(s dockerguard.ContainerSpec) string {
	b, _ := json.Marshal(struct {
		Name string
		Spec dockerguard.ContainerSpec
	}{s.Name, s})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// replace makes container c run spec: it keeps a running container made
// from the same spec, and otherwise swaps in a new one, keeping the old
// one as <name>-prev until the deploy ends.
func (r *Runtime) replace(ctx context.Context, t target, c dockerrender.Container, spec dockerguard.ContainerSpec) (swap, error) {
	spec.Labels = maps.Clone(spec.Labels)
	hash := specHash(spec)
	spec.Labels[LabelSpec] = hash
	wait := time.Duration(c.WaitSeconds)*time.Second + r.pullGrace()
	s := swap{name: c.Name}

	cur, err := r.Docker.InspectContainer(ctx, c.Name)
	exists := err == nil
	if err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
		return s, err
	}
	if exists && cur.Config.Labels[LabelSpec] == hash {
		if !cur.State.Running {
			if err := r.Docker.StartContainer(ctx, c.Name); err != nil {
				return s, err
			}
		}
		if err := r.Docker.WaitHealthy(ctx, c.Name, wait, r.poll()); err != nil {
			logs, _ := r.Docker.LogTail(ctx, c.Name, LogLines)
			return s, fmt.Errorf("%s is not healthy: %v\n%s", c.Node, t.scrub(err.Error()), t.scrub(strings.TrimSpace(logs)))
		}
		return s, nil
	}

	prevName := c.Name + "-prev"
	// A -prev left by a deploy that stopped half way is older than the
	// container now running: it goes.
	if err := r.Docker.RemoveContainer(ctx, prevName, true); err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
		return s, err
	}
	// Networks the old container joined after it was made (a shared
	// instance on its consumers' networks): the new one joins them too.
	type extra struct {
		network string
		aliases []string
	}
	var extras []extra
	if exists {
		own := spec.HostConfig.NetworkMode
		for n, ep := range cur.NetworkSettings.Networks {
			if n != own {
				extras = append(extras, extra{n, slices.DeleteFunc(slices.Clone(ep.Aliases), func(a string) bool {
					return strings.HasPrefix(cur.ID, a) // Docker's own alias: the short id
				})})
			}
		}
		r.logf("replacing %s", c.Name)
		if err := r.Docker.StopContainer(ctx, c.Name, r.stopGrace()); err != nil {
			return s, err
		}
		if err := r.Docker.RenameContainer(ctx, c.Name, prevName); err != nil {
			_ = r.Docker.StartContainer(ctx, c.Name)
			return s, err
		}
		s.prev = true
	}
	restore := func() {
		if !s.prev {
			return
		}
		bg := context.WithoutCancel(ctx)
		if err := r.Docker.RenameContainer(bg, prevName, c.Name); err != nil {
			r.logf("could not put %s back: %v", c.Name, err)
			return
		}
		if err := r.Docker.StartContainer(bg, c.Name); err != nil {
			r.logf("could not start %s again: %v", c.Name, err)
		}
	}

	id, err := r.Docker.CreateContainer(ctx, spec, c.Profile)
	if err != nil {
		restore()
		return s, err
	}
	s.made = true
	fail := func(err error) (swap, error) {
		bg := context.WithoutCancel(ctx)
		logs, _ := r.Docker.LogTail(bg, id, LogLines)
		if rerr := r.Docker.RemoveContainer(bg, id, true); rerr != nil {
			r.logf("could not remove the failed %s: %v", c.Name, rerr)
		}
		restore()
		msg := t.scrub(err.Error())
		if l := strings.TrimSpace(t.scrub(logs)); l != "" {
			msg += "\nIts last lines:\n" + l
		}
		if s.prev {
			msg += "\nThe previous version is running again."
		}
		return swap{}, fmt.Errorf("%s did not start: %s", c.Node, msg)
	}
	for _, e := range extras {
		if err := r.Docker.ConnectNetwork(ctx, e.network, id, e.aliases); err != nil {
			return fail(err)
		}
	}
	if err := r.Docker.StartContainer(ctx, id); err != nil {
		return fail(err)
	}
	if err := r.Docker.WaitHealthy(ctx, id, wait, r.poll()); err != nil {
		return fail(err)
	}
	return s, nil
}

// rollback undoes a deploy's swaps, last first: each new container goes,
// and the -prev it replaced takes its name back and starts.
func (r *Runtime) rollback(ctx context.Context, done []swap) {
	bg := context.WithoutCancel(ctx)
	for i := len(done) - 1; i >= 0; i-- {
		s := done[i]
		if !s.made {
			continue
		}
		if err := r.Docker.RemoveContainer(bg, s.name, true); err != nil && !errors.Is(err, dockerapi.ErrNotFound) {
			r.logf("rollback: could not remove %s: %v", s.name, err)
		}
		if !s.prev {
			continue
		}
		if err := r.Docker.RenameContainer(bg, s.name+"-prev", s.name); err != nil {
			r.logf("rollback: could not put %s back: %v", s.name, err)
			continue
		}
		if err := r.Docker.StartContainer(bg, s.name); err != nil {
			r.logf("rollback: could not start %s: %v", s.name, err)
		}
	}
}

// putRoutes makes Caddy's routes of the app match set: Caddy joins the
// app's network, each route is put, and routes of hosts the app no longer
// has go.
// serverSources are the sources a restricted app refuses before its list
// is read: subnets.ServerSources and the ranges of Docker's networks, one
// of each, in order, so a route that has them already is left alone.
func (r *Runtime) serverSources(ctx context.Context) ([]string, error) {
	all := subnets.ServerSources()
	if r.NetworkRanges != nil {
		nets, err := r.NetworkRanges(ctx)
		if err != nil {
			return nil, fmt.Errorf("could not read the ranges of Docker's networks: %w", err)
		}
		all = append(all, subnets.ParsePrefixes(nets)...)
	}
	var keep []netip.Prefix
	for _, p := range all {
		p = p.Masked()
		// Inside one of the others already: not needed.
		if slices.ContainsFunc(all, func(o netip.Prefix) bool {
			o = o.Masked()
			return o != p && o.Bits() < p.Bits() && o.Contains(p.Addr())
		}) {
			continue
		}
		if !slices.Contains(keep, p) {
			keep = append(keep, p)
		}
	}
	slices.SortFunc(keep, func(a, b netip.Prefix) int {
		if c := a.Addr().Compare(b.Addr()); c != 0 {
			return c
		}
		return a.Bits() - b.Bits()
	})
	out := make([]string, len(keep))
	for i, p := range keep {
		out[i] = p.String()
	}
	return out, nil
}

func (r *Runtime) putRoutes(ctx context.Context, app string, set *dockerrender.Set) error {
	if err := r.putRoutesOn(ctx, app, set.Network.Name, set.Routes, true); err != nil {
		return err
	}
	return r.record(ctx, app, func(a *AppRecord) { a.Network, a.Routes = set.Network.Name, set.Routes })
}

// restoreRoutes puts back the routes rec says app has, when Caddy lost
// them: it restarted, or its container was made again.
func (r *Runtime) restoreRoutes(ctx context.Context, app string, rec AppRecord) error {
	if len(rec.Routes) == 0 || rec.Network == "" {
		return nil
	}
	return r.putRoutesOn(ctx, app, rec.Network, rec.Routes, false)
}

// putRoutesOn makes Caddy's routes of app match routes on network; with
// prune, routes of hosts the app no longer has go.
func (r *Runtime) putRoutesOn(ctx context.Context, app, network string, routes []dockerrender.Route, prune bool) error {
	if r.Proxy == nil {
		return nil
	}
	if len(routes) > 0 {
		if err := r.join(ctx, network, r.proxyContainer(), r.ProxyAliases); err != nil {
			return fmt.Errorf("Caddy could not join the app's network: %w", err)
		}
	}
	want := map[string]bool{}
	var refuse []string
	for _, rt := range routes {
		want[rt.Host] = true
		if rt.Restricted && refuse == nil {
			var err error
			if refuse, err = r.serverSources(ctx); err != nil {
				return err
			}
		}
		route := caddyadmin.Route{App: app, Host: rt.Host, Upstream: rt.Upstream,
			Restricted: rt.Restricted, Allow: rt.Allow}
		if rt.Restricted {
			route.Refuse = refuse
		}
		if err := r.Proxy.PutRoute(ctx, route); err != nil {
			return err
		}
	}
	if !prune {
		return nil
	}
	have, err := r.Proxy.Routes(ctx)
	if err != nil {
		return err
	}
	for _, h := range have {
		if h.App == app && !want[h.Host] {
			if err := r.Proxy.RemoveRoute(ctx, app, h.Host); err != nil {
				return err
			}
		}
	}
	return nil
}
