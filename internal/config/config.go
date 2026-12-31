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
	"slices"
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
	// Mode is ModeDomain or ModeIP. Empty in configs written before IP
	// mode existed; read that as ModeDomain.
	Mode string `yaml:"mode,omitempty"`
	// IP is the server's address in IP mode; empty in domain mode.
	IP string `yaml:"ip,omitempty"`
	// Listen is ListenLocal or ListenPublic in IP mode: whether the ports
	// open on 127.0.0.1 or on IP. Empty means ListenLocal.
	Listen string `yaml:"listen,omitempty"`
	// Domain is the stack's domain; empty in IP mode.
	Domain string `yaml:"domain"`
	// MovingFrom is the domain hatchyard move is moving the stack away
	// from, while that move is not finished; Domain is then the new one.
	// Running hatchyard move again with the new domain finishes it.
	MovingFrom string `yaml:"movingFrom,omitempty"`
	Email      string `yaml:"email"`
	Kubeconfig string `yaml:"kubeconfig"`
	// IngressClass is the cluster's ingress class, chosen at up. Empty in
	// configs written before it was saved; read that as the default.
	IngressClass string               `yaml:"ingressClass,omitempty"`
	Gateway      GatewayConf          `yaml:"gateway"`
	Bundles      map[string]Installed `yaml:"bundles"`
	// Certificates turns on wildcard certificates by DNS-01. Nil (the
	// default) keeps one certificate per name by HTTP-01.
	Certificates *Certificates `yaml:"certificates,omitempty"`
	// CookieZone is the parent domain this server shares with others, such
	// as example.com for acme.example.com, set with --cookie-zone. Traefik
	// then drops cookies apps set for it. Empty (the default) means off.
	CookieZone string `yaml:"cookieZone,omitempty"`
	// DataDisk is the attached disk that holds every app's data, set by
	// up --data-disk or move-data. Nil (the default) keeps the data on
	// the root disk.
	DataDisk *DataDisk `yaml:"dataDisk,omitempty"`
	// FirewallAllow lists the addresses (192.0.2.7) or ranges
	// (192.0.2.0/24) let through to the Kubernetes ports Hatchyard closes
	// to other machines (docs/install.md, "Firewall"). This is where the
	// other machines of a cluster of several go; it is empty on a single
	// server. hatchyard upgrade applies a change.
	FirewallAllow []string `yaml:"firewallAllow,omitempty"`
}

// DataDisk is the disk that holds the apps' data (docs/install.md, "A
// data disk").
type DataDisk struct {
	// Device is the disk as Hatchyard found it: its /dev/disk/by-id path
	// when it has one.
	Device string `yaml:"device"`
	// UUID is its file system's UUID, which fstab mounts it by.
	UUID string `yaml:"uuid"`
}

// CookieZoneOff is the --cookie-zone value that turns the cookie filter off.
const CookieZoneOff = "none"

// ipNameSuffixes are services whose names carry an IP address. Nobody here
// owns their parent, so none can be a cookie zone.
var ipNameSuffixes = []string{"sslip.io", "nip.io", "xip.io", "traefik.me", "localtest.me"}

// ValidateCookieZone accepts zone as the cookie zone of a server named
// domain: a domain of two labels or more that domain is strictly under,
// and not a name that embeds an IP address.
func ValidateCookieZone(zone, domain string) error {
	if err := ValidateDomain(zone); err != nil {
		return err
	}
	for _, s := range ipNameSuffixes {
		if zone == s || strings.HasSuffix(zone, "."+s) {
			return fmt.Errorf("%s names servers by their IP address, so it cannot be a cookie zone", zone)
		}
	}
	if domain == "" {
		return errors.New("a cookie zone needs a domain; a server in IP mode has none")
	}
	if !strings.HasSuffix(domain, "."+zone) {
		return fmt.Errorf("the server's domain %s is not under %s; the cookie zone must be a parent of the domain, such as %s", domain, zone, parentOf(domain))
	}
	return nil
}

// parentOf is domain without its first label, for examples in messages.
func parentOf(domain string) string {
	if _, rest, ok := strings.Cut(domain, "."); ok && strings.Contains(rest, ".") {
		return rest
	}
	return "example.com"
}

// Certificates is how the stack gets one wildcard certificate for its
// domain (<domain> and *.<domain>) by a DNS-01 challenge. It names the
// token file; the token itself is never in hatchyard.yaml.
type Certificates struct {
	// DNSProvider is who writes the challenge record: one of DNSProviders.
	DNSProvider string `yaml:"dnsProvider"`
	// TokenFile is the file holding the provider's API token, read at every
	// up, upgrade and move. Empty for DNSProviderConsole, which takes none.
	TokenFile string `yaml:"tokenFile,omitempty"`
}

const (
	// DNSProviderDigitalOcean is DigitalOcean DNS, with the server's own
	// API token.
	DNSProviderDigitalOcean = "digitalocean"
	// DNSProviderConsole is the console the server is linked to: it holds
	// the zone's DNS token and writes this server's challenge records
	// only, so no token is on the server.
	DNSProviderConsole = "console"
)

// DNSProviders are the DNS providers wildcard certificates support, in
// the order messages list them.
var DNSProviders = []string{DNSProviderDigitalOcean, DNSProviderConsole}

// ValidateDNSProvider accepts a DNS provider wildcard certificates support.
func ValidateDNSProvider(s string) error {
	if slices.Contains(DNSProviders, s) {
		return nil
	}
	return fmt.Errorf("%q is not a DNS provider Hatchyard supports for wildcard certificates; it supports %s", s, strings.Join(DNSProviders, " and "))
}

// DNSProviderTakesToken says whether provider needs a token file on the
// server: every provider but the console.
func DNSProviderTakesToken(provider string) bool { return provider != DNSProviderConsole }

// WildcardZone is the domain whose wildcard certificate serves the
// stack's names, or "" when wildcard certificates are off (the default,
// and always in IP mode).
func (in *Install) WildcardZone() string {
	if in.IPMode() || in.Certificates == nil || in.Certificates.DNSProvider == "" {
		return ""
	}
	return in.Domain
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
		// RetainDays is how many days the gateway keeps tool call records
		// in its database. Older ones are moved to the call archive (usage
		// metadata only), never simply deleted.
		RetainDays int `yaml:"retain_days"`
		// VisibleDays is how many days of tool call records the gateway
		// shows through its API, 1 to RetainDays. 0 (not set) means
		// RetainDays.
		VisibleDays int `yaml:"visible_days,omitempty"`
	} `yaml:"audit"`
	Apps struct {
		// MaxSize is the biggest size an app may be given on this server:
		// small, medium or large. Empty means large, so every size.
		MaxSize string `yaml:"max_size,omitempty"`
	} `yaml:"apps,omitempty"`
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
	if err := in.checkMode(); err != nil {
		return nil, fmt.Errorf("%s is not valid: %v", path, err)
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
	// Findings never block unless the owner opts in: the scans report
	// them, and the owner decides what to fix.
	p.Scans.BlockOn = "none"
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
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultPolicy(""), nil
	}
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", path, err)
	}
	return ParsePolicy(b)
}

// ParsePolicy is LoadPolicy for a policy file already read. Fields left
// out keep their defaults.
func ParsePolicy(b []byte) (*Policy, error) {
	p := DefaultPolicy("")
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
	if p.Audit.VisibleDays != 0 {
		if err := ValidateVisibleDays(p.Audit.VisibleDays, p.Audit.RetainDays); err != nil {
			return nil, fmt.Errorf("policy.yaml: audit.visible_days %s", err.Error())
		}
	}
	if p.Limits.CallsPerMinute < 1 {
		return nil, fmt.Errorf("policy.yaml: limits.calls_per_minute must be 1 or more (found %d)", p.Limits.CallsPerMinute)
	}
	if p.Apps.MaxSize != "" {
		if err := ValidateMaxSize(p.Apps.MaxSize); err != nil {
			return nil, fmt.Errorf("policy.yaml: apps.max_size %s", err.Error())
		}
	}
	return p, nil
}

// AppSizes are the sizes an app may have, smallest first. They are the
// recipes' size presets (recipes.SizeNames).
var AppSizes = []string{"small", "medium", "large"}

// LargestSize is the biggest app size, what apps.max_size means when it is
// not set.
const LargestSize = "large"

// ValidateMaxSize checks an apps.max_size value (a --max-size flag).
func ValidateMaxSize(size string) error {
	if SizeRank(size) < 0 {
		return fmt.Errorf("must be small, medium or large (found %q)", size)
	}
	return nil
}

// SizeRank is the place of size in AppSizes, smallest 0, or -1 when it is
// no app size.
func SizeRank(size string) int {
	for i, s := range AppSizes {
		if s == size {
			return i
		}
	}
	return -1
}

// MaxSize is the biggest size an app may be given under p: apps.max_size,
// or large when it is not set.
func (p *Policy) MaxSize() string {
	if p == nil || p.Apps.MaxSize == "" {
		return LargestSize
	}
	return p.Apps.MaxSize
}

// MaxRetainDays is the most days of tool call records a --retain-days
// flag may ask for: ten years.
const MaxRetainDays = 3650

// ValidateRetainDays checks a --retain-days value.
func ValidateRetainDays(days int) error {
	if days < 1 || days > MaxRetainDays {
		return fmt.Errorf("must be a whole number of days from 1 to %d, such as 7 or 90 (found %d)", MaxRetainDays, days)
	}
	return nil
}

// ValidateVisibleDays checks an audit.visible_days value (a
// --visible-days flag) against the days records are kept.
func ValidateVisibleDays(days, retainDays int) error {
	if days < 1 || days > retainDays {
		return fmt.Errorf("must be a whole number of days from 1 to %d (audit.retain_days: records cannot be shown longer than they are kept), such as 7 (found %d)", retainDays, days)
	}
	return nil
}

// VisibleDays is how many days of tool call records the gateway shows:
// audit.visible_days, or audit.retain_days when it is not set.
func (p *Policy) VisibleDays() int {
	if p.Audit.VisibleDays > 0 {
		return p.Audit.VisibleDays
	}
	return p.Audit.RetainDays
}

// PolicyChange is a change to policy.yaml's settings that hatchyard
// upgrade and the console's policy requests may make. A zero field is
// left as it is.
type PolicyChange struct {
	RetainDays  int
	VisibleDays int
	MaxSize     string
}

// WithChange returns the policy file b with every setting of c set,
// everything else in the file, comments included, kept. The settings are
// checked together, so a change that lowers retain_days and visible_days
// at once is not refused half way. The result is checked as ParsePolicy
// checks it, so a file that was not usable before is refused rather than
// rewritten.
func WithChange(b []byte, c PolicyChange) ([]byte, error) {
	var sets []setting
	if c.RetainDays != 0 {
		if err := ValidateRetainDays(c.RetainDays); err != nil {
			return nil, fmt.Errorf("audit.retain_days %s", err.Error())
		}
		sets = append(sets, setting{"audit", "retain_days", "!!int", fmt.Sprint(c.RetainDays)})
	}
	if c.VisibleDays != 0 {
		if err := ValidateRetainDays(c.VisibleDays); err != nil {
			return nil, fmt.Errorf("audit.visible_days %s", err.Error())
		}
		sets = append(sets, setting{"audit", "visible_days", "!!int", fmt.Sprint(c.VisibleDays)})
	}
	if c.MaxSize != "" {
		if err := ValidateMaxSize(c.MaxSize); err != nil {
			return nil, fmt.Errorf("apps.max_size %s", err.Error())
		}
		sets = append(sets, setting{"apps", "max_size", "!!str", c.MaxSize})
	}
	if len(sets) == 0 {
		return nil, errors.New("no policy setting to change")
	}
	return withSettings(b, sets, func(p *Policy) bool {
		return (c.RetainDays == 0 || p.Audit.RetainDays == c.RetainDays) &&
			(c.VisibleDays == 0 || p.Audit.VisibleDays == c.VisibleDays) &&
			(c.MaxSize == "" || p.Apps.MaxSize == c.MaxSize)
	})
}

// WithRetainDays returns the policy file b with audit.retain_days set to
// days, keeping the rest of the file as WithChange does.
func WithRetainDays(b []byte, days int) ([]byte, error) {
	if err := ValidateRetainDays(days); err != nil {
		return nil, fmt.Errorf("audit.retain_days %s", err.Error())
	}
	return WithChange(b, PolicyChange{RetainDays: days})
}

// WithVisibleDays returns the policy file b with audit.visible_days set
// to days, keeping the rest of the file as WithChange does. days must not
// be more than the file's audit.retain_days.
func WithVisibleDays(b []byte, days int) ([]byte, error) {
	if err := ValidateRetainDays(days); err != nil {
		return nil, fmt.Errorf("audit.visible_days %s", err.Error())
	}
	return WithChange(b, PolicyChange{VisibleDays: days})
}

// WithMaxSize returns the policy file b with apps.max_size set to size,
// keeping the rest of the file as WithChange does.
func WithMaxSize(b []byte, size string) ([]byte, error) {
	if err := ValidateMaxSize(size); err != nil {
		return nil, fmt.Errorf("apps.max_size %s", err.Error())
	}
	return WithChange(b, PolicyChange{MaxSize: size})
}

// setting is one scalar of policy.yaml: section.key, a value of tag.
type setting struct{ section, key, tag, value string }

// withSettings returns the policy file b with every setting set,
// everything else kept. ok checks the result holds them.
func withSettings(b []byte, sets []setting, ok func(*Policy) bool) ([]byte, error) {
	if _, err := ParsePolicy(b); err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("policy.yaml is not valid: %w", err)
	}
	if doc.Kind == 0 {
		// An empty file: a document holding one empty mapping.
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("policy.yaml is not valid: it must be a mapping of settings")
	}
	for _, st := range sets {
		m, err := mappingValue(doc.Content[0], st.section, yaml.MappingNode)
		if err != nil {
			return nil, err
		}
		n, err := mappingValue(m, st.key, yaml.ScalarNode)
		if err != nil {
			return nil, err
		}
		n.Tag, n.Value, n.Style = st.tag, st.value, 0
	}
	out, err := yaml.Marshal(&doc)
	if err != nil {
		return nil, fmt.Errorf("could not encode the policy: %w", err)
	}
	p, err := ParsePolicy(out)
	if err != nil {
		return nil, err
	}
	if !ok(p) {
		return nil, errors.New("could not set the new values in the policy")
	}
	return out, nil
}

// mappingValue is the value of key in the mapping m, added (empty, of
// kind) when m has no such key. A value of another kind is refused,
// except an empty one (audit: with nothing after it), which is replaced.
func mappingValue(m *yaml.Node, key string, kind yaml.Kind) (*yaml.Node, error) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value != key {
			continue
		}
		v := m.Content[i+1]
		if v.Kind == yaml.ScalarNode && v.Tag == "!!null" && kind == yaml.MappingNode {
			*v = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		}
		if v.Kind != kind {
			return nil, fmt.Errorf("policy.yaml is not valid: %s is not the kind of setting it should be", key)
		}
		return v, nil
	}
	k := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}
	v := &yaml.Node{Kind: kind}
	if kind == yaml.MappingNode {
		v.Tag = "!!map"
	}
	m.Content = append(m.Content, k, v)
	return v, nil
}

// The install modes and listen choices.
const (
	ModeDomain   = "domain"
	ModeIP       = "ip"
	ListenLocal  = "local"
	ListenPublic = "public"
)

// IPMode reports whether the install serves on an IP address, one port per
// door, rather than on names under a domain.
func (in *Install) IPMode() bool { return in.Mode == ModeIP }

// ListenPublicly reports whether, in IP mode, the ports open on the
// server's IP address rather than on 127.0.0.1.
func (in *Install) ListenPublicly() bool { return in.IPMode() && in.Listen == ListenPublic }

// BindIP is the one address IP mode's ports open on: 127.0.0.1, or the
// server's IP with listen: public. Empty in domain mode.
func (in *Install) BindIP() string { return BindIP(in.Mode, in.IP, in.Listen) }

// BindIP is the address IP mode's ports open on for this mode, IP and
// listen choice: 127.0.0.1 unless listen is public. Empty in domain mode.
func BindIP(mode, ip, listen string) string {
	switch {
	case mode != ModeIP:
		return ""
	case listen == ListenPublic:
		return ip
	}
	return "127.0.0.1"
}

// checkMode refuses a mode, IP or listen choice that does not fit together.
func (in *Install) checkMode() error {
	switch in.Mode {
	case "", ModeDomain:
		if in.IP != "" || in.Listen != "" {
			return errors.New("ip and listen are only for mode: ip")
		}
		if in.MovingFrom != "" {
			if err := ValidateDomain(in.MovingFrom); err != nil {
				return fmt.Errorf("movingFrom: %v", err)
			}
		}
		if in.CookieZone != "" {
			if err := ValidateCookieZone(in.CookieZone, in.Domain); err != nil {
				return fmt.Errorf("cookieZone: %v", err)
			}
		}
	case ModeIP:
		if in.Domain != "" || in.MovingFrom != "" || in.CookieZone != "" {
			return errors.New("mode: ip takes no domain and no cookie zone")
		}
		ip, err := ValidateIP(in.IP)
		if err != nil {
			return fmt.Errorf("ip: %v", err)
		}
		if ip != in.IP {
			return fmt.Errorf("ip: write %s as %s", in.IP, ip)
		}
		if in.Listen != "" {
			if err := ValidateListen(in.Listen); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("mode must be domain or ip (found %q)", in.Mode)
	}
	if c := in.Certificates; c != nil {
		if in.Mode == ModeIP {
			return errors.New("certificates: IP mode has no names, so no certificates")
		}
		if err := ValidateDNSProvider(c.DNSProvider); err != nil {
			return fmt.Errorf("certificates.dnsProvider: %v", err)
		}
		if !DNSProviderTakesToken(c.DNSProvider) {
			if c.TokenFile != "" {
				return fmt.Errorf("certificates.tokenFile: the %s DNS provider takes no token file; remove the line", c.DNSProvider)
			}
			return nil
		}
		if !filepath.IsAbs(c.TokenFile) && !strings.HasPrefix(c.TokenFile, "/") {
			return fmt.Errorf("certificates.tokenFile must be a full path, like /etc/hatchyard/dns-token (found %q)", c.TokenFile)
		}
	}
	return nil
}

// ValidateIP accepts one IP address for IP mode and returns it in its
// usual form (an IPv4 address written as IPv6 becomes plain IPv4). It
// refuses an address that means every address (0.0.0.0, ::), a multicast
// address and one with a zone.
func ValidateIP(s string) (string, error) {
	ip := net.ParseIP(s)
	if ip == nil || strings.Contains(s, "%") {
		return "", fmt.Errorf("%q is not an IP address; give this server's own address, like 203.0.113.10", s)
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsUnspecified() {
		return "", fmt.Errorf("%s means every address on the server; give this server's own address, like 203.0.113.10", ip)
	}
	if ip.IsMulticast() {
		return "", fmt.Errorf("%s is a multicast address; give this server's own address, like 203.0.113.10", ip)
	}
	return ip.String(), nil
}

// ValidateListen accepts local or public.
func ValidateListen(s string) error {
	if s == ListenLocal || s == ListenPublic {
		return nil
	}
	return fmt.Errorf("listen must be local (127.0.0.1 only, the default) or public (the server's IP address), not %q", s)
}

// IsIP reports whether s is a bare IP address, which up takes as IP mode.
func IsIP(s string) bool { return net.ParseIP(s) != nil }

// LocalDomain is the stack domain of the Docker edition's local mode: apps
// answer at <name>.localhost on this computer only, which browsers send to
// 127.0.0.1 by themselves (RFC 6761).
const LocalDomain = "localhost"

// ValidateStackDomain accepts the domain apps are named under: a domain
// ValidateDomain accepts, or LocalDomain. It is for app hosts only; every
// place that asks for a public name (certificates, custom domains, up
// --domain) keeps ValidateDomain.
func ValidateStackDomain(s string) error {
	if s == LocalDomain {
		return nil
	}
	return ValidateDomain(s)
}

// ValidateDomain accepts a lower-case RFC 1123 hostname with at least two
// labels. A bare IP address is not a domain: up runs in IP mode for it.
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

// acmeForbiddenMailDomains are the domains Let's Encrypt refuses by name
// in an account's contact address (Boulder's forbiddenMailDomains in
// policy/pa.go: the RFC 2606 example domains, which people copy from
// examples and which never receive mail).
var acmeForbiddenMailDomains = map[string]bool{
	"example.com": true,
	"example.net": true,
	"example.org": true,
}

// acmeReservedTLDs are the RFC 2606 and RFC 6761 reserved top-level names,
// plus .local (RFC 6762). None is a public suffix, so Let's Encrypt's
// domain check refuses an address under any of them.
var acmeReservedTLDs = map[string]bool{
	"example":   true,
	"test":      true,
	"invalid":   true,
	"localhost": true,
	"local":     true,
}

// ValidateACMEEmail accepts the addresses ValidateEmail accepts, except
// those Let's Encrypt refuses as an account contact: an address at
// example.com, example.net or example.org, under a reserved top-level name
// (.example, .test, .invalid, .localhost, .local), at a name with no dot
// such as localhost, or at an IP address. Checking it first means
// hatchyard refuses before it changes anything, rather than certificates
// failing after the install has started.
func ValidateACMEEmail(s string) error {
	if err := ValidateEmail(s); err != nil {
		return err
	}
	domain := strings.ToLower(s[strings.LastIndex(s, "@")+1:])
	refused := fmt.Errorf("%q is at %s, a domain Let's Encrypt refuses for contact addresses, so the certificates would fail. Use an address at a domain where you receive mail", s, domain)
	if strings.HasPrefix(domain, "[") || IsIP(domain) || acmeForbiddenMailDomains[domain] {
		return refused
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 || acmeReservedTLDs[labels[len(labels)-1]] {
		return refused
	}
	return nil
}
