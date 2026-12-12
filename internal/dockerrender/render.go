// Package dockerrender turns resolved recipes into what the Docker edition
// runs (section 6.2 of docs/specs/2026-12-12-docker-edition.md): one
// network per app, named volumes, a container spec per recipe node, the
// shared database instances that join the app's network, and the proxy
// routes of its public hosts.
//
// It is the Docker counterpart of internal/engine/generate and reads the
// same input, recipes.Resolved, so the catalog stays one source. It is
// pure: a plan in, a Set out, no daemon. Every container spec it makes is
// built from a zero value and comes with the dockerguard.Profile it must
// pass; Render checks each one itself, and internal/dockerapi checks it
// again just before the create call.
package dockerrender

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// Fixed values of every app container (section 4.3).
const (
	PidsLimit   = 1024
	LogMaxSize  = "10m"
	LogMaxFiles = "3"
	// RestartPolicy is "no": Docker never starts an app container by
	// itself, not even when the box boots. The runner starts them, and only
	// once its egress rules are in place (section 4.5).
	RestartPolicy = "no"
	// HealthRetries is how many failed checks in a row make a container
	// unhealthy once its start period is over, as the Kubernetes probes.
	HealthRetries = 3
)

// Plan is one app to render: the app and the recipes installed for it.
type Plan struct {
	// AppID is the gateway's id of the app: 32 hex digits. Every object
	// name and label is made from it, never from the app's name, so a
	// later app of the same name never gets an earlier one's data.
	AppID string
	// Nodes are the resolved recipes in install order: dependencies first,
	// the app itself last. The app's Resolved.App is the app's name; a
	// dependency's is recipes.DependencyApp of its consumer.
	Nodes []*recipes.Resolved
	// Shared names the shared database instances (shareddb) the app holds
	// a database on. Each joins the app's network.
	Shared []string
	// Publish gives the app's public hosts proxy routes. An app that waits
	// for its manual setup is rendered without (section 3.6).
	Publish bool
	// Restricted and Allow are who can reach the app's hosts
	// (model.App.Restricted and AllowCIDRs): only the listed ranges, and
	// nobody when the list is empty. Every route of the app carries them.
	Restricted bool
	Allow      []string
}

// Set is what one plan becomes.
type Set struct {
	Network    Network     `json:"network"`
	Volumes    []Volume    `json:"volumes"`
	Prepare    []Prepare   `json:"prepare,omitempty"`
	Containers []Container `json:"containers"`
	Shared     []SharedUse `json:"shared,omitempty"`
	Routes     []Route     `json:"routes,omitempty"`
}

// Network is the app's own network. The proxy and the app's shared
// database instances join it; no other app does.
type Network struct {
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
}

// Volume is one named volume.
type Volume struct {
	Name string `json:"name"`
	// Node is the resolved app it belongs to; Volume the recipe's name.
	Node   string `json:"node"`
	Volume string `json:"volume"`
	// Size is the recipe's size. Docker's local volumes do not enforce it
	// (section 4.6); the runner measures use against it.
	Size   string            `json:"size"`
	Labels map[string]string `json:"labels"`
}

// Prepare is a volume-prepare run (section 3.7): before a container of a
// non-root user first uses its volumes, their top folders are given to
// that user.
type Prepare struct {
	// Name is the one-shot container's name: the node's container name
	// and -prepare.
	Name    string   `json:"name"`
	Node    string   `json:"node"`
	Volumes []string `json:"volumes"`
	UID     int64    `json:"uid"`
}

// Container is one container to create, in order: each waits for the ones
// before it to be healthy.
type Container struct {
	// Name is the container's name (Spec.Name, which is not in its JSON).
	Name    string                    `json:"name"`
	Node    string                    `json:"node"`
	Spec    dockerguard.ContainerSpec `json:"spec"`
	Profile dockerguard.Profile       `json:"profile"`
	// Wait is how long the deploy waits for the container to be healthy:
	// the recipe's health.start (the engine adds the pull grace).
	WaitSeconds int `json:"waitSeconds"`
}

// SharedUse is a shared database instance that joins the app's network,
// with the name the app's recipe reaches it by.
type SharedUse struct {
	Instance  string   `json:"instance"`
	Container string   `json:"container"`
	Aliases   []string `json:"aliases"`
}

// Route is one public host of the app: the proxy sends it to Upstream
// (container:port) on the app's network.
type Route struct {
	Host     string `json:"host"`
	Upstream string `json:"upstream"`
	// Extra marks a domain of the app's own, whose certificate the proxy
	// fetches on demand once its check passed.
	Extra bool `json:"extra,omitempty"`
	// Restricted and Allow are the plan's (Plan.Restricted).
	Restricted bool     `json:"restricted,omitempty"`
	Allow      []string `json:"allow,omitempty"`
}

var appIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Names of an app's objects. Each part after the app id starts with
// something no other starts with, as in generate: "-d-" for a dependency
// (recipes.DependencyApp), "-v-" for a volume.
func networkName(appID string) string { return "hy-a-" + appID }

func containerName(appID, suffix string) string { return "hy-" + appID + suffix }

func volumeName(appID, suffix, vol string) string { return "hy-" + appID + suffix + "-v-" + vol }

// Names of a shared instance's objects.
func sharedName(instance string) string { return "hy-shared-" + instance }

// SharedApp is the LabelApp value of a shared instance's objects.
func SharedApp(instance string) string { return "shared-" + instance }

// Render renders p. Every container it returns passes dockerguard.Check
// with its profile.
func Render(p Plan) (*Set, error) {
	if !appIDRe.MatchString(p.AppID) {
		return nil, fmt.Errorf("dockerrender: %q is not an app id", p.AppID)
	}
	if len(p.Nodes) == 0 {
		return nil, fmt.Errorf("dockerrender: the plan has no app")
	}
	top := p.Nodes[len(p.Nodes)-1]
	app := top.App
	set := &Set{Network: Network{
		Name:   networkName(p.AppID),
		Labels: labels(p.AppID, dockerguard.RoleNetwork, nil),
	}}
	seen := map[string]bool{}
	for i, r := range p.Nodes {
		if r == nil || r.Recipe == nil {
			return nil, fmt.Errorf("dockerrender: node %d has no resolved recipe", i)
		}
		dep := i < len(p.Nodes)-1
		suffix := ""
		if dep {
			s, ok := strings.CutPrefix(r.App, app)
			if !ok || !strings.HasPrefix(s, "-d-") {
				return nil, fmt.Errorf("dockerrender: %s is not a dependency of %s", r.App, app)
			}
			suffix = s
		}
		if seen[r.App] {
			return nil, fmt.Errorf("dockerrender: %s is in the plan twice", r.App)
		}
		seen[r.App] = true
		role := dockerguard.RoleApp
		if dep {
			role = dockerguard.RoleDependency
		}
		n := node{
			r: r, app: p.AppID, role: role, network: set.Network.Name,
			name: containerName(p.AppID, suffix),
			volumeName: func(vol string) string {
				return volumeName(p.AppID, suffix, vol)
			},
		}
		if err := n.render(set); err != nil {
			return nil, fmt.Errorf("dockerrender: %s: %w", r.App, err)
		}
		if p.Publish {
			for _, h := range r.Hosts {
				set.Routes = append(set.Routes, Route{Host: h.Host, Upstream: n.name + ":" + strconv.Itoa(h.Number), Extra: h.Extra,
					Restricted: p.Restricted, Allow: slices.Clone(p.Allow)})
			}
		}
	}
	for _, s := range p.Shared {
		in, ok := shareddb.ByName(s)
		if !ok {
			return nil, fmt.Errorf("dockerrender: %q is not a shared database instance", s)
		}
		// The app's recipe reads the instance's address from its exports
		// (shareddb.Instance.Exports): the Kubernetes service name. On
		// Docker that name is the instance's alias on the app's network.
		set.Shared = append(set.Shared, SharedUse{Instance: in.Name, Container: sharedName(in.Name), Aliases: []string{in.Host()}})
	}
	return set, nil
}

// RenderShared renders a shared database instance: res is
// shareddb.Instance.Resolve's result. It has a home network of its own
// (internal, no way out) and joins each consumer's network later
// (Set.Shared of the consumer).
func RenderShared(in shareddb.Instance, res *recipes.Resolved) (*Set, error) {
	if res == nil || res.Recipe == nil || res.Recipe.Name != in.Recipe {
		return nil, fmt.Errorf("dockerrender: the shared %s needs its own recipe", in.Title)
	}
	app := SharedApp(in.Name)
	set := &Set{Network: Network{Name: sharedName(in.Name), Labels: labels(app, dockerguard.RoleNetwork, nil)}}
	n := node{
		r: res, app: app, role: dockerguard.RoleShared, network: set.Network.Name, name: sharedName(in.Name),
		volumeName: func(vol string) string { return sharedName(in.Name) + "-" + vol },
		aliases:    []string{in.Name, in.Host()},
	}
	if err := n.render(set); err != nil {
		return nil, fmt.Errorf("dockerrender: the shared %s: %w", in.Title, err)
	}
	return set, nil
}

// labels are an object's labels: managed, its app, its role and extra.
func labels(app, role string, extra map[string]string) map[string]string {
	m := map[string]string{
		dockerguard.LabelManaged: dockerguard.ManagedValue,
		dockerguard.LabelApp:     app,
		dockerguard.LabelRole:    role,
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// node renders one resolved recipe into a Set.
type node struct {
	r          *recipes.Resolved
	app, role  string
	network    string
	name       string
	volumeName func(vol string) string
	// aliases replace the default aliases (its app name and service name).
	aliases []string
}

func (n node) render(set *Set) error {
	r := n.r
	if len(r.Files) > 0 {
		return fmt.Errorf("it needs credential files, which the Docker edition does not mount yet")
	}
	if r.Replicas > 1 {
		return fmt.Errorf("it runs %d copies, and the Docker edition runs one", r.Replicas)
	}
	if !dockerguard.Pinned(r.Image) {
		return fmt.Errorf("its image %q is not pinned by digest", r.Image)
	}

	cpu, err := resource.ParseQuantity(r.CPU)
	if err != nil {
		return fmt.Errorf("cpu %q: %v", r.CPU, err)
	}
	mem, err := resource.ParseQuantity(r.Memory)
	if err != nil {
		return fmt.Errorf("memory %q: %v", r.Memory, err)
	}
	eph, err := resource.ParseQuantity(r.Ephemeral)
	if err != nil {
		return fmt.Errorf("ephemeral %q: %v", r.Ephemeral, err)
	}
	// The same reserve the Kubernetes renderer asks the scheduler for.
	_, reserve := generate.Requests(cpu, mem, r.Reserve)

	user := fmt.Sprintf("%d:%d", r.User, r.User)
	bindService := false
	for _, p := range r.Ports {
		if p.Port < 1024 && r.User == 0 {
			bindService = true
		}
	}
	extra := map[string]string{dockerguard.LabelNode: r.App, dockerguard.LabelRecipe: r.Recipe.Name}
	if r.RunsAsRoot {
		extra[dockerguard.LabelRunsAsRoot] = "true"
	}

	s := dockerguard.ContainerSpec{
		Name:       n.name,
		User:       user,
		Image:      r.Image,
		Entrypoint: slices.Clone(r.Command),
		Cmd:        slices.Clone(r.Args),
		Labels:     labels(n.app, n.role, extra),
	}
	for _, e := range r.Env {
		if strings.ContainsRune(e.Name, '=') || strings.ContainsRune(e.Name+e.Value, 0) {
			return fmt.Errorf("environment variable %q cannot be passed to Docker", e.Name)
		}
		s.Env = append(s.Env, e.Name+"="+e.Value)
	}
	for _, p := range r.Ports {
		if s.ExposedPorts == nil {
			s.ExposedPorts = map[string]struct{}{}
		}
		s.ExposedPorts[strconv.Itoa(p.Port)+"/tcp"] = struct{}{}
	}

	h := &s.HostConfig
	h.NetworkMode = n.network
	h.RestartPolicy = &dockerguard.RestartPolicy{Name: RestartPolicy}
	h.CapDrop = []string{"ALL"}
	if bindService {
		h.CapAdd = []string{"NET_BIND_SERVICE"}
	}
	h.SecurityOpt = []string{"no-new-privileges:true"}
	h.ReadonlyRootfs = r.ReadOnlyRoot
	h.LogConfig = &dockerguard.LogConfig{Type: "json-file", Config: map[string]string{"max-size": LogMaxSize, "max-file": LogMaxFiles}}
	h.NanoCPUs = cpu.MilliValue() * 1_000_000
	h.Memory = mem.Value()
	h.MemorySwap = mem.Value()
	h.MemoryReservation = reserve.Value()
	h.PidsLimit = new(int64)
	*h.PidsLimit = PidsLimit

	// Scratch folders: each capped at the size's scratch disk, as each
	// emptyDir is on Kubernetes. Exec is allowed, as on an emptyDir.
	for _, t := range r.Tmp {
		if h.Tmpfs == nil {
			h.Tmpfs = map[string]string{}
		}
		h.Tmpfs[t] = fmt.Sprintf("rw,exec,nosuid,nodev,size=%d,mode=1777", eph.Value())
	}

	var vols []string
	for _, v := range r.Volumes {
		name := n.volumeName(v.Name)
		vols = append(vols, name)
		set.Volumes = append(set.Volumes, Volume{
			Name: name, Node: r.App, Volume: v.Name, Size: v.Size,
			Labels: labels(n.app, dockerguard.RoleData, map[string]string{dockerguard.LabelNode: r.App, dockerguard.LabelVolume: v.Name}),
		})
		h.Mounts = append(h.Mounts, dockerguard.Mount{Type: "volume", Source: name, Target: v.Path})
	}
	if len(vols) > 0 && r.User != 0 {
		set.Prepare = append(set.Prepare, Prepare{Name: n.name + "-prepare", Node: r.App, Volumes: vols, UID: r.User})
	}

	hc, probe, err := healthcheck(r)
	if err != nil {
		return err
	}
	s.Healthcheck = hc
	if probe {
		h.Mounts = append(h.Mounts, dockerguard.Mount{Type: "volume", Source: dockerguard.ProbeVolume, Target: dockerguard.ProbeTarget, ReadOnly: true})
	}

	aliases := n.aliases
	if aliases == nil {
		// The names the recipe's exports and the bootstrap use: the app
		// name and its Kubernetes service name.
		aliases = []string{r.App, r.App + "." + r.Namespace + ".svc"}
	}
	s.NetworkingConfig = &dockerguard.NetworkingConfig{EndpointsConfig: map[string]*dockerguard.EndpointSettings{
		n.network: {Aliases: aliases},
	}}

	p := dockerguard.Profile{
		Kind: dockerguard.KindApp, App: n.app, Network: n.network, Volumes: vols,
		Images: []string{r.Image}, User: user, BindService: bindService,
	}
	if err := dockerguard.Check(s, p); err != nil {
		return err
	}
	set.Containers = append(set.Containers, Container{Name: s.Name, Node: r.App, Spec: s, Profile: p, WaitSeconds: r.StartSeconds})
	return nil
}

// healthcheck is the Docker HEALTHCHECK of the recipe's health check, and
// whether it needs the probe mounted. HTTP and TCP checks run hy-probe
// against the container's own address (section 3.8); an HTTP check names
// the app in its Host header, as the Kubernetes probe does.
func healthcheck(r *recipes.Resolved) (*dockerguard.Healthcheck, bool, error) {
	port := func(name string) (string, error) {
		for _, p := range r.Ports {
			if p.Name == name {
				return strconv.Itoa(p.Port), nil
			}
		}
		return "", fmt.Errorf("its health check names the port %q, which it does not have", name)
	}
	var test []string
	probe := false
	switch h := r.Health; {
	case h.HTTP != nil:
		p, err := port(h.HTTP.Port)
		if err != nil {
			return nil, false, err
		}
		test, probe = []string{"CMD", dockerguard.ProbeBinary, "http", p, h.HTTP.Path, r.App}, true
	case h.TCP != nil:
		p, err := port(h.TCP.Port)
		if err != nil {
			return nil, false, err
		}
		test, probe = []string{"CMD", dockerguard.ProbeBinary, "tcp", p}, true
	case len(h.Exec) > 0:
		test = append([]string{"CMD"}, h.Exec...)
	default:
		return nil, false, nil
	}
	interval := time.Duration(r.IntervalSeconds) * time.Second
	return &dockerguard.Healthcheck{
		Test:        test,
		Interval:    int64(interval),
		Timeout:     int64(min(interval, 5*time.Second)),
		StartPeriod: int64(time.Duration(r.StartSeconds) * time.Second),
		Retries:     HealthRetries,
	}, probe, nil
}

// Volume-prepare (section 3.7).
const (
	prepareMemory = 64 << 20
	prepareCPU    = 500_000_000
	preparePids   = 64
	// PrepareMount is where volume-prepare sees each volume: PrepareMount/<name>.
	PrepareMount = "/v"
)

// PrepareContainer is the one-shot volume-prepare container for pr:
// Hatchyard's own image (image, pinned by digest), root with only
// CAP_CHOWN and CAP_FOWNER, no network, a read-only root, the volumes
// mounted under PrepareMount. It runs "hatchyard volume-prepare", which
// gives each volume's top folder to the uid when its owner differs.
func PrepareContainer(appID string, pr Prepare, image string) (Container, error) {
	if !appIDRe.MatchString(appID) && !strings.HasPrefix(appID, "shared-") {
		return Container{}, fmt.Errorf("dockerrender: %q is not an app id", appID)
	}
	if pr.UID <= 0 {
		return Container{}, fmt.Errorf("dockerrender: volume-prepare is for a non-root user")
	}
	name := pr.Name
	uid := strconv.FormatInt(pr.UID, 10)
	s := dockerguard.ContainerSpec{
		Name:       name,
		User:       "0:0",
		Image:      image,
		Entrypoint: []string{"hatchyard", "volume-prepare"},
		Cmd:        []string{"--uid", uid, "--gid", uid},
		Labels:     labels(appID, dockerguard.RolePrepare, map[string]string{dockerguard.LabelNode: pr.Node}),
	}
	h := &s.HostConfig
	h.NetworkMode = "none"
	h.RestartPolicy = &dockerguard.RestartPolicy{Name: "no"}
	h.CapDrop = []string{"ALL"}
	h.CapAdd = []string{"CHOWN", "FOWNER"}
	h.SecurityOpt = []string{"no-new-privileges:true"}
	h.ReadonlyRootfs = true
	h.LogConfig = &dockerguard.LogConfig{Type: "json-file", Config: map[string]string{"max-size": LogMaxSize, "max-file": LogMaxFiles}}
	h.NanoCPUs, h.Memory, h.MemorySwap = prepareCPU, prepareMemory, prepareMemory
	h.PidsLimit = new(int64)
	*h.PidsLimit = preparePids
	for _, v := range pr.Volumes {
		target := PrepareMount + "/" + v
		h.Mounts = append(h.Mounts, dockerguard.Mount{Type: "volume", Source: v, Target: target})
		s.Cmd = append(s.Cmd, target)
	}
	p := dockerguard.Profile{Kind: dockerguard.KindPrepare, App: appID, Volumes: slices.Clone(pr.Volumes), Images: []string{image}, User: "0:0"}
	if err := dockerguard.Check(s, p); err != nil {
		return Container{}, err
	}
	return Container{Name: s.Name, Node: pr.Node, Spec: s, Profile: p}, nil
}
