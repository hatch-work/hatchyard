package cluster

// Wildcard certificates by DNS-01. With a DNS provider and its token,
// Traefik gets a second resolver, letsencrypt-dns, next to the HTTP-01 one.
// It proves the stack owns its domain by writing a TXT record at the DNS
// provider, so it can get one certificate for <domain> and *.<domain>
// (internal/ingress), instead of one per name. Let's Encrypt allows 50
// certificates a week per registered domain, and many workspaces under one
// parent domain would use that up.
//
// The token goes from a private file into the Secret
// kube-system/traefik-dns-token, which Traefik reads as an environment
// variable (lego reads DO_AUTH_TOKEN for DigitalOcean). It is never in the
// HelmChartConfig, a ConfigMap, a log line or an error.
//
// With the console as the provider there is no token on the server: the
// console holds the zone's token, and the server holds a credential for
// the console's ACME endpoint (console/acme.go), which writes only this
// server's own challenge records. Traefik runs lego's httpreq provider
// against it, with HTTPREQ_ENDPOINT, HTTPREQ_USERNAME and HTTPREQ_PASSWORD
// from the Secret kube-system/traefik-acme-console. Everything else, the
// resolver, its storage and the names it serves, is the same as for
// DigitalOcean.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/config"
)

const (
	// dnsTokenSecret holds the DNS provider's token, in Traefik's namespace.
	dnsTokenSecret = "traefik-dns-token"
	dnsTokenKey    = "token"
	// dnsStorage is where the DNS-01 resolver keeps its certificates, apart
	// from the HTTP-01 resolver's acme.json.
	dnsStorage = "/data/acme-dns.json"
	// maxTokenFile is the most a token file may hold.
	maxTokenFile = 4096
	// dnsStampAnnotation, on Traefik's pods, is the SHA-256 of the DNS
	// Secret they were started with: an environment variable from a Secret
	// is read only when the pod starts, so a Secret that no longer matches
	// changes the settings and restarts Traefik (stampDNS).
	dnsStampAnnotation = "hatchyard.dev/dns-credential"
)

const (
	// consoleACMESecret holds the console's ACME credential, in Traefik's
	// namespace.
	consoleACMESecret  = "traefik-acme-console"
	consoleEndpointKey = "endpoint"
	consoleUserKey     = "username"
	consolePassKey     = "password"
	// consoleZoneKey is the workspace address the credential is for; lego
	// does not read it.
	consoleZoneKey = "zone"
)

// dnsEnv is one environment variable lego reads, from a key of the
// provider's Secret.
type dnsEnv struct{ name, key string }

// dnsProvider is how one DNS provider reaches Traefik: lego's name for it,
// the Secret its credential is kept in, and the environment variables lego
// (Traefik's ACME library) reads from that Secret.
type dnsProvider struct {
	lego   string
	secret string
	env    []dnsEnv
}

// dnsProviders are the providers of config.DNSProviders.
var dnsProviders = map[string]dnsProvider{
	config.DNSProviderDigitalOcean: {lego: "digitalocean", secret: dnsTokenSecret, env: []dnsEnv{{"DO_AUTH_TOKEN", dnsTokenKey}}},
	config.DNSProviderConsole: {lego: "httpreq", secret: consoleACMESecret, env: []dnsEnv{
		{"HTTPREQ_ENDPOINT", consoleEndpointKey}, {"HTTPREQ_USERNAME", consoleUserKey}, {"HTTPREQ_PASSWORD", consolePassKey},
	}},
}

// providerOf is provider's entry, or the reason it has none.
func providerOf(provider string) (dnsProvider, error) {
	p, ok := dnsProviders[provider]
	if !ok {
		if err := config.ValidateDNSProvider(provider); err != nil {
			return dnsProvider{}, err
		}
		return dnsProvider{}, fmt.Errorf("the DNS provider %s is not set up for Traefik", provider)
	}
	return p, nil
}

// DNSToken is a DNS provider's API token. It prints as [hidden], so a
// struct holding it can be logged or wrapped in an error without showing
// it; string(t) is the only way to the value.
type DNSToken string

func (DNSToken) String() string   { return "[hidden]" }
func (DNSToken) GoString() string { return "[hidden]" }

// MarshalText keeps the token out of JSON and YAML.
func (DNSToken) MarshalText() ([]byte, error) { return []byte("[hidden]"), nil }

// DNSChallenge turns on wildcard certificates: the DNS provider Traefik
// writes the challenge record at, and its token. Nil means off.
//
// For config.DNSProviderConsole, Token is empty and Console is a
// credential the console just made, to keep in the cluster: Traefik
// restarts to read it, since the console dropped the one before. Nil
// Console keeps the one the cluster has (ApplyTraefikACME refuses when it
// has none).
type DNSChallenge struct {
	Provider string
	Token    DNSToken
	Console  *ConsoleACME
	// stamp is the hash of the provider's Secret that Traefik's pods are
	// stamped with (stampDNS); "" leaves them unstamped.
	stamp string
}

// ConsoleACME is a credential for the console's ACME endpoint. The
// password prints as [hidden], as a token does.
type ConsoleACME struct {
	Endpoint, Username string
	Password           DNSToken
	// Zone is the workspace address the console answers for: the
	// server's domain.
	Zone string
}

// ConsoleDNSChallenge is wildcard certificates through the console, with
// cred to keep, or nil for the credential the cluster has.
func ConsoleDNSChallenge(cred *ConsoleACME) *DNSChallenge {
	return &DNSChallenge{Provider: config.DNSProviderConsole, Console: cred}
}

// ConsoleACMEState is what the cluster holds of the console's credential,
// without the password: Present when Hatchyard's Secret has all three
// values, the endpoint they are for, and the zone the console answers for
// ("" in a Secret that has none).
type ConsoleACMEState struct {
	Present  bool
	Endpoint string
	Zone     string
}

// errConsoleACMEMissing is wildcard certificates through the console
// with no credential in the cluster.
var errConsoleACMEMissing = fmt.Errorf("the console's certificate credential is not in the cluster (Secret %s/%s). Get a new one with: sudo hatchyard upgrade --dns-provider %s", traefikNamespace, consoleACMESecret, config.DNSProviderConsole)

// LoadDNSChallenge reads provider's token from path. The file must be a
// plain file (not a link), readable by its owner only (mode 600 or 400),
// and owned by root or by the user running Hatchyard; when Hatchyard runs
// as root, by root. It must hold one token and nothing else. Errors name
// the file and what to fix, never what is in it.
func LoadDNSChallenge(provider, path string) (*DNSChallenge, error) {
	if err := config.ValidateDNSProvider(provider); err != nil {
		return nil, err
	}
	if !config.DNSProviderTakesToken(provider) {
		return nil, fmt.Errorf("the %s DNS provider takes no token file", provider)
	}
	lst, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("the DNS token file %s does not exist", path)
	}
	if err != nil {
		return nil, fmt.Errorf("the DNS token file %s could not be read; check its permissions", path)
	}
	uid, haveUID := fileOwner(lst)
	if err := checkTokenFile(path, lst.Mode(), uid, haveUID, os.Geteuid(), runtime.GOOS == "windows"); err != nil {
		return nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("the DNS token file %s could not be read; check its permissions", path)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxTokenFile+1))
	if err != nil {
		return nil, fmt.Errorf("the DNS token file %s could not be read", path)
	}
	tok, err := parseToken(path, b)
	if err != nil {
		return nil, err
	}
	return &DNSChallenge{Provider: provider, Token: tok}, nil
}

// checkTokenFile checks what LoadDNSChallenge asks of the file, from its
// mode and owner. haveUID is false where the system has no owner ids;
// onWindows skips the mode bits, which Windows does not keep.
func checkTokenFile(path string, mode fs.FileMode, uid int, haveUID bool, euid int, onWindows bool) error {
	if mode&fs.ModeSymlink != 0 {
		return fmt.Errorf("the DNS token file %s is a link; give the path of the file itself", path)
	}
	if !mode.IsRegular() {
		return fmt.Errorf("the DNS token file %s is not a plain file", path)
	}
	if onWindows {
		return nil
	}
	if mode.Perm()&0o077 != 0 {
		return fmt.Errorf("the DNS token file %s can be read by other users (mode %o); it holds a secret, so make it private first: chmod 600 %s", path, mode.Perm(), path)
	}
	if !haveUID {
		return nil
	}
	switch {
	case euid == 0 && uid != 0:
		return fmt.Errorf("the DNS token file %s is not owned by root, and Hatchyard runs as root; make root its owner first: chown root:root %s", path, path)
	case uid != 0 && uid != euid:
		return fmt.Errorf("the DNS token file %s belongs to another user; make it yours or root's first: chown root:root %s", path, path)
	}
	return nil
}

// parseToken takes the one token in b: printable ASCII with no spaces,
// around which only a final newline is allowed.
func parseToken(path string, b []byte) (DNSToken, error) {
	if len(b) > maxTokenFile {
		return "", fmt.Errorf("the DNS token file %s is too big to hold one token", path)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("the DNS token file %s is empty; put the token in it", path)
	}
	if len(s) > 512 {
		return "", fmt.Errorf("the DNS token file %s must hold one API token and nothing else", path)
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] > '~' {
			return "", fmt.Errorf("the DNS token file %s must hold one API token and nothing else", path)
		}
	}
	return DNSToken(s), nil
}

// dnsResolver is the DNS-01 resolver's values: the same account email,
// its own storage file, and the provider as lego names it.
func dnsResolver(email string, p dnsProvider) traefikResolver {
	return traefikResolver{ACME: traefikACMEValues{
		Email:        email,
		Storage:      dnsStorage,
		DNSChallenge: &traefikDNSChallenge{Provider: p.lego},
	}}
}

// dnsEnvVars are Traefik's environment variables for the provider's
// credential: references to its Secret, never the values.
func dnsEnvVars(p dnsProvider) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(p.env))
	for _, e := range p.env {
		out = append(out, corev1.EnvVar{Name: e.name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: p.secret}, Key: e.key,
		}}})
	}
	return out
}

// putDNSCredential keeps dns's credential in its provider's Secret, and
// reports whether the Secret changed, so a Traefik that keeps its settings
// restarts to read it. For the console without a new credential, the one
// the cluster has stays, and there must be one.
func (k *Kube) putDNSCredential(ctx context.Context, dns *DNSChallenge) (bool, error) {
	p, err := providerOf(dns.Provider)
	if err != nil {
		return false, err
	}
	switch {
	case dns.Provider != config.DNSProviderConsole:
		return k.putDNSSecret(ctx, p.secret, map[string][]byte{dnsTokenKey: []byte(string(dns.Token))})
	case dns.Console != nil:
		c := dns.Console
		if c.Endpoint == "" || c.Username == "" || c.Password == "" || c.Zone == "" {
			return false, errors.New("the console's certificate credential is incomplete")
		}
		return k.putDNSSecret(ctx, p.secret, map[string][]byte{
			consoleEndpointKey: []byte(c.Endpoint), consoleUserKey: []byte(c.Username), consolePassKey: []byte(string(c.Password)), consoleZoneKey: []byte(c.Zone),
		})
	}
	st, err := k.ConsoleACMESecret(ctx)
	if err != nil {
		return false, err
	}
	if !st.Present {
		return false, errConsoleACMEMissing
	}
	return false, nil
}

// PutConsoleACME keeps a new console credential in its Secret at once, so
// the cluster never holds one the console has already replaced.
func (k *Kube) PutConsoleACME(ctx context.Context, c *ConsoleACME) error {
	if c == nil {
		return errors.New("no console credential to keep")
	}
	_, err := k.putDNSCredential(ctx, ConsoleDNSChallenge(c))
	return err
}

// putDNSSecret writes want into Secret name, Hatchyard's. It reports
// whether the Secret changed.
func (k *Kube) putDNSSecret(ctx context.Context, name string, want map[string][]byte) (bool, error) {
	secrets := k.typed.CoreV1().Secrets(traefikNamespace)
	cur, err := secrets.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		s := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: traefikNamespace, Labels: map[string]string{ManagedByLabel: "hatchyard"}},
			Type:       corev1.SecretTypeOpaque,
			Data:       want,
		}
		if _, err := secrets.Create(ctx, s, metav1.CreateOptions{FieldManager: fieldManager}); err != nil {
			return false, fmt.Errorf("could not save the DNS credential in the cluster (Secret %s/%s): %s", traefikNamespace, name, apiReason(err))
		}
		return true, nil
	case err != nil:
		return false, fmt.Errorf("could not read the Secret %s/%s: %s", traefikNamespace, name, apiReason(err))
	}
	if sameSecretData(cur.Data, want) {
		return false, nil
	}
	if cur.Labels[ManagedByLabel] != "hatchyard" {
		return false, fmt.Errorf("the Secret %s/%s already exists and Hatchyard did not make it; remove it or rename it, then run again", traefikNamespace, name)
	}
	cur.Data = want
	if _, err := secrets.Update(ctx, cur, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
		return false, fmt.Errorf("could not save the DNS credential in the cluster (Secret %s/%s): %s", traefikNamespace, name, apiReason(err))
	}
	return true, nil
}

// sameSecretData says whether a and b hold the same keys and values,
// each value compared in constant time.
func sameSecretData(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	same := 1
	for k, v := range b {
		w, ok := a[k]
		if !ok {
			return false
		}
		same &= subtle.ConstantTimeCompare(w, v)
	}
	return same == 1
}

// ConsoleACMESecret reads what the cluster holds of the console's
// credential, never giving the password. A Secret of that name that
// Hatchyard did not make is an error: Hatchyard would not overwrite it.
func (k *Kube) ConsoleACMESecret(ctx context.Context) (ConsoleACMEState, error) {
	cur, err := k.typed.CoreV1().Secrets(traefikNamespace).Get(ctx, consoleACMESecret, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return ConsoleACMEState{}, nil
	case err != nil:
		return ConsoleACMEState{}, fmt.Errorf("could not read the Secret %s/%s: %s", traefikNamespace, consoleACMESecret, apiReason(err))
	case cur.Labels[ManagedByLabel] != "hatchyard":
		return ConsoleACMEState{}, fmt.Errorf("the Secret %s/%s already exists and Hatchyard did not make it; remove it or rename it, then run again", traefikNamespace, consoleACMESecret)
	}
	present := len(cur.Data[consoleEndpointKey]) > 0 && len(cur.Data[consoleUserKey]) > 0 && len(cur.Data[consolePassKey]) > 0
	return ConsoleACMEState{Present: present, Endpoint: string(cur.Data[consoleEndpointKey]), Zone: string(cur.Data[consoleZoneKey])}, nil
}

// dropUnusedDNSSecrets removes the Secret of every provider but dns's:
// all of them when wildcard certificates are off. A Secret Hatchyard did
// not make is left alone.
func (k *Kube) dropUnusedDNSSecrets(ctx context.Context, dns *DNSChallenge) error {
	keep := ""
	if dns != nil {
		if p, ok := dnsProviders[dns.Provider]; ok {
			keep = p.secret
		}
	}
	for _, provider := range config.DNSProviders {
		if p := dnsProviders[provider]; p.secret != keep {
			if err := k.dropDNSSecret(ctx, p.secret); err != nil {
				return err
			}
		}
	}
	return nil
}

// dropDNSSecret removes Secret name, when Hatchyard made it.
func (k *Kube) dropDNSSecret(ctx context.Context, name string) error {
	secrets := k.typed.CoreV1().Secrets(traefikNamespace)
	cur, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && cur.Labels[ManagedByLabel] != "hatchyard") {
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not read the Secret %s/%s: %s", traefikNamespace, name, apiReason(err))
	}
	if err := secrets.Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("could not remove the DNS credential from the cluster (Secret %s/%s): %s", traefikNamespace, name, apiReason(err))
	}
	return nil
}

// secretDataHash is the hex SHA-256 of a Secret's keys and values, in
// key order, each length-prefixed. The values are random tokens and
// passwords, so the hash gives nothing of them away.
func secretDataHash(data map[string][]byte) string {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%d:%s%d:", len(k), k, len(data[k]))
		h.Write(data[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// stampDNS is dns with the hash of its provider's Secret as it is now, for
// Traefik's pods. A Traefik whose live settings carry no stamp yet (one
// set up before the stamp) is stamped only with force: when its settings
// change or its Secret changed in this run anyway. Stamping alone would
// restart it for nothing, since it read the Secret when it last started.
func (k *Kube) stampDNS(ctx context.Context, dns *DNSChallenge, live *unstructured.Unstructured, force bool) (*DNSChallenge, error) {
	if dns == nil {
		return nil, nil
	}
	c := *dns
	c.stamp = ""
	if !force && dnsStampOf(live) == "" {
		return &c, nil
	}
	p, err := providerOf(dns.Provider)
	if err != nil {
		return nil, err
	}
	cur, err := k.typed.CoreV1().Secrets(traefikNamespace).Get(ctx, p.secret, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return &c, nil
	case err != nil:
		return nil, fmt.Errorf("could not read the Secret %s/%s: %s", traefikNamespace, p.secret, apiReason(err))
	}
	c.stamp = secretDataHash(cur.Data)
	return &c, nil
}

// traefikWithStamp renders Traefik's settings for a step other than
// ApplyTraefikACME (the cookie guard, the private network). When nothing
// but the DNS stamp would differ from live, live's stamp is kept, so the
// step restarts nothing: a credential's restart is ApplyTraefikACME's.
// When the settings change anyway, Traefik restarts and reads the Secret
// as it is now, so they carry that Secret's stamp.
func (k *Kube) traefikWithStamp(ctx context.Context, live *unstructured.Unstructured, dns *DNSChallenge, render func(*DNSChallenge) (*unstructured.Unstructured, error)) (*DNSChallenge, *unstructured.Unstructured, error) {
	var kept *DNSChallenge
	if dns != nil {
		c := *dns
		c.stamp = dnsStampOf(live)
		kept = &c
	}
	u, err := render(kept)
	if err != nil || sameValues(live, u) || dns == nil {
		return kept, u, err
	}
	fresh, err := k.stampDNS(ctx, dns, live, true)
	if err != nil {
		return nil, nil, err
	}
	u, err = render(fresh)
	return fresh, u, err
}

// addDNSStamp puts the credential's stamp on Traefik's pods.
func addDNSStamp(v *traefikValues, stamp string) {
	if stamp == "" {
		return
	}
	if v.Deployment == nil {
		v.Deployment = &traefikDeploymentValues{}
	}
	if v.Deployment.PodAnnotations == nil {
		v.Deployment.PodAnnotations = map[string]string{}
	}
	v.Deployment.PodAnnotations[dnsStampAnnotation] = stamp
}

// dnsStampOf is the credential stamp of live Traefik settings, "" when
// they have none.
func dnsStampOf(live *unstructured.Unstructured) string {
	if live == nil {
		return ""
	}
	vc, _, _ := unstructured.NestedString(live.Object, "spec", "valuesContent")
	var v struct {
		Deployment struct {
			PodAnnotations map[string]string `json:"podAnnotations"`
		} `json:"deployment"`
	}
	if vc == "" || sigsyaml.Unmarshal([]byte(vc), &v) != nil {
		return ""
	}
	return v.Deployment.PodAnnotations[dnsStampAnnotation]
}

// apiReason is a short reason from a Kubernetes API error, which never
// carries a Secret's data.
func apiReason(err error) string {
	if s, ok := err.(apierrors.APIStatus); ok {
		if r := s.Status().Reason; r != "" {
			return strings.ToLower(string(r))
		}
	}
	return err.Error()
}
