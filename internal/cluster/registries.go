package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sigsyaml "sigs.k8s.io/yaml"
)

// The in-cluster registry (bundles/registry) and how the node pulls from it.
//
// Pods reach the registry by its Service name, RegistryHost, through the
// cluster's DNS. The node's container runtime (k3s's containerd) does not
// use the cluster's DNS, so it cannot resolve that name. k3s reads
// /etc/rancher/k3s/registries.yaml at start: Hatchyard writes a mirror there
// that sends pulls for RegistryHost to the Service's cluster IP over plain
// HTTP (kube-proxy makes cluster IPs reachable from the node, and the
// traffic never leaves the machine), with the registry's read user as the
// credential for that endpoint. containerd sends the credentials of a pod's
// imagePullSecret only to the registry named in the image, not to a mirror,
// so the mirror needs its own; the per-namespace pull Secret
// (build.PullSecret) keeps the pod spec correct for any runtime that talks
// to RegistryHost directly.
//
// Nothing is exposed: no NodePort, no hostPort, no Ingress.

const (
	// RegistryHost is the host every image in the in-cluster registry is
	// named with: <RegistryHost>/<team>/<app>@sha256:...
	RegistryHost = "registry.registry.svc.cluster.local:5000"
	// RegistryNamespace and RegistryService name the registry's Service.
	RegistryNamespace = "registry"
	RegistryService   = "registry"
	// RegistryPort is the Service port.
	RegistryPort = 5000
	// RegistryPullUser is the registry's read user (see bundles/registry).
	RegistryPullUser = "pull"
	// K3sRegistriesFile is where k3s reads its registry settings.
	K3sRegistriesFile = "/etc/rancher/k3s/registries.yaml"
)

// registryPasswordRe is the alphabet of the generated registry passwords.
// Anything else is refused before it reaches a file.
var registryPasswordRe = regexp.MustCompile(`^[A-Za-z0-9]{16,128}$`)

// registriesFile is the part of k3s's registries.yaml Hatchyard reads and
// writes. Other top-level keys and other registries are kept as they are.
type registriesFile map[string]any

// MergeRegistries returns existing (the content of registries.yaml, or
// empty) with the mirror for RegistryHost pointing at clusterIP and the
// pull user's credential for that endpoint. An earlier endpoint of the same
// mirror loses its credential. Everything else in the file is kept.
func MergeRegistries(existing []byte, clusterIP, password string) ([]byte, error) {
	ip := net.ParseIP(clusterIP)
	if ip == nil || ip.IsUnspecified() {
		return nil, fmt.Errorf("%q is not a cluster IP address", clusterIP)
	}
	if !registryPasswordRe.MatchString(password) {
		return nil, errors.New("the registry's pull password is not one Hatchyard made; run hatchyard add registry again")
	}
	f := registriesFile{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := sigsyaml.Unmarshal(existing, &f); err != nil {
			return nil, fmt.Errorf("%s is not valid YAML (%v); fix or remove it, then run again", K3sRegistriesFile, err)
		}
		if f == nil {
			f = registriesFile{}
		}
	}
	mirrors, err := section(f, "mirrors")
	if err != nil {
		return nil, err
	}
	configs, err := section(f, "configs")
	if err != nil {
		return nil, err
	}
	endpointHost := net.JoinHostPort(ip.String(), fmt.Sprint(RegistryPort))
	// The credential of an earlier endpoint goes: the cluster IP changes
	// only when the registry's Service was made again.
	if old, ok := mirrors[RegistryHost].(map[string]any); ok {
		if eps, ok := old["endpoint"].([]any); ok {
			for _, e := range eps {
				if s, ok := e.(string); ok {
					if h := hostOf(s); h != "" && h != endpointHost {
						delete(configs, h)
					}
				}
			}
		}
	}
	mirrors[RegistryHost] = map[string]any{"endpoint": []any{"http://" + endpointHost}}
	configs[endpointHost] = map[string]any{"auth": map[string]any{
		"username": RegistryPullUser,
		"password": password,
	}}
	f["mirrors"], f["configs"] = mirrors, configs
	return sigsyaml.Marshal(f)
}

// MirrorConfigured reports whether registries.yaml (its content) sends
// pulls for RegistryHost to clusterIP with the pull user's credential.
func MirrorConfigured(content []byte, clusterIP string) bool {
	f := registriesFile{}
	if sigsyaml.Unmarshal(content, &f) != nil || f == nil {
		return false
	}
	mirrors, err1 := section(f, "mirrors")
	configs, err2 := section(f, "configs")
	if err1 != nil || err2 != nil {
		return false
	}
	endpointHost := net.JoinHostPort(clusterIP, fmt.Sprint(RegistryPort))
	m, _ := mirrors[RegistryHost].(map[string]any)
	eps, _ := m["endpoint"].([]any)
	found := false
	for _, e := range eps {
		found = found || e == "http://"+endpointHost
	}
	c, _ := configs[endpointHost].(map[string]any)
	auth, _ := c["auth"].(map[string]any)
	return found && auth["username"] == RegistryPullUser && auth["password"] != ""
}

// section returns f[key] as a mapping, making it when it is missing.
func section(f registriesFile, key string) (map[string]any, error) {
	v, ok := f[key]
	if !ok || v == nil {
		return map[string]any{}, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: %s is not a mapping; fix it, then run again", K3sRegistriesFile, key)
	}
	return m, nil
}

// hostOf is the host:port of an endpoint URL such as http://10.43.0.9:5000.
func hostOf(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Host
}

// RegistryClusterIP is the cluster IP of the registry's Service.
func (k *Kube) RegistryClusterIP(ctx context.Context) (string, error) {
	svc, err := k.typed.CoreV1().Services(RegistryNamespace).Get(ctx, RegistryService, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", errors.New("the registry's Service is missing; run hatchyard add registry")
	}
	if err != nil {
		return "", fmt.Errorf("could not read the registry's Service: %w", err)
	}
	ip := svc.Spec.ClusterIP
	if net.ParseIP(ip) == nil {
		return "", fmt.Errorf("the registry's Service has no cluster IP (%q)", ip)
	}
	return ip, nil
}

// NodeRegistry writes the registry mirror into k3s's registries.yaml on
// this machine and restarts k3s when the file changed, so containerd reads
// it. Its fields are the machine; tests replace them.
type NodeRegistry struct {
	// Path is the registries.yaml to write; "" is K3sRegistriesFile.
	Path string
	// Restart restarts k3s; nil runs systemctl restart k3s.
	Restart func(ctx context.Context) error
	// Ready waits until the cluster answers again after a restart; nil
	// does not wait.
	Ready func(ctx context.Context) error
	// Log gets one line per thing done.
	Log func(string)
}

// Configure points the node at the registry whose Service has clusterIP,
// authenticated as the pull user. It is safe to run again: an unchanged
// file is not written and k3s is not restarted.
func (n *NodeRegistry) Configure(ctx context.Context, clusterIP, password string) error {
	path := n.Path
	if path == "" {
		path = K3sRegistriesFile
	}
	log := n.Log
	if log == nil {
		log = func(string) {}
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not read %s (run as root): %w", path, err)
	}
	merged, err := MergeRegistries(old, clusterIP, password)
	if err != nil {
		return err
	}
	if bytes.Equal(old, merged) {
		log("The node already pulls from the registry.")
		return nil
	}
	if err := writeFileAtomic(path, merged, 0o600); err != nil {
		return fmt.Errorf("could not write %s (run as root): %w", path, err)
	}
	log("Wrote " + path + "; restarting k3s so the node pulls from the registry.")
	restart := n.Restart
	if restart == nil {
		restart = restartK3s
	}
	if err := restart(ctx); err != nil {
		return fmt.Errorf("%s was written, but k3s could not be restarted (%v). Restart it with: systemctl restart k3s", path, err)
	}
	if n.Ready != nil {
		if err := n.Ready(ctx); err != nil {
			return fmt.Errorf("k3s was restarted but does not answer yet (%v). Check it with: systemctl status k3s", err)
		}
	}
	return nil
}

// writeFileAtomic writes data to a temporary file next to path and renames
// it over path, so k3s never reads half a file.
func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".registries-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// restartK3s restarts the k3s server unit. Running pods keep running: their
// containers outlive the k3s process.
func restartK3s(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "restart", "k3s").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, bytes.TrimSpace(out))
	}
	return nil
}

// WaitK3sReady waits until the k3s API answers again, up to three minutes.
func WaitK3sReady(ctx context.Context) error {
	return newK3sSetup().waitReady(ctx)
}
