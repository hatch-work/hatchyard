package cluster

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

func testPrivateNetworkOpts() PrivateNetworkOpts {
	return PrivateNetworkOpts{
		Domain: "example.com", Image: "ghcr.io/hatch-work/hatchyard:v0.9.0", Email: "a@b.com",
		PodRanges:  []string{"10.42.0.0/16"},
		Workspaces: []TunnelWorkspace{{Name: "hatchyard", Gateway: "http://192.0.2.10:80", Range: netip.MustParsePrefix("100.96.1.0/24")}},
	}
}

func privateNetworkDocs(t *testing.T, o PrivateNetworkOpts) map[string][]byte {
	t.Helper()
	data, err := PrivateNetworkManifests(o)
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string][]byte{}
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatal(err)
		}
		raw, err := sigsyaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		md := doc["metadata"].(map[string]any)
		docs[doc["kind"].(string)+"/"+md["namespace"].(string)+"/"+md["name"].(string)] = raw
	}
	return docs
}

// The constants agree with the tunnel program's own.
func TestTunnelConstantsMatchTheProgram(t *testing.T) {
	if ":"+strconv.Itoa(TunnelFallbackPort) != tunnel.DefaultFallbackListen {
		t.Fatalf("fallback port %d, the tunnel listens on %s", TunnelFallbackPort, tunnel.DefaultFallbackListen)
	}
	if TunnelUDPPort != tunnel.UDPPort || TunnelReadHashPath != netpeers.TokenHashFile ||
		"/etc/hatchyard/"+tunnelReadHashRel != netpeers.TokenHashFile {
		t.Fatal("the tunnel's ports or the hash path drifted from internal/tunnel and internal/netpeers")
	}
}

func TestPrivateNetworkTunnelDeployment(t *testing.T) {
	docs := privateNetworkDocs(t, testPrivateNetworkOpts())
	var dep appsv1.Deployment
	decodeDoc(t, docs, "Deployment/kube-system/hatchyard-tunnel", &dep)
	pod := dep.Spec.Template.Spec
	// internal/tunnel's package doc: never the cluster's CoreDNS.
	if pod.DNSPolicy != corev1.DNSDefault {
		t.Fatalf("dnsPolicy %q, want Default", pod.DNSPolicy)
	}
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Fatal("the tunnel must not get a service account token")
	}
	if dep.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatalf("strategy %q: two pods cannot hold the hostPort", dep.Spec.Strategy.Type)
	}
	if pod.SecurityContext == nil || pod.SecurityContext.RunAsNonRoot == nil || !*pod.SecurityContext.RunAsNonRoot {
		t.Fatal("pod is not non-root")
	}
	if len(pod.Containers) != 1 {
		t.Fatalf("%d containers", len(pod.Containers))
	}
	c := pod.Containers[0]
	sc := c.SecurityContext
	if sc == nil || sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		sc.Capabilities == nil || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || len(sc.Capabilities.Add) != 0 || sc.Privileged != nil {
		t.Fatalf("security context %+v", sc)
	}
	if c.Image != "ghcr.io/hatch-work/hatchyard:v0.9.0" || !slices.Equal(c.Command, []string{"/usr/local/bin/hatchyard"}) || c.Args[0] != "tunnel" {
		t.Fatalf("image %q command %q args %q", c.Image, c.Command, c.Args)
	}
	want := map[string]string{
		"--udp=":             ":51830",
		"--listen=":          ":8080",
		"--upstream=":        "$(HATCHYARD_TRAEFIK_TUNNEL_SERVICE_HOST):8444",
		"--trusted-proxy=":   "10.42.0.0/16",
		"--info-listen=":     ":8081",
		"--endpoint=":        "connect.example.com",
		"--key-file=":        "/run/secrets/tunnel-key/key",
		"--read-token-file=": "/run/secrets/tunnel-read/token",
		"--workspace=":       "name=hatchyard,gateway=http://192.0.2.10:80,range=100.96.1.0/24",
	}
	for flag, v := range want {
		if !slices.Contains(c.Args, flag+v) {
			t.Errorf("args %q lack %s%s", c.Args, flag, v)
		}
	}
	ports := map[string]corev1.ContainerPort{}
	for _, p := range c.Ports {
		ports[p.Name] = p
	}
	if p := ports["wireguard"]; p.Protocol != corev1.ProtocolUDP || p.ContainerPort != 51830 || p.HostPort != 51830 {
		t.Fatalf("wireguard port %+v", p)
	}
	for name, n := range map[string]int32{"fallback": 8080, "info": 8081} {
		if p := ports[name]; p.Protocol != corev1.ProtocolTCP || p.ContainerPort != n || p.HostPort != 0 {
			t.Fatalf("%s port %+v: only WireGuard is on the node", name, p)
		}
	}
	var keyVol *corev1.Volume
	for i := range pod.Volumes {
		if pod.Volumes[i].Name == "key" {
			keyVol = &pod.Volumes[i]
		}
	}
	if keyVol == nil || keyVol.Secret == nil || keyVol.Secret.SecretName != tunnelKeySecret || *keyVol.Secret.DefaultMode != 0o400 {
		t.Fatalf("key volume %+v", keyVol)
	}

	// The upstream's variable is the Service's, in the same namespace.
	var svc corev1.Service
	decodeDoc(t, docs, "Service/kube-system/hatchyard-traefik-tunnel", &svc)
	if serviceHostEnv(svc.Name) != "HATCHYARD_TRAEFIK_TUNNEL_SERVICE_HOST" || svc.Namespace != dep.Namespace ||
		svc.Spec.Type != "" || svc.Spec.Ports[0].Port != 8444 || svc.Spec.Selector["app.kubernetes.io/name"] != "traefik" {
		t.Fatalf("traefik tunnel service %+v", svc)
	}
}

// ruleAdmits reports whether rule admits proto/port from peers (nil: anyone).
func portIn(p networkingv1.NetworkPolicyPort, proto corev1.Protocol, port int32) bool {
	if p.Protocol == nil || *p.Protocol != proto || p.Port == nil {
		return false
	}
	lo := p.Port.IntVal
	hi := lo
	if p.EndPort != nil {
		hi = *p.EndPort
	}
	return port >= lo && port <= hi
}

// admits lists which rules of pol admit proto/port.
func admits(pol networkingv1.NetworkPolicy, proto corev1.Protocol, port int32) []networkingv1.NetworkPolicyIngressRule {
	var out []networkingv1.NetworkPolicyIngressRule
	for _, r := range pol.Spec.Ingress {
		for _, p := range r.Ports {
			if portIn(p, proto, port) {
				out = append(out, r)
				break
			}
		}
	}
	return out
}

func onlyFrom(t *testing.T, what string, rules []networkingv1.NetworkPolicyIngressRule, ns, name string) {
	t.Helper()
	if len(rules) != 1 || len(rules[0].From) != 1 {
		t.Fatalf("%s: rules %+v, want one rule with one source", what, rules)
	}
	f := rules[0].From[0]
	if f.IPBlock != nil || f.NamespaceSelector == nil || f.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != ns ||
		len(f.NamespaceSelector.MatchLabels) != 1 || f.PodSelector == nil || f.PodSelector.MatchLabels["app.kubernetes.io/name"] != name {
		t.Fatalf("%s: source %+v, want pods %s in namespace %s", what, f, name, ns)
	}
}

func TestPrivateNetworkPolicies(t *testing.T) {
	docs := privateNetworkDocs(t, testPrivateNetworkOpts())

	var tp networkingv1.NetworkPolicy
	decodeDoc(t, docs, "NetworkPolicy/kube-system/hatchyard-traefik-tunnel", &tp)
	if tp.Spec.PodSelector.MatchLabels["app.kubernetes.io/name"] != "traefik" || !slices.Equal(tp.Spec.PolicyTypes, []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}) {
		t.Fatalf("traefik policy selects %+v types %v", tp.Spec.PodSelector, tp.Spec.PolicyTypes)
	}
	// Only the tunnel pod reaches :8444.
	onlyFrom(t, "traefik :8444", admits(tp, corev1.ProtocolTCP, TunnelEntryPort), "kube-system", "hatchyard-tunnel")
	// No port ranges: a policy controller that ignored endPort would shut
	// every app.
	for _, r := range tp.Spec.Ingress {
		for _, p := range r.Ports {
			if p.EndPort != nil {
				t.Fatalf("the Traefik policy uses a port range: %+v", p)
			}
		}
	}
	// Every port Traefik's chart defines stays open to anyone: web,
	// websecure, its own port and metrics.
	for _, port := range []int32{8080, 8000, 8443, 9100} {
		rules := admits(tp, corev1.ProtocolTCP, port)
		if len(rules) != 1 || len(rules[0].From) != 0 {
			t.Errorf("traefik %d: rules %+v, want open to anyone", port, rules)
		}
	}

	var np networkingv1.NetworkPolicy
	decodeDoc(t, docs, "NetworkPolicy/kube-system/hatchyard-tunnel", &np)
	if np.Spec.PodSelector.MatchLabels["app.kubernetes.io/name"] != "hatchyard-tunnel" {
		t.Fatalf("tunnel policy selects %+v", np.Spec.PodSelector)
	}
	if r := admits(np, corev1.ProtocolUDP, TunnelUDPPort); len(r) != 1 || len(r[0].From) != 0 {
		t.Fatalf("WireGuard: %+v, want open to anyone", r)
	}
	onlyFrom(t, "tunnel :8080", admits(np, corev1.ProtocolTCP, TunnelFallbackPort), "kube-system", "traefik")
	onlyFrom(t, "tunnel :8081", admits(np, corev1.ProtocolTCP, TunnelInfoPort), "hatchyard", "hatchyard-gateway")
	// Deny by default: nothing else reaches the tunnel.
	for _, p := range []int32{53, 80, 443, 8444, 51830} {
		if r := admits(np, corev1.ProtocolTCP, p); len(r) != 0 {
			t.Errorf("tunnel TCP %d is open: %+v", p, r)
		}
	}
	if len(np.Spec.Ingress) != 3 {
		t.Fatalf("tunnel policy has %d rules, want 3", len(np.Spec.Ingress))
	}
	checkTunnelEgress(t, np)
}

// The tunnel pod opens only what it uses: Traefik's :8444, the gateway's
// port, DNS and UDP outside the pod network. No TCP to anywhere else.
func checkTunnelEgress(t *testing.T, np networkingv1.NetworkPolicy) {
	t.Helper()
	if !slices.Contains(np.Spec.PolicyTypes, networkingv1.PolicyTypeEgress) {
		t.Fatalf("tunnel policy types %v: egress is not held", np.Spec.PolicyTypes)
	}
	eg := np.Spec.Egress
	if len(eg) != 4 {
		t.Fatalf("tunnel egress has %d rules, want 4: %+v", len(eg), eg)
	}
	to := func(i int, ns, name string, port int32) {
		t.Helper()
		r := eg[i]
		if len(r.Ports) != 1 || !portIn(r.Ports[0], corev1.ProtocolTCP, port) || len(r.To) != 1 ||
			r.To[0].IPBlock != nil || r.To[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != ns ||
			r.To[0].PodSelector.MatchLabels["app.kubernetes.io/name"] != name {
			t.Errorf("egress rule %d: %+v, want TCP %d to %s/%s only", i, r, port, ns, name)
		}
	}
	to(0, "kube-system", "traefik", TunnelEntryPort)
	to(1, "hatchyard", "hatchyard-gateway", gatewayPort)
	outside := func(r networkingv1.NetworkPolicyEgressRule) {
		t.Helper()
		if len(r.To) != 1 || r.To[0].IPBlock == nil || r.To[0].IPBlock.CIDR != "0.0.0.0/0" ||
			!slices.Equal(r.To[0].IPBlock.Except, []string{"10.42.0.0/16"}) || r.To[0].PodSelector != nil || r.To[0].NamespaceSelector != nil {
			t.Errorf("egress %+v: want every address but the pod range", r.To)
		}
	}
	dns := eg[2]
	if len(dns.Ports) != 2 || !portIn(dns.Ports[0], corev1.ProtocolUDP, 53) || !portIn(dns.Ports[1], corev1.ProtocolTCP, 53) {
		t.Errorf("DNS egress ports %+v", dns.Ports)
	}
	outside(dns)
	wg := eg[3]
	if len(wg.Ports) != 1 || wg.Ports[0].Protocol == nil || *wg.Ports[0].Protocol != corev1.ProtocolUDP || wg.Ports[0].Port != nil {
		t.Errorf("WireGuard egress ports %+v, want UDP on any port", wg.Ports)
	}
	outside(wg)
	// No other TCP: only the two pod rules and DNS name a TCP port.
	for i, r := range eg {
		for _, p := range r.Ports {
			if p.Protocol != nil && *p.Protocol == corev1.ProtocolTCP && p.Port == nil {
				t.Errorf("egress rule %d opens TCP on every port", i)
			}
		}
		if len(r.Ports) == 0 {
			t.Errorf("egress rule %d opens every port", i)
		}
	}
}

func TestTunnelEgressFamilies(t *testing.T) {
	got := outsidePods([]string{"10.42.0.0/16", "fd00:42::/56"})
	if len(got) != 2 || got[0].IPBlock.CIDR != "0.0.0.0/0" || got[1].IPBlock.CIDR != "::/0" ||
		!slices.Equal(got[0].IPBlock.Except, []string{"10.42.0.0/16"}) || !slices.Equal(got[1].IPBlock.Except, []string{"fd00:42::/56"}) {
		t.Fatalf("dual stack: %+v", got)
	}
	if got := outsidePods([]string{"10.42.0.0/16"}); len(got) != 1 {
		t.Fatalf("IPv4 only gave %d blocks, want 1 (no IPv6 open)", len(got))
	}
}

func TestPrivateNetworkRoutes(t *testing.T) {
	docs := privateNetworkDocs(t, testPrivateNetworkOpts())
	check := func(key, ns, path, svc string, port int32) {
		t.Helper()
		var ing networkingv1.Ingress
		decodeDoc(t, docs, key, &ing)
		r := ing.Spec.Rules
		if ing.Namespace != ns || len(r) != 1 || r[0].Host != "connect.example.com" || len(r[0].HTTP.Paths) != 1 {
			t.Fatalf("%s: %+v", key, ing)
		}
		p := r[0].HTTP.Paths[0]
		if p.Path != path || *p.PathType != networkingv1.PathTypeExact || p.Backend.Service.Name != svc || p.Backend.Service.Port.Number != port {
			t.Fatalf("%s path %+v", key, p)
		}
		// Through the public websecure entry point, with a certificate.
		if ing.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] != "websecure" || len(ing.Spec.TLS) != 1 {
			t.Fatalf("%s annotations %v tls %+v", key, ing.Annotations, ing.Spec.TLS)
		}
	}
	check("Ingress/kube-system/hatchyard-tunnel", "kube-system", tunnel.WebSocketPath, "hatchyard-tunnel", 8080)
	check("Ingress/hatchyard/hatchyard-connect-join", "hatchyard", "/join", "hatchyard", 80)
}

func TestPrivateNetworkOptsChecked(t *testing.T) {
	for name, mod := range map[string]func(*PrivateNetworkOpts){
		"no domain":      func(o *PrivateNetworkOpts) { o.Domain = "" },
		"bad image":      func(o *PrivateNetworkOpts) { o.Image = "a b" },
		"no pod range":   func(o *PrivateNetworkOpts) { o.PodRanges = nil },
		"bad pod range":  func(o *PrivateNetworkOpts) { o.PodRanges = []string{"nope"} },
		"no workspace":   func(o *PrivateNetworkOpts) { o.Workspaces = nil },
		"comma in name":  func(o *PrivateNetworkOpts) { o.Workspaces[0].Name = "a,b" },
		"other wildcard": func(o *PrivateNetworkOpts) { o.Wildcard = "example.org" },
	} {
		o := testPrivateNetworkOpts()
		mod(&o)
		if _, err := PrivateNetworkManifests(o); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func valuesContent(t *testing.T, data []byte) string {
	t.Helper()
	var obj map[string]any
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	return obj["spec"].(map[string]any)["valuesContent"].(string)
}

func TestTraefikTunnelEntryPoint(t *testing.T) {
	data, err := traefikACME("a@b.com", nil, testGuard(), true, &traefikTunnel{TrustedIPs: []string{"10.42.0.0/16"}})
	if err != nil {
		t.Fatal(err)
	}
	vc := valuesContent(t, data)
	var v map[string]any
	if err := sigsyaml.Unmarshal([]byte(vc), &v); err != nil {
		t.Fatal(err)
	}
	port := dig(t, v, "ports", "tunnel").(map[string]any)
	if port["port"] != float64(8444) || dig(t, port, "expose", "default") != false {
		t.Fatalf("tunnel port %v: it must never be on the public Service", port)
	}
	args := []string{}
	for _, a := range v["additionalArguments"].([]any) {
		args = append(args, a.(string))
	}
	for _, want := range []string{
		"--entryPoints.tunnel.proxyProtocol.trustedIPs=10.42.0.0/16",
		"--entryPoints.tunnel.http.tls=true",
		// The entry header is set last, after the strip removed any a
		// device sent.
		"--entryPoints.tunnel.http.middlewares=" + doorStripRef + "," + cookieGuardRef + "," + tunnelEntryMiddlewareRef,
		"--entryPoints.websecure.http.middlewares=" + doorStripRef + "," + cookieGuardRef,
	} {
		if !slices.Contains(args, want) {
			t.Errorf("args %q lack %q", args, want)
		}
	}
	got := tunnelInValues(vc)
	if got == nil || !slices.Equal(got.TrustedIPs, []string{"10.42.0.0/16"}) {
		t.Fatalf("read back %+v", got)
	}

	plain, err := TraefikACME("a@b.com", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pvc := valuesContent(t, plain); tunnelInValues(pvc) != nil || strings.Contains(pvc, "tunnel") {
		t.Fatalf("settings without the private network name it:\n%s", pvc)
	}
}

func tunnelHarness(t *testing.T, objs ...runtime.Object) *harness {
	h := newHarness(t, objs...)
	m := testMapper().(*meta.DefaultRESTMapper)
	m.Add(schema.GroupVersionKind{Group: "helm.cattle.io", Version: "v1", Kind: "HelmChartConfig"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "NetworkPolicy"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "Ingress"}, meta.RESTScopeNamespace)
	h.kube.mapper = m
	return h
}

func traefikApplies(h *harness) []applied {
	var out []applied
	for _, a := range h.applies() {
		if a.Resource == "helmchartconfigs" {
			out = append(out, a)
		}
	}
	return out
}

func appliedValues(t *testing.T, a applied) string {
	t.Helper()
	vc, _ := dig(t, a.Body, "spec", "valuesContent").(string)
	return vc
}

// An ordinary upgrade on a server without the private network leaves
// Traefik's settings as they were: no tunnel entry point, no restart.
func TestOrdinaryUpgradeAddsNoTunnelEntryPoint(t *testing.T) {
	h := traefikHarness(t, true)
	sameTraefikValues(t, h)
	traefikRestarts(h, traefikDeployment(1, 1, 1, 1, 1))
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	for _, a := range traefikApplies(h) {
		if tunnelInValues(appliedValues(t, a)) != nil {
			t.Fatal("an ordinary upgrade added the tunnel entry point")
		}
	}
	// And the private network's own step does nothing there.
	if err := EnsurePrivateNetwork(context.Background(), h.kube, testPrivateNetworkOpts(), false, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if got := len(h.applies()); got != 1 {
		t.Fatalf("%d applies, want only ApplyTraefikACME's unchanged one", got)
	}
	if s, _ := h.typed.CoreV1().Secrets("kube-system").List(context.Background(), metav1.ListOptions{}); len(s.Items) != 0 {
		t.Fatalf("made %d Secrets on a server without the private network", len(s.Items))
	}
}

// An ordinary upgrade on a server with the private network keeps the entry
// point exactly as it is, so Traefik's settings are unchanged.
func TestOrdinaryUpgradeKeepsTunnelEntryPoint(t *testing.T) {
	h := traefikHarness(t, true)
	data, err := traefikACME("a@b.com", nil, nil, true, &traefikTunnel{TrustedIPs: []string{"10.42.0.0/16"}})
	if err != nil {
		t.Fatal(err)
	}
	existingTraefikValues(h, valuesContent(t, data))
	n := traefikRestarts(h, traefikDeployment(1, 1, 1, 1, 1))
	var logs []string
	if err := ApplyTraefikACME(context.Background(), h.kube, "a@b.com", nil, func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0] != "HTTPS settings in Traefik are unchanged." {
		t.Fatalf("logs %q: the settings with the tunnel entry point must count as unchanged", logs)
	}
	if got := atomic.LoadInt32(n); got != 1 {
		t.Fatalf("looked at Traefik %d times, want one look at a settled Deployment", got)
	}
	a := traefikApplies(h)
	if len(a) != 1 || appliedValues(t, a[0]) != valuesContent(t, data) {
		t.Fatal("the applied settings differ from the cluster's")
	}
}

func gatewayServiceObj() *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: gatewayService, Namespace: gatewayNamespace},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.43.0.20", Ports: []corev1.ServicePort{{Port: 80}}},
	}
}

func TestEnsurePrivateNetworkTurnOn(t *testing.T) {
	h := tunnelHarness(t, gatewayServiceObj())
	sameTraefikValues(t, h)
	traefikRestarts(h, traefikDeployment(1, 1, 1, 1, 1), traefikDeployment(2, 2, 1, 1, 1))
	o := testPrivateNetworkOpts()
	o.Workspaces = nil // filled in from the cluster
	ctx := context.Background()
	if err := EnsurePrivateNetwork(ctx, h.kube, o, true, func(string) {}); err != nil {
		t.Fatal(err)
	}
	// The key and the token, made once.
	key1, err := h.typed.CoreV1().Secrets("kube-system").Get(ctx, tunnelKeySecret, metav1.GetOptions{})
	if err != nil || len(key1.Data[tunnelKeyItem]) != 45 {
		t.Fatalf("key secret %v %v", key1, err)
	}
	ranges, err := h.typed.CoreV1().ConfigMaps("kube-system").Get(ctx, tunnelRanges, metav1.GetOptions{})
	if err != nil || ranges.Data["hatchyard"] != "100.96.1.0/24" {
		t.Fatalf("ranges %v %v", ranges, err)
	}
	var names []string
	var traefik []applied
	for _, a := range h.applies() {
		names = append(names, a.Resource+"/"+a.Namespace+"/"+a.Name)
		if a.Resource == "helmchartconfigs" {
			traefik = append(traefik, a)
		}
	}
	for _, want := range []string{
		"secrets/hatchyard/" + TunnelReadHashSecret,
		"networkpolicies/kube-system/hatchyard-traefik-tunnel",
		"networkpolicies/kube-system/hatchyard-tunnel",
		"deployments/kube-system/hatchyard-tunnel",
		"ingresses/hatchyard/hatchyard-connect-join",
	} {
		if !slices.Contains(names, want) {
			t.Errorf("applied %q, lacks %s", names, want)
		}
	}
	// The policy that guards :8444 goes in before Traefik opens it.
	// So do the Middlewares Traefik's settings and routes name.
	for _, before := range []string{
		"networkpolicies/kube-system/hatchyard-traefik-tunnel",
		"middlewares/kube-system/" + tunnelEntryMiddleware,
		"middlewares/hatchyard/" + internalClosed,
	} {
		i := slices.Index(names, before)
		if i < 0 || i > slices.Index(names, "helmchartconfigs/kube-system/traefik") {
			t.Fatalf("order %q: %s must come before Traefik's new entry point", names, before)
		}
	}
	if len(traefik) != 1 || tunnelInValues(appliedValues(t, traefik[0])) == nil {
		t.Fatalf("Traefik settings applied %d times, want once with the tunnel entry point", len(traefik))
	}
	for _, a := range h.applies() {
		if a.Resource == "deployments" {
			args := dig(t, a.Body, "spec", "template", "spec", "containers").([]any)[0].(map[string]any)["args"].([]any)
			if !slices.Contains(args, any("--workspace=name=hatchyard,gateway=http://10.43.0.20:80,range=100.96.1.0/24")) {
				t.Fatalf("args %v", args)
			}
		}
	}

}

func TestEnsureTunnelSecretsKeepsExisting(t *testing.T) {
	h := tunnelHarness(t)
	ctx := context.Background()
	if err := h.kube.ensureTunnelSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	k1, _ := h.typed.CoreV1().Secrets("kube-system").Get(ctx, tunnelKeySecret, metav1.GetOptions{})
	t1, _ := h.typed.CoreV1().Secrets("kube-system").Get(ctx, tunnelReadSecret, metav1.GetOptions{})
	if err := h.kube.ensureTunnelSecrets(ctx); err != nil {
		t.Fatal(err)
	}
	k2, _ := h.typed.CoreV1().Secrets("kube-system").Get(ctx, tunnelKeySecret, metav1.GetOptions{})
	t2, _ := h.typed.CoreV1().Secrets("kube-system").Get(ctx, tunnelReadSecret, metav1.GetOptions{})
	if !bytes.Equal(k1.Data[tunnelKeyItem], k2.Data[tunnelKeyItem]) || !bytes.Equal(t1.Data[tunnelReadItem], t2.Data[tunnelReadItem]) {
		t.Fatal("a second run replaced the key or the token")
	}
}

// The host firewall never closes the tunnel's UDP port: devices on the
// internet reach WireGuard on the node.
func TestFirewallLeavesTunnelPortOpen(t *testing.T) {
	if slices.Contains(FirewallUDPPorts, TunnelUDPPort) || slices.Contains(FirewallTCPPorts, TunnelUDPPort) {
		t.Fatalf("the firewall closes %d", TunnelUDPPort)
	}
	h := newFakeHost()
	p, err := h.firewall("/etc/hatchyard", nil).plan()
	if err != nil {
		t.Fatal(err)
	}
	for _, v6 := range []bool{false, true} {
		if p.v6 == nil && v6 {
			continue
		}
		if rules := p.rules(v6); strings.Contains(rules, strconv.Itoa(TunnelUDPPort)) {
			t.Fatalf("rules name the tunnel's port:\n%s", rules)
		}
	}
	if got := verdict(t, p.rules(false), packet{"eth0", "198.51.100.9", "udp", TunnelUDPPort}); got != "" {
		t.Fatalf("internet to the tunnel: %q, want no rule to match", got)
	}
}

// The cookie filter's step keeps the tunnel entry point too: with both on,
// a rerun changes nothing in Traefik.
func TestCookieGuardKeepsTunnelEntryPoint(t *testing.T) {
	h := tunnelHarness(t)
	data, err := traefikACME("a@b.com", nil, testGuard(), true, &traefikTunnel{TrustedIPs: []string{"10.42.0.0/16"}})
	if err != nil {
		t.Fatal(err)
	}
	existingTraefikValues(h, valuesContent(t, data))
	if err := ApplyCookieGuard(context.Background(), h.kube, "a@b.com", nil, testGuard(), nil, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if a := traefikApplies(h); len(a) != 0 {
		t.Fatalf("Traefik settings applied %d times; with the guard and the tunnel already on, want none", len(a))
	}
}

// Every port Hatchyard's Traefik settings define is in the Traefik policy:
// open to anyone, but the tunnel entry point, which only the tunnel pod
// reaches. A port added to the settings later cannot be shut by accident.
func TestTraefikPolicyCoversEverySettingsPort(t *testing.T) {
	data, err := traefikACME("a@b.com", nil, testGuard(), true, &traefikTunnel{TrustedIPs: []string{"10.42.0.0/16"}})
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Ports map[string]map[string]any `json:"ports"`
	}
	if err := sigsyaml.Unmarshal([]byte(valuesContent(t, data)), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Ports) < 2 {
		t.Fatalf("ports %v", v.Ports)
	}
	docs := privateNetworkDocs(t, testPrivateNetworkOpts())
	var tp networkingv1.NetworkPolicy
	decodeDoc(t, docs, "NetworkPolicy/kube-system/hatchyard-traefik-tunnel", &tp)
	for name, settings := range v.Ports {
		port, ok := traefikChartPorts[name]
		if n, set := settings["port"].(float64); set {
			port, ok = int32(n), true
		}
		if !ok {
			t.Errorf("Traefik's settings define port %q, which the policy does not know: add it to traefikChartPorts", name)
			continue
		}
		rules := admits(tp, corev1.ProtocolTCP, port)
		if name == TunnelEntryPoint {
			onlyFrom(t, "tunnel entry point", rules, "kube-system", "hatchyard-tunnel")
			continue
		}
		if len(rules) != 1 || len(rules[0].From) != 0 {
			t.Errorf("Traefik port %s (%d) is not open to anyone: %+v", name, port, rules)
		}
	}
	for name, port := range traefikChartPorts {
		if rules := admits(tp, corev1.ProtocolTCP, port); len(rules) != 1 || len(rules[0].From) != 0 {
			t.Errorf("chart port %s (%d) is not open to anyone: %+v", name, port, rules)
		}
	}
}

// The entry header is set on the tunnel entry point only. On websecure the
// door strip removes it, like every X-Hatchyard-* header a visitor sends;
// web only redirects. No entry point trusts forwarded headers, so
// X-Real-Ip is the connection's own address: on the tunnel entry point,
// the PROXY header's client, the device's private address.
func TestTunnelEntryHeader(t *testing.T) {
	if !strings.HasPrefix(tunnelEntryHeader, DoorHeaderPrefix) || slices.Contains(doorStripKeep, tunnelEntryHeader) {
		t.Fatalf("the door strip would not remove %s on websecure", tunnelEntryHeader)
	}
	mw := tunnelEntryObject()
	if got := dig(t, mw.Object, "spec", "headers", "customRequestHeaders", tunnelEntryHeader); got != "tunnel" {
		t.Fatalf("entry header set to %v", got)
	}
	for _, guard := range []*CookieGuard{nil, testGuard()} {
		for _, strip := range []bool{true, false} {
			data, err := traefikACME("a@b.com", nil, guard, strip, &traefikTunnel{TrustedIPs: []string{"10.42.0.0/16"}})
			if err != nil {
				t.Fatal(err)
			}
			var v struct {
				AdditionalArguments []string `json:"additionalArguments"`
			}
			if err := sigsyaml.Unmarshal([]byte(valuesContent(t, data)), &v); err != nil {
				t.Fatal(err)
			}
			for _, a := range v.AdditionalArguments {
				if strings.Contains(strings.ToLower(a), "forwardedheaders") {
					t.Fatalf("an entry point trusts forwarded headers: %s", a)
				}
				if strings.Contains(a, tunnelEntryMiddlewareRef) && !strings.HasPrefix(a, "--entryPoints.tunnel.http.middlewares=") {
					t.Fatalf("the entry header is set off the tunnel entry point: %s", a)
				}
			}
			if !slices.ContainsFunc(v.AdditionalArguments, func(a string) bool {
				return strings.HasPrefix(a, "--entryPoints.tunnel.http.middlewares=") && strings.HasSuffix(a, tunnelEntryMiddlewareRef)
			}) {
				t.Fatalf("the tunnel entry point does not set the entry header last: %q", v.AdditionalArguments)
			}
		}
	}
}

// Traefik never routes the gateway's /internal paths on its public names.
func TestInternalPathsClosed(t *testing.T) {
	docs := privateNetworkDocs(t, testPrivateNetworkOpts())
	var ing networkingv1.Ingress
	decodeDoc(t, docs, "Ingress/hatchyard/"+internalClosed, &ing)
	hosts := map[string]bool{}
	for _, r := range ing.Spec.Rules {
		hosts[r.Host] = true
		p := r.HTTP.Paths
		if len(p) != 1 || p[0].Path != "/internal" || *p[0].PathType != networkingv1.PathTypePrefix {
			t.Fatalf("rule %+v", r)
		}
	}
	for _, h := range []string{"yard.example.com", "hatchyard-setup.example.com", "connect.example.com"} {
		if !hosts[h] {
			t.Errorf("/internal is not closed on %s", h)
		}
	}
	if ing.Annotations["traefik.ingress.kubernetes.io/router.middlewares"] != "hatchyard-hatchyard-internal-closed@kubernetescrd" {
		t.Fatalf("annotations %v", ing.Annotations)
	}
	var mw map[string]any
	if err := sigsyaml.Unmarshal(docs["Middleware/hatchyard/"+internalClosed], &mw); err != nil {
		t.Fatal(err)
	}
	if r := dig(t, mw, "spec", "ipAllowList", "sourceRange").([]any); len(r) != 1 || r[0] != "255.255.255.255/32" {
		t.Fatalf("closed middleware lets in %v", r)
	}
	if !strings.HasPrefix(netpeers.PeersPath, InternalPrefix+"/") {
		t.Fatalf("%s is not under %s", netpeers.PeersPath, InternalPrefix)
	}
}

// With the tunnel entry point, web and websecure are the default entry
// points, so a route that names none stays off the tunnel; the tunnel is
// never a default. Without the private network, nothing changes.
func TestTunnelDefaultEntryPoints(t *testing.T) {
	args := func(tun *traefikTunnel, guard *CookieGuard, strip bool) []string {
		t.Helper()
		data, err := traefikACME("a@b.com", nil, guard, strip, tun)
		if err != nil {
			t.Fatal(err)
		}
		var v struct {
			AdditionalArguments []string `json:"additionalArguments"`
		}
		if err := sigsyaml.Unmarshal([]byte(valuesContent(t, data)), &v); err != nil {
			t.Fatal(err)
		}
		return v.AdditionalArguments
	}
	for _, guard := range []*CookieGuard{nil, testGuard()} {
		for _, strip := range []bool{true, false} {
			on := args(&traefikTunnel{TrustedIPs: []string{"10.42.0.0/16"}}, guard, strip)
			for _, want := range []string{"--entryPoints.web.asDefault=true", "--entryPoints.websecure.asDefault=true"} {
				if !slices.Contains(on, want) {
					t.Errorf("tunnel on, args %q lack %q", on, want)
				}
			}
			for _, a := range on {
				if strings.HasPrefix(a, "--entryPoints.tunnel.asDefault") {
					t.Errorf("the tunnel is a default entry point: %s", a)
				}
			}
			for _, a := range args(nil, guard, strip) {
				if strings.Contains(a, "asDefault") {
					t.Errorf("tunnel off, but %s", a)
				}
			}
		}
	}
	// Every writer that keeps the tunnel keeps the defaults too: the
	// settings read back as the tunnel's carry them again.
	vc := valuesContent(t, mustTraefikACME(t, &traefikTunnel{TrustedIPs: []string{"10.42.0.0/16"}}))
	again := valuesContent(t, mustTraefikACME(t, tunnelInValues(vc)))
	if vc != again {
		t.Fatalf("settings change when rebuilt from the live ones:\n%s\n---\n%s", vc, again)
	}
}

func mustTraefikACME(t *testing.T, tun *traefikTunnel) []byte {
	t.Helper()
	data, err := traefikACME("a@b.com", nil, testGuard(), true, tun)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestTunnelAllowList(t *testing.T) {
	mw := TunnelAllowList("team-a", "team-a", netip.MustParsePrefix("100.96.7.0/24"))
	if dig(t, mw, "kind") != "Middleware" || dig(t, mw, "metadata", "namespace") != "team-a" || dig(t, mw, "metadata", "name") != "tunnel-only-team-a" {
		t.Fatalf("middleware %v", mw)
	}
	allow := dig(t, mw, "spec", "ipAllowList").(map[string]any)
	if r := allow["sourceRange"].([]any); len(r) != 1 || r[0] != "100.96.7.0/24" {
		t.Fatalf("sourceRange %v", allow["sourceRange"])
	}
	// The default strategy: the connection's address, the PROXY client.
	if _, set := allow["ipStrategy"]; set {
		t.Fatalf("ipStrategy set: %v", allow)
	}
	long := strings.Repeat("a", 63)
	if n := TunnelAllowListName(long); len(n) > 63 || n == TunnelAllowListName(strings.Repeat("a", 62)+"b") {
		t.Fatalf("long names: %q", n)
	}
	// Setup writes one per workspace, in the workspace's namespace.
	docs := privateNetworkDocs(t, testPrivateNetworkOpts())
	var got map[string]any
	if err := sigsyaml.Unmarshal(docs["Middleware/hatchyard/tunnel-only-hatchyard"], &got); err != nil || got == nil {
		t.Fatalf("no allow list for workspace hatchyard: %v", err)
	}
	if r := dig(t, got, "spec", "ipAllowList", "sourceRange").([]any); r[0] != "100.96.1.0/24" {
		t.Fatalf("sourceRange %v", r)
	}
}
