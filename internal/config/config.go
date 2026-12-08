// Package config reads and writes the install config (hatchyard.yaml) and the
// policy file (policy.yaml). It imports only the standard library and yaml.v3.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"
)

const (
	installFile = "hatchyard.yaml"
	defaultDir  = "/etc/hatchyard"
)

// ErrNotInstalled is returned when there is no install config yet.
var ErrNotInstalled = errors.New("Hatchyard is not installed on this machine yet. Run: hatchyard up --domain <your domain> --email <your email>")

type Install struct {
	Domain     string `yaml:"domain"`
	Email      string `yaml:"email"`
	Kubeconfig string `yaml:"kubeconfig"`
	// IngressClass is the cluster's ingress class, chosen at up. Empty in
	// configs written before it was saved; read that as the default.
	IngressClass string               `yaml:"ingressClass,omitempty"`
	Gateway      GatewayConf          `yaml:"gateway"`
	Bundles      map[string]Installed `yaml:"bundles"`
}

type GatewayConf struct {
	URL       string `yaml:"url"`
	Namespace string `yaml:"namespace"`
	// InstallID is the gateway's install id (GET /api/install), saved by up
	// or by the agent at its first start. The agent refuses queued requests
	// that carry another id. Empty in configs written before it was saved.
	InstallID string `yaml:"installID,omitempty"`
}

type Installed struct {
	Version  string `yaml:"version"`
	Revision int    `yaml:"revision"`
	// Set is the bundle's --set values, merged over on every add, so
	// upgrade installs it with the same settings.
	Set map[string]string `yaml:"set,omitempty"`
	// Rendered is the SHA-256 (hex) of the bundle's rendered templates at
	// the last apply. upgrade and policy apply re-apply when it differs.
	// Empty in configs written before it was saved.
	Rendered string `yaml:"rendered,omitempty"`
}

type Policy struct {
	Scans struct {
		BlockOn string   `yaml:"block_on"`
		Notify  []string `yaml:"notify"`
	} `yaml:"scans"`
	Audit struct {
		RetainDays int `yaml:"retain_days"`
	} `yaml:"audit"`
	Limits struct {
		CallsPerMinute int `yaml:"calls_per_minute"`
	} `yaml:"limits"`
}

// Dir is the config directory: HATCHYARD_CONFIG_DIR, or /etc/hatchyard.
func Dir() string {
	if d := os.Getenv("HATCHYARD_CONFIG_DIR"); d != "" {
		return d
	}
	return defaultDir
}

// LoadInstall reads hatchyard.yaml from dir.
func LoadInstall(dir string) (*Install, error) {
	path := filepath.Join(dir, installFile)
	b, err := os.ReadFile(path)
	// ENOTDIR: a parent of the config dir is a plain file, so nothing is installed here.
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, ErrNotInstalled
	}
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", path, err)
	}
	var in Install
	if err := yaml.Unmarshal(b, &in); err != nil {
		return nil, fmt.Errorf("%s is not valid: %w", path, err)
	}
	if in.Bundles == nil {
		in.Bundles = map[string]Installed{}
	}
	return &in, nil
}

// SaveInstall writes hatchyard.yaml atomically with mode 0600.
func SaveInstall(dir string, in *Install) error {
	b, err := yaml.Marshal(in)
	if err != nil {
		return fmt.Errorf("could not encode the install config: %w", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("could not create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".hatchyard-*.tmp")
	if err != nil {
		return fmt.Errorf("could not write the install config in %s: %w", dir, err)
	}
	defer os.Remove(tmp.Name()) // no-op after a successful rename
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, os.ErrPermission) {
		tmp.Close()
		return fmt.Errorf("could not secure the install config: %w", err)
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return fmt.Errorf("could not write the install config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("could not write the install config: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, installFile)); err != nil {
		return fmt.Errorf("could not save the install config: %w", err)
	}
	return nil
}

// DefaultPolicy returns the policy used when no policy file says otherwise.
func DefaultPolicy(email string) *Policy {
	p := &Policy{}
	p.Scans.BlockOn = "critical"
	if email != "" {
		p.Scans.Notify = []string{email}
	}
	p.Audit.RetainDays = 90
	p.Limits.CallsPerMinute = 600
	return p
}

// LoadPolicy reads policy.yaml at path. Fields left out keep their defaults,
// and a missing file gives the defaults.
func LoadPolicy(path string) (*Policy, error) {
	p := DefaultPolicy("")
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", path, err)
	}
	if err := yaml.Unmarshal(b, p); err != nil {
		return nil, fmt.Errorf("policy.yaml is not valid: %w", err)
	}
	switch p.Scans.BlockOn {
	case "critical", "high", "none":
	default:
		return nil, fmt.Errorf("policy.yaml: scans.block_on must be critical, high or none (found %q)", p.Scans.BlockOn)
	}
	if p.Audit.RetainDays < 1 {
		return nil, fmt.Errorf("policy.yaml: audit.retain_days must be 1 or more (found %d)", p.Audit.RetainDays)
	}
	if p.Limits.CallsPerMinute < 1 {
		return nil, fmt.Errorf("policy.yaml: limits.calls_per_minute must be 1 or more (found %d)", p.Limits.CallsPerMinute)
	}
	return p, nil
}

// IPDomain turns a bare IP address into the sslip.io name that points at
// it, so a server with no domain still gets names for its tools and real
// certificates: 203.0.113.10 becomes 203.0.113.10.sslip.io. Hatchyard routes
// by name (yard., gitea., one per app), and a bare IP has no names under it.
// ok is false when s is not an IP address.
func IPDomain(s string) (domain string, ok bool) {
	ip := net.ParseIP(s)
	if ip == nil {
		return "", false
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String() + ".sslip.io", true
	}
	// sslip.io writes an IPv6 address with dashes for colons.
	return strings.ReplaceAll(ip.String(), ":", "-") + ".sslip.io", true
}

// ValidateDomain accepts a lower-case RFC 1123 hostname with at least two
// labels. up turns a bare IP address into its sslip.io name first (IPDomain).
func ValidateDomain(s string) error {
	if s == "" {
		return errors.New("the domain is empty")
	}
	if len(s) > 253 {
		return errors.New("the domain is longer than 253 characters")
	}
	labels := strings.Split(s, ".")
	if len(labels) < 2 {
		return fmt.Errorf("%q needs at least two parts, like yard.example.com", s)
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 {
			return fmt.Errorf("%q is not a valid domain: each part must be 1 to 63 characters, with no empty parts or trailing dot", s)
		}
		if l[0] == '-' || l[len(l)-1] == '-' {
			return fmt.Errorf("%q is not a valid domain: a part cannot start or end with a hyphen", s)
		}
		for _, c := range l {
			if c >= 'A' && c <= 'Z' {
				return fmt.Errorf("%q is not a valid domain: use lower-case letters in the domain, like %s", s, strings.ToLower(s))
			}
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return fmt.Errorf("%q is not a valid domain: use only letters, digits, hyphens and dots", s)
			}
		}
	}
	return nil
}

// ValidateEmail accepts a bare address such as me@example.com.
func ValidateEmail(s string) error {
	a, err := mail.ParseAddress(s)
	if err != nil || a.Name != "" || a.Address != s {
		return fmt.Errorf("%q is not a valid email address; use a bare address like me@example.com", s)
	}
	return nil
}
