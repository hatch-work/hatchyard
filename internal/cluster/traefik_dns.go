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

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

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
	// restartAnnotation makes Traefik restart when only its token changed:
	// an environment variable from a Secret is read when the pod starts.
	restartAnnotation = "hatchyard.dev/restarted-at"
)

// dnsTokenEnv is the environment variable lego (Traefik's ACME library)
// reads each provider's token from.
var dnsTokenEnv = map[string]string{config.DNSProviderDigitalOcean: "DO_AUTH_TOKEN"}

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
type DNSChallenge struct {
	Provider string
	Token    DNSToken
}

// LoadDNSChallenge reads provider's token from path. The file must be a
// plain file (not a link), readable by its owner only (mode 600 or 400),
// and owned by root or by the user running Hatchyard; when Hatchyard runs
// as root, by root. It must hold one token and nothing else. Errors name
// the file and what to fix, never what is in it.
func LoadDNSChallenge(provider, path string) (*DNSChallenge, error) {
	if err := config.ValidateDNSProvider(provider); err != nil {
		return nil, err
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
// its own storage file, and the provider.
func dnsResolver(email, provider string) traefikResolver {
	return traefikResolver{ACME: traefikACMEValues{
		Email:        email,
		Storage:      dnsStorage,
		DNSChallenge: &traefikDNSChallenge{Provider: provider},
	}}
}

// dnsTokenEnvVar is Traefik's environment variable for the token: a
// reference to the Secret, never the value.
func dnsTokenEnvVar(provider string) (corev1.EnvVar, error) {
	name, ok := dnsTokenEnv[provider]
	if !ok {
		return corev1.EnvVar{}, config.ValidateDNSProvider(provider)
	}
	return corev1.EnvVar{Name: name, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: dnsTokenSecret}, Key: dnsTokenKey,
	}}}, nil
}

// putDNSToken writes the token into its Secret. It reports whether the
// Secret changed, so a Traefik that keeps its settings restarts to read the
// new token.
func (k *Kube) putDNSToken(ctx context.Context, tok DNSToken) (bool, error) {
	secrets := k.typed.CoreV1().Secrets(traefikNamespace)
	want := []byte(string(tok))
	cur, err := secrets.Get(ctx, dnsTokenSecret, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		s := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: dnsTokenSecret, Namespace: traefikNamespace, Labels: map[string]string{ManagedByLabel: "hatchyard"}},
			Type:       corev1.SecretTypeOpaque,
			Data:       map[string][]byte{dnsTokenKey: want},
		}
		if _, err := secrets.Create(ctx, s, metav1.CreateOptions{FieldManager: fieldManager}); err != nil {
			return false, fmt.Errorf("could not save the DNS token in the cluster (Secret %s/%s): %s", traefikNamespace, dnsTokenSecret, apiReason(err))
		}
		return true, nil
	case err != nil:
		return false, fmt.Errorf("could not read the Secret %s/%s: %s", traefikNamespace, dnsTokenSecret, apiReason(err))
	}
	if subtle.ConstantTimeCompare(cur.Data[dnsTokenKey], want) == 1 {
		return false, nil
	}
	if cur.Labels[ManagedByLabel] != "hatchyard" {
		return false, fmt.Errorf("the Secret %s/%s already exists and Hatchyard did not make it; remove it or rename it, then run again", traefikNamespace, dnsTokenSecret)
	}
	cur.Data = map[string][]byte{dnsTokenKey: want}
	if _, err := secrets.Update(ctx, cur, metav1.UpdateOptions{FieldManager: fieldManager}); err != nil {
		return false, fmt.Errorf("could not save the DNS token in the cluster (Secret %s/%s): %s", traefikNamespace, dnsTokenSecret, apiReason(err))
	}
	return true, nil
}

// dropDNSToken removes the token's Secret when wildcard certificates are
// off. A Secret Hatchyard did not make is left alone.
func (k *Kube) dropDNSToken(ctx context.Context) error {
	secrets := k.typed.CoreV1().Secrets(traefikNamespace)
	cur, err := secrets.Get(ctx, dnsTokenSecret, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || (err == nil && cur.Labels[ManagedByLabel] != "hatchyard") {
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not read the Secret %s/%s: %s", traefikNamespace, dnsTokenSecret, apiReason(err))
	}
	if err := secrets.Delete(ctx, dnsTokenSecret, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("could not remove the DNS token from the cluster (Secret %s/%s): %s", traefikNamespace, dnsTokenSecret, apiReason(err))
	}
	return nil
}

// restartTraefik restarts Traefik's pods, as kubectl rollout restart does.
func (k *Kube) restartTraefik(ctx context.Context) error {
	patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{%q:%q}}}}}`, restartAnnotation, time.Now().UTC().Format(time.RFC3339))
	_, err := k.typed.AppsV1().Deployments(traefikNamespace).Patch(ctx, traefikName, types.StrategicMergePatchType, []byte(patch), metav1.PatchOptions{FieldManager: fieldManager})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not restart Traefik to read the new DNS token: %s. Restart it with: kubectl -n kube-system rollout restart deployment/traefik", apiReason(err))
	}
	return nil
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
