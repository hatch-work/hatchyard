package recipes

import (
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/config"
)

// Inputs is everything an install adds to a recipe.
type Inputs struct {
	// App is the app's name, a DNS label; its objects are named after it
	// (the generator refuses a name that makes any object name too long).
	// A dependency's app name is DependencyApp(consumer, alias).
	App string
	// InstallID is a random value the engine makes once per app (with
	// NewInstallID) and keeps. It keys the config hash on the pods, so the
	// hash says nothing about the values behind it.
	InstallID string
	Namespace string
	Domain    string
	Size      string // small, medium or large
	// Config holds the user's values; sizes and defaults fill the rest.
	Config map[string]string
	// Secrets holds the generated secrets, by name. The engine makes them
	// once with NewSecrets and keeps them.
	Secrets map[string]string
	// Settings holds the values of the secret settings (config with
	// secret: true), by name. They never come in Config.
	Settings map[string]string
	// Creds holds the bound credentials: need as -> field -> value.
	Creds map[string]map[string]string
	// Deps holds the exports of the required apps: requires as -> export.
	Deps map[string]map[string]Export
	// Image is the image the engine built, for recipes with source.build.
	Image string
	// Prefixes overrides host prefixes by port name, for a second install
	// of the same recipe on one domain. The gateway picks them once, when
	// it records the app (ChoosePrefixes), and keeps them on its record.
	Prefixes map[string]string
	// ExtraHosts are domains of the app's own (www.example.org), served by
	// its first public port beside the names Hatchyard gives it. Each is
	// checked with CheckExtraHost against Domain.
	ExtraHosts []string
	// Login is the app's sign-in client while personal sign-in is on
	// (client_id, client_secret, issuer), nil while it is off. With it,
	// the recipe's login.env is added over run.env, all of it secret.
	Login map[string]string
}

// Export is one resolved export. Secret is true when it was made from a
// secret, so consumers keep it in their Secret.
type Export struct {
	Value  string
	Secret bool
}

// EnvVar is one environment variable. Secret values go to the app's
// Secret, the others to its ConfigMap.
type EnvVar struct {
	Name   string
	Value  string
	Secret bool
}

// CredFile is a credential field mounted read-only at Path. Key is its key
// in the app's Secret.
type CredFile struct {
	Path  string
	Key   string
	Value string
}

// ResolvedHost is a public hostname for one port.
type ResolvedHost struct {
	Host   string
	Port   string
	Number int
	// Extra marks a domain of the app's own (Inputs.ExtraHosts).
	Extra bool
}

// ResolvedVolume is a volume with a concrete size.
type ResolvedVolume struct {
	Name string
	Path string
	Size string
}

// Resolved is a recipe with a size, config, secrets, credentials and
// dependency exports applied: every value concrete. The generator reads
// only this.
type Resolved struct {
	Recipe    *Recipe
	App       string
	Namespace string
	Domain    string
	Size      string
	InstallID string

	Image        string
	RunsAsRoot   bool
	Command      []string
	Args         []string
	User         int64
	Env          []EnvVar // sorted by name
	Files        []CredFile
	Ports        []Port
	Hosts        []ResolvedHost
	Volumes      []ResolvedVolume
	Tmp          []string // always starts with /tmp
	ReadOnlyRoot bool
	Replicas     int
	CPU          string
	Memory       string
	Reserve      string // memory the server holds for the app; empty is half of Memory
	Ephemeral    string // scratch disk: tmp dirs, writable root and logs

	Health          Health
	StartSeconds    int
	IntervalSeconds int

	Strategy string            // bluegreen or recreate
	Config   map[string]string // effective config values, secret settings left out
	Settings map[string]string // secret settings: they go only to the Secret
	Secrets  map[string]string // generated secrets, kept in the Secret
	Exports  map[string]Export

	// lookup resolves a reference to the app's values, for the bootstrap.
	lookup func(Ref) (string, bool, error)
}

// Defaults for health timing.
const (
	DefaultStart    = 60 * time.Second
	DefaultInterval = 10 * time.Second
)

var dnsLabelRe = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// DependencyApp is the app name of the dependency installed as alias for
// app: <app>-d-<alias>. The "-d-" part keeps its objects apart from the
// consumer's (<app>-env, <app>-preview, <app>-v-<volume>, <app>-h-<port>).
func DependencyApp(app, alias string) string { return app + "-d-" + alias }

// Resolve applies in to r. r must come from Load or Parse.
func Resolve(r *Recipe, in Inputs) (*Resolved, error) {
	if !dnsLabelRe.MatchString(in.App) {
		return nil, fmt.Errorf("app name %q must be lower-case letters, digits and dashes, starting with a letter", in.App)
	}
	if in.InstallID == "" {
		return nil, errors.New("the app has no install id; make one once with NewInstallID and keep it")
	}
	if !labelOK(in.Namespace) || in.Namespace[0] < 'a' {
		return nil, fmt.Errorf("namespace %q is not a DNS label", in.Namespace)
	}
	if in.Namespace == "hatchyard" || in.Namespace == "default" || strings.HasPrefix(in.Namespace, "kube-") {
		return nil, fmt.Errorf("%s is a namespace Hatchyard or Kubernetes uses for itself", in.Namespace)
	}
	if err := config.ValidateStackDomain(in.Domain); err != nil {
		return nil, err
	}
	size, ok := r.Sizes[in.Size]
	if !ok {
		return nil, fmt.Errorf("%s has no size %q; it has %s", r.Name, in.Size, strings.Join(r.sizeList(), ", "))
	}
	out := &Resolved{
		Recipe: r, App: in.App, Namespace: in.Namespace, Domain: in.Domain, Size: in.Size, InstallID: in.InstallID,
		ReadOnlyRoot: r.Run.ReadOnlyRoot, RunsAsRoot: r.RunsAsRoot(),
		CPU: size.CPU, Memory: size.Memory, Reserve: size.Reserve, Ephemeral: r.EphemeralOf(in.Size), Health: r.Health, Strategy: r.Strategy(),
		Ports: append([]Port(nil), r.Run.Ports...),
	}
	if r.Run.User != nil {
		out.User = *r.Run.User
	}
	out.Replicas = max(r.Run.Replicas, 1)

	// Image.
	switch {
	case r.Source.Image != "":
		out.Image = r.Source.Image
	case in.Image != "":
		if !imageRe.MatchString(in.Image) {
			return nil, fmt.Errorf("the built image %q is not pinned by digest", in.Image)
		}
		out.Image = in.Image
	default:
		return nil, fmt.Errorf("%s is built from git; build it first and pass the image by digest", r.Name)
	}

	// Config: user, then size, then default.
	for k := range in.Config {
		c, ok := r.Config[k]
		if !ok {
			return nil, fmt.Errorf("%s has no config %q", r.Name, k)
		}
		if c.Secret {
			return nil, fmt.Errorf("config %s is secret and must come with the app's secret settings, not its config", k)
		}
	}
	for k := range in.Settings {
		if !r.Config[k].Secret {
			return nil, fmt.Errorf("%s has no secret setting %q", r.Name, k)
		}
	}
	out.Config, out.Settings = map[string]string{}, map[string]string{}
	for _, name := range r.ConfigOrder {
		c := r.Config[name]
		if c.Secret {
			v, ok := in.Settings[name]
			if !ok || v == "" {
				return nil, fmt.Errorf("the secret setting %s needs a value", name)
			}
			if err := checkValue(c, v); err != nil {
				return nil, fmt.Errorf("the secret setting %s does not fit its rules", name)
			}
			out.Settings[name] = v
			continue
		}
		v, ok := in.Config[name]
		if !ok {
			v, ok = size.Config[name]
		}
		if !ok && c.Default != nil {
			v, ok = *c.Default, true
		}
		if !ok {
			return nil, fmt.Errorf("config %s needs a value", name)
		}
		if err := checkValue(c, v); err != nil {
			return nil, fmt.Errorf("config %s: %v", name, err)
		}
		out.Config[name] = v
	}

	// Generated secrets.
	out.Secrets = map[string]string{}
	for _, s := range r.Secrets {
		v := in.Secrets[s.Name]
		if v == "" {
			return nil, fmt.Errorf("secret %s has no value; make it once with NewSecrets and keep it", s.Name)
		}
		out.Secrets[s.Name] = v
	}

	// Hosts.
	first := true
	for _, p := range r.Run.Ports {
		if !p.Public {
			continue
		}
		prefix := hostPrefix(r, in.App, in.Prefixes, p, first)
		if !labelOK(prefix) {
			return nil, fmt.Errorf("host prefix %q is not a DNS label", prefix)
		}
		// A second lock behind the validator: the prefix may come from the
		// app name or the install, which the validator never saw.
		if IsReservedHost(prefix) {
			return nil, fmt.Errorf("%s.%s is a host Hatchyard keeps for itself; choose another app name or prefix", prefix, in.Domain)
		}
		first = false
		out.Hosts = append(out.Hosts, ResolvedHost{Host: prefix + "." + in.Domain, Port: p.Name, Number: p.Port})
	}
	// Domains of the app's own go to its first public port.
	if len(in.ExtraHosts) > 0 {
		if len(out.Hosts) == 0 {
			return nil, fmt.Errorf("%s has no public port, so it cannot have a domain of its own", r.Name)
		}
		if err := CheckExtraHosts(in.ExtraHosts, in.Domain); err != nil {
			return nil, err
		}
		first := out.Hosts[0]
		for _, h := range in.ExtraHosts {
			for _, have := range out.Hosts {
				if have.Host == h {
					return nil, fmt.Errorf("%s is listed twice", h)
				}
			}
			out.Hosts = append(out.Hosts, ResolvedHost{Host: h, Port: first.Port, Number: first.Number, Extra: true})
		}
	}

	// Credentials present?
	for _, n := range r.Needs {
		vals, ok := in.Creds[n.As]
		if !ok {
			if n.Optional {
				continue
			}
			return nil, fmt.Errorf("%s needs a %s credential (%s); bind one before installing", r.Name, n.Type, n.As)
		}
		for _, f := range needFields(n) {
			if _, ok := vals[f]; !ok {
				return nil, fmt.Errorf("the %s credential bound as %s has no %s", n.Type, n.As, f)
			}
		}
	}
	for _, q := range r.Requires {
		if _, ok := in.Deps[q.As]; !ok {
			return nil, fmt.Errorf("%s requires %s (%s); install it first and pass its exports", r.Name, q.Recipe, q.As)
		}
	}

	lookup := func(ref Ref) (string, bool, error) {
		switch ref.Kind {
		case "config":
			if v, ok := out.Settings[ref.Path[0]]; ok {
				return v, true, nil
			}
			v, ok := out.Config[ref.Path[0]]
			if !ok {
				return "", false, fmt.Errorf("%s is not declared", ref)
			}
			return v, false, nil
		case "secret":
			v, ok := out.Secrets[ref.Path[0]]
			if !ok {
				return "", false, fmt.Errorf("%s is not declared", ref)
			}
			return v, true, nil
		case "cred":
			n, ok := r.need(ref.Path[0])
			if !ok {
				return "", false, fmt.Errorf("%s is not declared", ref)
			}
			vals, ok := in.Creds[ref.Path[0]]
			if !ok && n.Optional {
				return "", true, nil
			}
			v, ok := vals[ref.Path[1]]
			if !ok {
				return "", false, fmt.Errorf("%s: the bound credential has no %s", ref, ref.Path[1])
			}
			return v, true, nil
		case "dep":
			e, ok := in.Deps[ref.Path[0]][ref.Path[1]]
			if !ok {
				return "", false, fmt.Errorf("%s: the dependency exports no %s", ref, ref.Path[1])
			}
			return e.Value, e.Secret, nil
		case "size":
			switch ref.Path[0] {
			case "cpu":
				return size.CPU, false, nil
			case "memory":
				return size.Memory, false, nil
			default:
				if size.Storage == "" {
					return "", false, fmt.Errorf("size %s has no storage", in.Size)
				}
				return size.Storage, false, nil
			}
		case "app":
			switch ref.Path[0] {
			case "name":
				return in.App, false, nil
			case "namespace":
				return in.Namespace, false, nil
			case "host", "url":
				if len(out.Hosts) == 0 {
					return "", false, fmt.Errorf("%s: the app has no public port", ref)
				}
				if ref.Path[0] == "url" {
					return "https://" + out.Hosts[0].Host, false, nil
				}
				return out.Hosts[0].Host, false, nil
			}
		case "login":
			if in.Login == nil {
				return "", false, fmt.Errorf("%s: personal sign-in is off", ref)
			}
			if ref.Path[0] == LoginDiscoveryURL {
				if in.Login[LoginIssuer] == "" {
					return "", false, fmt.Errorf("%s: the sign-in client has no issuer", ref)
				}
				return in.Login[LoginIssuer] + "/.well-known/openid-configuration", true, nil
			}
			v := in.Login[ref.Path[0]]
			if v == "" {
				return "", false, fmt.Errorf("%s: the sign-in client has no %s", ref, ref.Path[0])
			}
			return v, true, nil
		}
		return "", false, fmt.Errorf("%s is not a reference a recipe can use", ref)
	}
	out.lookup = lookup
	plain := func(what, s string) (string, error) {
		v, secret, err := expand(s, lookup)
		if err != nil {
			return "", fmt.Errorf("%s: %w", what, err)
		}
		if secret {
			return "", fmt.Errorf("%s would show a secret in the pod spec", what)
		}
		return v, nil
	}

	for i, c := range r.Run.Command {
		v, err := plain(fmt.Sprintf("run.command[%d]", i), c)
		if err != nil {
			return nil, err
		}
		out.Command = append(out.Command, v)
	}
	for i, a := range r.Run.Args {
		v, err := plain(fmt.Sprintf("run.args[%d]", i), a)
		if err != nil {
			return nil, err
		}
		out.Args = append(out.Args, v)
	}

	// Environment.
	add := func(name, value string, secret bool) {
		out.Env = append(out.Env, EnvVar{Name: name, Value: value, Secret: secret})
	}
	for _, k := range sortedKeys(r.Run.Env) {
		v, secret, err := expand(r.Run.Env[k], lookup)
		if err != nil {
			return nil, fmt.Errorf("run.env.%s: %w", k, err)
		}
		add(k, v, secret)
	}
	for _, name := range r.ConfigOrder {
		if e := r.Config[name].Env; e != "" {
			if v, ok := out.Settings[name]; ok {
				add(e, v, true)
			} else {
				add(e, out.Config[name], false)
			}
		}
	}
	for _, s := range r.Secrets {
		if s.Env != "" {
			add(s.Env, out.Secrets[s.Name], true)
		}
	}
	for _, n := range r.Needs {
		vals, ok := in.Creds[n.As]
		if !ok {
			continue // optional and not bound
		}
		for _, k := range sortedKeys(n.Env) {
			add(k, vals[n.Env[k]], true)
		}
		for i, fp := range sortedKeys(n.Files) {
			out.Files = append(out.Files, CredFile{Path: fp, Key: fmt.Sprintf("file.%s.%d", n.As, i), Value: vals[n.Files[fp]]})
		}
	}
	for _, q := range r.Requires {
		for _, k := range sortedKeys(q.Env) {
			v, secret, err := expand(q.Env[k], lookup)
			if err != nil {
				return nil, fmt.Errorf("requires.%s.env.%s: %w", q.As, k, err)
			}
			add(k, v, secret)
		}
	}
	// Personal sign-in: login.env, over anything run.env set under the
	// same name (sign-up off, for one), and always into the Secret.
	if in.Login != nil && r.LoginMethod() == LoginOIDC {
		for _, k := range sortedKeys(r.Login.Env) {
			v, _, err := expand(r.Login.Env[k], lookup)
			if err != nil {
				return nil, fmt.Errorf("login.env.%s: %w", k, err)
			}
			out.Env = slices.DeleteFunc(out.Env, func(e EnvVar) bool { return e.Name == k })
			add(k, v, true)
		}
	}
	sort.SliceStable(out.Env, func(i, j int) bool { return out.Env[i].Name < out.Env[j].Name })
	for i := 1; i < len(out.Env); i++ {
		if out.Env[i].Name == out.Env[i-1].Name {
			return nil, fmt.Errorf("environment variable %s is set more than once", out.Env[i].Name)
		}
	}
	sort.Slice(out.Files, func(i, j int) bool { return out.Files[i].Path < out.Files[j].Path })

	// Volumes and tmp.
	for _, v := range r.Run.Volumes {
		sz := v.Size
		if sz == "${size.storage}" {
			if size.Storage == "" {
				return nil, fmt.Errorf("volume %s uses ${size.storage}, but size %s has none", v.Name, in.Size)
			}
			sz = size.Storage
		}
		out.Volumes = append(out.Volumes, ResolvedVolume{Name: v.Name, Path: v.Path, Size: sz})
	}
	out.Tmp = []string{"/tmp"}
	for _, t := range r.Run.Tmp {
		if t != "/tmp" {
			out.Tmp = append(out.Tmp, t)
		}
	}

	// Health timing.
	start, interval := DefaultStart, DefaultInterval
	if r.Health.Start != "" {
		start, _ = time.ParseDuration(r.Health.Start)
	}
	if r.Health.Interval != "" {
		interval, _ = time.ParseDuration(r.Health.Interval)
	}
	out.StartSeconds = int(start / time.Second)
	out.IntervalSeconds = max(int(interval/time.Second), 1)

	// Exports.
	out.Exports = map[string]Export{}
	for _, k := range sortedKeys(r.Exports) {
		v, secret, err := expand(r.Exports[k], lookup)
		if err != nil {
			return nil, fmt.Errorf("exports.%s: %w", k, err)
		}
		out.Exports[k] = Export{Value: v, Secret: secret}
	}
	return out, nil
}

func needFields(n Need) []string {
	var out []string
	for _, k := range sortedKeys(n.Env) {
		out = append(out, n.Env[k])
	}
	for _, k := range sortedKeys(n.Files) {
		out = append(out, n.Files[k])
	}
	return out
}

func labelOK(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func (r *Recipe) sizeList() []string {
	var out []string
	for _, s := range SizeNames {
		if _, ok := r.Sizes[s]; ok {
			out = append(out, s)
		}
	}
	return out
}

// NewInstallID makes a random install id for Inputs.InstallID.
func NewInstallID() (string, error) {
	var b strings.Builder
	for range 32 {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(secretAlphabet))))
		if err != nil {
			return "", errors.New("could not make an install id: " + err.Error())
		}
		b.WriteByte(secretAlphabet[n.Int64()])
	}
	return b.String(), nil
}

const secretAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// NewSecrets returns have plus a random value for every declared secret
// have lacks. Values are letters and digits, so they are safe in URLs.
func NewSecrets(r *Recipe, have map[string]string) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range have {
		out[k] = v
	}
	for _, s := range r.Secrets {
		if out[s.Name] != "" {
			continue
		}
		v, err := randomText(s.Length)
		if err != nil {
			return nil, err
		}
		out[s.Name] = v
	}
	return out, nil
}

// randomText is n random letters and digits.
func randomText(n int) (string, error) {
	var b strings.Builder
	for range n {
		i, err := rand.Int(rand.Reader, big.NewInt(int64(len(secretAlphabet))))
		if err != nil {
			return "", errors.New("could not make a random secret: " + err.Error())
		}
		b.WriteByte(secretAlphabet[i.Int64()])
	}
	return b.String(), nil
}
