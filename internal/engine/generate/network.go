package generate

import (
	"fmt"
	"net/netip"
	"regexp"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/hatch-work/hatchyard/internal/ingress"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// Where Traefik and cluster DNS run on k3s.
const (
	systemNamespace = "kube-system"
	traefikLabel    = "traefik"
	dnsLabel        = "kube-dns"
)

// Where the gateway runs (internal/cluster/gateway.go): its namespace and
// its pods' app.kubernetes.io/name.
const (
	GatewayNamespace = "hatchyard"
	GatewayPodName   = "hatchyard-gateway"
)

// BlockedV4 and BlockedV6 are the ranges an app may never reach: "this"
// network, cluster pod and service ranges, private networks, CGNAT,
// link-local (169.254.169.254, the metadata address), loopback and reserved
// space. Section 6 of the engine spec. The node's own addresses are added
// per app (App.NodeIPs).
var (
	BlockedV4 = []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16", "240.0.0.0/4"}
	BlockedV6 = []string{"::1/128", "fc00::/7", "fe80::/10"}
)

// appIDRe is an app's id, as the gateway makes them.
var appIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// hasPort reports whether the app listens on port.
func hasPort(r *recipes.Resolved, port int) bool {
	for _, p := range r.Ports {
		if p.Port == port {
			return true
		}
	}
	return false
}

// services is the app's Service, plus the -preview Service blue/green
// needs. Both select the app's pods; Argo Rollouts narrows each to its
// version.
func services(r *recipes.Resolved, labels, selector map[string]string) []*corev1.Service {
	if len(r.Ports) == 0 {
		return nil
	}
	var ports []corev1.ServicePort
	for _, p := range r.Ports {
		ports = append(ports, corev1.ServicePort{
			Name: p.Name, Port: int32(p.Port), TargetPort: intstr.FromString(p.Name), Protocol: corev1.ProtocolTCP,
		})
	}
	mk := func(name string) *corev1.Service {
		return &corev1.Service{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
			ObjectMeta: meta(name, r.Namespace, labels),
			Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Selector: selector, Ports: ports},
		}
	}
	out := []*corev1.Service{mk(r.App)}
	if r.Strategy == "bluegreen" {
		out = append(out, mk(previewName(r.App)))
	}
	return out
}

// ingresses routes https://<host>/ to the app's Service for each public
// port, with the Ingress the bundles use too (internal/ingress).
func ingresses(r *recipes.Resolved, labels map[string]string, class, wildcard string) []*networkingv1.Ingress {
	var out []*networkingv1.Ingress
	for _, h := range r.Hosts {
		name := ingressName(r.App, h.Port)
		if h.Extra {
			name = domainIngressName(r.App, h.Host)
		}
		out = append(out, ingress.Build(ingress.Spec{
			Name: name, Namespace: r.Namespace, Labels: meta("", "", labels).Labels,
			Host: h.Host, Service: r.App, Port: int32(h.Number), Class: class, Wildcard: wildcard,
		}))
	}
	return out
}

// blockedRanges is BlockedV4/BlockedV6 plus each node address as a single
// host.
func blockedRanges(nodeIPs []string) (v4, v6 []string, err error) {
	v4 = append([]string{}, BlockedV4...)
	v6 = append([]string{}, BlockedV6...)
	for _, s := range nodeIPs {
		a, perr := netip.ParseAddr(s)
		if perr != nil {
			return nil, nil, fmt.Errorf("node address %q is not an IP address", s)
		}
		a = a.Unmap()
		if a.Is4() {
			v4 = append(v4, netip.PrefixFrom(a, 32).String())
		} else {
			v6 = append(v6, netip.PrefixFrom(a, 128).String())
		}
	}
	return v4, v6, nil
}

// networkPolicy denies ingress except from pods in the same namespace (the
// app and the dependencies installed with it) and from Traefik to the
// public ports, and, with setupPort, from the gateway's pod to that one
// port while a manual setup waits. Egress may reach those pods, cluster DNS and the internet,
// but none of the blocked ranges or the node's own addresses: so not the
// gateway, other namespaces, the Kubernetes API, the kubelet or the
// metadata address. The one way between two apps is a wire of an app
// stack: app.Reach opens egress to each giving app's namespace on its one
// port, and app.ReachedBy opens ingress from each taking app's namespace
// on one port of this app's own.
func networkPolicy(r *recipes.Resolved, labels, selector map[string]string, app App) (*networkingv1.NetworkPolicy, error) {
	nodeIPs, setupPort := app.NodeIPs, app.SetupPort
	v4, v6, err := blockedRanges(nodeIPs)
	if err != nil {
		return nil, err
	}
	peerRules := func(peers []Peer, own bool) ([]networkingv1.NetworkPolicyPeer, [][]networkingv1.NetworkPolicyPort, error) {
		var from []networkingv1.NetworkPolicyPeer
		var ports [][]networkingv1.NetworkPolicyPort
		for _, p := range peers {
			if !appIDRe.MatchString(p.AppID) {
				return nil, nil, fmt.Errorf("%q is not an app id", p.AppID)
			}
			if p.Port < 1 || p.Port > 65535 {
				return nil, nil, fmt.Errorf("the port %d of a wire is not a port", p.Port)
			}
			if own && !hasPort(r, p.Port) {
				return nil, nil, fmt.Errorf("the port %d other apps may reach is not one of %s's ports", p.Port, r.App)
			}
			from = append(from, networkingv1.NetworkPolicyPeer{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{LabelAppID: p.AppID}},
				PodSelector:       &metav1.LabelSelector{},
			})
			ports = append(ports, []networkingv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(int32(p.Port)))}})
		}
		return from, ports, nil
	}
	reachedFrom, reachedPorts, err := peerRules(app.ReachedBy, true)
	if err != nil {
		return nil, err
	}
	reachTo, reachPorts, err := peerRules(app.Reach, false)
	if err != nil {
		return nil, err
	}
	sameNamespace := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
	system := func(app string, key string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": systemNamespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{key: app}},
		}
	}
	in := []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{sameNamespace}}}
	if len(r.Hosts) > 0 {
		var ports []networkingv1.NetworkPolicyPort
		opened := map[int]bool{}
		for _, h := range r.Hosts {
			if opened[h.Number] {
				continue
			}
			opened[h.Number] = true
			ports = append(ports, networkingv1.NetworkPolicyPort{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(int32(h.Number)))})
		}
		in = append(in, networkingv1.NetworkPolicyIngressRule{
			From:  []networkingv1.NetworkPolicyPeer{system(traefikLabel, "app.kubernetes.io/name")},
			Ports: ports,
		})
	}
	if setupPort > 0 {
		if setupPort > 65535 {
			return nil, fmt.Errorf("the setup port %d is not a port", setupPort)
		}
		in = append(in, networkingv1.NetworkPolicyIngressRule{
			From: []networkingv1.NetworkPolicyPeer{{
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": GatewayNamespace}},
				PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": GatewayPodName}},
			}},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(int32(setupPort)))}},
		})
	}
	for i := range reachedFrom {
		in = append(in, networkingv1.NetworkPolicyIngressRule{From: reachedFrom[i : i+1], Ports: reachedPorts[i]})
	}
	dns := intstr.FromInt32(53)
	egress := []networkingv1.NetworkPolicyEgressRule{
		{To: []networkingv1.NetworkPolicyPeer{sameNamespace}},
		{
			To: []networkingv1.NetworkPolicyPeer{system(dnsLabel, "k8s-app")},
			Ports: []networkingv1.NetworkPolicyPort{
				{Protocol: ptr.To(corev1.ProtocolUDP), Port: &dns},
				{Protocol: ptr.To(corev1.ProtocolTCP), Port: &dns},
			},
		},
		{To: []networkingv1.NetworkPolicyPeer{
			{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: v4}},
			{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: v6}},
		}},
	}
	for i := range reachTo {
		egress = append(egress, networkingv1.NetworkPolicyEgressRule{To: reachTo[i : i+1], Ports: reachPorts[i]})
	}
	for _, s := range app.Shared {
		rule, err := sharedEgress(s)
		if err != nil {
			return nil, err
		}
		egress = append(egress, rule)
	}
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: meta(r.App, r.Namespace, labels),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: selector},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     in,
			Egress:      egress,
		},
	}, nil
}
