// Package dockerguard is the allowlist every container spec passes just
// before Hatchyard asks Docker to create it (Ruling D4 of
// docs/specs/2026-12-12-docker-edition.md).
//
// The types in this file are the body of Docker's container create call
// (POST /containers/create), cut down to the fields Hatchyard knows. A
// field that is not here can never reach the daemon, because the client
// (internal/dockerapi) encodes these types and nothing else. Some fields
// are here only so the guard can refuse them by name (Privileged, Devices,
// the host modes): a test fails when a field is added without a rule.
//
// Check is a pure function: a spec and the profile it must fit in, and an
// error that lists, in plain words, everything the spec asks for that the
// profile does not allow.
package dockerguard

// Labels every object Hatchyard makes carries. The client lists, changes
// and removes only objects with LabelManaged set to ManagedValue; other
// containers, networks and volumes on the box are never touched.
const (
	LabelManaged = "work.hatch.managed"
	ManagedValue = "1"
	// LabelApp is the app id the object belongs to (the gateway's 32 hex
	// digits), "shared-<instance>" for a shared database instance, or
	// AppHatchyard for Hatchyard's own objects.
	LabelApp = "work.hatch.app"
	// AppHatchyard is LabelApp of Hatchyard's own objects: what docker
	// compose makes (standalone, the runner, Caddy, hy-front and their
	// volumes) and the probe volume. The client never changes or removes
	// one; it only joins Caddy to app networks.
	AppHatchyard = "hatchyard"
	// LabelNode is the resolved app name inside the app: the app itself,
	// or <app>-d-<alias> for a dependency.
	LabelNode = "work.hatch.node"
	// LabelRole is what the object is (the Role* values).
	LabelRole = "work.hatch.role"
	// LabelRecipe is the recipe a container runs.
	LabelRecipe = "work.hatch.recipe"
	// LabelVolume is a volume's name in its recipe.
	LabelVolume = "work.hatch.volume"
	// LabelRunsAsRoot is "true" on a container whose program runs as uid 0.
	LabelRunsAsRoot = "work.hatch.runs-as-root"
)

// Roles.
const (
	RoleApp        = "app"        // an app's own container
	RoleDependency = "dependency" // a recipe installed for one app
	RoleShared     = "shared"     // a shared database instance
	RolePrepare    = "prepare"    // the one-shot volume-prepare container
	RoleProbe      = "probe"      // the read-only probe volume
	RoleNetwork    = "network"    // an app network
	RoleData       = "data"       // an app's named volume
	RoleCaddy      = "caddy"      // the proxy, made by compose; never removed
	RoleNetguard   = "netguard"   // the one-shot netguard container
	RoleBackup     = "backup"     // the one-shot backup helper
)

// ProbeVolume is the read-only volume holding hy-probe, mounted into every
// app container at ProbeTarget (section 3.8).
const (
	ProbeVolume = "hatchyard-probe"
	ProbeTarget = "/.hatchyard/probe"
	// ProbeBinary is the probe's path inside an app container.
	ProbeBinary = ProbeTarget + "/hy-probe"
)

// ContainerSpec is one container create request. Name is the container's
// name, sent in the query string; the rest is the JSON body.
type ContainerSpec struct {
	Name string `json:"-"`

	Hostname     string              `json:",omitempty"`
	User         string              `json:",omitempty"`
	Env          []string            `json:",omitempty"`
	Entrypoint   []string            `json:",omitempty"`
	Cmd          []string            `json:",omitempty"`
	Image        string              `json:",omitempty"`
	WorkingDir   string              `json:",omitempty"`
	Labels       map[string]string   `json:",omitempty"`
	ExposedPorts map[string]struct{} `json:",omitempty"`
	// Volumes are anonymous volumes. Always refused: every volume is a
	// named one Hatchyard made and labelled.
	Volumes     map[string]struct{} `json:",omitempty"`
	Healthcheck *Healthcheck        `json:",omitempty"`
	StopSignal  string              `json:",omitempty"`
	StopTimeout *int                `json:",omitempty"`

	HostConfig       HostConfig        `json:"HostConfig"`
	NetworkingConfig *NetworkingConfig `json:",omitempty"`
}

// Healthcheck is Docker's HEALTHCHECK. Durations are nanoseconds.
type Healthcheck struct {
	Test        []string `json:",omitempty"`
	Interval    int64    `json:",omitempty"`
	Timeout     int64    `json:",omitempty"`
	StartPeriod int64    `json:",omitempty"`
	Retries     int      `json:",omitempty"`
}

// HostConfig is the part of the spec that says how the container may touch
// the host. Every field has a rule in Check (fieldRules).
type HostConfig struct {
	// Binds is the short "source:target" mount syntax. Always refused, so
	// every mount goes through Mounts and its typed checks.
	Binds           []string                 `json:",omitempty"`
	NetworkMode     string                   `json:",omitempty"`
	PortBindings    map[string][]PortBinding `json:",omitempty"`
	PublishAllPorts bool                     `json:",omitempty"`
	RestartPolicy   *RestartPolicy           `json:",omitempty"`
	AutoRemove      bool                     `json:",omitempty"`
	VolumeDriver    string                   `json:",omitempty"`
	VolumesFrom     []string                 `json:",omitempty"`
	Mounts          []Mount                  `json:",omitempty"`
	CapAdd          []string                 `json:",omitempty"`
	CapDrop         []string                 `json:",omitempty"`
	CgroupnsMode    string                   `json:",omitempty"`
	DNS             []string                 `json:"Dns,omitempty"`
	ExtraHosts      []string                 `json:",omitempty"`
	GroupAdd        []string                 `json:",omitempty"`
	IpcMode         string                   `json:",omitempty"`
	Links           []string                 `json:",omitempty"`
	PidMode         string                   `json:",omitempty"`
	Privileged      bool                     `json:",omitempty"`
	ReadonlyRootfs  bool                     `json:",omitempty"`
	SecurityOpt     []string                 `json:",omitempty"`
	Tmpfs           map[string]string        `json:",omitempty"`
	UTSMode         string                   `json:",omitempty"`
	UsernsMode      string                   `json:",omitempty"`
	Sysctls         map[string]string        `json:",omitempty"`
	Runtime         string                   `json:",omitempty"`
	Init            *bool                    `json:",omitempty"`
	LogConfig       *LogConfig               `json:",omitempty"`

	// Resources.
	CgroupParent      string          `json:",omitempty"`
	NanoCPUs          int64           `json:"NanoCpus,omitempty"`
	Memory            int64           `json:",omitempty"`
	MemoryReservation int64           `json:",omitempty"`
	MemorySwap        int64           `json:",omitempty"`
	PidsLimit         *int64          `json:",omitempty"`
	OomKillDisable    *bool           `json:",omitempty"`
	Devices           []DeviceMapping `json:",omitempty"`
	DeviceRequests    []DeviceRequest `json:",omitempty"`
	DeviceCgroupRules []string        `json:",omitempty"`
}

// PortBinding publishes a container port on the host.
type PortBinding struct {
	HostIP   string `json:"HostIp,omitempty"`
	HostPort string `json:",omitempty"`
}

// RestartPolicy is what Docker does when the container stops.
type RestartPolicy struct {
	Name              string `json:",omitempty"`
	MaximumRetryCount int    `json:",omitempty"`
}

// Mount is one mount. Type is "volume" or "tmpfs" for anything Check
// allows; "bind" and "npipe" are refused.
type Mount struct {
	Type          string         `json:",omitempty"`
	Source        string         `json:",omitempty"`
	Target        string         `json:",omitempty"`
	ReadOnly      bool           `json:",omitempty"`
	VolumeOptions *VolumeOptions `json:",omitempty"`
	TmpfsOptions  *TmpfsOptions  `json:",omitempty"`
}

// VolumeOptions are a volume mount's options.
type VolumeOptions struct {
	NoCopy       bool          `json:",omitempty"`
	Subpath      string        `json:",omitempty"`
	DriverConfig *DriverConfig `json:",omitempty"`
}

// DriverConfig names a volume driver. Only "local" (or none) is allowed.
type DriverConfig struct {
	Name    string            `json:",omitempty"`
	Options map[string]string `json:",omitempty"`
}

// TmpfsOptions are a tmpfs mount's options.
type TmpfsOptions struct {
	SizeBytes int64 `json:",omitempty"`
	Mode      int   `json:",omitempty"`
}

// LogConfig is the container's log driver.
type LogConfig struct {
	Type   string            `json:",omitempty"`
	Config map[string]string `json:",omitempty"`
}

// DeviceMapping maps a host device. Always refused.
type DeviceMapping struct {
	PathOnHost        string `json:",omitempty"`
	PathInContainer   string `json:",omitempty"`
	CgroupPermissions string `json:",omitempty"`
}

// DeviceRequest asks for devices such as GPUs. Always refused.
type DeviceRequest struct {
	Driver       string     `json:",omitempty"`
	Count        int        `json:",omitempty"`
	DeviceIDs    []string   `json:",omitempty"`
	Capabilities [][]string `json:",omitempty"`
}

// NetworkingConfig names the networks the container joins at create.
type NetworkingConfig struct {
	EndpointsConfig map[string]*EndpointSettings `json:",omitempty"`
}

// EndpointSettings are the container's settings on one network.
type EndpointSettings struct {
	Aliases []string `json:",omitempty"`
}
