package dockerguard

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

const (
	testApp   = "0123456789abcdef0123456789abcdef"
	testImage = "docker.io/louislam/uptime-kuma:2@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	ownImage  = "ghcr.io/hatch-work/hatchyard-docker@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	caddyRef  = "docker.io/library/caddy:2@sha256:3333333333333333333333333333333333333333333333333333333333333333"
)

func ptr[T any](v T) *T { return &v }

func appProfile() Profile {
	return Profile{
		Kind: KindApp, App: testApp, Network: "hy-a-" + testApp,
		Volumes: []string{"hy-" + testApp + "-v-data"}, Images: []string{testImage}, User: "1000:1000",
	}
}

// goodApp is the shape the renderer makes for an app.
func goodApp() ContainerSpec {
	return ContainerSpec{
		Name:   "hy-" + testApp,
		User:   "1000:1000",
		Image:  testImage,
		Env:    []string{"A=b"},
		Labels: map[string]string{LabelManaged: ManagedValue, LabelApp: testApp, LabelRole: RoleApp},
		Healthcheck: &Healthcheck{
			Test: []string{"CMD", ProbeBinary, "tcp", "3001"}, Interval: 10e9, Timeout: 5e9, Retries: 3,
		},
		HostConfig: HostConfig{
			NetworkMode:   "hy-a-" + testApp,
			RestartPolicy: &RestartPolicy{Name: "no"},
			Mounts: []Mount{
				{Type: "volume", Source: "hy-" + testApp + "-v-data", Target: "/app/data"},
				{Type: "volume", Source: ProbeVolume, Target: ProbeTarget, ReadOnly: true},
			},
			CapDrop:           []string{"ALL"},
			SecurityOpt:       []string{"no-new-privileges:true"},
			Tmpfs:             map[string]string{"/tmp": "rw,exec,nosuid,nodev,size=1073741824,mode=1777"},
			LogConfig:         &LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
			NanoCPUs:          5e8,
			Memory:            1 << 30,
			MemorySwap:        1 << 30,
			MemoryReservation: 256 << 20,
			PidsLimit:         ptr(int64(1024)),
		},
		NetworkingConfig: &NetworkingConfig{EndpointsConfig: map[string]*EndpointSettings{
			"hy-a-" + testApp: {Aliases: []string{"status", "status.status.svc"}},
		}},
	}
}

func prepareProfile() Profile {
	return Profile{Kind: KindPrepare, App: testApp, Volumes: []string{"hy-" + testApp + "-v-data"}, Images: []string{ownImage}, User: "0:0"}
}

func goodPrepare() ContainerSpec {
	s := goodApp()
	s.Name = "hy-" + testApp + "-prepare"
	s.Image = ownImage
	s.User = "0:0"
	s.Labels = map[string]string{LabelManaged: ManagedValue, LabelApp: testApp, LabelRole: RolePrepare}
	s.Healthcheck = nil
	s.NetworkingConfig = nil
	s.HostConfig.NetworkMode = "none"
	s.HostConfig.RestartPolicy = &RestartPolicy{Name: "no"}
	s.HostConfig.Mounts = []Mount{{Type: "volume", Source: "hy-" + testApp + "-v-data", Target: "/v/data"}}
	s.HostConfig.CapAdd = []string{"CHOWN", "CAP_FOWNER"}
	s.HostConfig.ReadonlyRootfs = true
	s.HostConfig.Tmpfs = nil
	return s
}

func caddyProfile() Profile {
	return Profile{Kind: KindCaddy, App: "hatchyard", Network: "hy-front", Volumes: []string{"caddy-data", "caddy-admin"}, Images: []string{caddyRef}, User: "0:0"}
}

func goodCaddy() ContainerSpec {
	s := goodApp()
	s.Name = "hatchyard-caddy-1"
	s.Image = caddyRef
	s.User = "0:0"
	s.Labels = map[string]string{LabelManaged: ManagedValue, LabelApp: "hatchyard", LabelRole: RoleCaddy}
	s.NetworkingConfig = nil
	s.HostConfig.NetworkMode = "hy-front"
	s.HostConfig.Mounts = []Mount{{Type: "volume", Source: "caddy-data", Target: "/data"}, {Type: "volume", Source: "caddy-admin", Target: "/run/caddy"}}
	s.HostConfig.CapAdd = []string{"NET_BIND_SERVICE"}
	s.HostConfig.PortBindings = map[string][]PortBinding{
		"80/tcp": {{HostPort: "80"}}, "443/tcp": {{HostPort: "443"}}, "443/udp": {{HostPort: "443"}},
	}
	return s
}

func TestAllowedShapes(t *testing.T) {
	for name, c := range map[string]struct {
		s ContainerSpec
		p Profile
	}{
		"app":     {goodApp(), appProfile()},
		"prepare": {goodPrepare(), prepareProfile()},
		"caddy":   {goodCaddy(), caddyProfile()},
		"caddy local mode": {func() ContainerSpec {
			s := goodCaddy()
			s.HostConfig.PortBindings = map[string][]PortBinding{"8080/tcp": {{HostIP: "127.0.0.1", HostPort: "8080"}}}
			return s
		}(), caddyProfile()},
		"root app on a low port": {func() ContainerSpec {
			s := goodApp()
			s.User = "0:0"
			s.HostConfig.CapAdd = []string{"NET_BIND_SERVICE"}
			return s
		}(), func() Profile { p := appProfile(); p.User = "0:0"; p.BindService = true; return p }()},
		"tmpfs mount": {func() ContainerSpec {
			s := goodApp()
			s.HostConfig.Mounts = append(s.HostConfig.Mounts, Mount{Type: "tmpfs", Target: "/run", TmpfsOptions: &TmpfsOptions{SizeBytes: 1 << 20}})
			return s
		}(), appProfile()},
	} {
		t.Run(name, func(t *testing.T) {
			if err := Check(c.s, c.p); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRefusals(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*ContainerSpec, *Profile)
		want string
	}{
		{"privileged", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Privileged = true }, "privileged"},
		{"host network", func(s *ContainerSpec, _ *Profile) { s.HostConfig.NetworkMode = "host" }, "host's network"},
		{"container network", func(s *ContainerSpec, _ *Profile) { s.HostConfig.NetworkMode = "container:other" }, "another container's network"},
		{"another app network", func(s *ContainerSpec, _ *Profile) { s.HostConfig.NetworkMode = "hy-a-other" }, "not its own"},
		{"bridge network", func(s *ContainerSpec, _ *Profile) { s.HostConfig.NetworkMode = "bridge" }, "not its own"},
		{"joins another network at create", func(s *ContainerSpec, _ *Profile) {
			s.NetworkingConfig.EndpointsConfig["hy-front"] = &EndpointSettings{}
		}, `network "hy-front"`},
		{"host pid", func(s *ContainerSpec, _ *Profile) { s.HostConfig.PidMode = "host" }, "share processes"},
		{"container pid", func(s *ContainerSpec, _ *Profile) { s.HostConfig.PidMode = "container:x" }, "share processes"},
		{"host ipc", func(s *ContainerSpec, _ *Profile) { s.HostConfig.IpcMode = "host" }, "IPC"},
		{"host uts", func(s *ContainerSpec, _ *Profile) { s.HostConfig.UTSMode = "host" }, "UTS"},
		{"host userns", func(s *ContainerSpec, _ *Profile) { s.HostConfig.UsernsMode = "host" }, "user namespace"},
		{"host cgroupns", func(s *ContainerSpec, _ *Profile) { s.HostConfig.CgroupnsMode = "host" }, "cgroup namespace"},
		{"cgroup parent", func(s *ContainerSpec, _ *Profile) { s.HostConfig.CgroupParent = "/x" }, "cgroup parent"},
		{"runtime", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Runtime = "runc-unsafe" }, "runtime"},
		{"sysctls", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Sysctls = map[string]string{"net.ipv4.ip_forward": "1"}
		}, "sysctls"},
		{"oom kill disabled", func(s *ContainerSpec, _ *Profile) { s.HostConfig.OomKillDisable = ptr(true) }, "out of memory"},
		{"binds", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Binds = []string{"/:/host"} }, "bind mounts"},
		{"bind mount", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Mounts = append(s.HostConfig.Mounts, Mount{Type: "bind", Source: "/var/run/docker.sock", Target: "/var/run/docker.sock"})
		}, "from the host"},
		{"npipe mount", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Mounts = append(s.HostConfig.Mounts, Mount{Type: "npipe", Source: `\\.\pipe\docker_engine`, Target: "/p"})
		}, `"npipe" mount`},
		{"another app's volume", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Mounts = append(s.HostConfig.Mounts, Mount{Type: "volume", Source: "hy-other-v-data", Target: "/x"})
		}, "not one of its own"},
		{"anonymous volume mount", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Mounts = append(s.HostConfig.Mounts, Mount{Type: "volume", Target: "/x"})
		}, "anonymous volume"},
		{"anonymous volumes", func(s *ContainerSpec, _ *Profile) { s.Volumes = map[string]struct{}{"/x": {}} }, "anonymous volumes"},
		{"probe volume writable", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Mounts[1].ReadOnly = false }, "probe volume"},
		{"probe volume elsewhere", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Mounts[1].Target = "/bin" }, "probe volume"},
		{"volume driver option", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Mounts[0].VolumeOptions = &VolumeOptions{DriverConfig: &DriverConfig{Name: "local", Options: map[string]string{"type": "none", "o": "bind", "device": "/etc"}}}
		}, "volume driver"},
		{"volume driver", func(s *ContainerSpec, _ *Profile) { s.HostConfig.VolumeDriver = "nfs" }, "volume driver"},
		{"volumes from", func(s *ContainerSpec, _ *Profile) { s.HostConfig.VolumesFrom = []string{"other"} }, "another container's volumes"},
		{"mount target not clean", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Mounts[0].Target = "/app/../etc" }, "clean absolute"},
		{"tmpfs mount no size", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Mounts = append(s.HostConfig.Mounts, Mount{Type: "tmpfs", Target: "/run"})
		}, "no size limit"},
		{"devices", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Devices = []DeviceMapping{{PathOnHost: "/dev/sda", PathInContainer: "/dev/sda"}}
		}, "devices of the host"},
		{"device requests", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.DeviceRequests = []DeviceRequest{{Driver: "nvidia", Count: -1}}
		}, "GPUs"},
		{"device cgroup rules", func(s *ContainerSpec, _ *Profile) { s.HostConfig.DeviceCgroupRules = []string{"c *:* rwm"} }, "device access"},
		{"cap add sys admin", func(s *ContainerSpec, _ *Profile) { s.HostConfig.CapAdd = []string{"SYS_ADMIN"} }, "SYS_ADMIN"},
		{"net bind service without a low port", func(s *ContainerSpec, _ *Profile) { s.HostConfig.CapAdd = []string{"NET_BIND_SERVICE"} }, "NET_BIND_SERVICE"},
		{"no cap drop", func(s *ContainerSpec, _ *Profile) { s.HostConfig.CapDrop = nil }, "cap-drop ALL"},
		{"cap drop some", func(s *ContainerSpec, _ *Profile) { s.HostConfig.CapDrop = []string{"NET_RAW"} }, "cap-drop ALL"},
		{"published port", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.PortBindings = map[string][]PortBinding{"3001/tcp": {{HostPort: "3001"}}}
		}, "only the proxy"},
		{"publish all", func(s *ContainerSpec, _ *Profile) { s.HostConfig.PublishAllPorts = true }, "every port"},
		{"no no-new-privileges", func(s *ContainerSpec, _ *Profile) { s.HostConfig.SecurityOpt = nil }, "no-new-privileges"},
		{"seccomp unconfined", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.SecurityOpt = append(s.HostConfig.SecurityOpt, "seccomp=unconfined")
		}, "seccomp=unconfined"},
		{"apparmor unconfined", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.SecurityOpt = append(s.HostConfig.SecurityOpt, "apparmor=unconfined")
		}, "apparmor"},
		{"image by tag", func(s *ContainerSpec, _ *Profile) { s.Image = "docker.io/louislam/uptime-kuma:2" }, "not pinned"},
		{"image by other digest", func(s *ContainerSpec, _ *Profile) {
			s.Image = "docker.io/louislam/uptime-kuma:2@sha256:9999999999999999999999999999999999999999999999999999999999999999"
		}, "verified with"},
		{"no memory limit", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Memory, s.HostConfig.MemorySwap = 0, 0 }, "no memory limit"},
		{"swap", func(s *ContainerSpec, _ *Profile) { s.HostConfig.MemorySwap = -1 }, "swap"},
		{"reservation above limit", func(s *ContainerSpec, _ *Profile) { s.HostConfig.MemoryReservation = 2 << 30 }, "reservation"},
		{"no cpu limit", func(s *ContainerSpec, _ *Profile) { s.HostConfig.NanoCPUs = 0 }, "CPU limit"},
		{"no pids limit", func(s *ContainerSpec, _ *Profile) { s.HostConfig.PidsLimit = nil }, "processes"},
		{"unlimited pids", func(s *ContainerSpec, _ *Profile) { s.HostConfig.PidsLimit = ptr(int64(-1)) }, "processes"},
		{"root instead of recipe user", func(s *ContainerSpec, _ *Profile) { s.User = "0:0" }, `runs as "0:0"`},
		{"image default user", func(s *ContainerSpec, _ *Profile) { s.User = "" }, "default user"},
		{"profile without user", func(_ *ContainerSpec, p *Profile) { p.User = "" }, "names no user"},
		{"no managed label", func(s *ContainerSpec, _ *Profile) { delete(s.Labels, LabelManaged) }, LabelManaged},
		{"other app label", func(s *ContainerSpec, _ *Profile) { s.Labels[LabelApp] = "x" }, LabelApp},
		{"wrong role", func(s *ContainerSpec, _ *Profile) { s.Labels[LabelRole] = RoleCaddy }, "role"},
		{"bad name", func(s *ContainerSpec, _ *Profile) { s.Name = "caddy" }, "not one Hatchyard makes"},
		{"dns", func(s *ContainerSpec, _ *Profile) { s.HostConfig.DNS = []string{"192.0.2.1"} }, "DNS"},
		{"extra hosts", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.ExtraHosts = []string{"console.example.com:192.0.2.1"}
		}, "hosts file"},
		{"group add", func(s *ContainerSpec, _ *Profile) { s.HostConfig.GroupAdd = []string{"docker"} }, "groups"},
		{"links", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Links = []string{"a:b"} }, "links"},
		{"tmpfs without size", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Tmpfs["/run"] = "rw,nosuid,nodev" }, "no size limit"},
		{"tmpfs with suid", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Tmpfs["/run"] = "rw,size=1m,suid" }, "nosuid"},
		{"tmpfs relative", func(s *ContainerSpec, _ *Profile) { s.HostConfig.Tmpfs["run"] = "rw,nosuid,nodev,size=1m" }, "clean absolute"},
		{"logs uncapped", func(s *ContainerSpec, _ *Profile) { s.HostConfig.LogConfig = &LogConfig{Type: "json-file"} }, "size cap"},
		{"no log config", func(s *ContainerSpec, _ *Profile) { s.HostConfig.LogConfig = nil }, "size cap"},
		{"restart always", func(s *ContainerSpec, _ *Profile) { s.HostConfig.RestartPolicy = &RestartPolicy{Name: "always"} }, "restart policy"},
		{"restart unless-stopped", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.RestartPolicy = &RestartPolicy{Name: "unless-stopped"}
		}, "started only by the runner"},
		{"shell health check", func(s *ContainerSpec, _ *Profile) {
			s.Healthcheck.Test = []string{"CMD-SHELL", "curl localhost"}
		}, "CMD-SHELL"},
		{"no profile", func(_ *ContainerSpec, p *Profile) { p.Kind = 0 }, "no known profile"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, p := goodApp(), appProfile()
			c.mut(&s, &p)
			err := Check(s, p)
			if err == nil {
				t.Fatal("allowed")
			}
			var r *Refusal
			if !errors.As(err, &r) {
				t.Fatalf("not a *Refusal: %T", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %q does not mention %q", err, c.want)
			}
		})
	}
}

func TestPrepareRefusals(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*ContainerSpec, *Profile)
		want string
	}{
		{"network", func(s *ContainerSpec, _ *Profile) { s.HostConfig.NetworkMode = "hy-a-" + testApp }, "not its own (none)"},
		{"joins a network", func(s *ContainerSpec, _ *Profile) {
			s.NetworkingConfig = &NetworkingConfig{EndpointsConfig: map[string]*EndpointSettings{"hy-front": {}}}
		}, "not its own"},
		{"dac override", func(s *ContainerSpec, _ *Profile) { s.HostConfig.CapAdd = []string{"DAC_OVERRIDE"} }, "DAC_OVERRIDE"},
		{"writable root", func(s *ContainerSpec, _ *Profile) { s.HostConfig.ReadonlyRootfs = false }, "read-only root"},
		{"restarted", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.RestartPolicy = &RestartPolicy{Name: "unless-stopped"}
		}, "never restarted"},
		{"recipe image", func(s *ContainerSpec, _ *Profile) { s.Image = testImage }, "verified with"},
		{"not root", func(_ *ContainerSpec, p *Profile) { p.User = "1000:1000" }, "0:0 only"},
		{"probe", func(s *ContainerSpec, _ *Profile) {
			s.HostConfig.Mounts = append(s.HostConfig.Mounts, Mount{Type: "volume", Source: ProbeVolume, Target: ProbeTarget, ReadOnly: true})
		}, "probe volume"},
		{"app role", func(s *ContainerSpec, _ *Profile) { s.Labels[LabelRole] = RoleApp }, "role"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, p := goodPrepare(), prepareProfile()
			c.mut(&s, &p)
			err := Check(s, p)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want a refusal mentioning %q", err, c.want)
			}
		})
	}
}

func TestCaddyRefusals(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*ContainerSpec)
		want string
	}{
		{"other port", func(s *ContainerSpec) { s.HostConfig.PortBindings["22/tcp"] = []PortBinding{{HostPort: "22"}} }, "22/tcp"},
		{"443 elsewhere", func(s *ContainerSpec) { s.HostConfig.PortBindings["443/tcp"] = []PortBinding{{HostPort: "8443"}} }, "443/tcp"},
		{"local mode on every address", func(s *ContainerSpec) {
			s.HostConfig.PortBindings = map[string][]PortBinding{"8080/tcp": {{HostPort: "8080"}}}
		}, "8080/tcp"},
		{"sys admin", func(s *ContainerSpec) { s.HostConfig.CapAdd = []string{"SYS_ADMIN"} }, "SYS_ADMIN"},
		{"docker socket", func(s *ContainerSpec) {
			s.HostConfig.Mounts = append(s.HostConfig.Mounts, Mount{Type: "bind", Source: "/var/run/docker.sock", Target: "/var/run/docker.sock"})
		}, "from the host"},
		{"probe volume", func(s *ContainerSpec) {
			s.HostConfig.Mounts = append(s.HostConfig.Mounts, Mount{Type: "volume", Source: ProbeVolume, Target: ProbeTarget, ReadOnly: true})
		}, "probe volume"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := goodCaddy()
			c.mut(&s)
			err := Check(s, caddyProfile())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want a refusal mentioning %q", err, c.want)
			}
		})
	}
}

// TestEveryHostConfigFieldHasARule fails when HostConfig gains a field the
// guard has no rule for, so nothing new reaches the daemon unchecked.
func TestEveryHostConfigFieldHasARule(t *testing.T) {
	rules := map[string]bool{}
	for _, r := range hostRules {
		if rules[r.field] {
			t.Errorf("two rules for %s", r.field)
		}
		rules[r.field] = true
	}
	ht := reflect.TypeFor[HostConfig]()
	for i := range ht.NumField() {
		f := ht.Field(i).Name
		if !rules[f] {
			t.Errorf("HostConfig.%s has no rule in hostRules", f)
		}
		delete(rules, f)
	}
	for f := range rules {
		t.Errorf("hostRules has a rule for %s, which HostConfig does not have", f)
	}
}

// TestEverySpecFieldIsKnown is the same for the fields outside HostConfig:
// each is either checked in checker.top or harmless, and listed here.
func TestEverySpecFieldIsKnown(t *testing.T) {
	known := map[string]bool{
		"Name": true, "Hostname": true, "User": true, "Env": true, "Entrypoint": true, "Cmd": true,
		"Image": true, "WorkingDir": true, "Labels": true, "ExposedPorts": true, "Volumes": true,
		"Healthcheck": true, "StopSignal": true, "StopTimeout": true, "HostConfig": true, "NetworkingConfig": true,
	}
	st := reflect.TypeFor[ContainerSpec]()
	for i := range st.NumField() {
		if !known[st.Field(i).Name] {
			t.Errorf("ContainerSpec.%s is new: give it a rule in guard.go and list it here", st.Field(i).Name)
		}
	}
}

func FuzzCheckRefusesPrivileged(f *testing.F) {
	f.Add("hy-a", "host", "SYS_ADMIN", "/", true, int64(0))
	f.Add("hy-b", "", "", "", false, int64(1<<30))
	f.Fuzz(func(t *testing.T, name, netMode, capAdd, bind string, privileged bool, mem int64) {
		s := goodApp()
		s.Name = name
		s.HostConfig.NetworkMode = netMode
		if capAdd != "" {
			s.HostConfig.CapAdd = []string{capAdd}
		}
		if bind != "" {
			s.HostConfig.Binds = []string{bind}
		}
		s.HostConfig.Privileged = privileged
		s.HostConfig.Memory, s.HostConfig.MemorySwap = mem, mem
		err := Check(s, appProfile())
		switch {
		case privileged && err == nil:
			t.Fatal("a privileged spec passed")
		case netMode == "host" && err == nil:
			t.Fatal("host network passed")
		case bind != "" && err == nil:
			t.Fatal("a bind passed")
		case mem <= 0 && err == nil:
			t.Fatal("no memory limit passed")
		case capAdd != "" && err == nil:
			t.Fatal("an added capability passed")
		}
	})
}
