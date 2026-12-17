package cluster

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	k8stesting "k8s.io/client-go/testing"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/netpeers"
)

func testGatewayOpts() GatewayOpts {
	return GatewayOpts{
		Domain:       "example.com",
		Image:        "ghcr.io/hatch-work/hatchyard:v0.2.0",
		IngressClass: "traefik",
		Policy:       []byte("scans:\n  block_on: high\n"),
	}
}

// gatewayDocs splits GatewayManifests output into raw documents keyed by
// "Kind/name".
func gatewayDocs(t *testing.T, o GatewayOpts) (map[string][]byte, []string) {
	t.Helper()
	data, err := GatewayManifests(o)
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string][]byte{}
	var order []string
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatal(err)
		}
		if len(doc) == 0 {
			continue
		}
		raw, err := sigsyaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		md, _ := doc["metadata"].(map[string]any)
		key := doc["kind"].(string) + "/" + md["name"].(string)
		docs[key] = raw
		order = append(order, key)
	}
	return docs, order
}

func decodeDoc(t *testing.T, docs map[string][]byte, key string, into any) {
	t.Helper()
	raw, ok := docs[key]
	if !ok {
		t.Fatalf("no %s in the manifests", key)
	}
	if err := sigsyaml.UnmarshalStrict(raw, into); err != nil {
		t.Fatalf("%s: %v", key, err)
	}
}

func TestGatewayManifestsHost(t *testing.T) {
	docs, _ := gatewayDocs(t, testGatewayOpts())

	var ing networkingv1.Ingress
	decodeDoc(t, docs, "Ingress/hatchyard", &ing)
	if ing.Namespace != "hatchyard" {
		t.Fatalf("ingress namespace %q", ing.Namespace)
	}
	if len(ing.Spec.Rules) != 2 || ing.Spec.Rules[0].Host != "yard.example.com" || ing.Spec.Rules[1].Host != "hatchyard-setup.example.com" {
		t.Fatalf("ingress rules %+v", ing.Spec.Rules)
	}
	if len(ing.Spec.TLS) != 2 || ing.Spec.TLS[1].Hosts[0] != "hatchyard-setup.example.com" {
		t.Fatalf("ingress tls %+v", ing.Spec.TLS)
	}
	if ing.Spec.IngressClassName == nil || *ing.Spec.IngressClassName != "traefik" {
		t.Fatalf("ingressClassName %v", ing.Spec.IngressClassName)
	}
	if got := ing.Annotations["traefik.ingress.kubernetes.io/router.tls.certresolver"]; got != "letsencrypt" {
		t.Fatalf("certresolver %q", got)
	}
	if got := ing.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"]; got != "websecure" {
		t.Fatalf("entrypoints %q", got)
	}
	paths := ing.Spec.Rules[0].HTTP.Paths
	if len(paths) != 1 || paths[0].Backend.Service.Name != "hatchyard" || paths[0].Backend.Service.Port.Number != 80 {
		t.Fatalf("ingress paths %+v", paths)
	}

	var dep appsv1.Deployment
	decodeDoc(t, docs, "Deployment/hatchyard-gateway", &dep)
	cs := dep.Spec.Template.Spec.Containers
	if len(cs) != 1 {
		t.Fatalf("%d containers", len(cs))
	}
	c := cs[0]
	if len(c.Args) != 1 || c.Args[0] != "serve" {
		t.Fatalf("args %q", c.Args)
	}
	if c.Image != "ghcr.io/hatch-work/hatchyard:v0.2.0" {
		t.Fatalf("image %q", c.Image)
	}
}

func TestGatewayManifestsDeployment(t *testing.T) {
	docs, order := gatewayDocs(t, testGatewayOpts())
	if order[0] != "Namespace/hatchyard" {
		t.Fatalf("first document is %s, want the namespace", order[0])
	}

	var ns corev1.Namespace
	decodeDoc(t, docs, "Namespace/hatchyard", &ns)
	if ns.Labels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Fatalf("namespace labels %v", ns.Labels)
	}

	var dep appsv1.Deployment
	decodeDoc(t, docs, "Deployment/hatchyard-gateway", &dep)
	if dep.Namespace != "hatchyard" || dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
		t.Fatalf("namespace %q replicas %v", dep.Namespace, dep.Spec.Replicas)
	}
	if dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatalf("strategy %q", dep.Spec.Strategy.Type)
	}
	pod := dep.Spec.Template.Spec
	if pod.ServiceAccountName != "hatchyard-gateway" {
		t.Fatalf("service account %q", pod.ServiceAccountName)
	}
	psc := pod.SecurityContext
	if psc == nil || psc.RunAsNonRoot == nil || !*psc.RunAsNonRoot || psc.RunAsUser == nil || *psc.RunAsUser != 65532 ||
		psc.FSGroup == nil || *psc.FSGroup != 65532 || psc.SeccompProfile == nil || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("pod security context %+v", psc)
	}
	c := pod.Containers[0]
	sc := c.SecurityContext
	if sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem ||
		sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" ||
		sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
		t.Fatalf("container security context %+v", sc)
	}

	env := map[string]corev1.EnvVar{}
	for _, e := range c.Env {
		env[e.Name] = e
	}
	for name, want := range map[string]string{
		"HATCHYARD_LISTEN":          ":8080",
		"HATCHYARD_DB":              "/var/lib/hatchyard/gateway.db",
		"HATCHYARD_POLICY":          "/etc/hatchyard/policy.yaml",
		"HATCHYARD_MASTER_KEY_FILE": "/run/secrets/master/key",
	} {
		if env[name].Value != want {
			t.Fatalf("%s = %q, want %q", name, env[name].Value, want)
		}
	}
	bk := env["HATCHYARD_BOOTSTRAP_KEY_SHA256"]
	if bk.ValueFrom == nil || bk.ValueFrom.SecretKeyRef == nil ||
		bk.ValueFrom.SecretKeyRef.Name != "hatchyard-bootstrap" || bk.ValueFrom.SecretKeyRef.Key != "operator-key-sha256" {
		t.Fatalf("HATCHYARD_BOOTSTRAP_KEY_SHA256 = %+v", bk)
	}

	for _, p := range []*corev1.Probe{c.ReadinessProbe, c.LivenessProbe} {
		if p == nil || p.HTTPGet == nil || p.HTTPGet.Path != "/healthz" || p.HTTPGet.Port.IntValue() != 8080 {
			t.Fatalf("probe %+v", p)
		}
	}

	mounts := map[string]corev1.VolumeMount{}
	for _, m := range c.VolumeMounts {
		mounts[m.Name] = m
	}
	vols := map[string]corev1.Volume{}
	for _, v := range pod.Volumes {
		vols[v.Name] = v
	}
	check := func(path string) (corev1.VolumeMount, corev1.Volume) {
		for _, m := range mounts {
			if m.MountPath == path {
				return m, vols[m.Name]
			}
		}
		t.Fatalf("nothing mounted at %s", path)
		return corev1.VolumeMount{}, corev1.Volume{}
	}
	if _, v := check("/var/lib/hatchyard"); v.PersistentVolumeClaim == nil || v.PersistentVolumeClaim.ClaimName != "hatchyard-data" {
		t.Fatalf("data volume %+v", v)
	}
	m, v := check("/run/secrets/master")
	if !m.ReadOnly || v.Secret == nil || v.Secret.SecretName != "hatchyard-master-key" ||
		v.Secret.DefaultMode == nil || *v.Secret.DefaultMode != 0o400 ||
		len(v.Secret.Items) != 1 || v.Secret.Items[0].Key != "key" || v.Secret.Items[0].Path != "key" {
		t.Fatalf("master key mount %+v volume %+v", m, v)
	}
	// The policy, and the private network's read token hash where
	// netpeers looks for it, optional so a gateway starts without it.
	if _, v := check("/etc/hatchyard"); v.Projected == nil || len(v.Projected.Sources) != 2 ||
		v.Projected.Sources[0].ConfigMap == nil || v.Projected.Sources[0].ConfigMap.Name != "hatchyard-policy" {
		t.Fatalf("policy volume %+v", v)
	} else if s := v.Projected.Sources[1].Secret; s == nil || s.Name != TunnelReadHashSecret || s.Optional == nil || !*s.Optional ||
		len(s.Items) != 1 || "/etc/hatchyard/"+s.Items[0].Path != netpeers.TokenHashFile {
		t.Fatalf("read token hash %+v", v.Projected.Sources[1])
	}

	var pvc corev1.PersistentVolumeClaim
	decodeDoc(t, docs, "PersistentVolumeClaim/hatchyard-data", &pvc)
	if len(pvc.Spec.AccessModes) != 1 || pvc.Spec.AccessModes[0] != corev1.ReadWriteOnce ||
		pvc.Spec.Resources.Requests.Storage().String() != "1Gi" {
		t.Fatalf("pvc %+v", pvc.Spec)
	}

	var cm corev1.ConfigMap
	decodeDoc(t, docs, "ConfigMap/hatchyard-policy", &cm)
	if cm.Data["policy.yaml"] != "scans:\n  block_on: high\n" {
		t.Fatalf("policy %q", cm.Data["policy.yaml"])
	}

	var svc corev1.Service
	decodeDoc(t, docs, "Service/hatchyard", &svc)
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Port != 80 || svc.Spec.Ports[0].TargetPort.IntValue() != 8080 {
		t.Fatalf("service ports %+v", svc.Spec.Ports)
	}
	for k, v := range svc.Spec.Selector {
		if dep.Spec.Template.Labels[k] != v {
			t.Fatalf("service selector %v does not match pod labels %v", svc.Spec.Selector, dep.Spec.Template.Labels)
		}
	}

	var sa corev1.ServiceAccount
	decodeDoc(t, docs, "ServiceAccount/hatchyard-gateway", &sa)
	if sa.Namespace != "hatchyard" {
		t.Fatalf("service account namespace %q", sa.Namespace)
	}
	var crb rbacv1.ClusterRoleBinding
	decodeDoc(t, docs, "ClusterRoleBinding/hatchyard-gateway", &crb)
	if crb.RoleRef.Kind != "ClusterRole" || crb.RoleRef.Name != "hatchyard-gateway" ||
		len(crb.Subjects) != 1 || crb.Subjects[0].Kind != "ServiceAccount" ||
		crb.Subjects[0].Name != "hatchyard-gateway" || crb.Subjects[0].Namespace != "hatchyard" {
		t.Fatalf("binding %+v", crb)
	}
}

func TestGatewayManifestsLeastPrivilege(t *testing.T) {
	docs, _ := gatewayDocs(t, testGatewayOpts())
	var cr rbacv1.ClusterRole
	decodeDoc(t, docs, "ClusterRole/hatchyard-gateway", &cr)
	got := map[string]bool{}
	for _, r := range cr.Rules {
		if len(r.NonResourceURLs) > 0 || len(r.ResourceNames) > 0 {
			t.Fatalf("unexpected rule %+v", r)
		}
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				for _, v := range r.Verbs {
					got[g+"|"+res+"|"+v] = true
				}
			}
		}
	}
	want := map[string]bool{
		"|namespaces|get": true, "|namespaces|list": true,
		"apps|deployments|get": true, "apps|deployments|list": true,
		"apps|statefulsets|get": true, "apps|statefulsets|list": true,
		"|pods|get": true, "|pods|list": true,
		"|pods/log|get":                   true,
		"apps|deployments|patch":          true,
		"networking.k8s.io|ingresses|get": true, "networking.k8s.io|ingresses|list": true,
		// The health check: node conditions, read only.
		"|nodes|get": true, "|nodes|list": true,
		// What an app uses now, for the operator's tracking: read only.
		"metrics.k8s.io|pods|get": true, "metrics.k8s.io|pods|list": true,
		// Sleeping apps, held to app namespaces by hatchyard-gateway-sleep.
		"apps|deployments/scale|patch": true, "apps|statefulsets/scale|patch": true,
		"argoproj.io|rollouts/scale|patch": true,
		// Blue/green apps: read like a Deployment; patched only to restart
		// them (spec.restartAt), held to that by hatchyard-gateway-sleep.
		"argoproj.io|rollouts|get": true, "argoproj.io|rollouts|list": true, "argoproj.io|rollouts|patch": true,
		// The image cleanup reads every workload's images: read only.
		"apps|daemonsets|get": true, "apps|daemonsets|list": true,
		"apps|replicasets|get": true, "apps|replicasets|list": true,
		"|replicationcontrollers|get": true, "|replicationcontrollers|list": true,
		"batch|jobs|get": true, "batch|jobs|list": true,
		"batch|cronjobs|get": true, "batch|cronjobs|list": true,
	}
	for k := range want {
		if !got[k] {
			t.Errorf("missing %s", k)
		}
	}
	for k := range got {
		if !want[k] {
			t.Errorf("extra permission %s", k)
		}
	}
}

// The build queue's rights are a Role in the build namespace only, with
// exactly these verbs: no Secret reads, no policy writes, nothing elsewhere.
func TestGatewayManifestsBuildRoleLeastPrivilege(t *testing.T) {
	docs, order := gatewayDocs(t, testGatewayOpts())
	if order[0] != "Namespace/hatchyard" || order[1] != "Namespace/hatchyard-build" {
		t.Fatalf("the namespaces must come first: %v", order[:2])
	}
	var ns corev1.Namespace
	decodeDoc(t, docs, "Namespace/hatchyard-build", &ns)
	if ns.Labels["pod-security.kubernetes.io/enforce"] != "baseline" {
		t.Fatalf("build namespace labels %v", ns.Labels)
	}
	var role rbacv1.Role
	decodeDoc(t, docs, "Role/hatchyard-gateway-builds", &role)
	if role.Namespace != BuildNamespace {
		t.Fatalf("the build role is in %q", role.Namespace)
	}
	got := map[string]bool{}
	for _, r := range role.Rules {
		if len(r.NonResourceURLs) > 0 || len(r.ResourceNames) > 0 {
			t.Fatalf("unexpected rule %+v", r)
		}
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				for _, v := range r.Verbs {
					got[g+"|"+res+"|"+v] = true
				}
			}
		}
	}
	want := map[string]bool{
		"batch|jobs|create": true, "batch|jobs|get": true, "batch|jobs|list": true, "batch|jobs|patch": true, "batch|jobs|delete": true,
		"|secrets|create": true, "|pods|get": true, "|pods|list": true, "|pods/log|get": true,
		"networking.k8s.io|networkpolicies|get": true, "|resourcequotas|get": true,
	}
	for k := range want {
		if !got[k] {
			t.Errorf("missing %s", k)
		}
	}
	for k := range got {
		if !want[k] {
			t.Errorf("extra permission %s", k)
		}
	}
	var rb rbacv1.RoleBinding
	decodeDoc(t, docs, "RoleBinding/hatchyard-gateway-builds", &rb)
	if rb.Namespace != BuildNamespace || rb.RoleRef.Kind != "Role" || len(rb.Subjects) != 1 ||
		rb.Subjects[0].Name != "hatchyard-gateway" || rb.Subjects[0].Namespace != "hatchyard" {
		t.Fatalf("binding %+v", rb)
	}
}

func TestGatewayManifestsRejectsBadInput(t *testing.T) {
	cases := map[string]func(*GatewayOpts){
		"bad domain":  func(o *GatewayOpts) { o.Domain = "example.com\nkind: Secret" },
		"empty image": func(o *GatewayOpts) { o.Image = "" },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			o := testGatewayOpts()
			mut(&o)
			if _, err := GatewayManifests(o); err == nil {
				t.Fatal("no error")
			}
		})
	}
}

// gatewayHarness is a harness whose mapper knows every kind the gateway
// uses.
func gatewayHarness(t *testing.T, objs ...*corev1.Secret) *harness {
	t.Helper()
	h := newHarness(t)
	for _, s := range objs {
		if _, err := h.typed.CoreV1().Secrets(s.Namespace).Create(context.Background(), s, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	m := testMapper().(*meta.DefaultRESTMapper)
	add := func(group, kind string, scope meta.RESTScope) {
		m.Add(schema.GroupVersionKind{Group: group, Version: "v1", Kind: kind}, scope)
	}
	add("", "ServiceAccount", meta.RESTScopeNamespace)
	add("", "PersistentVolumeClaim", meta.RESTScopeNamespace)
	add("networking.k8s.io", "Ingress", meta.RESTScopeNamespace)
	add("admissionregistration.k8s.io", "ValidatingAdmissionPolicy", meta.RESTScopeRoot)
	add("admissionregistration.k8s.io", "ValidatingAdmissionPolicyBinding", meta.RESTScopeRoot)
	h.kube.mapper = m
	return h
}

func getSecret(t *testing.T, h *harness, name string) *corev1.Secret {
	t.Helper()
	s, err := h.typed.CoreV1().Secrets("hatchyard").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("secret %s: %v", name, err)
	}
	return s
}

func TestEnsureGatewayAppliesEverything(t *testing.T) {
	h := gatewayHarness(t)
	if _, _, err := EnsureGateway(context.Background(), h.kube, testGatewayOpts()); err != nil {
		t.Fatal(err)
	}
	got := map[string]applied{}
	var first string
	for i, a := range h.applies() {
		if i == 0 {
			first = a.Resource
		}
		got[a.Resource+"/"+a.Name] = a
	}
	if first != "namespaces" {
		t.Fatalf("first apply was %s, want the namespace", first)
	}
	for _, key := range []string{
		"namespaces/hatchyard", "serviceaccounts/hatchyard-gateway",
		"clusterroles/hatchyard-gateway", "clusterrolebindings/hatchyard-gateway",
		"persistentvolumeclaims/hatchyard-data", "configmaps/hatchyard-policy",
		"deployments/hatchyard-gateway", "services/hatchyard", "ingresses/hatchyard",
		"validatingadmissionpolicies/hatchyard-gateway-sleep", "validatingadmissionpolicybindings/hatchyard-gateway-sleep",
		"roles/hatchyard-waker", "rolebindings/hatchyard-waker",
	} {
		a, ok := got[key]
		if !ok {
			t.Fatalf("%s was not applied; applied %v", key, h.applies())
		}
		if a.Opts.FieldManager != "hatchyard" {
			t.Fatalf("%s field manager %q", key, a.Opts.FieldManager)
		}
	}
	if got["clusterroles/hatchyard-gateway"].Namespace != "" {
		t.Fatal("cluster role applied into a namespace")
	}
	if got["deployments/hatchyard-gateway"].Namespace != "hatchyard" {
		t.Fatal("deployment not in namespace hatchyard")
	}
	for k := range got {
		if strings.HasPrefix(k, "secrets/") {
			t.Fatalf("applied a secret: %s", k)
		}
	}
}

func TestEnsureGatewayCreatesMasterKey(t *testing.T) {
	h := gatewayHarness(t)
	if _, _, err := EnsureGateway(context.Background(), h.kube, testGatewayOpts()); err != nil {
		t.Fatal(err)
	}
	s := getSecret(t, h, "hatchyard-master-key")
	if len(s.Data["key"]) != 32 {
		t.Fatalf("master key is %d bytes, want 32", len(s.Data["key"]))
	}
	if bytes.Equal(s.Data["key"], make([]byte, 32)) {
		t.Fatal("master key is all zeros")
	}
}

func TestEnsureGatewayKeepsMasterKey(t *testing.T) {
	orig := bytes.Repeat([]byte{7}, 32)
	pre := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "hatchyard", Name: "hatchyard-master-key", ResourceVersion: "41"},
		Data:       map[string][]byte{"key": append([]byte(nil), orig...)},
	}
	h := gatewayHarness(t, pre)
	for i := 0; i < 2; i++ {
		if _, _, err := EnsureGateway(context.Background(), h.kube, testGatewayOpts()); err != nil {
			t.Fatal(err)
		}
	}
	s := getSecret(t, h, "hatchyard-master-key")
	if !bytes.Equal(s.Data["key"], orig) || len(s.Data) != 1 {
		t.Fatal("the master key changed")
	}
	if s.ResourceVersion != "41" {
		t.Fatalf("the master key secret was written (resourceVersion %s)", s.ResourceVersion)
	}
	for _, a := range h.typed.Actions() {
		if a.GetResource().Resource == "secrets" && a.GetVerb() != "get" && a.GetVerb() != "create" {
			t.Fatalf("unexpected %s on secrets", a.GetVerb())
		}
	}
	for _, a := range h.applies() {
		if a.Resource == "secrets" {
			t.Fatalf("applied secret %s", a.Name)
		}
	}
}

var keyPattern = regexp.MustCompile(`^hy_[A-Za-z0-9_-]{43}$`)

func TestEnsureGatewaySecondRun(t *testing.T) {
	h := gatewayHarness(t)
	ctx := context.Background()
	key, created, err := EnsureGateway(ctx, h.kube, testGatewayOpts())
	if err != nil {
		t.Fatal(err)
	}
	if !created || !keyPattern.MatchString(key) {
		t.Fatalf("first run: created=%v, key has the right form: %v", created, keyPattern.MatchString(key))
	}
	hash1 := string(getSecret(t, h, "hatchyard-bootstrap").Data["operator-key-sha256"])

	key2, created2, err := EnsureGateway(ctx, h.kube, testGatewayOpts())
	if err != nil {
		t.Fatal(err)
	}
	if created2 || key2 != "" {
		t.Fatalf("second run: created=%v, key empty=%v", created2, key2 == "")
	}
	if hash2 := string(getSecret(t, h, "hatchyard-bootstrap").Data["operator-key-sha256"]); hash2 != hash1 {
		t.Fatal("the bootstrap hash changed on the second run")
	}
	// The Deployment still reads the hash on a re-apply.
	var sawEnv bool
	for _, a := range h.applies() {
		if a.Resource == "deployments" && strings.Contains(mustJSON(t, a.Body), "operator-key-sha256") {
			sawEnv = true
		}
	}
	if !sawEnv {
		t.Fatal("the deployment applied without HATCHYARD_BOOTSTRAP_KEY_SHA256")
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := sigsyaml.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestBootstrapStoresOnlyHash(t *testing.T) {
	h := gatewayHarness(t)
	key, created, err := EnsureGateway(context.Background(), h.kube, testGatewayOpts())
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	s := getSecret(t, h, "hatchyard-bootstrap")
	if len(s.Data) != 1 || len(s.StringData) != 0 {
		t.Fatalf("bootstrap secret holds %d data keys and %d string keys, want only the hash", len(s.Data), len(s.StringData))
	}
	got := string(s.Data["operator-key-sha256"])
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(got) {
		t.Fatal("operator-key-sha256 is not 64 lower-case hex characters")
	}
	// The gateway's own hash of the presented key must match.
	if got != gateway.HashKey(key) {
		t.Fatal("operator-key-sha256 is not the gateway's hash of the returned key")
	}
	for _, sec := range []*corev1.Secret{s, getSecret(t, h, "hatchyard-master-key")} {
		for _, v := range sec.Data {
			if bytes.Contains(v, []byte(key)) {
				t.Fatalf("secret %s holds the plain key", sec.Name)
			}
		}
		for _, v := range sec.Annotations {
			if strings.Contains(v, key) {
				t.Fatalf("secret %s annotations hold the plain key", sec.Name)
			}
		}
	}
	for _, a := range h.applies() {
		if strings.Contains(mustJSON(t, a.Body), key) {
			t.Fatalf("applied %s/%s contains the plain key", a.Resource, a.Name)
		}
	}
}

func TestEnsureGatewayBadBootstrapSecret(t *testing.T) {
	pre := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "hatchyard", Name: "hatchyard-bootstrap"},
		Data:       map[string][]byte{"operator-key-sha256": []byte("not-a-hash")},
	}
	h := gatewayHarness(t, pre)
	_, _, err := EnsureGateway(context.Background(), h.kube, testGatewayOpts())
	if err == nil || !strings.Contains(err.Error(), "hatchyard-bootstrap") ||
		!strings.Contains(err.Error(), "fresh install") ||
		!strings.Contains(err.Error(), "hatchyard keys create --name operator2 --grant operator") ||
		strings.Contains(strings.ToLower(err.Error()), "delete") {
		t.Fatalf("err = %v", err)
	}
	s := getSecret(t, h, "hatchyard-bootstrap")
	if string(s.Data["operator-key-sha256"]) != "not-a-hash" {
		t.Fatal("the bootstrap secret changed")
	}
	for _, a := range h.typed.Actions() {
		if a.GetResource().Resource == "secrets" && a.GetVerb() != "get" && a.GetVerb() != "create" {
			t.Fatalf("unexpected %s on secrets", a.GetVerb())
		}
	}
}

func TestEnsureGatewayAcceptsMasterKeyForms(t *testing.T) {
	cases := map[string][]byte{
		"raw":         bytes.Repeat([]byte{0xab}, 32),
		"hex":         []byte(strings.Repeat("0f", 32)),
		"hex newline": []byte(strings.Repeat("0f", 32) + "\n"),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			pre := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: "hatchyard", Name: "hatchyard-master-key"},
				Data:       map[string][]byte{"key": append([]byte(nil), data...)},
			}
			h := gatewayHarness(t, pre)
			if _, _, err := EnsureGateway(context.Background(), h.kube, testGatewayOpts()); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(getSecret(t, h, "hatchyard-master-key").Data["key"], data) {
				t.Fatal("the master key changed")
			}
		})
	}
}

func TestEnsureGatewayRefusesBadMasterKey(t *testing.T) {
	bad := []byte(strings.Repeat("zz", 32))
	pre := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "hatchyard", Name: "hatchyard-master-key"},
		Data:       map[string][]byte{"key": append([]byte(nil), bad...)},
	}
	h := gatewayHarness(t, pre)
	if _, _, err := EnsureGateway(context.Background(), h.kube, testGatewayOpts()); err == nil {
		t.Fatal("no error")
	}
	if !bytes.Equal(getSecret(t, h, "hatchyard-master-key").Data["key"], bad) {
		t.Fatal("the master key changed")
	}
}

// The gateway's own namespace is reserved for bundles but is applied
// through the system path, with the restricted level.
func TestEnsureGatewayUsesReservedNamespace(t *testing.T) {
	h := gatewayHarness(t)
	if _, _, err := EnsureGateway(context.Background(), h.kube, testGatewayOpts()); err != nil {
		t.Fatal(err)
	}
	if err := h.kube.EnsureNamespace(context.Background(), "hatchyard"); err == nil {
		t.Fatal("EnsureNamespace accepted hatchyard")
	}
	for _, a := range h.applies() {
		if a.Resource == "namespaces" && a.Name == "hatchyard" {
			lbl := dig(t, a.Body, "metadata", "labels").(map[string]any)
			if lbl["pod-security.kubernetes.io/enforce"] != "restricted" {
				t.Fatalf("labels %v", lbl)
			}
			return
		}
	}
	t.Fatal("namespace hatchyard was not applied")
}

func TestEnsureGatewayBadDomainAppliesNothing(t *testing.T) {
	h := gatewayHarness(t)
	o := testGatewayOpts()
	o.Domain = "nodots"
	if _, _, err := EnsureGateway(context.Background(), h.kube, o); err == nil {
		t.Fatal("no error")
	}
	if len(h.applies()) != 0 || len(h.typed.Actions()) != 0 {
		t.Fatal("touched the cluster")
	}
}

func TestWaitHealthyOK(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		if n.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	if err := waitHealthy(context.Background(), srv.Client(), srv.URL, 5*time.Second, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if n.Load() < 3 {
		t.Fatalf("polled %d times", n.Load())
	}
}

func TestWaitHealthyWrongBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "404 page not found")
	}))
	defer srv.Close()
	err := waitHealthy(context.Background(), srv.Client(), srv.URL, 50*time.Millisecond, time.Millisecond)
	want := "The gateway at " + srv.URL + " did not answer within 50ms."
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestWaitHealthyNothingListening(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	err := waitHealthy(context.Background(), http.DefaultClient, url, 50*time.Millisecond, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "did not answer within") {
		t.Fatalf("err = %v", err)
	}
}

func TestWaitHealthyPublic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	}))
	defer srv.Close()
	if err := WaitHealthy(context.Background(), srv.URL, 5*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayExists(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	if ok, err := h.kube.GatewayExists(ctx); err != nil || ok {
		t.Fatalf("empty cluster: exists=%v err=%v", ok, err)
	}
	h = newHarness(t, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "hatchyard", Name: "hatchyard-gateway"}})
	if ok, err := h.kube.GatewayExists(ctx); err != nil || !ok {
		t.Fatalf("with gateway: exists=%v err=%v", ok, err)
	}
	h = newHarness(t)
	h.typed.PrependReactor("get", "deployments", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	if _, err := h.kube.GatewayExists(ctx); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("API failure: err=%v", err)
	}
}

func TestGatewayExistsFromMasterKey(t *testing.T) {
	// Kept secrets from an earlier install count as an existing gateway.
	h := newHarness(t, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "hatchyard", Name: "hatchyard-master-key"}})
	if ok, err := h.kube.GatewayExists(context.Background()); err != nil || !ok {
		t.Fatalf("exists=%v err=%v", ok, err)
	}
}

func TestBootstrapHash(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	if got, err := h.kube.BootstrapHash(ctx); err != nil || got != "" {
		t.Fatalf("absent: %q %v", got, err)
	}
	hash := strings.Repeat("ab", 32)
	h = newHarness(t, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "hatchyard", Name: "hatchyard-bootstrap"},
		Data:       map[string][]byte{"operator-key-sha256": []byte(hash + "\n")},
	})
	if got, err := h.kube.BootstrapHash(ctx); err != nil || got != hash {
		t.Fatalf("present: %q %v", got, err)
	}
	h = newHarness(t)
	h.typed.PrependReactor("get", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("connection refused")
	})
	if _, err := h.kube.BootstrapHash(ctx); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("API failure: %v", err)
	}
}

func TestGatewayManifestsSentryDSN(t *testing.T) {
	envOf := func(o GatewayOpts) map[string]string {
		docs, _ := gatewayDocs(t, o)
		var dep appsv1.Deployment
		decodeDoc(t, docs, "Deployment/hatchyard-gateway", &dep)
		out := map[string]string{}
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			out[e.Name] = e.Value
		}
		return out
	}
	if _, ok := envOf(testGatewayOpts())["HATCHYARD_SENTRY_DSN"]; ok {
		t.Fatal("the gateway gets a DSN when none is set")
	}
	o := testGatewayOpts()
	o.SentryDSN = "https://abc123@o1.ingest.example.com/42"
	if got := envOf(o)["HATCHYARD_SENTRY_DSN"]; got != o.SentryDSN {
		t.Fatalf("HATCHYARD_SENTRY_DSN = %q", got)
	}
	o.SentryDSN = "http://abc123@o1.ingest.example.com/42"
	if _, err := GatewayManifests(o); err == nil || strings.Contains(err.Error(), "abc123") {
		t.Fatalf("an unsafe DSN: %v", err)
	}
}

// Wildcard certificates on: the gateway's two names share the domain's one
// certificate, and the gateway hears the zone for its waker. Off, neither.
func TestGatewayManifestsWildcard(t *testing.T) {
	envOf := func(docs map[string][]byte) map[string]string {
		var dep appsv1.Deployment
		decodeDoc(t, docs, "Deployment/hatchyard-gateway", &dep)
		out := map[string]string{}
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			out[e.Name] = e.Value
		}
		return out
	}
	o := testGatewayOpts()
	docs, _ := gatewayDocs(t, o)
	var ing networkingv1.Ingress
	decodeDoc(t, docs, "Ingress/hatchyard", &ing)
	if len(ing.Annotations) != 2 || ing.Annotations["traefik.ingress.kubernetes.io/router.tls.certresolver"] != "letsencrypt" {
		t.Fatalf("off: annotations %v", ing.Annotations)
	}
	if _, ok := envOf(docs)["HATCHYARD_WILDCARD_ZONE"]; ok {
		t.Fatal("off: the gateway was given a wildcard zone")
	}

	o.Wildcard = o.Domain
	docs, _ = gatewayDocs(t, o)
	ing = networkingv1.Ingress{}
	decodeDoc(t, docs, "Ingress/hatchyard", &ing)
	want := map[string]string{
		"traefik.ingress.kubernetes.io/router.tls.certresolver":   "letsencrypt-dns",
		"traefik.ingress.kubernetes.io/router.entrypoints":        "websecure",
		"traefik.ingress.kubernetes.io/router.tls.domains.0.main": "example.com",
		"traefik.ingress.kubernetes.io/router.tls.domains.0.sans": "*.example.com",
	}
	for k, v := range want {
		if ing.Annotations[k] != v {
			t.Errorf("on: %s = %q, want %q", k, ing.Annotations[k], v)
		}
	}
	if len(ing.Spec.TLS) != 2 || ing.Spec.TLS[0].Hosts[0] != "yard.example.com" {
		t.Fatalf("on: the TLS hosts changed: %+v", ing.Spec.TLS)
	}
	if got := envOf(docs)["HATCHYARD_WILDCARD_ZONE"]; got != "example.com" {
		t.Fatalf("on: HATCHYARD_WILDCARD_ZONE = %q", got)
	}

	o.Wildcard = "other.example.com"
	if _, err := GatewayManifests(o); err == nil {
		t.Fatal("a wildcard for another domain was taken")
	}
}

// The gateway gets the cookie zone in force as HATCHYARD_COOKIE_ZONE, only
// when there is one and only in domain mode.
func TestGatewayManifestsCookieZone(t *testing.T) {
	envOf := func(o GatewayOpts) map[string]string {
		docs, _ := gatewayDocs(t, o)
		var dep appsv1.Deployment
		decodeDoc(t, docs, "Deployment/hatchyard-gateway", &dep)
		out := map[string]string{}
		for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
			out[e.Name] = e.Value
		}
		return out
	}
	if _, ok := envOf(testGatewayOpts())["HATCHYARD_COOKIE_ZONE"]; ok {
		t.Fatal("the gateway gets a cookie zone when none is in force")
	}
	o := testGatewayOpts()
	o.Domain, o.CookieZone = "acme.example.com", "example.com"
	if got := envOf(o)["HATCHYARD_COOKIE_ZONE"]; got != "example.com" {
		t.Fatalf("HATCHYARD_COOKIE_ZONE = %q", got)
	}
}
