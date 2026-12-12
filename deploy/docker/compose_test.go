package docker

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/dockerguard"
)

type service struct {
	Image       string            `yaml:"image"`
	NetworkMode string            `yaml:"network_mode"`
	Networks    []string          `yaml:"networks"`
	Volumes     []string          `yaml:"volumes"`
	Ports       []string          `yaml:"ports"`
	CapDrop     []string          `yaml:"cap_drop"`
	CapAdd      []string          `yaml:"cap_add"`
	SecurityOpt []string          `yaml:"security_opt"`
	ReadOnly    bool              `yaml:"read_only"`
	Privileged  bool              `yaml:"privileged"`
	PidsLimit   int               `yaml:"pids_limit"`
	Labels      map[string]string `yaml:"labels"`
	Environment map[string]string `yaml:"environment"`
	Logging     struct {
		Driver  string            `yaml:"driver"`
		Options map[string]string `yaml:"options"`
	} `yaml:"logging"`
}

type composeFile struct {
	Name     string             `yaml:"name"`
	Services map[string]service `yaml:"services"`
	Networks map[string]struct {
		Name       string            `yaml:"name"`
		Labels     map[string]string `yaml:"labels"`
		EnableIPv6 bool              `yaml:"enable_ipv6"`
	} `yaml:"networks"`
	Volumes map[string]struct {
		Name   string            `yaml:"name"`
		Labels map[string]string `yaml:"labels"`
	} `yaml:"volumes"`
	Configs map[string]struct {
		Content string `yaml:"content"`
	} `yaml:"configs"`
}

func load(t *testing.T) composeFile {
	t.Helper()
	var c composeFile
	if err := yaml.Unmarshal(Compose, &c); err != nil {
		t.Fatalf("compose.yaml does not parse: %v", err)
	}
	return c
}

// defaultOf is the default of a ${VAR:-default} value, or s.
func defaultOf(s string) string {
	if m := regexp.MustCompile(`^\$\{[A-Z_]+:-(.*)\}$`).FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return s
}

func TestComposeShape(t *testing.T) {
	c := load(t)
	if c.Name != "hatchyard" {
		t.Errorf("project name %q", c.Name)
	}
	var names []string
	for n := range c.Services {
		names = append(names, n)
	}
	slices.Sort(names)
	if strings.Join(names, ",") != "caddy,hatchyard,runner" {
		t.Fatalf("services %v, want caddy, hatchyard and runner", names)
	}
	for name, s := range c.Services {
		if !dockerguard.Pinned(s.Image) {
			t.Errorf("%s: image %q is not pinned by digest", name, s.Image)
		}
		if s.Privileged {
			t.Errorf("%s runs privileged", name)
		}
		if !slices.Equal(s.CapDrop, []string{"ALL"}) || !slices.Contains(s.SecurityOpt, "no-new-privileges:true") {
			t.Errorf("%s: cap_drop %v security_opt %v", name, s.CapDrop, s.SecurityOpt)
		}
		if !s.ReadOnly || s.PidsLimit <= 0 {
			t.Errorf("%s: read_only %v pids_limit %d", name, s.ReadOnly, s.PidsLimit)
		}
		if s.Logging.Driver != "json-file" || s.Logging.Options["max-size"] == "" {
			t.Errorf("%s: logs not capped", name)
		}
		if s.Labels[dockerguard.LabelManaged] != dockerguard.ManagedValue || s.Labels[dockerguard.LabelApp] != dockerguard.AppHatchyard {
			t.Errorf("%s: labels %v", name, s.Labels)
		}
		for _, v := range s.Volumes {
			src, _, _ := strings.Cut(v, ":")
			if strings.HasPrefix(src, "/") && !(name == "runner" && src == "/var/run/docker.sock") {
				t.Errorf("%s mounts the host path %s", name, src)
			}
		}
		if len(s.Ports) > 0 && name != "caddy" {
			t.Errorf("%s publishes ports; only caddy does", name)
		}
	}
	for _, s := range []struct{ name, cap string }{{"caddy", "NET_BIND_SERVICE"}, {"runner", "SETUID"}, {"runner", "SETGID"}, {"hatchyard", "CHOWN"}} {
		if !slices.Contains(c.Services[s.name].CapAdd, s.cap) {
			t.Errorf("%s lacks %s", s.name, s.cap)
		}
	}
	allowedAdds := map[string][]string{"caddy": {"NET_BIND_SERVICE"}, "runner": {"CHOWN", "SETUID", "SETGID"}, "hatchyard": {"CHOWN", "SETUID", "SETGID"}}
	for name, s := range c.Services {
		for _, a := range s.CapAdd {
			if !slices.Contains(allowedAdds[name], a) {
				t.Errorf("%s adds %s", name, a)
			}
		}
	}
}

// TestRunnerAloneHoldsTheSocket: the Docker socket is root on the host, so
// only the runner mounts it, and the runner has no network.
func TestRunnerAloneHoldsTheSocket(t *testing.T) {
	c := load(t)
	for name, s := range c.Services {
		has := slices.ContainsFunc(s.Volumes, func(v string) bool { return strings.Contains(v, "docker.sock") })
		if has != (name == "runner") {
			t.Errorf("%s mounts the Docker socket: %v", name, has)
		}
	}
	r := c.Services["runner"]
	if r.NetworkMode != "none" || len(r.Networks) > 0 || len(r.Ports) > 0 {
		t.Errorf("runner network_mode %q networks %v ports %v", r.NetworkMode, r.Networks, r.Ports)
	}
	if h := c.Services["hatchyard"]; !slices.Equal(h.Networks, []string{"hy-front"}) {
		t.Errorf("hatchyard networks %v", h.Networks)
	}
}

// TestProbeVolume: the runner alone fills the probe volume, and it carries
// the labels the client checks before an app mounts it.
func TestProbeVolume(t *testing.T) {
	c := load(t)
	v, ok := c.Volumes[dockerguard.ProbeVolume]
	if !ok || v.Labels[dockerguard.LabelRole] != dockerguard.RoleProbe || v.Labels[dockerguard.LabelManaged] != dockerguard.ManagedValue {
		t.Fatalf("probe volume %+v", v)
	}
	for name, s := range c.Services {
		has := slices.ContainsFunc(s.Volumes, func(m string) bool { return strings.HasPrefix(m, dockerguard.ProbeVolume+":") })
		if has != (name == "runner") {
			t.Errorf("%s mounts the probe volume: %v", name, has)
		}
	}
}

// TestLocalModeIsLoopback: with no .env, Caddy publishes on 127.0.0.1 only.
func TestLocalModeIsLoopback(t *testing.T) {
	c := load(t)
	ports := c.Services["caddy"].Ports
	if len(ports) == 0 {
		t.Fatal("caddy publishes nothing")
	}
	for _, p := range ports {
		if d := defaultOf(p); !strings.HasPrefix(d, "127.0.0.1:") {
			t.Errorf("caddy publishes %q by default, not on loopback", p)
		}
	}
}

// TestCaddyfileValuesHaveDefaults: every {$VAR} the Caddyfile reads is set
// in Caddy's environment with a non-empty default. An empty value leaves
// a directive without its argument and Caddy does not start (found live:
// "email" with no .env).
func TestCaddyfileValuesHaveDefaults(t *testing.T) {
	c := load(t)
	env := c.Services["caddy"].Environment
	for _, m := range regexp.MustCompile(`\{\$\$([A-Z_]+)\}`).FindAllStringSubmatch(env["HATCHYARD_CADDYFILE"], -1) {
		v, ok := env[m[1]]
		if !ok || defaultOf(v) == "" || defaultOf(v) == v {
			t.Errorf("the Caddyfile reads %s, which has no non-empty default in Caddy's environment (%q)", m[1], v)
		}
	}
}

func TestCaddyfile(t *testing.T) {
	c := load(t)
	cf := c.Services["caddy"].Environment["HATCHYARD_CADDYFILE"]
	for _, want := range []string{
		"admin unix//run/caddy/admin.sock",
		"reverse_proxy hatchyard:8080",
		"{$$HATCHYARD_CONSOLE_ADDRESS}",
	} {
		if !strings.Contains(cf, want) {
			t.Errorf("the Caddyfile lacks %q", want)
		}
	}
	// Caddy's own placeholders are escaped, so compose leaves them to Caddy.
	if regexp.MustCompile(`\{\$[A-Z]`).MatchString(cf) {
		t.Error("a Caddy placeholder is not escaped with $$")
	}
	// No on-demand certificates until custom domains, and so no ask
	// endpoint that nothing serves.
	if strings.Contains(cf, "on_demand") || strings.Contains(cf, "tls-ask") {
		t.Error("the Caddyfile turns on on-demand TLS")
	}
	if strings.Contains(cf, "admin localhost") || strings.Contains(cf, "admin :") {
		t.Error("the admin API listens on a network port")
	}
}

// hy-front has IPv6, so an IPv6 client reaches Caddy with its own address,
// not the userland proxy's.
func TestFrontIPv6(t *testing.T) {
	if !load(t).Networks["hy-front"].EnableIPv6 {
		t.Error("hy-front has no IPv6")
	}
}

func TestOwnObjectsAreLabelled(t *testing.T) {
	c := load(t)
	for n, v := range c.Networks {
		if v.Labels[dockerguard.LabelApp] != dockerguard.AppHatchyard || v.Name != n {
			t.Errorf("network %s: %+v", n, v)
		}
	}
	for n, v := range c.Volumes {
		if v.Labels[dockerguard.LabelApp] != dockerguard.AppHatchyard || v.Name != n {
			t.Errorf("volume %s: %+v", n, v)
		}
	}
}

// TestNoRealHosts: only reserved example names, the two image registries
// and the label prefix (work.hatch.app) look like host names.
func TestNoRealHosts(t *testing.T) {
	for _, m := range regexp.MustCompile(`[a-z0-9-]+\.(com|dev|net|org|io|app)\b`).FindAllString(string(Compose), -1) {
		if m != "example.com" && m != "ghcr.io" && m != "docker.io" && m != "hatch.app" {
			t.Errorf("compose.yaml names %s; use example.com", m)
		}
	}
}
