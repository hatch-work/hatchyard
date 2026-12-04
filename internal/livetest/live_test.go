//go:build live

// Package livetest installs Hatchyard for real: a k3d cluster on this
// machine, the gateway built from this checkout, Gitea from its bundle, and
// one MCP call through the gateway to Gitea. It needs Linux, docker, k3d and
// the internet (images, the Gitea chart and sslip.io's DNS), and takes about
// ten minutes. The build tag is the opt-in:
//
//	go test -tags live -timeout 40m ./internal/livetest/ -v
package livetest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	clusterName = "hy-live"
	domain      = "127.0.0.1.sslip.io"
	gatewayURL  = "https://yard." + domain
	// The image as built from deploy/gateway/Dockerfile, then the same
	// image trusting the test's CA, which is what the cluster runs.
	builtImage = "hatchyard-gateway:live-build"
	liveImage  = "hatchyard-gateway:live"
	tlsSecret  = "hatchyard-live-tls"
	clientName = "live"
	toolName   = "gitea.repo_search"
)

// secretPattern matches Hatchyard keys, so nothing the test logs shows one.
var secretPattern = regexp.MustCompile(`hy_[A-Za-z0-9_-]+`)

func redact(s string) string { return secretPattern.ReplaceAllString(s, "hy_<hidden>") }

func TestLiveInstallGatewayAndGitea(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Fatalf("The live test runs on Linux only: it trusts its own certificate authority through SSL_CERT_FILE, which Go honours only on Linux. This machine runs %s.", runtime.GOOS)
	}
	for _, tool := range []string{"docker", "k3d"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("The live test needs %s on the PATH, and it is not there. Install %s, then run the test again.", tool, tool)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	cfgDir := filepath.Join(work, "config")

	// 1. A throwaway certificate authority and a certificate for
	// *.127.0.0.1.sslip.io. Made here, never saved anywhere but the temp dir.
	caFile, certPEM, keyPEM := makeCerts(t, work)

	// 2. The hatchyard program and the gateway image, from this checkout.
	bin := filepath.Join(work, "hatchyard")
	run(ctx, t, root, nil, "go", "build", "-o", bin, "./cmd/hatchyard")
	run(ctx, t, root, nil, "docker", "build", "-f", "deploy/gateway/Dockerfile", "--build-arg", "VERSION=live", "-t", builtImage, ".")
	// The gateway calls Gitea at https://gitea.127.0.0.1.sslip.io from
	// inside the cluster, so it must trust the test's CA too.
	caCtx := filepath.Join(work, "ca-image")
	if err := os.MkdirAll(caCtx, 0o755); err != nil {
		t.Fatal(err)
	}
	copyFile(t, caFile, filepath.Join(caCtx, "live-ca.pem"))
	writeFile(t, filepath.Join(caCtx, "Dockerfile"), "FROM "+builtImage+"\nCOPY live-ca.pem /tmp/live-ca.pem\nRUN cat /tmp/live-ca.pem >> /etc/ssl/certs/ca-certificates.crt && rm /tmp/live-ca.pem\n")
	run(ctx, t, caCtx, nil, "docker", "build", "-t", liveImage, ".")

	// 3. The cluster, deleted when the test ends however it ends.
	_ = exec.Command("k3d", "cluster", "delete", clusterName).Run() // a cluster left by an earlier run
	t.Cleanup(func() {
		out, err := exec.Command("k3d", "cluster", "delete", clusterName).CombinedOutput()
		if err != nil {
			t.Errorf("could not delete the k3d cluster %s: %v\n%s", clusterName, err, out)
		}
	})
	run(ctx, t, root, nil, "k3d", "cluster", "create", clusterName, "--port", "443:443@loadbalancer", "--port", "80:80@loadbalancer", "--wait")
	kubeconfig := filepath.Join(work, "kubeconfig")
	writeFile(t, kubeconfig, run(ctx, t, root, nil, "k3d", "kubeconfig", "get", clusterName))
	run(ctx, t, root, nil, "k3d", "image", "import", liveImage, "-c", clusterName)

	rest, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatalf("could not read the k3d kubeconfig: %v", err)
	}
	kube := kubernetes.NewForConfigOrDie(rest)
	dyn := dynamic.NewForConfigOrDie(rest)
	t.Cleanup(func() {
		if t.Failed() {
			describeCluster(t, kube)
		}
	})

	// 4. HTTPS without Let's Encrypt: Traefik's default certificate is the
	// test's, and inside the cluster the sslip.io names lead to Traefik.
	useTestCertificate(ctx, t, kube, dyn, certPEM, keyPEM)
	pointNamesAtTraefik(ctx, t, kube)

	// 5. Install, as a person would.
	env := []string{"SSL_CERT_FILE=" + caFile}
	upOut := run(ctx, t, work, env, bin, "up",
		"--kubeconfig", kubeconfig,
		"--domain", domain,
		"--email", "live@example.com",
		"--gateway-image", liveImage,
		"--config-dir", cfgDir)
	env = append(env, exportLines(t, upOut)...)
	if _, err := os.Stat(filepath.Join(cfgDir, "operator.key")); err != nil {
		t.Fatalf("up did not save the operator key in %s: %v", cfgDir, err)
	}
	run(ctx, t, work, env, bin, "add", "gitea")
	keyOut := run(ctx, t, work, env, bin, "keys", "create", "--name", clientName, "--grant", "gitea:read")
	clientKey := secretPattern.FindString(keyOut)
	if clientKey == "" {
		t.Fatal("keys create did not print a key")
	}

	// 6. One MCP call, as an AI would make it.
	callGitea(ctx, t, caFile, clientKey)

	// 7. The call is in the audit log.
	logs := run(ctx, t, work, env, bin, "logs", "--client", clientName, "--since", "1h")
	found := false
	for _, line := range strings.Split(logs, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 4 && contains(fields, toolName) && contains(fields, "ok") {
			found = true
		}
	}
	if !found {
		t.Fatalf("hatchyard logs does not show a successful %s call by %s:\n%s", toolName, clientName, redact(logs))
	}
}

// run runs a command in dir with env added to this process's, and returns
// its stdout. It fails the test, with the command's output, if the command
// fails. Output is redacted before it is shown.
func run(ctx context.Context, t *testing.T, dir string, env []string, name string, args ...string) string {
	t.Helper()
	t.Logf("running: %s %s", filepath.Base(name), strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	err := cmd.Run()
	if err != nil {
		t.Fatalf("%s %s failed after %s: %v\nstdout:\n%s\nstderr:\n%s", filepath.Base(name), strings.Join(args, " "), time.Since(start).Round(time.Second), err, redact(stdout.String()), redact(stderr.String()))
	}
	t.Logf("done in %s", time.Since(start).Round(time.Second))
	return stdout.String()
}

// exportLines turns the "export NAME=value" lines up prints into
// environment entries.
func exportLines(t *testing.T, out string) []string {
	t.Helper()
	var env []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "export ")
		if !ok {
			continue
		}
		name, value, ok := strings.Cut(rest, "=")
		if !ok {
			continue
		}
		env = append(env, name+"="+strings.Trim(value, "'"))
	}
	if len(env) == 0 {
		t.Fatalf("up printed no export lines:\n%s", redact(out))
	}
	return env
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// makeCerts writes the CA certificate to <dir>/ca.pem and returns its path,
// with the server certificate and key in PEM.
func makeCerts(t *testing.T, dir string) (caFile string, certPEM, keyPEM []byte) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Hatchyard live test CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "*." + domain},
		DNSNames:     []string{"*." + domain, domain},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	caFile = filepath.Join(dir, "ca.pem")
	writeFile(t, caFile, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})))
	return caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

// useTestCertificate stores the certificate in kube-system and makes it
// Traefik's default, through the TLSStore named default.
func useTestCertificate(ctx context.Context, t *testing.T, kube kubernetes.Interface, dyn dynamic.Interface, certPEM, keyPEM []byte) {
	t.Helper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: tlsSecret, Namespace: "kube-system"},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
	}
	if _, err := kube.CoreV1().Secrets("kube-system").Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		t.Fatalf("could not store the test certificate: %v", err)
	}
	store := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "TLSStore",
		"metadata":   map[string]any{"name": "default", "namespace": "kube-system"},
		"spec":       map[string]any{"defaultCertificate": map[string]any{"secretName": tlsSecret}},
	}}
	gvr := schema.GroupVersionResource{Group: "traefik.io", Version: "v1alpha1", Resource: "tlsstores"}
	// k3s installs Traefik, and its resource types, a little after the
	// cluster is ready.
	waitFor(ctx, t, 5*time.Minute, "Traefik's TLSStore type to exist", func() error {
		_, err := dyn.Resource(gvr).Namespace("kube-system").Create(ctx, store, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return err
	})
}

// pointNamesAtTraefik makes the cluster's DNS answer the sslip.io names
// with Traefik's service, so the gateway reaches Gitea the way it does on a
// real install: through the ingress, over HTTPS. (Outside, those names are
// 127.0.0.1, which inside a pod is the pod itself.) k3s's CoreDNS reads
// *.override files from the coredns-custom ConfigMap.
func pointNamesAtTraefik(ctx context.Context, t *testing.T, kube kubernetes.Interface) {
	t.Helper()
	target := "traefik.kube-system.svc.cluster.local"
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "coredns-custom", Namespace: "kube-system"},
		Data: map[string]string{"sslip.override": "rewrite name yard." + domain + " " + target + "\n" +
			"rewrite name gitea." + domain + " " + target + "\n"},
	}
	if _, err := kube.CoreV1().ConfigMaps("kube-system").Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		t.Fatalf("could not configure the cluster's DNS: %v", err)
	}
	// Restart CoreDNS so it reads the new file.
	pods := kube.CoreV1().Pods("kube-system")
	if err := pods.DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: "k8s-app=kube-dns"}); err != nil {
		t.Fatalf("could not restart the cluster's DNS: %v", err)
	}
	waitFor(ctx, t, 3*time.Minute, "the cluster's DNS to come back", func() error {
		d, err := kube.AppsV1().Deployments("kube-system").Get(ctx, "coredns", metav1.GetOptions{})
		if err != nil {
			return err
		}
		if d.Status.ReadyReplicas < 1 || d.Status.UpdatedReplicas < 1 {
			return errors.New("not ready")
		}
		list, err := pods.List(ctx, metav1.ListOptions{LabelSelector: "k8s-app=kube-dns"})
		if err != nil {
			return err
		}
		for _, p := range list.Items {
			if p.DeletionTimestamp != nil {
				return errors.New("the old pod is still stopping")
			}
		}
		return nil
	})
}

// callGitea makes one MCP tools/call of gitea.repo_search with the client
// key, and fails unless it succeeds.
func callGitea(ctx context.Context, t *testing.T, caFile, key string) {
	t.Helper()
	pemBytes, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pemBytes)
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	hc := &http.Client{Transport: bearer{key: key, next: tr}, Timeout: 2 * time.Minute}

	mc := mcp.NewClient(&mcp.Implementation{Name: "hatchyard-live-test", Version: "0"}, nil)
	session, err := mc.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: gatewayURL + "/mcp", HTTPClient: hc}, nil)
	if err != nil {
		t.Fatalf("could not connect to the gateway over MCP: %v", err)
	}
	defer session.Close()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("could not list the gateway's tools: %v", err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	if !contains(names, toolName) {
		t.Fatalf("the client key does not see %s; it sees: %s", toolName, strings.Join(names, ", "))
	}
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: toolName, Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("the %s call failed: %v", toolName, err)
	}
	if res.IsError {
		var text []string
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text = append(text, tc.Text)
			}
		}
		t.Fatalf("%s answered with an error: %s", toolName, redact(strings.Join(text, " ")))
	}
	t.Logf("%s answered with %d content item(s)", toolName, len(res.Content))
}

type bearer struct {
	key  string
	next http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return b.next.RoundTrip(r)
}

// waitFor retries check every few seconds until it returns nil or the
// timeout passes.
func waitFor(ctx context.Context, t *testing.T, timeout time.Duration, what string, check func() error) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("gave up waiting for %s after %s: %v", what, timeout, err)
		}
		time.Sleep(3 * time.Second)
	}
}

// describeCluster logs each pod that is not running well, and the
// gateway's recent log, to explain a failure.
func describeCluster(t *testing.T, kube kubernetes.Interface) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pods, err := kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Logf("could not list the cluster's pods: %v", err)
		return
	}
	for _, p := range pods.Items {
		var states []string
		for _, cs := range p.Status.ContainerStatuses {
			s := fmt.Sprintf("%s ready=%v restarts=%d", cs.Name, cs.Ready, cs.RestartCount)
			if w := cs.State.Waiting; w != nil {
				s += " waiting: " + w.Reason + " " + w.Message
			}
			states = append(states, s)
		}
		t.Logf("pod %s/%s %s: %s", p.Namespace, p.Name, p.Status.Phase, strings.Join(states, "; "))
		if strings.HasPrefix(p.Name, "hatchyard") || p.Namespace == "hatchyard" {
			raw, err := kube.CoreV1().Pods(p.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{TailLines: ptr(int64(40))}).DoRaw(ctx)
			if err == nil {
				t.Logf("log of %s/%s:\n%s", p.Namespace, p.Name, redact(string(raw)))
			}
		}
	}
}

func ptr[T any](v T) *T { return &v }

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
