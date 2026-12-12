package dockerruntime

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/caddyadmin"
	"github.com/hatch-work/hatchyard/internal/dockerapi"
	"github.com/hatch-work/hatchyard/internal/dockerguard"
	"github.com/hatch-work/hatchyard/internal/dockerrender"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
	"github.com/hatch-work/hatchyard/internal/subnets"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

// fakeDocker is a Docker daemon in memory behind the Docker interface. It
// runs dockerguard.Check on every create, as the real client does, and
// keeps names, renames, networks and run states the way the daemon does.
type fakeDocker struct {
	mu         sync.Mutex
	images     map[string]dockerapi.Image // held, by reference
	registry   map[string]dockerapi.Image // pullable, by reference
	pulls      []string
	networks   map[string]*dockerapi.Network
	subnets    map[string]string
	volumes    map[string]dockerapi.Volume
	containers map[string]*fakeCtr // by name
	ids        int
	// unhealthy images fail their health check.
	unhealthy    map[string]bool
	prepareExit  int
	netguardExit int
	execs        [][]string
	execIn       []string
	created      []dockerguard.ContainerSpec
	ops          []string
}

type fakeCtr struct {
	id, name string
	spec     dockerguard.ContainerSpec
	state    string
	exit     int
	networks map[string][]string
}

func newFakeDocker() *fakeDocker {
	return &fakeDocker{
		images: map[string]dockerapi.Image{}, registry: map[string]dockerapi.Image{},
		networks: map[string]*dockerapi.Network{}, subnets: map[string]string{},
		volumes: map[string]dockerapi.Volume{}, containers: map[string]*fakeCtr{},
		unhealthy: map[string]bool{},
	}
}

func notFound(what string) error {
	return &dockerapi.APIError{Op: "fake", Status: http.StatusNotFound, Message: "No such " + what}
}

func (f *fakeDocker) op(format string, args ...any) {
	f.ops = append(f.ops, fmt.Sprintf(format, args...))
}

func (f *fakeDocker) find(idOrName string) *fakeCtr {
	if c, ok := f.containers[idOrName]; ok {
		return c
	}
	for _, c := range f.containers {
		if c.id == idOrName {
			return c
		}
	}
	return nil
}

func (f *fakeDocker) PullImage(_ context.Context, ref string, _ func(dockerapi.PullProgress)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls = append(f.pulls, ref)
	img, ok := f.registry[ref]
	if !ok {
		img = dockerapi.Image{ID: "sha256:" + ref[strings.LastIndex(ref, ":")+1:]}
	}
	f.images[ref] = img
	return nil
}

func (f *fakeDocker) InspectImage(_ context.Context, ref string) (dockerapi.Image, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	img, ok := f.images[ref]
	if !ok {
		return img, notFound("image")
	}
	return img, nil
}

func (f *fakeDocker) CreateNetwork(_ context.Context, s dockerapi.NetworkSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.networks[s.Name]; ok {
		return "", fmt.Errorf("network %s exists", s.Name)
	}
	f.op("create network %s %s internal=%v", s.Name, s.Subnet, s.Internal)
	n := &dockerapi.Network{ID: s.Name, Name: s.Name, Internal: s.Internal, Labels: s.Labels, Containers: map[string]struct {
		Name string `json:"Name"`
	}{}}
	f.networks[s.Name] = n
	f.subnets[s.Name] = s.Subnet
	return s.Name, nil
}

func (f *fakeDocker) InspectNetwork(_ context.Context, id string) (dockerapi.Network, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.networks[id]
	if !ok {
		return dockerapi.Network{}, notFound("network")
	}
	return *n, nil
}

func (f *fakeDocker) ConnectNetwork(_ context.Context, network, container string, aliases []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.networks[network]
	c := f.find(container)
	if !ok || c == nil {
		return notFound("network or container")
	}
	if _, on := c.networks[network]; on {
		return fmt.Errorf("endpoint with name %s already exists in network %s", c.name, network)
	}
	f.op("connect %s to %s %v", c.name, network, aliases)
	c.networks[network] = aliases
	n.Containers[c.id] = struct {
		Name string `json:"Name"`
	}{c.name}
	return nil
}

func (f *fakeDocker) DisconnectNetwork(_ context.Context, network, container string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.networks[network]
	c := f.find(container)
	if !ok || c == nil {
		return notFound("network or container")
	}
	f.op("disconnect %s from %s", c.name, network)
	delete(c.networks, network)
	delete(n.Containers, c.id)
	return nil
}

func (f *fakeDocker) RemoveNetwork(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.networks[id]
	if !ok {
		return notFound("network")
	}
	if len(n.Containers) > 0 {
		return fmt.Errorf("network %s has active endpoints", id)
	}
	f.op("remove network %s", id)
	delete(f.networks, id)
	return nil
}

func (f *fakeDocker) CreateVolume(_ context.Context, s dockerapi.VolumeSpec) (dockerapi.Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.volumes[s.Name]; ok {
		return v, nil
	}
	f.op("create volume %s", s.Name)
	v := dockerapi.Volume{Name: s.Name, Driver: "local", Labels: s.Labels}
	f.volumes[s.Name] = v
	return v, nil
}

func matches(have, want map[string]string) bool {
	if have[dockerguard.LabelManaged] != dockerguard.ManagedValue {
		return false
	}
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func (f *fakeDocker) ListVolumes(_ context.Context, labels map[string]string) ([]dockerapi.Volume, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []dockerapi.Volume
	for _, v := range f.volumes {
		if matches(v.Labels, labels) {
			out = append(out, v)
		}
	}
	return out, nil
}

func (f *fakeDocker) RemoveVolume(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.volumes[name]; !ok {
		return notFound("volume")
	}
	for _, c := range f.containers {
		for _, m := range c.spec.HostConfig.Mounts {
			if m.Source == name {
				return fmt.Errorf("volume %s is in use by %s", name, c.name)
			}
		}
	}
	f.op("remove volume %s", name)
	delete(f.volumes, name)
	return nil
}

func (f *fakeDocker) CreateContainer(_ context.Context, spec dockerguard.ContainerSpec, p dockerguard.Profile) (string, error) {
	if err := dockerguard.Check(spec, p); err != nil {
		return "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.find(spec.Name) != nil {
		return "", fmt.Errorf("the container name %s is already in use", spec.Name)
	}
	for _, m := range spec.HostConfig.Mounts {
		if _, ok := f.volumes[m.Source]; m.Type == "volume" && !ok {
			return "", fmt.Errorf("volume %s is not there", m.Source)
		}
	}
	f.ids++
	c := &fakeCtr{id: fmt.Sprintf("%064x", f.ids), name: spec.Name, spec: spec, state: "created", networks: map[string][]string{}}
	if nm := spec.HostConfig.NetworkMode; nm != "none" && nm != "host" {
		n, ok := f.networks[nm]
		if !ok {
			return "", fmt.Errorf("network %s is not there", nm)
		}
		var aliases []string
		if spec.NetworkingConfig != nil && spec.NetworkingConfig.EndpointsConfig[nm] != nil {
			aliases = spec.NetworkingConfig.EndpointsConfig[nm].Aliases
		}
		c.networks[nm] = aliases
		n.Containers[c.id] = struct {
			Name string `json:"Name"`
		}{c.name}
	}
	f.containers[spec.Name] = c
	f.created = append(f.created, spec)
	f.op("create %s", spec.Name)
	return c.id, nil
}

func (f *fakeDocker) inspect(c *fakeCtr) dockerapi.Container {
	var ct dockerapi.Container
	ct.ID, ct.Name, ct.Image = c.id, "/"+c.name, c.spec.Image
	ct.Config.Image, ct.Config.User, ct.Config.Labels = c.spec.Image, c.spec.User, maps.Clone(c.spec.Labels)
	ct.State.Status, ct.State.Running, ct.State.ExitCode = c.state, c.state == "running", c.exit
	if c.spec.Healthcheck != nil && c.state == "running" {
		h := "healthy"
		if f.unhealthy[c.spec.Image] {
			h = "unhealthy"
		}
		ct.State.Health = &dockerapi.Health{Status: h}
	}
	ct.NetworkSettings.Networks = map[string]struct {
		Aliases []string `json:"Aliases"`
	}{}
	for n, a := range c.networks {
		ct.NetworkSettings.Networks[n] = struct {
			Aliases []string `json:"Aliases"`
		}{a}
	}
	return ct
}

func (f *fakeDocker) InspectContainer(_ context.Context, id string) (dockerapi.Container, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(id)
	if c == nil {
		return dockerapi.Container{}, notFound("container")
	}
	return f.inspect(c), nil
}

func (f *fakeDocker) StartContainer(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(id)
	if c == nil {
		return notFound("container")
	}
	f.op("start %s", c.name)
	if c.spec.Labels[dockerguard.LabelRole] == dockerguard.RoleNetguard {
		c.state, c.exit = "exited", f.netguardExit
		return nil
	}
	if c.spec.Labels[dockerguard.LabelRole] == dockerguard.RolePrepare {
		c.state, c.exit = "exited", f.prepareExit
		return nil
	}
	c.state = "running"
	return nil
}

func (f *fakeDocker) StopContainer(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(id)
	if c == nil {
		return notFound("container")
	}
	f.op("stop %s", c.name)
	c.state = "exited"
	return nil
}

func (f *fakeDocker) RestartContainer(_ context.Context, id string, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(id)
	if c == nil {
		return notFound("container")
	}
	f.op("restart %s", c.name)
	c.state = "running"
	return nil
}

func (f *fakeDocker) RenameContainer(_ context.Context, id, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(id)
	if c == nil {
		return notFound("container")
	}
	if f.containers[name] != nil {
		return fmt.Errorf("the name %s is in use", name)
	}
	f.op("rename %s %s", c.name, name)
	delete(f.containers, c.name)
	c.name = name
	f.containers[name] = c
	return nil
}

func (f *fakeDocker) RemoveContainer(_ context.Context, id string, _ bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(id)
	if c == nil {
		return notFound("container")
	}
	f.op("remove %s", c.name)
	for n := range c.networks {
		delete(f.networks[n].Containers, c.id)
	}
	delete(f.containers, c.name)
	return nil
}

func (f *fakeDocker) ListContainers(_ context.Context, labels map[string]string) ([]dockerapi.ContainerSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []dockerapi.ContainerSummary
	for _, c := range f.containers {
		if matches(c.spec.Labels, labels) {
			out = append(out, dockerapi.ContainerSummary{ID: c.id, Names: []string{"/" + c.name}, State: c.state, Labels: c.spec.Labels})
		}
	}
	return out, nil
}

func (f *fakeDocker) LogTail(_ context.Context, id string, _ int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(id)
	if c == nil {
		return "", notFound("container")
	}
	if c.spec.Labels[dockerguard.LabelRole] == dockerguard.RoleNetguard {
		out := "ran netguard " + strings.Join(c.spec.Cmd, " ")
		// Hold a moment, as a real run does, so overlapping runs show.
		f.mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		f.mu.Lock()
		return out, nil
	}
	// A log line that prints the app's environment, secrets and all.
	return "starting with " + strings.Join(c.spec.Env, " ") + "\nlistening", nil
}

func (f *fakeDocker) WaitHealthy(_ context.Context, id string, _, _ time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.find(id)
	if c == nil {
		return notFound("container")
	}
	if c.state != "running" {
		return fmt.Errorf("container %s stopped: %w", c.name, dockerapi.ErrUnhealthy)
	}
	if f.unhealthy[c.spec.Image] {
		return fmt.Errorf("container %s failed its health check: %w", c.name, dockerapi.ErrUnhealthy)
	}
	return nil
}

func (f *fakeDocker) ExecAllowed(_ context.Context, container string, argv []string, stdin io.Reader, stdout io.Writer) (int, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.find(container) == nil {
		return -1, "", notFound("container")
	}
	f.execs = append(f.execs, append([]string{container}, argv...))
	in := ""
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		in = string(b)
	}
	f.execIn = append(f.execIn, in)
	if strings.Contains(in, "FAIL") {
		return 3, "ERROR: near " + in, nil
	}
	if len(argv) > 1 && argv[1] == "call" {
		// hy-probe call: the request back as the body, with 201.
		b, _ := json.Marshal(map[string]any{"status": 201, "body": []byte(in)})
		_, _ = stdout.Write(b)
		return 0, "", nil
	}
	_, _ = io.WriteString(stdout, "200 OK\nhello")
	return 0, "", nil
}

// names lists the containers by name.
func (f *fakeDocker) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.containers))
}

// fakeProxy is Caddy's routes in memory.
type fakeProxy struct {
	mu     sync.Mutex
	routes []caddyadmin.Route
	fail   bool
}

func (p *fakeProxy) PutRoute(_ context.Context, r caddyadmin.Route) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail {
		return fmt.Errorf("caddy: no")
	}
	if err := r.Check(); err != nil {
		return err
	}
	p.routes = slices.DeleteFunc(p.routes, func(h caddyadmin.Route) bool { return h.Host == r.Host })
	p.routes = append(p.routes, r)
	return nil
}

func (p *fakeProxy) RemoveRoute(_ context.Context, app, host string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.routes = slices.DeleteFunc(p.routes, func(h caddyadmin.Route) bool { return h.App == app && h.Host == host })
	return nil
}

func (p *fakeProxy) RemoveApp(_ context.Context, app string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.routes = slices.DeleteFunc(p.routes, func(h caddyadmin.Route) bool { return h.App == app })
	return nil
}

func (p *fakeProxy) Routes(context.Context) ([]caddyadmin.Route, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.routes), nil
}

// planner resolves an app the way the engine does: requirements the
// gateway records as shared get a database on the shared instance, the
// rest are installed for the app, dependencies first. The same as
// dockerrender's test planner, with the app id and domain as inputs.
type planner struct {
	t      testing.TB
	all    map[string]*recipes.Recipe
	appID  string
	domain string
	nodes  []*recipes.Resolved
	shared []string
	dbs    map[string]shareddb.Database // by instance
}

func shipped(t testing.TB) map[string]*recipes.Recipe {
	t.Helper()
	all, err := recipes.LoadShipped(recipesfs.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func (pl *planner) resolve(rec *recipes.Recipe, name, ns, size string, depth int) *recipes.Resolved {
	t := pl.t
	deps := map[string]map[string]recipes.Export{}
	for _, q := range rec.Requires {
		if depth == 0 {
			if ch := shareddb.Decide(q, pl.all); ch.Shared {
				in, _ := shareddb.ByName(ch.Instance)
				db, err := shareddb.DatabaseName(pl.appID, q.As)
				if err != nil {
					t.Fatal(err)
				}
				d := shareddb.Database{Name: db, Password: "Pw" + strings.Repeat("x", shareddb.PasswordLength-4) + pl.appID[:2]}
				exports, err := in.Exports(pl.all[in.Recipe], d, pl.domain)
				if err != nil {
					t.Fatal(err)
				}
				deps[q.As] = exports
				if pl.dbs == nil {
					pl.dbs = map[string]shareddb.Database{}
				}
				pl.dbs[in.Name] = d
				if !slices.Contains(pl.shared, in.Name) {
					pl.shared = append(pl.shared, in.Name)
				}
				continue
			}
		}
		dep := pl.all[q.Recipe]
		depSize := q.Size
		if depSize == "" || depSize == "inherit" {
			depSize = size
		}
		if _, ok := dep.Sizes[depSize]; !ok {
			depSize = "small"
		}
		deps[q.As] = pl.resolve(dep, recipes.DependencyApp(name, q.As), ns, depSize, depth+1).Exports
	}
	secrets, err := recipes.NewSecrets(rec, nil)
	if err != nil {
		t.Fatal(err)
	}
	in := recipes.Inputs{
		App: name, InstallID: "install-" + pl.appID[:8], Namespace: ns, Domain: pl.domain, Size: size,
		Secrets: secrets, Creds: map[string]map[string]string{}, Deps: deps,
	}
	for as, fields := range rec.CredentialFields() {
		if as == recipes.SettingsNeed {
			if depth == 0 {
				in.Settings = map[string]string{}
				for _, f := range fields {
					in.Settings[f] = "Setting" + strings.Repeat("s", 20) + f
				}
			}
			continue
		}
		vals := map[string]string{}
		for _, f := range fields {
			vals[f] = "placeholder-" + f
		}
		in.Creds[as] = vals
	}
	res, err := recipes.Resolve(rec, in)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	pl.nodes = append(pl.nodes, res)
	return res
}

// planFor plans recipe as app appID named name, published.
func planFor(t testing.TB, all map[string]*recipes.Recipe, recipe, name, appID, domain string) (dockerrender.Plan, *planner) {
	t.Helper()
	pl := &planner{t: t, all: all, appID: appID, domain: domain}
	pl.resolve(all[recipe], name, name, "small", 0)
	return dockerrender.Plan{AppID: appID, Nodes: pl.nodes, Shared: pl.shared, Publish: true}, pl
}

// newRuntime is a runtime on fakes, with Caddy's container there.
func newRuntime(t testing.TB) (*Runtime, *fakeDocker, *fakeProxy, *subnets.Allocator) {
	t.Helper()
	d := newFakeDocker()
	d.networks["hy-front"] = &dockerapi.Network{ID: "hy-front", Name: "hy-front", Containers: map[string]struct {
		Name string `json:"Name"`
	}{}}
	caddy := &fakeCtr{id: strings.Repeat("c", 64), name: DefaultProxyContainer, state: "running", networks: map[string][]string{"hy-front": nil}}
	caddy.spec.Labels = map[string]string{dockerguard.LabelManaged: "1", dockerguard.LabelApp: dockerguard.AppHatchyard, dockerguard.LabelRole: dockerguard.RoleCaddy}
	d.containers[caddy.name] = caddy
	p := &fakeProxy{}
	sa := &subnets.Allocator{Store: &subnets.MemoryStore{}}
	r := &Runtime{Docker: d, Proxy: p, Subnets: sa, OwnImage: ownImage, Logf: t.Logf}
	return r, d, p, sa
}

const ownImage = "ghcr.io/hatch-work/hatchyard-docker@sha256:2222222222222222222222222222222222222222222222222222222222222222"
