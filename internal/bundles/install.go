package bundles

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/tools/openapi"
)

const (
	// addSteps is how many steps Add logs.
	addSteps = 7
	// helmTimeout bounds a chart install or upgrade, including its wait.
	helmTimeout = 15 * time.Minute
	// setupTimeout bounds the setup job.
	setupTimeout = 15 * time.Minute
	// defaultHealthTimeout is used when the manifest sets no health.timeout.
	defaultHealthTimeout = 10 * time.Minute
	// defaultHealthPoll is how often the health address is tried.
	defaultHealthPoll = 5 * time.Second
	// healthAttempt bounds one try of the health address.
	healthAttempt = 10 * time.Second
	// cleanupTimeout bounds removing the setup objects after a failure.
	cleanupTimeout = time.Minute
	// maxSpec caps the OpenAPI document the installer reads.
	maxSpec = 20 << 20
	// setupOutputSecret is the Secret a setup job writes its outputs to.
	setupOutputSecret = "hatchyard-setup-output"
	// secretAlphabet is what generated secrets are made of. It is a contract:
	// setup scripts put these values into JSON and curl configs unescaped.
	secretAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
)

// InstallLock is the name of the one lock Add and Remove take.
const InstallLock = "install"

// ErrLocked is what an Installer's Lock returns, wrapped or not, when another
// command holds the bundle's lock.
var ErrLocked = errors.New("the bundle is locked by another hatchyard command")

// Installer puts bundles onto the cluster and registers them with the
// gateway. Every secret goes to the gateway's store; none is logged or put in
// an error.
type Installer struct {
	Kube    Kube
	Helm    Helm
	GW      Gateway
	Catalog *Catalog
	// HTTP reads health addresses and OpenAPI documents. Nil uses a client
	// with a 30 second timeout.
	HTTP *http.Client
	// Policy is the install's policy, read by {{ .Policy "dotted.path" }}.
	// Nil means the defaults.
	Policy *config.Policy
	// Log gets one line per step: step is "[n/7]", msg plain words.
	Log func(step, msg string)
	// Lock takes the named lock, or returns ErrLocked when another command
	// holds it. Add and Remove take the one installer-wide lock
	// (InstallLock) for their whole run, so adding a bundle cannot race
	// removing one it requires; Helm's recovery of a pending release relies
	// on it too.
	Lock func(name string) (unlock func(), err error)

	// healthPoll is how often the health address is tried; 0 is 5 s.
	healthPoll time.Duration
}

// Target is where and how a bundle is installed.
type Target struct {
	Domain, Email string
	// IngressClass overrides the manifest's install.ingressClass.
	IngressClass string
	// Wildcard is Domain when wildcard certificates (DNS-01) are on: the
	// bundle's hosts share the domain's one certificate. Empty means one
	// certificate per host.
	Wildcard string
	// Set holds the --set values.
	Set map[string]string
	// Rotate makes the setup job issue every output again, also those the
	// gateway holds already. Without it the job makes only missing outputs
	// and leaves the existing ones alone.
	Rotate bool
}

// NotAnsweringError is a bundle that installed but whose health address did
// not answer in time, most often because DNS does not point at the machine
// yet. Its message says what to do.
type NotAnsweringError struct {
	Bundle, Host string
}

func (e *NotAnsweringError) Error() string {
	return fmt.Sprintf("%s is installed but https://%s does not answer yet. Point %s at this machine's public IP address, wait a few minutes, then run: hatchyard add %s",
		e.Bundle, e.Host, e.Host, e.Bundle)
}

// step is one numbered install or remove step.
type step struct {
	words string
	run   func() error
}

// Add installs the bundle name from the catalog, or brings an installed one
// up to date. installed lists the bundles already installed; every bundle
// name requires must be among them. It is safe to run again after any
// failure: secrets are kept, and the setup job runs only while one of its
// outputs is missing, making only the missing ones (t.Rotate: all of them).
func (in *Installer) Add(ctx context.Context, name string, t Target, installed []string) error {
	m, files, err := in.catalog().Get(name)
	if err != nil {
		return err
	}
	unlock, err := in.lock()
	if err != nil {
		return err
	}
	defer unlock()

	for _, dep := range m.Requires {
		if !slices.Contains(installed, dep) {
			return fmt.Errorf("%s needs %s installed first. Run: hatchyard add %s", name, dep, dep)
		}
	}
	if err := config.ValidateDomain(t.Domain); err != nil {
		return err
	}
	r := &addRun{in: in, ctx: ctx, m: m, files: files, t: t}
	r.d = in.data(ctx, m, t, r.keep)
	d := r.d
	if !ValidIngressClass(d.IngressClass) {
		return fmt.Errorf("invalid ingress class %q: use lowercase letters, digits and '-', at most 63 characters", d.IngressClass)
	}
	healthWords := "check that https://" + d.Host + " answers"
	if m.Internal() {
		// A cluster-only bundle has no host: there is nothing to try.
		healthWords = "check the web address"
	}
	steps := []step{
		{"create namespace " + m.Name, r.namespace},
		{"create the secrets", r.secrets},
		{"install " + m.Name, r.install},
		{"wait until " + m.Name + " is ready", r.ready},
		{setupWords, r.setup},
		{healthWords, r.health},
		{"register the tools with the gateway", r.tools},
	}
	pastSetup := false
	for i, s := range steps {
		in.log(i+1, len(steps), s.words)
		if err := s.run(); err != nil {
			var na *NotAnsweringError
			if errors.As(err, &na) {
				return err // it already says what to do
			}
			return &stepError{
				msg:       r.scrub(fmt.Sprintf("step %d (%s) failed: %v. It is safe to run hatchyard add %s again.", i+1, s.words, err, name)),
				err:       &scrubbedError{msg: r.scrub(err.Error()), orig: err},
				pastSetup: pastSetup,
			}
		}
		pastSetup = pastSetup || s.words == setupWords
	}
	return nil
}

// setupWords names the setup step.
const setupWords = "run the setup job"

// PastSetup reports whether the Add that returned err failed after its setup
// step had finished. Under Target.Rotate the new outputs are then stored and
// the old ones revoked, so what reads them must be refreshed. A bundle that
// does not answer (NotAnsweringError) is past its setup step.
func PastSetup(err error) bool {
	var na *NotAnsweringError
	if errors.As(err, &na) {
		return true
	}
	var se *stepError
	return errors.As(err, &se) && se.pastSetup
}

// RenderHash is the SHA-256 (hex) of what the bundle's templates render to
// for t: every file the manifest renders, in order, then the Ingress made
// from its hosts. The installer stores it after an apply; when it differs
// the next time, the settings (the policy, --set values, secrets read by
// the templates) have changed since. It reads the gateway only.
func (in *Installer) RenderHash(ctx context.Context, name string, t Target) (string, error) {
	m, files, err := in.catalog().Get(name)
	if err != nil {
		return "", err
	}
	d := in.data(ctx, m, t, nil)
	h := sha256.New()
	for _, p := range m.RenderedFiles() {
		b, err := renderBundleFile(m, files, p, d)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s %d\n", p, len(b))
		h.Write(b)
	}
	routes, err := hostIngresses(m, d.Domain, d.IngressClass, d.Wildcard)
	if err != nil {
		return "", err
	}
	h.Write(routes)
	// A gateway key whose grants are not the declared ones counts as a
	// changed setting, so hatchyard upgrade applies and makes it again.
	if hasKeys(m) {
		keys, err := in.GW.ListKeys(ctx)
		if err != nil {
			return "", err
		}
		for _, s := range m.Secrets {
			if len(s.Grants) > 0 && !keyCurrent(keys, m.Name+"-"+s.Name, s.Grants) {
				fmt.Fprintf(h, "key %s-%s is not current\n", m.Name, s.Name)
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Restart makes the pods of an installed bundle again, so they read their
// Secrets and env vars afresh: every Deployment and StatefulSet in the
// bundle's namespace is rolled.
func (in *Installer) Restart(ctx context.Context, name string) error {
	if _, _, err := in.catalog().Get(name); err != nil {
		return err
	}
	unlock, err := in.lock()
	if err != nil {
		return err
	}
	defer unlock()
	return in.Kube.RestartWorkloads(ctx, name)
}

// stepError is a failed step. Its message has every secret value the run
// handled replaced, in case a lower layer quoted one. Unwrap gives a
// scrubbed copy of the cause.
type stepError struct {
	msg string
	err error
	// pastSetup: the setup step had finished before this one failed.
	pastSetup bool
}

func (e *stepError) Error() string { return e.msg }
func (e *stepError) Unwrap() error { return e.err }

// scrubbedError is a cause with its message scrubbed. It does not unwrap,
// so no unscrubbed text can be reached through it, but errors.Is still finds
// the sentinels the original wraps.
type scrubbedError struct {
	msg  string
	orig error
}

func (e *scrubbedError) Error() string        { return e.msg }
func (e *scrubbedError) Is(target error) bool { return errors.Is(e.orig, target) }

// Remove uninstalls the bundle and unregisters its tools. Its data (volumes,
// namespace, stored secrets) is kept unless purge is set; its gateway keys
// are revoked either way, and a later Add makes fresh ones. installed lists the
// bundles currently installed; Remove refuses while one of them requires
// this bundle.
func (in *Installer) Remove(ctx context.Context, name string, purge bool, installed []string) error {
	m, files, err := in.catalog().Get(name)
	if err != nil {
		return err
	}
	unlock, err := in.lock()
	if err != nil {
		return err
	}
	defer unlock()

	others := append([]string(nil), installed...)
	sort.Strings(others)
	for _, o := range others {
		if o == name {
			continue
		}
		if om := in.catalog().manifests[o]; om != nil && slices.Contains(om.Requires, name) {
			return fmt.Errorf("%s uses %s. Remove %s first.", o, name, o)
		}
	}

	steps := []step{
		{"uninstall " + name, func() error { return in.uninstall(ctx, m, files) }},
		{"unregister the tools of " + name, func() error {
			if err := in.GW.DeleteBundle(ctx, name); err != nil && !errors.Is(err, client.ErrNotFound) {
				return err
			}
			return nil
		}},
	}
	if !purge && hasKeys(m) {
		steps = append(steps, step{"revoke the gateway keys of " + name, func() error { return in.revokeKeys(ctx, m) }})
	}
	if purge {
		steps = append(steps,
			step{"delete the data of " + name, func() error {
				if err := in.Kube.DeletePVCs(ctx, name); err != nil {
					return err
				}
				return in.Kube.DeleteNamespace(ctx, name)
			}},
			step{"delete the secrets of " + name, func() error { return in.purgeSecrets(ctx, m) }},
		)
	}
	again := "hatchyard remove " + name
	if purge {
		again += " --purge"
	}
	for i, s := range steps {
		in.log(i+1, len(steps), s.words)
		if err := s.run(); err != nil {
			return fmt.Errorf("step %d (%s) failed: %w. It is safe to run %s again.", i+1, s.words, err, again)
		}
	}
	return nil
}

// Health waits until the bundle's health address answers, up to its
// health.timeout. When it does not, the error is a *NotAnsweringError.
func (in *Installer) Health(ctx context.Context, name string, t Target) error {
	m, _, err := in.catalog().Get(name)
	if err != nil {
		return err
	}
	if err := config.ValidateDomain(t.Domain); err != nil {
		return err
	}
	return in.waitHealthy(ctx, m, in.data(ctx, m, t, nil))
}

// systemNamespaces belong to Hatchyard or Kubernetes.
var systemNamespaces = []string{"default", "hatchyard", "kube-node-lease", "kube-public", "kube-system"}

// protectedNamespaces are the namespaces no cluster access may touch: the
// system ones and every bundle's in the catalog, sorted.
func (in *Installer) protectedNamespaces() []string {
	out := append(slices.Clone(systemNamespaces), in.catalog().Names()...)
	sort.Strings(out)
	return slices.Compact(out)
}

func (in *Installer) catalog() *Catalog {
	if in.Catalog == nil {
		return &Catalog{}
	}
	return in.Catalog
}

func (in *Installer) lock() (func(), error) {
	if in.Lock == nil {
		return nil, errors.New("the installer was started without a lock; this is a bug in hatchyard")
	}
	unlock, err := in.Lock(InstallLock)
	if errors.Is(err, ErrLocked) {
		return nil, errors.New("another hatchyard command is already running; wait for it to finish")
	}
	if err != nil {
		return nil, fmt.Errorf("could not take the installer lock: %w", err)
	}
	if unlock == nil {
		unlock = func() {}
	}
	return unlock, nil
}

func (in *Installer) log(n, total int, msg string) {
	if in.Log != nil {
		in.Log(fmt.Sprintf("[%d/%d]", n, total), msg)
	}
}

func (in *Installer) httpClient() *http.Client {
	if in.HTTP != nil {
		return in.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// hostFor is the bundle's public host: its first hosts entry, or its name,
// under the install domain.
func hostFor(m *Manifest, domain string) string {
	name := m.Name
	if len(m.Hosts) > 0 && m.Hosts[0].Name != "" {
		name = m.Hosts[0].Name
	}
	return name + "." + domain
}

// declaredSecrets is every secret name the bundle may read with .Secret.
func declaredSecrets(m *Manifest) []string {
	var out []string
	for _, s := range m.Secrets {
		out = append(out, s.Name)
	}
	if m.Setup != nil {
		out = append(out, m.Setup.Outputs...)
	}
	return out
}

// data is what the bundle's templates are filled in with. Secrets are read
// from the gateway when a template asks for them; seen, when set, is told
// each value read.
func (in *Installer) data(ctx context.Context, m *Manifest, t Target, seen func(string)) Data {
	if seen == nil {
		seen = func(string) {}
	}
	class := t.IngressClass
	if class == "" {
		class = m.Install.IngressClass
	}
	if class == "" {
		class = DefaultIngressClass
	}
	declared := declaredSecrets(m)
	return Data{
		Domain: t.Domain, Host: hostFor(m, t.Domain), Email: t.Email, Set: t.Set,
		IngressClass: class, Wildcard: t.Wildcard,
		Secrets: func(name string) (string, error) {
			if !slices.Contains(declared, name) {
				return "", fmt.Errorf("%s does not declare it in secrets or setup.outputs", m.Name)
			}
			v, err := in.readSecret(ctx, m.Name, name)
			seen(v)
			return v, err
		},
		Shared: func(b, n string) (string, error) {
			v, err := in.sharedFor(ctx, m)(b, n)
			seen(v)
			return v, err
		},
		Policy: in.policyValue,
		RegistryCert: func() (string, error) {
			rc, ok := in.GW.(RegistryCerts)
			if !ok {
				return "", errors.New("this gateway client cannot give the registry certificate")
			}
			return rc.RegistryCert(ctx)
		},
		Signin: in.signinFor(ctx, m),
	}
}

// SigninSources is a gateway that says whether a bundle's personal
// sign-in is on (Data.Signin). client.ErrNotFound means off: the bundle
// cannot sign people in, or the gateway predates personal sign-in.
type SigninSources interface {
	BundleSigninSettings(ctx context.Context, bundle string) (model.BundleSigninSettings, error)
}

// signinFor is Data.Signin for m: read once per run, so every file of one
// run sees the same answer. Any error but "not found" fails the run, so
// sign-in never goes off by accident.
func (in *Installer) signinFor(ctx context.Context, m *Manifest) func() (model.BundleSigninSettings, error) {
	var (
		done bool
		s    model.BundleSigninSettings
		err  error
	)
	return func() (model.BundleSigninSettings, error) {
		if m.Login == nil {
			return model.BundleSigninSettings{}, fmt.Errorf("%s has no login block, so it cannot use .Signin", m.Name)
		}
		if done {
			return s, err
		}
		done = true
		src, ok := in.GW.(SigninSources)
		if !ok {
			return s, nil
		}
		s, err = src.BundleSigninSettings(ctx, m.Name)
		if errors.Is(err, client.ErrNotFound) {
			s, err = model.BundleSigninSettings{}, nil
		}
		if err != nil {
			err = fmt.Errorf("whether personal sign-in is on for %s could not be read from the gateway: %w", m.Name, err)
		} else if s.On && !gateway.IssuerOK(s.Issuer) {
			// It goes into a URL and a chart's script: a plain https
			// address only.
			s, err = model.BundleSigninSettings{}, fmt.Errorf("the gateway gave %s a console address that is not a plain https address; nothing was changed", m.Name)
		}
		return s, err
	}
}

// RegistryCerts is a gateway that hands out the in-cluster registry's
// token certificate. The seed behind it never leaves the gateway.
type RegistryCerts interface {
	RegistryCert(ctx context.Context) (string, error)
}

// sharedFor is the authoritative check on {{ .Shared }}: consumer may read
// b's secret n only when b is in its requires and b lists n in shares. The
// catalog's own check is an early warning; this one is the gate.
func (in *Installer) sharedFor(ctx context.Context, consumer *Manifest) func(b, n string) (string, error) {
	return func(b, n string) (string, error) {
		provider := in.catalog().manifests[b]
		if !slices.Contains(consumer.Requires, b) || provider == nil || !slices.Contains(provider.Shares, n) {
			return "", fmt.Errorf("%s may not read %s/%s", consumer.Name, b, n)
		}
		return in.readSecret(ctx, b, n)
	}
}

func (in *Installer) readSecret(ctx context.Context, bundle, name string) (string, error) {
	v, err := in.GW.GetSecret(ctx, bundle, name)
	if errors.Is(err, client.ErrNotFound) {
		return "", fmt.Errorf("%s/%s is not stored in the gateway yet", bundle, name)
	}
	if err != nil {
		return "", fmt.Errorf("could not read %s/%s from the gateway: %w", bundle, name, err)
	}
	return string(v), nil
}

// policyValue reads one policy setting by its dotted path.
func (in *Installer) policyValue(path string) (string, error) {
	p := in.Policy
	if p == nil {
		p = config.DefaultPolicy("")
	}
	switch path {
	case "scans.block_on":
		return p.Scans.BlockOn, nil
	case "audit.retain_days":
		return strconv.Itoa(p.Audit.RetainDays), nil
	case "limits.calls_per_minute":
		return strconv.Itoa(p.Limits.CallsPerMinute), nil
	case "apps.max_size":
		return p.MaxSize(), nil
	}
	return "", fmt.Errorf("there is no policy setting %q; use scans.block_on, audit.retain_days, limits.calls_per_minute or apps.max_size", path)
}

// generateSecret returns n characters from secretAlphabet, drawn from
// crypto/rand without bias.
func generateSecret(n int) (string, error) {
	const limit = 256 - 256%len(secretAlphabet) // 248: a multiple of 62
	out := make([]byte, 0, n)
	buf := make([]byte, 2*n)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("could not make a random secret: %w", err)
		}
		for _, b := range buf {
			if int(b) < limit && len(out) < n {
				out = append(out, secretAlphabet[int(b)%len(secretAlphabet)])
			}
		}
	}
	return string(out), nil
}

// addRun is one Add: the bundle, its files and its template data.
type addRun struct {
	in    *Installer
	ctx   context.Context
	m     *Manifest
	files fs.FS
	d     Data
	t     Target
	// seen is every secret value this run read, made or received.
	seen []string
	// reissued is set when a stored gateway key was made again because
	// its grants changed: the pods hold the old value until restarted.
	reissued bool
}

// keep records a secret value so scrub can take it out of messages.
func (r *addRun) keep(v string) {
	if v != "" {
		r.seen = append(r.seen, v)
	}
}

// scrub replaces every secret value the run handled with [secret].
func (r *addRun) scrub(s string) string {
	vals := append([]string(nil), r.seen...)
	// Longest first, so a value that contains another is replaced whole.
	sort.Slice(vals, func(i, j int) bool { return len(vals[i]) > len(vals[j]) })
	for _, v := range vals {
		s = strings.ReplaceAll(s, v, "[secret]")
	}
	return s
}

// render fills in one of the files the manifest names (RenderedFiles),
// read through the bundle's own file system.
func (r *addRun) render(p string) ([]byte, error) {
	return renderBundleFile(r.m, r.files, p, r.d)
}

func renderBundleFile(m *Manifest, files fs.FS, p string, d Data) ([]byte, error) {
	if !slices.Contains(m.RenderedFiles(), p) {
		return nil, fmt.Errorf("%s is not a file the manifest names", p)
	}
	b, err := fs.ReadFile(files, p)
	if err != nil {
		return nil, fmt.Errorf("could not read %s from the bundle", p)
	}
	return Render(p, b, d)
}

func (r *addRun) namespace() error {
	return r.in.Kube.EnsureNamespace(r.ctx, r.m.Name)
}

// secrets makes each declared secret that the gateway does not hold yet.
// A stored secret is never replaced, except a gateway key whose grants are
// no longer the ones the manifest declares (a newer revision changed them)
// or that is no longer active: it is made again with the declared grants.
func (r *addRun) secrets() error {
	gw := r.in.GW
	var keys []model.Key
	listed := false
	for _, s := range r.m.Secrets {
		_, err := gw.GetSecret(r.ctx, r.m.Name, s.Name)
		if err == nil {
			if len(s.Grants) == 0 {
				continue
			}
			if !listed {
				if keys, err = gw.ListKeys(r.ctx); err != nil {
					return fmt.Errorf("could not list the gateway keys to check %s: %w", s.Name, err)
				}
				listed = true
			}
			if keyCurrent(keys, r.m.Name+"-"+s.Name, s.Grants) {
				continue
			}
			r.in.log(2, addSteps, "gateway key "+r.m.Name+"-"+s.Name+" does not have the grants this revision declares; making it again")
			r.reissued = true
		} else if !errors.Is(err, client.ErrNotFound) {
			return fmt.Errorf("could not check secret %s in the gateway: %w", s.Name, err)
		}
		var value string
		if len(s.Grants) > 0 {
			key := r.m.Name + "-" + s.Name
			// A key of this name without a stored secret is left from a run
			// that failed in between; it is useless, because its plain value
			// is gone.
			if err := gw.RevokeKey(r.ctx, key); err != nil && !errors.Is(err, client.ErrNotFound) {
				return fmt.Errorf("could not revoke the old gateway key %s: %w", key, err)
			}
			plain, _, err := gw.CreateKey(r.ctx, key, s.Grants)
			if err != nil {
				return fmt.Errorf("could not create gateway key %s: %w", key, err)
			}
			value = plain
			r.keep(plain)
		} else {
			if value, err = generateSecret(s.Length); err != nil {
				return err
			}
			r.keep(value)
		}
		if err := gw.PutSecret(r.ctx, r.m.Name, s.Name, []byte(value)); err != nil {
			if len(s.Grants) > 0 {
				// The new key's plain value is lost with this run. Left
				// active, the next run would take it as current and keep
				// the stored value, the old revoked key; revoked, the next
				// run makes it again.
				if rerr := gw.RevokeKey(r.ctx, r.m.Name+"-"+s.Name); rerr != nil {
					return fmt.Errorf("could not store secret %s in the gateway (%w), and the gateway key made for it could not be revoked: %v", s.Name, err, rerr)
				}
			}
			return fmt.Errorf("could not store secret %s in the gateway: %w", s.Name, err)
		}
	}
	return nil
}

// keyCurrent reports whether the active key called name has exactly the
// grants want, in any order.
func keyCurrent(keys []model.Key, name string, want []string) bool {
	for _, k := range keys {
		if k.Name != name || k.Revoked {
			continue
		}
		if !k.ExpiresAt.IsZero() && !k.ExpiresAt.After(time.Now()) {
			continue
		}
		have := slices.Clone(k.Grants)
		w := slices.Clone(want)
		slices.Sort(have)
		slices.Sort(w)
		return slices.Equal(have, w)
	}
	return false
}

// install grants the bundle's cluster access (or deletes any left from an
// earlier revision when it asks for none), applies the bundle's own
// manifests (the chart's pods may read a Secret from them, and the chart
// install waits for those pods), then installs or upgrades the chart
// (release and namespace are the bundle name), then applies an Ingress for
// each hosts entry.
func (r *addRun) install() error {
	if len(r.m.ClusterAccess) > 0 {
		if err := r.in.Kube.ApplyClusterAccess(r.ctx, r.m.Name, r.m.ClusterAccess, r.in.protectedNamespaces()); err != nil {
			return err
		}
	} else if err := r.in.Kube.DeleteClusterAccess(r.ctx, r.m.Name); err != nil {
		return err
	}
	for _, f := range r.m.Install.Manifests {
		b, err := r.render(f)
		if err != nil {
			return err
		}
		if err := r.in.Kube.Apply(r.ctx, r.m.Name, b); err != nil {
			return err
		}
	}
	if h := r.m.Install.Helm; h != nil {
		var values []byte
		if h.Values != "" {
			v, err := r.render(h.Values)
			if err != nil {
				return err
			}
			values = v
		}
		if err := r.in.Helm.UpgradeInstall(r.ctx, r.m.Name, r.m.Name, *h, values, helmTimeout); err != nil {
			return err
		}
	}
	for _, f := range r.m.Install.AfterHelm {
		b, err := r.render(f)
		if err != nil {
			return err
		}
		if err := r.in.Kube.Apply(r.ctx, r.m.Name, b); err != nil {
			return err
		}
	}
	routes, err := hostIngresses(r.m, r.d.Domain, r.d.IngressClass, r.d.Wildcard)
	if err != nil {
		return err
	}
	if len(routes) > 0 {
		if err := r.in.Kube.Apply(r.ctx, r.m.Name, routes); err != nil {
			return err
		}
	}
	if r.reissued {
		// The pods read the old key from their Secret at start.
		if err := r.in.Kube.RestartWorkloads(r.ctx, r.m.Name); err != nil {
			return fmt.Errorf("the gateway key was made again, but the pods could not be restarted to read it: %w", err)
		}
	}
	return nil
}

// ready checks that Helm reports the release deployed. UpgradeInstall has
// waited for its resources already.
func (r *addRun) ready() error {
	if r.m.Install.Helm == nil {
		return nil
	}
	_, deployed, err := r.in.Helm.Status(r.ctx, r.m.Name, r.m.Name)
	if err != nil {
		return err
	}
	if !deployed {
		return fmt.Errorf("Helm does not report the release %s as deployed", r.m.Name)
	}
	return nil
}

// outputSecretYAML names the setup job's output Secret for Kube.Delete.
const outputSecretYAML = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: " + setupOutputSecret + "\n"

// setup runs the setup job unless every output it makes is stored already
// or an earlier run's results are still waiting in the output Secret. The
// job is told which outputs are stored (HATCHYARD_EXISTING_OUTPUTS, from
// {{ .ExistingOutputs }}), leaves them alone and makes only the others; the
// stored values are kept. With Target.Rotate the list is empty, so the job
// issues every output again. setup stores the outputs and deletes every
// object setup.yaml created, also when the job fails. After a failure the
// output Secret is kept, so the next run can use what the job wrote.
func (r *addRun) setup() error {
	m := r.m
	if m.Setup == nil {
		r.in.log(5, addSteps, "skipped: "+m.Name+" has no setup job")
		return nil
	}
	var existing []string
	if len(m.Setup.Outputs) > 0 && !r.t.Rotate {
		var err error
		if existing, err = r.storedOutputs(m.Setup.Outputs); err != nil {
			return err
		}
	}
	var missing []string
	for _, o := range m.Setup.Outputs {
		if !slices.Contains(existing, o) {
			missing = append(missing, o)
		}
	}
	d := r.d
	d.ExistingOutputs = strings.Join(existing, ",")
	rendered, err := renderBundleFile(m, r.files, m.Setup.Job, d)
	if err != nil {
		return err
	}
	// Everything setup.yaml made, and the output Secret.
	all := append(append(append([]byte(nil), rendered...), "\n---\n"...), outputSecretYAML...)
	switch {
	case len(m.Setup.Outputs) == 0:
	case r.t.Rotate:
		// The job refuses to start while an output Secret is waiting, and
		// every output is issued again anyway.
		if err := r.in.Kube.Delete(r.ctx, m.Name, []byte(outputSecretYAML)); err != nil {
			return fmt.Errorf("could not remove the results an earlier setup run left: %w", err)
		}
		r.in.log(5, addSteps, "issuing every output of "+m.Name+" again")
	default:
		// A leftover that holds every missing output is used. When none is
		// missing, a complete leftover still wins: it was handed over after
		// the stored values (by a --rotate whose results were not read), and
		// the job revoked the tokens those values are.
		want := missing
		if len(want) == 0 {
			want = m.Setup.Outputs
		}
		stored, err := r.takeLeftover(want)
		if err != nil {
			return err
		}
		if !stored && len(missing) == 0 {
			stored = true
			r.in.log(5, addSteps, "skipped: the setup job's results are stored already")
		}
		if stored {
			// Clear anything an earlier run could not remove.
			if err := r.in.Kube.Delete(r.ctx, m.Name, all); err != nil {
				return fmt.Errorf("could not remove what an earlier setup job left: %w", err)
			}
			return nil
		}
	}
	before, job, err := splitSetup(rendered)
	if err != nil {
		return err
	}
	runErr := r.runSetup(before, job, missing)
	cctx, cancel := context.WithTimeout(context.WithoutCancel(r.ctx), cleanupTimeout)
	defer cancel()
	if runErr != nil {
		if err := r.in.Kube.Delete(cctx, m.Name, rendered); err != nil {
			r.in.log(5, addSteps, "could not remove the setup job's objects; the next run removes them")
		}
		return runErr
	}
	if err := r.in.Kube.Delete(cctx, m.Name, all); err != nil {
		return fmt.Errorf("the setup job finished, but its objects could not be removed: %w", err)
	}
	return nil
}

// takeLeftover looks for the output Secret of an earlier run that stopped
// before the installer read it. One that holds every missing output is
// stored and used (true); an incomplete or unreadable one is deleted so the
// job can write a new one.
func (r *addRun) takeLeftover(missing []string) (bool, error) {
	m := r.m
	out, err := r.in.Kube.TakeSecret(r.ctx, m.Name, setupOutputSecret, missing)
	switch {
	case errors.Is(err, ErrSecretNotFound):
		return false, nil
	case (err == nil || errors.Is(err, ErrSecretNotDeleted)) && hasAll(out, missing):
		if serr := r.storeOutputs(out, missing); serr != nil {
			return false, serr
		}
		r.in.log(5, addSteps, "found the results of an earlier setup run; using them")
		if err != nil {
			r.warnNotDeleted()
		}
		return true, nil
	}
	if derr := r.in.Kube.Delete(r.ctx, m.Name, []byte(outputSecretYAML)); derr != nil {
		return false, fmt.Errorf("an earlier setup run left %s incomplete, and it could not be removed: %w", setupOutputSecret, derr)
	}
	r.in.log(5, addSteps, "removed the incomplete results of an earlier setup run")
	return false, nil
}

func hasAll(out map[string]string, keys []string) bool {
	for _, k := range keys {
		if _, ok := out[k]; !ok {
			return false
		}
	}
	return true
}

func (r *addRun) warnNotDeleted() {
	r.in.log(5, addSteps, "warning: the results are stored, but the Secret "+setupOutputSecret+
		" in namespace "+r.m.Name+" could not be deleted; the next hatchyard add "+r.m.Name+" removes it")
}

// storeOutputs puts the named outputs of the setup job into the gateway.
// Outputs not named keep the value the gateway holds.
func (r *addRun) storeOutputs(out map[string]string, names []string) error {
	for _, k := range names {
		r.keep(out[k])
	}
	for _, k := range names {
		if err := r.in.GW.PutSecret(r.ctx, r.m.Name, k, []byte(out[k])); err != nil {
			return fmt.Errorf("could not store %s in the gateway: %w", k, err)
		}
	}
	return nil
}

// runSetup applies the objects the job needs, runs it and stores the
// outputs it was asked to make (names).
func (r *addRun) runSetup(before, job []byte, names []string) error {
	m := r.m
	if len(before) > 0 {
		if err := r.in.Kube.Apply(r.ctx, m.Name, before); err != nil {
			return err
		}
	}
	if err := r.in.Kube.RunJob(r.ctx, m.Name, job, setupTimeout); err != nil {
		return err
	}
	if len(names) == 0 {
		return nil
	}
	out, err := r.in.Kube.TakeSecret(r.ctx, m.Name, setupOutputSecret, names)
	notDeleted := errors.Is(err, ErrSecretNotDeleted) && hasAll(out, names)
	if err != nil && !notDeleted {
		return err
	}
	if err := r.storeOutputs(out, names); err != nil {
		return err
	}
	if notDeleted {
		r.warnNotDeleted()
	}
	return nil
}

// storedOutputs returns the names among names that the gateway holds.
func (r *addRun) storedOutputs(names []string) ([]string, error) {
	var out []string
	for _, n := range names {
		_, err := r.in.GW.GetSecret(r.ctx, r.m.Name, n)
		if errors.Is(err, client.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("could not check %s in the gateway: %w", n, err)
		}
		out = append(out, n)
	}
	return out, nil
}

// splitSetup separates a rendered setup file into the objects the job needs
// first (applied before it) and the one Job.
func splitSetup(rendered []byte) (before, job []byte, err error) {
	dec := yaml.NewDecoder(bytes.NewReader(rendered))
	var pre [][]byte
	for i := 1; ; i++ {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("document %d of the setup file is not valid YAML", i)
		}
		if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode || len(doc.Content[0].Content) == 0 {
			continue
		}
		kind, _, _ := find(doc.Content[0], "kind")
		b, err := yaml.Marshal(&doc)
		if err != nil {
			return nil, nil, fmt.Errorf("could not encode document %d of the setup file", i)
		}
		if kind != nil && kind.Kind == yaml.ScalarNode && kind.Value == "Job" {
			if job != nil {
				return nil, nil, errors.New("the setup file has more than one Job; it must have exactly one")
			}
			job = b
			continue
		}
		pre = append(pre, b)
	}
	if job == nil {
		return nil, nil, errors.New("the setup file has no Job")
	}
	return bytes.Join(pre, []byte("---\n")), job, nil
}

func (r *addRun) health() error {
	if r.m.Internal() {
		r.in.log(6, addSteps, "skipped: "+r.m.Name+" is reached only inside the cluster")
		return nil
	}
	return r.in.waitHealthy(r.ctx, r.m, r.d)
}

// waitHealthy tries the rendered health address until it answers with a
// 2xx status or health.timeout passes. A cluster-only bundle (Internal) has
// no address to try; its setup job is its readiness check.
func (in *Installer) waitHealthy(ctx context.Context, m *Manifest, d Data) error {
	if m.Internal() {
		return nil
	}
	raw, err := Render("health.http", []byte(m.Health.HTTP), d)
	if err != nil {
		return err
	}
	u, err := url.Parse(strings.TrimSpace(string(raw)))
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("health.http is not a web address after filling in your settings")
	}
	timeout := time.Duration(m.Health.Timeout)
	if timeout <= 0 {
		timeout = defaultHealthTimeout
	}
	poll := in.healthPoll
	if poll <= 0 {
		poll = defaultHealthPoll
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		if in.answers(wctx, u.String()) {
			return nil
		}
		select {
		case <-wctx.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &NotAnsweringError{Bundle: m.Name, Host: u.Hostname()}
		case <-tick.C:
		}
	}
}

func (in *Installer) answers(ctx context.Context, u string) bool {
	ctx, cancel := context.WithTimeout(ctx, healthAttempt)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false
	}
	resp, err := in.httpClient().Do(req)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// tools builds the bundle's tools (generated from OpenAPI, and from
// tools.custom), keeps those some scope lists, and registers them.
func (r *addRun) tools() error {
	m := r.m
	var tools []model.Tool
	if o := m.Tools.OpenAPI; o != nil {
		gen, err := r.openAPITools(o)
		if err != nil {
			return err
		}
		tools = append(tools, gen...)
	}
	if m.Tools.Custom != "" {
		b, err := r.render(m.Tools.Custom)
		if err != nil {
			return err
		}
		custom, err := ParseTools(m.Tools.Custom, b)
		if err != nil {
			// The unrendered file passed the catalog's check, so the
			// settings broke it; the messages could quote them.
			return fmt.Errorf("%s is not a valid tools file after filling in your settings", m.Tools.Custom)
		}
		for _, c := range custom {
			tools = append(tools, model.Tool{
				Name: m.Name + "." + c.Name, Description: c.Description,
				InputSchema: c.InputSchema, Upstream: c.Upstream,
			})
		}
	}
	scoped := map[string]bool{}
	scopes := map[string][]string{}
	for s, names := range m.Scopes {
		list := make([]string, 0, len(names))
		for _, n := range names {
			scoped[m.Name+"."+n] = true
			list = append(list, m.Name+"."+n)
		}
		scopes[s] = list
	}
	for _, s := range m.GrantOnly {
		if _, ok := scopes[s]; !ok {
			scopes[s] = []string{}
		}
	}
	var kept []model.Tool
	var dropped []string
	for _, t := range tools {
		if scoped[t.Name] {
			kept = append(kept, t)
		} else {
			dropped = append(dropped, t.Name)
		}
	}
	if len(dropped) > 0 {
		r.in.log(addSteps, addSteps, "not exposed, because no scope lists them: "+strings.Join(dropped, ", "))
	}
	if len(kept) == 0 && len(scopes) == 0 {
		// A controller such as rollouts: it is registered with no tools
		// all the same, so the gateway (and the console reading it) lists
		// it as installed.
		r.in.log(addSteps, addSteps, m.Name+" has no tools; registering it so the gateway lists it")
	}
	return r.in.GW.RegisterBundle(r.ctx, model.Bundle{
		Name: m.Name, Revision: m.Revision, Tools: kept, Scopes: scopes, GrantOnly: m.GrantOnly,
	})
}

// openAPITools fetches the bundle's OpenAPI document and generates a tool
// for each included operation.
func (r *addRun) openAPITools(o *OpenAPISpec) ([]model.Tool, error) {
	m := r.m
	raw, err := Render("tools.openapi.url", []byte(o.URL), r.d)
	if err != nil {
		return nil, err
	}
	specURL, err := url.Parse(strings.TrimSpace(string(raw)))
	if err != nil || specURL.Hostname() == "" {
		return nil, errors.New("tools.openapi.url is not a web address after filling in your settings")
	}
	if specURL.Scheme != "https" {
		return nil, errors.New("tools.openapi.url must be an https address; the API description is never read over plain http")
	}
	var header, value string
	var auth *openapi.Auth
	if o.Auth.Secret != "" {
		secret, err := r.in.readSecret(r.ctx, m.Name, o.Auth.Secret)
		if err != nil {
			return nil, err
		}
		r.keep(secret)
		header, value = o.Auth.Header, o.Auth.Prefix+secret
		auth = &openapi.Auth{Header: o.Auth.Header, Prefix: o.Auth.Prefix, Secret: o.Auth.Secret}
	}
	doc, err := r.in.fetchSpec(r.ctx, specURL, header, value)
	if err != nil {
		return nil, err
	}
	ops, err := openapi.Generate(doc, o.Include)
	if err != nil {
		return nil, err
	}
	base, err := apiBaseURL(specURL, doc)
	if err != nil {
		return nil, err
	}
	out := make([]model.Tool, 0, len(ops))
	for _, op := range ops {
		out = append(out, model.Tool{
			Name: m.Name + "." + op.Name, Description: op.Description,
			InputSchema: op.InputSchema, Upstream: openapi.UpstreamFor(op, base, auth),
		})
	}
	return out, nil
}

// fetchSpec reads the OpenAPI document over https, at most maxSpec bytes.
// Redirects must stay on https and on the same host, so the auth header is
// never sent anywhere else. Errors name only the host.
func (in *Installer) fetchSpec(ctx context.Context, u *url.URL, header, value string) ([]byte, error) {
	c := *in.httpClient()
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || req.URL.Host != u.Host {
			return errors.New("the API description moved to another address, which Hatchyard does not follow")
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	}
	where := "https://" + u.Host
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("could not ask %s for its API description", where)
	}
	if header != "" {
		req.Header.Set(header, value)
	}
	resp, err := c.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("could not read the API description from %s: %v", where, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %d when asked for its API description", where, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxSpec+1))
	if err != nil {
		return nil, fmt.Errorf("could not read the API description from %s: %v", where, err)
	}
	if len(b) > maxSpec {
		return nil, fmt.Errorf("the API description from %s is larger than 20 MiB", where)
	}
	return b, nil
}

// apiBaseURL is where the generated tools send their calls: the scheme and
// host of the document's address, plus the document's basePath (Swagger 2)
// or the path of its first server (OpenAPI 3).
func apiBaseURL(spec *url.URL, doc []byte) (string, error) {
	var probe struct {
		BasePath string `yaml:"basePath"`
		Servers  []struct {
			URL string `yaml:"url"`
		} `yaml:"servers"`
	}
	if err := yaml.Unmarshal(doc, &probe); err != nil {
		return "", errors.New("the API description could not be read for its base path")
	}
	p := probe.BasePath
	if p == "" && len(probe.Servers) > 0 {
		su, err := url.Parse(probe.Servers[0].URL)
		if err != nil {
			return "", errors.New("the first server address in the API description is not valid")
		}
		if su.RawQuery != "" || su.ForceQuery || su.Fragment != "" {
			return "", errors.New("the first server address in the API description has a query or fragment, which a base URL may not have")
		}
		p = su.EscapedPath()
	}
	// The path is put straight after the host, so one that does not start
	// with "/" (".evil.example", ":8443") would change the host or port the
	// tools call, and the secret with them.
	if p != "" && !strings.HasPrefix(p, "/") {
		return "", errors.New("the API description's base path must start with /")
	}
	base := spec.Scheme + "://" + spec.Host + strings.TrimRight(p, "/")
	if err := validateBaseURL(base); err != nil {
		return "", err
	}
	if u, err := url.Parse(base); err != nil || u.Host != spec.Host {
		return "", errors.New("the API description's base path would send the tools' calls to another host")
	}
	return base, nil
}

// validateBaseURL checks a tool's base URL: https only, with a host and no
// user name, query or fragment.
func validateBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("the API base URL %q is not valid", raw)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return fmt.Errorf("the API base URL %s may not have a query or fragment", u.Scheme+"://"+u.Host+u.EscapedPath())
	}
	if u.User != nil {
		return errors.New("the API base URL may not contain a user name or password")
	}
	if u.Hostname() == "" {
		return fmt.Errorf("the API base URL %q has no host", raw)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("the API base URL %s must use https", raw)
	}
	return nil
}

// uninstall removes the chart, the Ingresses made from hosts and the
// bundle's own manifests. Those are built only to learn their kinds and
// names, so the domain and secrets stand in as placeholders.
func (in *Installer) uninstall(ctx context.Context, m *Manifest, files fs.FS) error {
	// The cluster-wide grant goes first, always: an earlier revision may
	// have had one even when this one has none.
	if err := in.Kube.DeleteClusterAccess(ctx, m.Name); err != nil {
		return err
	}
	if m.Install.Helm != nil {
		if err := in.Helm.Uninstall(ctx, m.Name, m.Name); err != nil {
			return err
		}
	}
	routes, err := hostIngresses(m, "removed.invalid", DefaultIngressClass, "")
	if err != nil {
		return err
	}
	if len(routes) > 0 {
		if err := in.Kube.Delete(ctx, m.Name, routes); err != nil {
			return err
		}
	}
	stub := func(string) (string, error) { return "removed", nil }
	d := Data{
		Domain: "removed.invalid", Host: m.Name + ".removed.invalid", IngressClass: m.Install.IngressClass,
		Secrets: stub, Shared: func(string, string) (string, error) { return "removed", nil }, Policy: stub,
		RegistryCert: func() (string, error) { return "removed", nil },
		Signin:       func() (model.BundleSigninSettings, error) { return model.BundleSigninSettings{}, nil },
	}
	for _, f := range m.Install.Manifests {
		b, err := renderBundleFile(m, files, f, d)
		if err != nil {
			return err
		}
		if err := in.Kube.Delete(ctx, m.Name, b); err != nil {
			return err
		}
	}
	return nil
}

// hasKeys reports whether the bundle has a grants secret, a gateway key.
func hasKeys(m *Manifest) bool {
	return slices.ContainsFunc(m.Secrets, func(s SecretSpec) bool { return len(s.Grants) > 0 })
}

// revokeKeys revokes the bundle's gateway keys and deletes the stored
// copies, so a later add makes fresh ones. Its other secrets are kept.
func (in *Installer) revokeKeys(ctx context.Context, m *Manifest) error {
	for _, s := range m.Secrets {
		if len(s.Grants) == 0 {
			continue
		}
		key := m.Name + "-" + s.Name
		if err := in.GW.RevokeKey(ctx, key); err != nil && !errors.Is(err, client.ErrNotFound) {
			return fmt.Errorf("could not revoke gateway key %s: %w", key, err)
		}
		if err := in.GW.DeleteSecret(ctx, m.Name, s.Name); err != nil && !errors.Is(err, client.ErrNotFound) {
			return fmt.Errorf("could not delete secret %s: %w", s.Name, err)
		}
	}
	return nil
}

// purgeSecrets deletes every secret the bundle stored and revokes its
// gateway keys.
func (in *Installer) purgeSecrets(ctx context.Context, m *Manifest) error {
	if err := in.revokeKeys(ctx, m); err != nil {
		return err
	}
	for _, n := range declaredSecrets(m) {
		if err := in.GW.DeleteSecret(ctx, m.Name, n); err != nil && !errors.Is(err, client.ErrNotFound) {
			return fmt.Errorf("could not delete secret %s: %w", n, err)
		}
	}
	return nil
}
