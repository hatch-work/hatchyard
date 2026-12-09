//go:build live

package livetest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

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

// testHTTP is an HTTP client that trusts the test's CA only.
func testHTTP(t *testing.T, caFile string, timeout time.Duration) *http.Client {
	t.Helper()
	pemBytes, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pemBytes)
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	return &http.Client{Transport: tr, Timeout: timeout}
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

// pointNamesAtTraefik makes the cluster's DNS answer the stack's sslip.io
// names with Traefik's service, so the tools reach each other the way they
// do on a real install: through the ingress, over HTTPS. (Outside, those
// names are 127.0.0.1, which inside a pod is the pod itself.) k3s's CoreDNS
// reads *.override files from the coredns-custom ConfigMap.
func pointNamesAtTraefik(ctx context.Context, t *testing.T, kube kubernetes.Interface) {
	t.Helper()
	target := "traefik.kube-system.svc.cluster.local"
	var rules strings.Builder
	for _, h := range stackHosts {
		fmt.Fprintf(&rules, "rewrite name %s.%s %s\n", h, domain, target)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "coredns-custom", Namespace: "kube-system"},
		Data:       map[string]string{"sslip.override": rules.String()},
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

// docker runs docker with args and returns its combined output, or an
// error that carries it.
func docker(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("docker %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// caBundles are the files Go's crypto/x509 reads the system's CAs from on
// Linux, in its order; the node's k3s and containerd read the first that
// exists.
const caBundles = "/etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/ca-bundle.pem /etc/pki/tls/cacert.pem /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem /etc/ssl/cert.pem"

// pointNodeAtRegistry does on the k3d node what hatchyard add registry does
// on a k3s box it installed (it leaves a cluster it did not install alone):
// the registries.yaml mirror, written by the same code
// (cluster.NodeRegistry), then a restart of the node so containerd reads
// it. The node's containerd also has to reach the registry's token realm,
// https://yard.<domain>/registry/token: it gets the test's CA, and an
// /etc/hosts line sending yard.<domain> to Traefik's cluster IP. node is
// the docker container of the cluster's one node.
func pointNodeAtRegistry(ctx context.Context, t *testing.T, kube kubernetes.Interface, hk *cluster.Kube, node, work, caFile, cfgDir string) {
	t.Helper()
	ip, err := hk.RegistryClusterIP(ctx)
	if err != nil {
		t.Fatalf("could not find the registry's cluster IP: %v", err)
	}
	opKey, err := os.ReadFile(filepath.Join(cfgDir, "operator.key"))
	if err != nil {
		t.Fatalf("could not read the operator key: %v", err)
	}
	gw := client.New(gatewayURL, strings.TrimSpace(string(opKey)), client.WithHTTPClient(testHTTP(t, caFile, time.Minute)))
	pw, err := gw.GetSecret(ctx, "registry", "pull-password")
	if err != nil {
		t.Fatalf("could not read the registry's pull password from the gateway: %v", err)
	}
	hc := testHTTP(t, caFile, 10*time.Second)
	n := &cluster.NodeRegistry{
		Path: filepath.Join(work, "registries.yaml"),
		Log:  func(s string) { t.Log(s) },
		Restart: func(ctx context.Context) error {
			if _, err := docker(ctx, "cp", filepath.Join(work, "registries.yaml"), node+":/etc/rancher/k3s/registries.yaml"); err != nil {
				return err
			}
			if _, err := docker(ctx, "cp", caFile, node+":/tmp/live-ca.pem"); err != nil {
				return err
			}
			script := `for f in ` + caBundles + `; do if [ -f "$f" ]; then cat /tmp/live-ca.pem >> "$f" && exit 0; fi; done; echo "no CA bundle on the node" >&2; exit 1`
			if _, err := docker(ctx, "exec", node, "sh", "-c", script); err != nil {
				return fmt.Errorf("could not add the test's CA to the node: %w", err)
			}
			t.Log("Restarting the k3d node so k3s reads registries.yaml; every pod restarts with it.")
			_, err := docker(ctx, "restart", node)
			return err
		},
		Ready: func(ctx context.Context) error {
			deadline := time.Now().Add(6 * time.Minute)
			for {
				err := nodeAndGatewayReady(ctx, kube, hc)
				if err == nil {
					return nil
				}
				if time.Now().After(deadline) || ctx.Err() != nil {
					return fmt.Errorf("the node or the gateway did not come back within 6 minutes of the restart: %w", err)
				}
				sleep(ctx, 5*time.Second)
			}
		},
	}
	if err := n.Configure(ctx, ip, string(pw)); err != nil {
		t.Fatalf("could not point the node at the registry: %v", err)
	}
	// Docker writes /etc/hosts afresh when a container starts, so this goes
	// in after the restart.
	traefik, err := kube.CoreV1().Services("kube-system").Get(ctx, "traefik", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("could not read Traefik's Service: %v", err)
	}
	line := traefik.Spec.ClusterIP + " yard." + domain
	if _, err := docker(ctx, "exec", node, "sh", "-c", "echo '"+line+"' >> /etc/hosts"); err != nil {
		t.Fatalf("could not send yard.%s to Traefik on the node: %v", domain, err)
	}
	t.Logf("The node pulls %s from %s:5000, signing in at %s/registry/token.", cluster.RegistryHost, ip, gatewayURL)
}

// nodeAndGatewayReady is nil when every node is Ready and the gateway
// answers its health check over HTTPS.
func nodeAndGatewayReady(ctx context.Context, kube kubernetes.Interface, hc *http.Client) error {
	nodes, err := kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for _, n := range nodes.Items {
		ready := false
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		if !ready {
			return fmt.Errorf("node %s is not Ready", n.Name)
		}
	}
	code, _, err := httpsGet(ctx, hc, gatewayURL+"/healthz")
	if err != nil {
		return fmt.Errorf("the gateway does not answer: %w", err)
	}
	if code != http.StatusOK {
		return fmt.Errorf("the gateway's health check answers %d", code)
	}
	return nil
}

// trustCAInArgo adds the test's CA for gitea.<domain> to ArgoCD's
// argocd-tls-certs-cm, which its repo server reads to clone over HTTPS. On
// a real install Gitea's certificate is Let's Encrypt's and nothing is
// needed.
//
// The repo server sees the ConfigMap as files in /app/config/tls, and the
// kubelet brings a change of a ConfigMap into a running pod only on its
// next sync, up to a minute or two later. Until then ArgoCD cannot reach
// Gitea, and refuses every change of an application (it tests the
// repository on each). So this waits until the CA is in the pod, as
// trustCAInJenkins checks Jenkins from inside: a CA problem is named here,
// not as a failed hand-over later.
func trustCAInArgo(ctx context.Context, t *testing.T, kube kubernetes.Interface, hk *cluster.Kube, caFile string) {
	t.Helper()
	ca, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	cms := kube.CoreV1().ConfigMaps("argocd")
	cm, err := cms.Get(ctx, "argocd-tls-certs-cm", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "argocd-tls-certs-cm", Namespace: "argocd",
			Labels: map[string]string{"app.kubernetes.io/part-of": "argocd"}}}
		if cm, err = cms.Create(ctx, cm, metav1.CreateOptions{}); err != nil {
			t.Fatalf("could not make ArgoCD's argocd-tls-certs-cm: %v", err)
		}
	} else if err != nil {
		t.Fatalf("could not read ArgoCD's argocd-tls-certs-cm: %v", err)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data["gitea."+domain] = string(ca)
	if _, err := cms.Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("could not add the test's CA to ArgoCD's argocd-tls-certs-cm: %v", err)
	}
	file := "/app/config/tls/gitea." + domain
	waitFor(ctx, t, 4*time.Minute, "ArgoCD's repo server to have the test's CA in "+file, func() error {
		pod, err := hk.PodFor(ctx, "argocd", "app.kubernetes.io/component=repo-server")
		if err != nil {
			return err
		}
		var got bytes.Buffer
		if err := hk.Exec(ctx, "argocd", pod, "repo-server", []string{"cat", file}, nil, &got); err != nil {
			return err
		}
		if strings.TrimSpace(got.String()) != strings.TrimSpace(string(ca)) {
			return errors.New("the file is not the test's CA yet")
		}
		return nil
	})
}

// trustCAInJenkins makes the Jenkins controller trust the test's CA: its
// pipelines call Gitea, the gateway and ArgoCD at their public names with
// curl and git. The controller's own CA bundle plus the test's CA goes into
// a ConfigMap mounted over /etc/ssl/certs/ca-certificates.crt, and the
// controller restarts with it. On a real install the certificates are
// Let's Encrypt's and nothing is needed.
func trustCAInJenkins(ctx context.Context, t *testing.T, kube kubernetes.Interface, hk *cluster.Kube, caFile string) {
	t.Helper()
	const ns, bundle = "jenkins", "/etc/ssl/certs/ca-certificates.crt"
	ca, err := os.ReadFile(caFile)
	if err != nil {
		t.Fatal(err)
	}
	pod, err := hk.PodFor(ctx, ns, "app.kubernetes.io/component=jenkins-controller")
	if err != nil {
		t.Fatalf("could not find the Jenkins controller's pod: %v", err)
	}
	var system bytes.Buffer
	if err := hk.Exec(ctx, ns, pod, "jenkins", []string{"cat", bundle}, nil, &system); err != nil {
		t.Fatalf("could not read the Jenkins controller's CA bundle: %v", err)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "hy-live-ca", Namespace: ns},
		Data:       map[string]string{"ca-certificates.crt": strings.TrimRight(system.String(), "\n") + "\n" + string(ca)},
	}
	if _, err := kube.CoreV1().ConfigMaps(ns).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
		t.Fatalf("could not store the CA bundle for Jenkins: %v", err)
	}
	patch, _ := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
		"volumes": []any{map[string]any{"name": "hy-live-ca", "configMap": map[string]any{"name": "hy-live-ca"}}},
		"containers": []any{map[string]any{"name": "jenkins",
			"volumeMounts": []any{map[string]any{"name": "hy-live-ca", "mountPath": bundle, "subPath": "ca-certificates.crt", "readOnly": true}}}},
	}}}})
	sts := kube.AppsV1().StatefulSets(ns)
	if _, err := sts.Patch(ctx, "jenkins", types.StrategicMergePatchType, patch, metav1.PatchOptions{}); err != nil {
		t.Fatalf("could not mount the CA bundle into Jenkins: %v", err)
	}
	waitFor(ctx, t, 8*time.Minute, "Jenkins to restart with the test's CA", func() error {
		s, err := sts.Get(ctx, "jenkins", metav1.GetOptions{})
		if err != nil {
			return err
		}
		want := int32(1)
		if s.Spec.Replicas != nil {
			want = *s.Spec.Replicas
		}
		if s.Status.ObservedGeneration < s.Generation || s.Status.UpdatedReplicas != want || s.Status.ReadyReplicas != want || s.Status.CurrentRevision != s.Status.UpdateRevision {
			return fmt.Errorf("%d of %d pods updated and %d ready", s.Status.UpdatedReplicas, want, s.Status.ReadyReplicas)
		}
		return nil
	})
	// Check from inside, so a CA problem is named here and not as a
	// failed build later.
	pod, err = hk.PodFor(ctx, ns, "app.kubernetes.io/component=jenkins-controller")
	if err != nil {
		t.Fatalf("could not find the restarted Jenkins controller's pod: %v", err)
	}
	for _, h := range []string{"gitea", "yard", "argocd"} {
		url := "https://" + h + "." + domain + "/"
		var out bytes.Buffer
		if err := hk.Exec(ctx, ns, pod, "jenkins", []string{"curl", "-sS", "-o", "/dev/null", "-w", "%{http_code}", "--max-time", "20", url}, nil, &out); err != nil {
			t.Fatalf("The Jenkins controller cannot reach %s over HTTPS, so its pipelines could not either: %v", url, err)
		}
		t.Logf("Jenkins reaches %s (HTTP %s).", url, out.String())
	}
}

// describeCluster logs each pod that is not running well with the end of
// its log, the gateway's log, and the latest warning events, to explain a
// failure.
func describeCluster(t *testing.T, kube kubernetes.Interface) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	pods, err := kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Logf("could not list the cluster's pods: %v", err)
		return
	}
	tail := func(ns, pod, container string, lines int64, previous bool) {
		raw, err := kube.CoreV1().Pods(ns).GetLogs(pod, &corev1.PodLogOptions{Container: container, TailLines: ptr(lines), Previous: previous}).DoRaw(ctx)
		if err != nil {
			return
		}
		which := "log"
		if previous {
			which = "log before its last restart"
		}
		t.Logf("---- %s of %s/%s (%s), last %d lines:\n%s", which, ns, pod, container, lines, redact(string(raw)))
	}
	t.Log("---- pods:")
	for _, p := range pods.Items {
		var states []string
		healthy := p.Status.Phase == corev1.PodRunning || p.Status.Phase == corev1.PodSucceeded
		for _, cs := range p.Status.ContainerStatuses {
			s := fmt.Sprintf("%s ready=%v restarts=%d", cs.Name, cs.Ready, cs.RestartCount)
			if w := cs.State.Waiting; w != nil {
				s += " waiting: " + w.Reason + " " + w.Message
			}
			if term := cs.LastTerminationState.Terminated; term != nil {
				s += fmt.Sprintf(" last exit: %d %s", term.ExitCode, term.Reason)
			}
			if p.Status.Phase == corev1.PodRunning && (!cs.Ready || cs.RestartCount > 0) {
				healthy = false
			}
			states = append(states, s)
		}
		t.Logf("pod %s/%s %s: %s", p.Namespace, p.Name, p.Status.Phase, strings.Join(states, "; "))
		gateway := p.Namespace == "hatchyard"
		if healthy && !gateway {
			continue
		}
		for _, cs := range p.Status.ContainerStatuses {
			tail(p.Namespace, p.Name, cs.Name, 40, false)
			if cs.RestartCount > 0 {
				tail(p.Namespace, p.Name, cs.Name, 20, true)
			}
		}
	}
	events, err := kube.CoreV1().Events("").List(ctx, metav1.ListOptions{FieldSelector: "type=Warning"})
	if err != nil {
		t.Logf("could not list the cluster's events: %v", err)
		return
	}
	when := func(e corev1.Event) time.Time {
		if !e.LastTimestamp.IsZero() {
			return e.LastTimestamp.Time
		}
		return e.EventTime.Time
	}
	sort.Slice(events.Items, func(i, j int) bool { return when(events.Items[i]).Before(when(events.Items[j])) })
	items := events.Items
	if len(items) > 30 {
		items = items[len(items)-30:]
	}
	t.Logf("---- the last %d warning events:", len(items))
	for _, e := range items {
		t.Logf("%s %s %s/%s: %s (x%d)", when(e).UTC().Format("15:04:05"), e.Reason, e.InvolvedObject.Namespace, e.InvolvedObject.Name, redact(e.Message), e.Count)
	}
}
