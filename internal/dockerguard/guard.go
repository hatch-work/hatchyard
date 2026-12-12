package dockerguard

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Kind is which of Hatchyard's container shapes a spec must fit.
type Kind int

const (
	// KindApp is an app, a dependency or a shared database instance: a
	// container built from a recipe. The strictest profile.
	KindApp Kind = iota + 1
	// KindPrepare is the one-shot volume-prepare container (section 3.7):
	// Hatchyard's own image, no network, root with only CAP_CHOWN and
	// CAP_FOWNER, the app's volumes mounted.
	KindPrepare
	// KindCaddy is the proxy, the only container that publishes ports:
	// 80 and 443 on the box, or 127.0.0.1:8080 in local mode.
	KindCaddy
	// KindNetguard is the one-shot netguard container (section 4.5):
	// Hatchyard's own image on the host's network, root with NET_ADMIN only,
	// a read-only root and no volumes. The only container on the host's
	// network.
	KindNetguard
	// KindBackup is the one-shot backup helper: Hatchyard's own image, no
	// network, a read-only root, the app's volumes mounted read-only and only
	// the backup's own volume (Profile.Writable) read-write. It may add
	// DAC_READ_SEARCH alone, to read files of any owner.
	KindBackup
)

func (k Kind) String() string {
	switch k {
	case KindApp:
		return "app"
	case KindPrepare:
		return "volume-prepare"
	case KindCaddy:
		return "caddy"
	case KindNetguard:
		return "netguard"
	case KindBackup:
		return "backup"
	}
	return "unknown"
}

// MarshalText writes the kind by name.
func (k Kind) MarshalText() ([]byte, error) { return []byte(k.String()), nil }

// Profile is what one container may be. The renderer fills it from the
// verified recipe and the plan, never from the spec it checks.
type Profile struct {
	Kind Kind
	// App is the value the spec's LabelApp must carry.
	App string
	// Network is the one network the container may join: the app's own
	// network, or hy-front for Caddy. KindPrepare joins none.
	Network string
	// Volumes are the named volumes the container may mount read-write,
	// each one Hatchyard made for this app. The client checks their
	// labels on the daemon too.
	Volumes []string
	// Images are the image references the container may run, each pinned
	// by digest: the digest in the verified recipe, or Hatchyard's own.
	Images []string
	// User is the "uid:gid" the container must run as: the recipe's
	// run.user, or "0:0" for KindPrepare.
	User string
	// BindService lets an app add NET_BIND_SERVICE: only a root program
	// on a port below 1024 (the Kubernetes rule).
	BindService bool
	// Writable are the volumes of Volumes that KindBackup may mount
	// read-write: the backup's own. Every other one is read-only.
	Writable []string `json:",omitempty"`
}

// Refusal is a spec the guard refused, with every reason in plain words.
type Refusal struct {
	Container string
	Problems  []string
}

func (r *Refusal) Error() string {
	return fmt.Sprintf("Hatchyard refused to create the container %s: %s", r.Container, strings.Join(r.Problems, "; "))
}

var (
	// pinnedRe is an image reference pinned by digest.
	pinnedRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:-]*@sha256:[0-9a-f]{64}$`)
	// nameRe is a container name Hatchyard makes.
	nameRe = regexp.MustCompile(`^hy-[a-z0-9][a-z0-9.-]{0,126}$`)
	userRe = regexp.MustCompile(`^[0-9]{1,10}:[0-9]{1,10}$`)
	// NetguardArgRe is every word the netguard container may be given:
	// its subcommands, flags and ranges.
	NetguardArgRe = regexp.MustCompile(`^(apply|check|remove|routes|--range|--subnet|[0-9a-f.:]{2,39}/[0-9]{1,3})$`)
)

// NetguardEntrypoint is the netguard container's only program.
var NetguardEntrypoint = []string{"hatchyard", "netguard"}

// Pinned reports whether ref names an image by digest. It also refuses
// path tricks (".." or an empty path part), since the client puts a
// reference into a URL path.
func Pinned(ref string) bool {
	return len(ref) <= 512 && pinnedRe.MatchString(ref) &&
		!strings.Contains(ref, "..") && !strings.Contains(ref, "//") && !strings.Contains(ref, "/.")
}

// Check refuses spec unless it fits p. It returns nil or a *Refusal.
func Check(spec ContainerSpec, p Profile) error {
	c := &checker{p: p}
	c.top(spec)
	h := spec.HostConfig
	for _, rule := range hostRules {
		rule.check(c, h)
	}
	c.networking(spec.NetworkingConfig)
	if len(c.problems) == 0 {
		return nil
	}
	name := spec.Name
	if name == "" {
		name = "(no name)"
	}
	return &Refusal{Container: name, Problems: c.problems}
}

type checker struct {
	p        Profile
	problems []string
}

func (c *checker) add(format string, args ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, args...))
}

// top checks the fields outside HostConfig.
func (c *checker) top(s ContainerSpec) {
	p := c.p
	switch p.Kind {
	case KindApp, KindPrepare, KindCaddy, KindNetguard, KindBackup:
	default:
		c.add("it has no known profile")
		return
	}
	if p.Kind != KindCaddy && !nameRe.MatchString(s.Name) {
		c.add("its name %q is not one Hatchyard makes (hy- and lower-case letters, digits, dots and dashes)", s.Name)
	}
	if s.Labels[LabelManaged] != ManagedValue {
		c.add("it does not carry the label %s=%s", LabelManaged, ManagedValue)
	}
	if p.App == "" || s.Labels[LabelApp] != p.App {
		c.add("its label %s is %q, not the app it is made for", LabelApp, s.Labels[LabelApp])
	}
	role := s.Labels[LabelRole]
	switch p.Kind {
	case KindApp:
		if role != RoleApp && role != RoleDependency && role != RoleShared {
			c.add("its role label %q is not an app's", role)
		}
	case KindPrepare:
		if role != RolePrepare {
			c.add("its role label %q is not volume-prepare's", role)
		}
	case KindCaddy:
		if role != RoleCaddy {
			c.add("its role label %q is not the proxy's", role)
		}
	case KindNetguard:
		if role != RoleNetguard || p.App != AppHatchyard {
			c.add("its labels are not the netguard container's (%s=%s, %s=%s)", LabelApp, AppHatchyard, LabelRole, RoleNetguard)
		}
	case KindBackup:
		if role != RoleBackup {
			c.add("its role label %q is not the backup helper's", role)
		}
	}

	if !Pinned(s.Image) {
		c.add("its image %q is not pinned by digest", s.Image)
	} else if !slices.Contains(p.Images, s.Image) {
		c.add("its image %q is not the one its recipe was verified with", s.Image)
	}

	switch {
	case p.User == "":
		c.add("its profile names no user to run as")
	case !userRe.MatchString(p.User):
		c.add("its profile's user %q is not uid:gid", p.User)
	case s.User != p.User:
		if s.User == "" {
			c.add("it runs as the image's default user (often root), not %s", p.User)
		} else {
			c.add("it runs as %q, not %s", s.User, p.User)
		}
	}
	if (p.Kind == KindPrepare || p.Kind == KindNetguard) && p.User != "0:0" {
		c.add("%s runs as 0:0 only", p.Kind)
	}
	if p.Kind == KindNetguard {
		if !slices.Equal(s.Entrypoint, NetguardEntrypoint) {
			c.add("it runs %q, not hatchyard netguard", s.Entrypoint)
		}
		if len(s.Cmd) == 0 {
			c.add("it gives netguard no subcommand")
		}
		for _, a := range s.Cmd {
			if !NetguardArgRe.MatchString(a) {
				c.add("it gives netguard %q, which is not one of its subcommands, flags or ranges", a)
			}
		}
	}
	if len(s.Volumes) > 0 {
		c.add("it asks for anonymous volumes; every volume is a named one Hatchyard made")
	}
	if hc := s.Healthcheck; hc != nil && len(hc.Test) > 0 && hc.Test[0] != "CMD" && hc.Test[0] != "NONE" {
		c.add("its health check runs %q; only CMD (no shell string) is allowed", hc.Test[0])
	}
}

func (c *checker) networking(n *NetworkingConfig) {
	if n == nil {
		return
	}
	for name := range n.EndpointsConfig {
		if c.p.oneShot() || name != c.p.Network {
			c.add("it joins the network %q, which is not its own", name)
		}
	}
}

// oneShot reports a container that runs once to its end: volume-prepare,
// netguard and the backup helper.
func (p Profile) oneShot() bool {
	return p.Kind == KindPrepare || p.Kind == KindNetguard || p.Kind == KindBackup
}

// hostRule is the rule for one HostConfig field. hostRules holds one per
// field; a test fails when HostConfig gains a field without one.
type hostRule struct {
	field string
	check func(c *checker, h HostConfig)
}

func refuseIf(field string, bad func(HostConfig) bool, why string) hostRule {
	return hostRule{field, func(c *checker, h HostConfig) {
		if bad(h) {
			c.add("%s", why)
		}
	}}
}

func allow(field string) hostRule { return hostRule{field, func(*checker, HostConfig) {}} }

var hostRules = []hostRule{
	refuseIf("Binds", func(h HostConfig) bool { return len(h.Binds) > 0 },
		"it asks for bind mounts; containers never mount paths of the host"),
	{"NetworkMode", func(c *checker, h HostConfig) {
		want := c.p.Network
		switch c.p.Kind {
		case KindPrepare, KindBackup:
			want = "none"
		case KindNetguard:
			if h.NetworkMode != "host" {
				c.add("netguard runs on the host's network, not %q", h.NetworkMode)
			}
			return
		}
		switch {
		case h.NetworkMode == "host":
			c.add("it asks for the host's network")
		case strings.HasPrefix(h.NetworkMode, "container:"):
			c.add("it asks to share another container's network")
		case want == "":
			c.add("its profile names no network")
		case h.NetworkMode != want:
			c.add("it joins the network %q, not its own (%s)", h.NetworkMode, want)
		}
	}},
	{"PortBindings", func(c *checker, h HostConfig) {
		if len(h.PortBindings) == 0 {
			return
		}
		if c.p.Kind != KindCaddy {
			c.add("it publishes ports on the host; only the proxy does")
			return
		}
		for port, bs := range h.PortBindings {
			for _, b := range bs {
				if !caddyBindingOK(port, b) {
					c.add("the proxy may publish only 80 and 443, or 127.0.0.1:8080 in local mode, not %s on %s:%s", port, b.HostIP, b.HostPort)
				}
			}
		}
	}},
	refuseIf("PublishAllPorts", func(h HostConfig) bool { return h.PublishAllPorts },
		"it asks to publish every port on the host"),
	{"RestartPolicy", func(c *checker, h HostConfig) {
		if h.RestartPolicy == nil {
			return
		}
		switch h.RestartPolicy.Name {
		case "", "no":
		case "unless-stopped":
			switch {
			case c.p.oneShot():
				c.add("%s runs once and is never restarted", c.p.Kind)
			case c.p.Kind == KindApp:
				// Docker would start it at boot, before the runner puts its
				// egress rules back.
				c.add("its restart policy is unless-stopped; an app container is started only by the runner, once the egress rules are in place")
			}
		default:
			c.add("its restart policy %q is not one Hatchyard uses", h.RestartPolicy.Name)
		}
	}},
	allow("AutoRemove"),
	refuseIf("VolumeDriver", func(h HostConfig) bool { return h.VolumeDriver != "" && h.VolumeDriver != "local" },
		"it asks for a volume driver other than local"),
	refuseIf("VolumesFrom", func(h HostConfig) bool { return len(h.VolumesFrom) > 0 },
		"it asks for another container's volumes"),
	{"Mounts", func(c *checker, h HostConfig) { c.mounts(h.Mounts) }},
	{"CapAdd", func(c *checker, h HostConfig) {
		var allowed []string
		switch c.p.Kind {
		case KindApp:
			if c.p.BindService {
				allowed = []string{"NET_BIND_SERVICE"}
			}
		case KindPrepare:
			allowed = []string{"CHOWN", "FOWNER"}
		case KindCaddy:
			allowed = []string{"NET_BIND_SERVICE"}
		case KindNetguard:
			allowed = []string{"NET_ADMIN"}
		case KindBackup:
			allowed = []string{"DAC_READ_SEARCH"}
		}
		for _, cp := range h.CapAdd {
			if !slices.Contains(allowed, capName(cp)) {
				c.add("it adds the capability %s, which this container may not have", cp)
			}
		}
	}},
	{"CapDrop", func(c *checker, h HostConfig) {
		if !slices.ContainsFunc(h.CapDrop, func(s string) bool { return capName(s) == "ALL" }) {
			c.add("it does not drop every capability (cap-drop ALL)")
		}
	}},
	refuseIf("CgroupnsMode", func(h HostConfig) bool { return h.CgroupnsMode != "" && h.CgroupnsMode != "private" },
		"it asks for the host's cgroup namespace"),
	refuseIf("DNS", func(h HostConfig) bool { return len(h.DNS) > 0 },
		"it sets its own DNS servers"),
	refuseIf("ExtraHosts", func(h HostConfig) bool { return len(h.ExtraHosts) > 0 },
		"it adds names to its hosts file"),
	refuseIf("GroupAdd", func(h HostConfig) bool { return len(h.GroupAdd) > 0 },
		"it adds groups to its user"),
	refuseIf("IpcMode", func(h HostConfig) bool {
		return h.IpcMode != "" && h.IpcMode != "private" && h.IpcMode != "none"
	}, "it asks to share IPC with the host or another container"),
	refuseIf("Links", func(h HostConfig) bool { return len(h.Links) > 0 },
		"it asks for legacy container links"),
	refuseIf("PidMode", func(h HostConfig) bool { return h.PidMode != "" },
		"it asks to share processes with the host or another container"),
	refuseIf("Privileged", func(h HostConfig) bool { return h.Privileged },
		"it asks to run privileged; Hatchyard never runs privileged containers"),
	{"ReadonlyRootfs", func(c *checker, h HostConfig) {
		if c.p.oneShot() && !h.ReadonlyRootfs {
			c.add("%s runs with a read-only root", c.p.Kind)
		}
	}},
	{"SecurityOpt", func(c *checker, h HostConfig) {
		nnp := false
		for _, o := range h.SecurityOpt {
			if o == "no-new-privileges:true" || o == "no-new-privileges" {
				nnp = true
				continue
			}
			c.add("it sets the security option %q; only no-new-privileges is allowed", o)
		}
		if !nnp {
			c.add("it does not set no-new-privileges")
		}
	}},
	{"Tmpfs", func(c *checker, h HostConfig) {
		for p, opts := range h.Tmpfs {
			if !path.IsAbs(p) || path.Clean(p) != p {
				c.add("its tmpfs path %q is not a clean absolute path", p)
			}
			o := strings.Split(opts, ",")
			if !slices.ContainsFunc(o, func(s string) bool { return strings.HasPrefix(s, "size=") }) {
				c.add("its tmpfs %s has no size limit", p)
			}
			if !slices.Contains(o, "nosuid") || !slices.Contains(o, "nodev") {
				c.add("its tmpfs %s is not nosuid,nodev", p)
			}
			if slices.Contains(o, "suid") || slices.Contains(o, "dev") {
				c.add("its tmpfs %s allows set-user-id files or devices", p)
			}
		}
	}},
	refuseIf("UTSMode", func(h HostConfig) bool { return h.UTSMode != "" },
		"it asks for the host's UTS namespace"),
	refuseIf("UsernsMode", func(h HostConfig) bool { return h.UsernsMode != "" },
		"it asks for the host's user namespace"),
	refuseIf("Sysctls", func(h HostConfig) bool { return len(h.Sysctls) > 0 },
		"it sets kernel parameters (sysctls)"),
	refuseIf("Runtime", func(h HostConfig) bool { return h.Runtime != "" },
		"it asks for another container runtime"),
	allow("Init"),
	{"LogConfig", func(c *checker, h HostConfig) {
		l := h.LogConfig
		if l == nil || l.Type != "json-file" || l.Config["max-size"] == "" || l.Config["max-file"] == "" {
			c.add("its logs are not json-file with a size cap")
		}
	}},
	refuseIf("CgroupParent", func(h HostConfig) bool { return h.CgroupParent != "" },
		"it asks for another cgroup parent"),
	{"NanoCPUs", func(c *checker, h HostConfig) {
		if h.NanoCPUs <= 0 {
			c.add("it has no CPU limit")
		}
	}},
	{"Memory", func(c *checker, h HostConfig) {
		if h.Memory <= 0 {
			c.add("it has no memory limit")
		}
	}},
	{"MemoryReservation", func(c *checker, h HostConfig) {
		if h.MemoryReservation < 0 || h.Memory > 0 && h.MemoryReservation > h.Memory {
			c.add("its memory reservation is above its limit")
		}
	}},
	{"MemorySwap", func(c *checker, h HostConfig) {
		if h.Memory > 0 && h.MemorySwap != h.Memory {
			c.add("it may use swap (memory-swap must equal its memory limit)")
		}
	}},
	{"PidsLimit", func(c *checker, h HostConfig) {
		if h.PidsLimit == nil || *h.PidsLimit <= 0 {
			c.add("it has no limit on processes")
		}
	}},
	refuseIf("OomKillDisable", func(h HostConfig) bool { return h.OomKillDisable != nil && *h.OomKillDisable },
		"it asks not to be stopped when out of memory"),
	refuseIf("Devices", func(h HostConfig) bool { return len(h.Devices) > 0 },
		"it asks for devices of the host"),
	refuseIf("DeviceRequests", func(h HostConfig) bool { return len(h.DeviceRequests) > 0 },
		"it asks for devices of the host (such as GPUs)"),
	refuseIf("DeviceCgroupRules", func(h HostConfig) bool { return len(h.DeviceCgroupRules) > 0 },
		"it asks for device access rules"),
}

func (c *checker) mounts(ms []Mount) {
	for _, m := range ms {
		if !path.IsAbs(m.Target) || path.Clean(m.Target) != m.Target {
			c.add("its mount target %q is not a clean absolute path", m.Target)
		}
		switch m.Type {
		case "volume":
			if o := m.VolumeOptions; o != nil && o.DriverConfig != nil &&
				(o.DriverConfig.Name != "" && o.DriverConfig.Name != "local" || len(o.DriverConfig.Options) > 0) {
				c.add("its volume %s asks for a volume driver or driver options", m.Source)
			}
			switch {
			case m.Source == ProbeVolume:
				if c.p.Kind != KindApp || m.Target != ProbeTarget || !m.ReadOnly {
					c.add("the probe volume may be mounted only read-only at %s in an app", ProbeTarget)
				}
			case m.Source == "":
				c.add("it mounts an anonymous volume at %s", m.Target)
			case !slices.Contains(c.p.Volumes, m.Source):
				c.add("it mounts the volume %s, which is not one of its own", m.Source)
			case c.p.Kind == KindBackup && !m.ReadOnly && !slices.Contains(c.p.Writable, m.Source):
				c.add("the backup helper mounts %s read-write; only the backup's own volume is", m.Source)
			}
		case "tmpfs":
			if m.TmpfsOptions == nil || m.TmpfsOptions.SizeBytes <= 0 {
				c.add("its tmpfs at %s has no size limit", m.Target)
			}
		case "bind":
			c.add("it mounts %s from the host; containers never mount paths of the host", m.Source)
		default:
			c.add("it asks for a %q mount", m.Type)
		}
	}
}

// caddyBindingOK reports whether the proxy may publish container port
// port (such as "443/tcp") as b.
func caddyBindingOK(port string, b PortBinding) bool {
	switch port {
	case "80/tcp", "443/tcp", "443/udp":
		want := strings.TrimSuffix(strings.TrimSuffix(port, "/tcp"), "/udp")
		return b.HostPort == want
	case "8080/tcp":
		return b.HostIP == "127.0.0.1" && b.HostPort == "8080"
	}
	return false
}

// capName is a capability's name without CAP_, in capitals.
func capName(s string) string {
	return strings.TrimPrefix(strings.ToUpper(s), "CAP_")
}
