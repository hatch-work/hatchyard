package cluster

// The private network's cluster half: the tunnel (internal/tunnel, run as
// `hatchyard tunnel`) as a Deployment in kube-system, Traefik's tunnel
// entry point, the NetworkPolicies that hold both to their callers, and the
// routes at connect.<domain>.
//
//   - The tunnel pod takes WireGuard on UDP 51830 through a hostPort, and
//     the fallback's WebSocket on plain HTTP :8080, which only Traefik
//     reaches (the route connect.<domain>/tunnel). Every stream a device
//     opens to the server's tunnel address :443 goes to Traefik's tunnel
//     entry point (:8444) behind a PROXY v2 header.
//   - Traefik's tunnel entry point is never on the public Service
//     (expose.default false). The tunnel reaches it through a Service of its
//     own, hatchyard-traefik-tunnel. Traefik trusts PROXY headers from the
//     pod network, which is safe only because a NetworkPolicy admits :8444
//     from the tunnel pod alone.
//   - The tunnel runs with dnsPolicy Default (see internal/tunnel's package
//     doc), so it cannot resolve cluster names: it finds Traefik's Service
//     through the address Kubernetes puts in its environment.
//   - The tunnel's WireGuard key is made once, in a Secret; so is the token
//     it reads devices from the gateways with. Each gateway gets the
//     token's SHA-256 in a Secret of its own namespace, mounted at
//     TunnelReadHashPath; a gateway without the file refuses the read.
//
// When it changes. Traefik's new entry point restarts Traefik, and no
// unplanned restart may happen on a server already in use. So
// EnsurePrivateNetwork adds the entry point only when asked to (turnOn):
// on a fresh setup (hatchyard up on a cluster with no gateway yet), or
// when the operator runs hatchyard upgrade --private-network. Otherwise it
// looks at Traefik's settings in the cluster: with the entry point already
// there it keeps the tunnel's objects up to date (a new release restarts
// the tunnel pod, never Traefik); without it, it changes nothing. Every
// other step that writes Traefik's settings (ApplyTraefikACME, the cookie
// filter, their rollbacks) keeps the entry point exactly as the cluster
// has it, so an ordinary upgrade neither adds nor drops it.
//
// The host firewall needs no change: HATCHYARD-INPUT only drops the
// Kubernetes ports, never UDP 51830, and a hostPort is rewritten before
// INPUT anyway (firewall.go). A cloud firewall in front of the server, if
// there is one, must allow UDP 51830.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/ingress"
	"github.com/hatch-work/hatchyard/internal/netpeers"
	"github.com/hatch-work/hatchyard/internal/tunnel"
)

// Names and ports of the private network's cluster objects, in one place.
const (
	// TunnelNamespace is where the tunnel runs: beside Traefik, outside
	// any team's namespace, so its hostPort is allowed.
	TunnelNamespace = traefikNamespace
	// TunnelName names the tunnel's Deployment, Service, pods (label
	// app.kubernetes.io/name) and NetworkPolicy.
	TunnelName = "hatchyard-tunnel"
	// TunnelEntryPoint is Traefik's entry point for streams from the
	// tunnel, and TunnelEntryPort its port in Traefik's pods.
	TunnelEntryPoint = netpeers.TunnelEntryPoint
	TunnelEntryPort  = 8444
	// TunnelUDPPort is WireGuard's port, on the node (hostPort) and in the
	// pod.
	TunnelUDPPort = tunnel.UDPPort
	// TunnelFallbackPort is where the tunnel serves the fallback's
	// WebSocket (tunnel.DefaultFallbackListen), for Traefik only.
	TunnelFallbackPort = 8080
	// TunnelInfoPort is where the tunnel serves netpeers.InfoPath and
	// StatusPath for the gateways.
	TunnelInfoPort = 8081
	// TunnelReadHashPath is where each gateway finds the SHA-256 of the
	// tunnel's read token (hex). The gateway refuses the read without it.
	TunnelReadHashPath = netpeers.TokenHashFile
	// TunnelReadHashSecret holds that hash in each gateway's namespace.
	TunnelReadHashSecret = "hatchyard-tunnel-read-hash"
	// TunnelConnectPrefix starts the name devices reach the server by:
	// connect.<domain>, for the fallback and for joining.
	TunnelConnectPrefix = "connect."
	// TunnelJoinPath is the gateway's join endpoint on that name.
	TunnelJoinPath = "/join"

	tunnelKeySecret    = "hatchyard-tunnel-key"
	tunnelKeyItem      = "key"
	tunnelKeyDir       = "/run/secrets/tunnel-key"
	tunnelReadSecret   = "hatchyard-tunnel-read"
	tunnelReadItem     = "token"
	tunnelReadDir      = "/run/secrets/tunnel-read"
	tunnelReadHashItem = "hash"
	// tunnelReadHashRel is TunnelReadHashPath inside the gateway's
	// /etc/hatchyard volume.
	tunnelReadHashRel    = "tunnel-read/hash"
	tunnelJoinIngress    = "hatchyard-connect-join"
	traefikTunnelService = "hatchyard-traefik-tunnel"
	// traefikTunnelPolicy holds Traefik's :8444 to the tunnel pod.
	traefikTunnelPolicy = "hatchyard-traefik-tunnel"
	// tunnelRanges keeps each workspace's /24 of the private network's
	// range, made once per workspace and never changed: devices keep their
	// addresses.
	tunnelRanges     = "hatchyard-tunnel-ranges"
	tunnelUser       = 65532
	tunnelTokenBytes = 32
	// tunnelProgram is the hatchyard binary in the gateway image. It is run
	// directly, not through the image's entrypoint, which expects to start
	// as root.
	tunnelProgram = "/usr/local/bin/hatchyard"
)

// tunnelLabels are the tunnel pod's labels, which the policies select.
func tunnelLabels() map[string]string {
	return map[string]string{"app.kubernetes.io/name": TunnelName, ManagedByLabel: "hatchyard"}
}

// traefikPodLabels select Traefik's pods (traefikPodSelector).
func traefikPodLabels() map[string]string {
	return map[string]string{"app.kubernetes.io/name": traefikName}
}

// namespaceIs selects a namespace by its name, through the label
// Kubernetes sets itself and nobody else can.
func namespaceIs(name string) *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": name}}
}

// serviceHostEnv is the variable Kubernetes gives pods in a Service's
// namespace with the Service's address.
func serviceHostEnv(service string) string {
	return strings.ToUpper(strings.ReplaceAll(service, "-", "_")) + "_SERVICE_HOST"
}

// PrivateNetworkOpts are the private network's settings on a server.
type PrivateNetworkOpts struct {
	// Domain is the server's domain: devices reach it at connect.<Domain>.
	Domain string
	// Image is the hatchyard image (the gateway's), which runs the tunnel.
	Image string
	// Email and DNS are Traefik's certificate settings, as for
	// ApplyTraefikACME.
	Email string
	DNS   *DNSChallenge
	// Wildcard is Domain when wildcard certificates are on.
	Wildcard string
	// PodRanges are the cluster's pod ranges (K3sPodRanges): the sources
	// Traefik's tunnel entry point takes PROXY headers from, and the
	// tunnel's fallback takes X-Forwarded-For from. The NetworkPolicies
	// narrow both to the one pod that may send them.
	PodRanges []string
	// Workspaces are the workspaces whose devices the tunnel reads. Filled
	// in by EnsurePrivateNetwork: the server's one gateway today. Hook: a
	// shared server adds each placed workspace.
	Workspaces []TunnelWorkspace
}

// TunnelWorkspace is one workspace the tunnel serves: its key (the
// gateway's namespace), its gateway's address, and its /24.
type TunnelWorkspace struct {
	Name string
	// Gateway is the gateway's base URL by address: the tunnel has no
	// cluster DNS.
	Gateway string
	Range   netip.Prefix
}

// Flag is the workspace as `hatchyard tunnel --workspace` reads it.
func (w TunnelWorkspace) Flag() string {
	return "name=" + w.Name + ",gateway=" + w.Gateway + ",range=" + w.Range.String()
}

func (o PrivateNetworkOpts) check() error {
	if err := config.ValidateDomain(o.Domain); err != nil {
		return err
	}
	if strings.TrimSpace(o.Image) == "" || strings.ContainsAny(o.Image, " \t\r\n") {
		return fmt.Errorf("the tunnel image %q is not a valid image reference", o.Image)
	}
	if o.Wildcard != "" && o.Wildcard != o.Domain {
		return fmt.Errorf("the wildcard certificate must be for the server's own domain %q, not %q", o.Domain, o.Wildcard)
	}
	if len(o.PodRanges) == 0 {
		return errors.New("the private network needs the cluster's pod range, such as 10.42.0.0/16")
	}
	for _, r := range o.PodRanges {
		if _, err := netip.ParsePrefix(r); err != nil {
			return fmt.Errorf("the pod range %q is not an address range such as 10.42.0.0/16", r)
		}
	}
	if len(o.Workspaces) == 0 {
		return errors.New("the private network needs at least one workspace")
	}
	for _, w := range o.Workspaces {
		if w.Name == "" || strings.ContainsAny(w.Name+w.Gateway, ", \t\r\n") || !strings.HasPrefix(w.Gateway, "http://") || !w.Range.IsValid() {
			return fmt.Errorf("the private network's workspace %q is not complete: it needs a name, its gateway's address and its block", w.Name)
		}
	}
	return nil
}

// K3sPodRanges are this server's pod ranges, from k3s's settings (as the
// firewall reads them), or k3s's default.
func K3sPodRanges() ([]string, error) {
	n, err := readK3sNetwork(os.ReadFile, filepath.Glob, k3sUnitDir)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(n.pods))
	for _, p := range n.pods {
		out = append(out, p.String())
	}
	return out, nil
}

// traefikTunnel is Traefik's tunnel entry point in its settings: present
// or not, and the sources it trusts PROXY headers from.
type traefikTunnel struct {
	TrustedIPs []string
}

// tunnelTrustArg starts the argument that lists the trusted sources.
// traefikDefaultEntryArgs make web and websecure Traefik's default entry
// points (addTraefikTunnel).
var traefikDefaultEntryArgs = []string{"--entryPoints.web.asDefault=true", "--entryPoints.websecure.asDefault=true"}

const tunnelTrustArg = "--entryPoints." + TunnelEntryPoint + ".proxyProtocol.trustedIPs="

// traefikEntryPort is one entry of the Traefik chart's ports value.
type traefikEntryPort struct {
	Port        int32         `json:"port"`
	ExposedPort int32         `json:"exposedPort"`
	Protocol    string        `json:"protocol"`
	Expose      traefikExpose `json:"expose"`
}

type traefikExpose struct {
	Default bool `json:"default"`
}

// addTraefikTunnel adds the tunnel entry point to Traefik's values: the
// port, kept off the public Service, TLS on every route, and the PROXY
// trust. entry are the entry point middlewares websecure runs (the door
// strip, the cookie guard): the tunnel's routes get the same, then the
// one that sets tunnelEntryHeader, after the strip has removed any a
// device sent.
//
// forwardedHeaders is never trusted, here or on websecure and web: Traefik
// then sets X-Real-Ip and X-Forwarded-For from the connection's own
// address. On this entry point that is the PROXY header's client, the
// device's private network address (100.96.x.y), which the tunnel writes
// (internal/tunnel's forward).
//
// web and websecure become the default entry points. Traefik puts a route
// that names no entry point on every default one, and with none marked
// default on all of them: without this, Gitea, ArgoCD and every app would
// be served on the tunnel entry point too. Only routes that name it, each
// with its workspace's TunnelAllowList, belong there.
func addTraefikTunnel(v *traefikValues, t *traefikTunnel, entry []string) {
	v.Ports.Tunnel = &traefikEntryPort{Port: TunnelEntryPort, ExposedPort: TunnelEntryPort, Protocol: "TCP", Expose: traefikExpose{Default: false}}
	v.AdditionalArguments = append(v.AdditionalArguments, traefikDefaultEntryArgs...)
	v.AdditionalArguments = append(v.AdditionalArguments, "--entryPoints."+TunnelEntryPoint+".http.tls=true")
	if len(t.TrustedIPs) > 0 {
		v.AdditionalArguments = append(v.AdditionalArguments, tunnelTrustArg+strings.Join(t.TrustedIPs, ","))
	}
	mws := append(append([]string(nil), entry...), tunnelEntryMiddlewareRef)
	v.AdditionalArguments = append(v.AdditionalArguments, "--entryPoints."+TunnelEntryPoint+".http.middlewares="+strings.Join(mws, ","))
}

// liveTunnel is the tunnel entry point in live, Hatchyard's Traefik
// settings in the cluster, or nil when they have none.
func liveTunnel(live *unstructured.Unstructured) *traefikTunnel {
	if live == nil {
		return nil
	}
	vc, _, _ := unstructured.NestedString(live.Object, "spec", "valuesContent")
	return tunnelInValues(vc)
}

// tunnelInValues reads the tunnel entry point from Traefik's values.
func tunnelInValues(valuesContent string) *traefikTunnel {
	var v struct {
		Ports struct {
			Tunnel *traefikEntryPort `json:"tunnel"`
		} `json:"ports"`
		AdditionalArguments []string `json:"additionalArguments"`
	}
	if valuesContent == "" || sigsyaml.Unmarshal([]byte(valuesContent), &v) != nil || v.Ports.Tunnel == nil {
		return nil
	}
	t := &traefikTunnel{}
	for _, a := range v.AdditionalArguments {
		if rest, ok := strings.CutPrefix(a, tunnelTrustArg); ok {
			t.TrustedIPs = splitComma(rest)
		}
	}
	return t
}

// traefikConfigRef names Hatchyard's Traefik settings, for a read.
func traefikConfigRef() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "helm.cattle.io/v1", "kind": "HelmChartConfig",
		"metadata": map[string]any{"name": traefikName, "namespace": traefikNamespace}}}
}

// traefikObject is traefikACME's settings as an object to apply.
func traefikObject(email string, dns *DNSChallenge, guard *CookieGuard, strip bool, tun *traefikTunnel) (*unstructured.Unstructured, error) {
	data, err := traefikACME(email, dns, guard, strip, tun)
	if err != nil {
		return nil, err
	}
	obj := map[string]any{}
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("could not read the Traefik settings: %v", err)
	}
	return &unstructured.Unstructured{Object: obj}, nil
}

// traefikChartPorts are the container ports of Traefik's entry points, by
// name, as the Traefik chart k3s ships defines them (the chart's
// values.yaml, ports: traefik, web, websecure, metrics; k3s's own
// manifest adds none). All are TCP: the chart's HTTP/3 (UDP) is off, and
// Hatchyard does not turn it on. A policy that selects Traefik's pods
// refuses every port it does not list, so the Traefik policy lists each of
// these, open to anyone, and a test checks that every port Hatchyard's
// settings name is here: a port added later cannot be shut by accident.
var traefikChartPorts = map[string]int32{
	"traefik":   8080,
	"web":       8000,
	"websecure": 8443,
	"metrics":   9100,
}

// traefikOpenPorts are traefikChartPorts as policy ports, in a fixed
// order. Single ports only: the policy needs no port ranges (endPort),
// which not every policy controller handles.
func traefikOpenPorts() []networkingv1.NetworkPolicyPort {
	nums := make([]int, 0, len(traefikChartPorts))
	for _, p := range traefikChartPorts {
		nums = append(nums, int(p))
	}
	sort.Ints(nums)
	out := make([]networkingv1.NetworkPolicyPort, 0, len(nums))
	for _, n := range nums {
		out = append(out, tcpPort(int32(n))...)
	}
	return out
}

// tunnelEntryHeader marks a request that came in through the tunnel entry
// point, so the gateway and the door can tell it from one off the
// internet. Only the tunnel entry point sets it. On websecure the door
// strip, which removes every X-Hatchyard-* header a visitor sends
// (doorstrip.go), removes it; web serves only the redirect to https and
// Let's Encrypt's challenges.
const (
	tunnelEntryHeader = netpeers.EntryHeader
	tunnelEntryValue  = netpeers.EntryTunnel
)

// tunnelEntryMiddleware sets tunnelEntryHeader on the tunnel entry point.
const (
	tunnelEntryMiddleware    = "hatchyard-tunnel-entry"
	tunnelEntryMiddlewareRef = traefikNamespace + "-" + tunnelEntryMiddleware + "@kubernetescrd"
)

// tunnelEntryObject is the headers Middleware that sets tunnelEntryHeader
// to the entry point's name.
func tunnelEntryObject() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "Middleware",
		"metadata":   map[string]any{"name": tunnelEntryMiddleware, "namespace": traefikNamespace, "labels": map[string]any{ManagedByLabel: "hatchyard"}},
		"spec": map[string]any{"headers": map[string]any{
			"customRequestHeaders": map[string]any{tunnelEntryHeader: tunnelEntryValue},
		}},
	}}
}

// TunnelAllowListName is the name of a workspace's tunnel allow list
// Middleware (netpeers.TunnelAllowListName, the one definition).
func TunnelAllowListName(workspace string) string { return netpeers.TunnelAllowListName(workspace) }

// TunnelAllowList is a workspace's tunnel allow list: a Middleware in
// namespace that lets in only addresses in the workspace's own block. It
// leaves ipStrategy at its default, so Traefik checks the connection's
// address, which on the tunnel entry point is the PROXY header's client,
// the device's private network address.
//
// Hook for the engine: EVERY router on the tunnel entry point (:8444) must
// name this Middleware for the app's workspace, as its first middleware.
// An app anyone may open skips the door in tunnel mode, and the connector
// relays every name under .<domain>, so without it any workspace's device
// could reach any other workspace's app.
func TunnelAllowList(namespace, workspace string, block netip.Prefix) map[string]any {
	return map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "Middleware",
		"metadata": map[string]any{"name": TunnelAllowListName(workspace), "namespace": namespace,
			"labels": map[string]any{ManagedByLabel: "hatchyard"}},
		"spec": map[string]any{"ipAllowList": map[string]any{"sourceRange": []any{block.Masked().String()}}},
	}
}

func tcpPort(port int32) []networkingv1.NetworkPolicyPort {
	return []networkingv1.NetworkPolicyPort{{Protocol: ptr(corev1.ProtocolTCP), Port: ptr(intstr.FromInt32(port))}}
}

// fromTunnel is the tunnel pod, in its namespace.
func fromTunnel() []networkingv1.NetworkPolicyPeer {
	return []networkingv1.NetworkPolicyPeer{{NamespaceSelector: namespaceIs(TunnelNamespace), PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": TunnelName}}}}
}

// tunnelEgress is every connection the tunnel pod opens, and nothing
// more (replies to what its ingress rules let in need no rule):
//   - its upstream, Traefik's tunnel entry point (:8444);
//   - each gateway's devices (netpeers.PeersPath, the gateway pod's port).
//     Hook: a shared server adds each placed workspace's gateway namespace;
//   - DNS to the node's resolver (dnsPolicy Default), which may be a router
//     on the server's own network, so any address but the pod network's:
//     CoreDNS stays out of reach;
//   - WireGuard to devices: the server starts a handshake to a device's
//     last address once the conntrack entry of its flow is gone, on
//     whatever port the device's NAT gave it.
//
// No TCP leaves for the internet, the node, the API server or any other
// pod. The fallback's WebSocket comes in through Traefik and needs nothing
// here; the tunnel uses no time server.
func tunnelEgress(podRanges []string) []networkingv1.NetworkPolicyEgressRule {
	udp, tcp := corev1.ProtocolUDP, corev1.ProtocolTCP
	dns := intstr.FromInt32(53)
	outside := outsidePods(podRanges)
	return []networkingv1.NetworkPolicyEgressRule{
		{Ports: tcpPort(TunnelEntryPort), To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: namespaceIs(traefikNamespace), PodSelector: &metav1.LabelSelector{MatchLabels: traefikPodLabels()},
		}}},
		{Ports: tcpPort(gatewayPort), To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: namespaceIs(gatewayNamespace), PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": gatewayName}},
		}}},
		{Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}}, To: outside},
		{Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp}}, To: outside},
	}
}

// outsidePods is every address of each family the pod ranges use, but
// the pod ranges.
func outsidePods(podRanges []string) []networkingv1.NetworkPolicyPeer {
	except := map[bool][]string{}
	for _, r := range podRanges {
		p, err := netip.ParsePrefix(r)
		if err != nil {
			continue // check refused it already
		}
		v4 := p.Addr().Unmap().Is4()
		except[v4] = append(except[v4], p.Masked().String())
	}
	var out []networkingv1.NetworkPolicyPeer
	if e, ok := except[true]; ok {
		out = append(out, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: e}})
	}
	if e, ok := except[false]; ok {
		out = append(out, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: e}})
	}
	return out
}

func netpol(name, ns string, pods map[string]string, rules []networkingv1.NetworkPolicyIngressRule) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: pods},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress:     rules,
		},
	}
}

// privateNetworkObjects are the private network's objects, in the order
// they are applied: the policies before what they guard, the Services
// before the Deployment that reads their address.
func privateNetworkObjects(o PrivateNetworkOpts) ([]any, error) {
	if err := o.check(); err != nil {
		return nil, err
	}
	host := TunnelConnectPrefix + o.Domain

	// Traefik's :8444 from the tunnel pod only; every other port of
	// Traefik's as before.
	traefikPolicy := netpol(traefikTunnelPolicy, traefikNamespace, traefikPodLabels(), []networkingv1.NetworkPolicyIngressRule{
		{Ports: traefikOpenPorts()},
		{Ports: tcpPort(TunnelEntryPort), From: fromTunnel()},
	})
	// The tunnel pod: WireGuard from anywhere, the fallback from Traefik
	// only, the info port from the gateway only. Nothing else in; out, only
	// what tunnelEgress lists.
	udp := corev1.ProtocolUDP
	tunnelPolicy := netpol(TunnelName, TunnelNamespace, map[string]string{"app.kubernetes.io/name": TunnelName}, []networkingv1.NetworkPolicyIngressRule{
		{Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: ptr(intstr.FromInt32(TunnelUDPPort))}}},
		{Ports: tcpPort(TunnelFallbackPort), From: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: namespaceIs(traefikNamespace), PodSelector: &metav1.LabelSelector{MatchLabels: traefikPodLabels()},
		}}},
		// Hook: on a shared server every workspace's gateway namespace is
		// added here as it is placed.
		{Ports: tcpPort(TunnelInfoPort), From: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: namespaceIs(gatewayNamespace), PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": gatewayName}},
		}}},
	})
	tunnelPolicy.Spec.PolicyTypes = append(tunnelPolicy.Spec.PolicyTypes, networkingv1.PolicyTypeEgress)
	tunnelPolicy.Spec.Egress = tunnelEgress(o.PodRanges)

	traefikSvc := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: traefikTunnelService, Namespace: traefikNamespace, Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Spec: corev1.ServiceSpec{
			Selector: traefikPodLabels(),
			Ports:    []corev1.ServicePort{{Name: TunnelEntryPoint, Port: TunnelEntryPort, TargetPort: intstr.FromInt32(TunnelEntryPort), Protocol: corev1.ProtocolTCP}},
		},
	}
	tunnelSvc := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{Name: TunnelName, Namespace: TunnelNamespace, Labels: tunnelLabels()},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app.kubernetes.io/name": TunnelName},
			Ports: []corev1.ServicePort{
				{Name: "fallback", Port: TunnelFallbackPort, TargetPort: intstr.FromInt32(TunnelFallbackPort), Protocol: corev1.ProtocolTCP},
				{Name: "info", Port: TunnelInfoPort, TargetPort: intstr.FromInt32(TunnelInfoPort), Protocol: corev1.ProtocolTCP},
			},
		},
	}

	container := corev1.Container{
		Name:            "tunnel",
		Image:           o.Image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{tunnelProgram},
		// Devices come from each workspace's gateway (internal/netpeers),
		// read with the token in tunnelReadDir.
		Args: append([]string{
			"tunnel",
			"--key-file=" + tunnelKeyDir + "/" + tunnelKeyItem,
			"--udp=:" + strconv.Itoa(TunnelUDPPort),
			"--listen=:" + strconv.Itoa(TunnelFallbackPort),
			// Expanded by Kubernetes from the Service's address in the pod's
			// environment: with dnsPolicy Default there is no cluster DNS.
			"--upstream=$(" + serviceHostEnv(traefikTunnelService) + "):" + strconv.Itoa(TunnelEntryPort),
			"--trusted-proxy=" + strings.Join(o.PodRanges, ","),
			"--info-listen=:" + strconv.Itoa(TunnelInfoPort),
			"--read-token-file=" + tunnelReadDir + "/" + tunnelReadItem,
			"--endpoint=" + host,
		}, workspaceFlags(o.Workspaces)...),
		Ports: []corev1.ContainerPort{
			{Name: "wireguard", ContainerPort: TunnelUDPPort, HostPort: TunnelUDPPort, Protocol: corev1.ProtocolUDP},
			{Name: "fallback", ContainerPort: TunnelFallbackPort, Protocol: corev1.ProtocolTCP},
			{Name: "info", ContainerPort: TunnelInfoPort, Protocol: corev1.ProtocolTCP},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "key", MountPath: tunnelKeyDir, ReadOnly: true},
			{Name: "read-token", MountPath: tunnelReadDir, ReadOnly: true},
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("512Mi")},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             ptr(true),
			RunAsUser:                ptr(int64(tunnelUser)),
			RunAsGroup:               ptr(int64(tunnelUser)),
			ReadOnlyRootFilesystem:   ptr(true),
			AllowPrivilegeEscalation: ptr(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
	dep := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{Name: TunnelName, Namespace: TunnelNamespace, Labels: tunnelLabels()},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(1)),
			// The hostPort can be held by one pod at a time.
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": TunnelName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: tunnelLabels()},
				Spec: corev1.PodSpec{
					// The node's resolver, never CoreDNS: internal/tunnel's
					// package doc.
					DNSPolicy: corev1.DNSDefault,
					// The upstream's address comes from the Service links.
					EnableServiceLinks: ptr(true),
					// The tunnel never talks to Kubernetes.
					AutomountServiceAccountToken: ptr(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr(true),
						RunAsUser:      ptr(int64(tunnelUser)),
						RunAsGroup:     ptr(int64(tunnelUser)),
						FSGroup:        ptr(int64(tunnelUser)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{container},
					Volumes: []corev1.Volume{
						{Name: "key", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
							SecretName: tunnelKeySecret, Items: []corev1.KeyToPath{{Key: tunnelKeyItem, Path: tunnelKeyItem}}, DefaultMode: ptr(int32(0o400)),
						}}},
						{Name: "read-token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
							SecretName: tunnelReadSecret, Items: []corev1.KeyToPath{{Key: tunnelReadItem, Path: tunnelReadItem}}, DefaultMode: ptr(int32(0o400)),
						}}},
					},
				},
			},
		},
	}

	route := func(name, ns, path string, pt networkingv1.PathType, svc string, port int32) *networkingv1.Ingress {
		return &networkingv1.Ingress{
			TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{ManagedByLabel: "hatchyard"},
				Annotations: ingress.TLSAnnotations(o.Wildcard, host)},
			Spec: networkingv1.IngressSpec{
				IngressClassName: ptr("traefik"),
				TLS:              []networkingv1.IngressTLS{{Hosts: []string{host}}},
				Rules: []networkingv1.IngressRule{{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
					Paths: []networkingv1.HTTPIngressPath{{Path: path, PathType: ptr(pt), Backend: networkingv1.IngressBackend{
						Service: &networkingv1.IngressServiceBackend{Name: svc, Port: networkingv1.ServiceBackendPort{Number: port}},
					}}},
				}}}},
			},
		}
	}
	// The fallback, through Traefik's public websecure entry point.
	fallback := route(TunnelName, TunnelNamespace, tunnel.WebSocketPath, networkingv1.PathTypeExact, TunnelName, TunnelFallbackPort)
	// Joining goes to the gateway (POST /join). Hook: a shared server
	// writes one per workspace, connect.<slug>.<domain> to that
	// workspace's gateway.
	join := route(tunnelJoinIngress, gatewayNamespace, TunnelJoinPath, networkingv1.PathTypeExact, gatewayService, 80)

	closedMW, closedIng := internalClosedObjects(o)
	out := []any{traefikPolicy, tunnelPolicy, closedMW, closedIng}
	// Each workspace's allow list, in its own namespace (a workspace is
	// named by its gateway's namespace), ready for the tunnel-mode routers.
	for _, w := range o.Workspaces {
		out = append(out, TunnelAllowList(w.Name, w.Name, w.Range))
	}
	return append(out, traefikSvc, tunnelSvc, dep, fallback, join), nil
}

// InternalPrefix starts the gateway's paths for the cluster only, such as
// netpeers.PeersPath, which the tunnel reads. Traefik never routes them.
const InternalPrefix = "/internal"

const (
	// internalClosed is the Middleware and Ingress that keep InternalPrefix
	// off every public name the gateway answers on.
	internalClosed = "hatchyard-internal-closed"
	// nobodyRange is the only source the closed Middleware lets in: the
	// broadcast address, which never opens a TCP connection. Everyone gets
	// 403 Forbidden.
	nobodyRange = "255.255.255.255/32"
)

// internalClosedObjects answer every request for InternalPrefix on the
// gateway's names (yard, setup and connect) with 403, before it reaches
// the gateway: the Ingress's longer path wins over the gateway's "/".
// Hook: the waker and the door (Ingresses the gateway writes for app
// names) route other paths to the gateway; the gateway itself must
// refuse InternalPrefix on those.
func internalClosedObjects(o PrivateNetworkOpts) (map[string]any, *networkingv1.Ingress) {
	mw := map[string]any{
		"apiVersion": "traefik.io/v1alpha1",
		"kind":       "Middleware",
		"metadata":   map[string]any{"name": internalClosed, "namespace": gatewayNamespace, "labels": map[string]any{ManagedByLabel: "hatchyard"}},
		"spec":       map[string]any{"ipAllowList": map[string]any{"sourceRange": []any{nobodyRange}}},
	}
	hosts := []string{"yard." + o.Domain, gateway.SetupHost(o.Domain), TunnelConnectPrefix + o.Domain}
	ann := ingress.TLSAnnotations(o.Wildcard, hosts...)
	ann["traefik.ingress.kubernetes.io/router.middlewares"] = gatewayNamespace + "-" + internalClosed + "@kubernetescrd"
	var rules []networkingv1.IngressRule
	for _, h := range hosts {
		rules = append(rules, networkingv1.IngressRule{Host: h, IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
			Paths: []networkingv1.HTTPIngressPath{{Path: InternalPrefix, PathType: ptr(networkingv1.PathTypePrefix), Backend: networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{Name: gatewayService, Port: networkingv1.ServiceBackendPort{Number: 80}},
			}}},
		}}})
	}
	ing := &networkingv1.Ingress{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"},
		ObjectMeta: metav1.ObjectMeta{Name: internalClosed, Namespace: gatewayNamespace, Labels: map[string]string{ManagedByLabel: "hatchyard"}, Annotations: ann},
		Spec: networkingv1.IngressSpec{
			IngressClassName: ptr("traefik"),
			TLS:              []networkingv1.IngressTLS{{Hosts: hosts}},
			Rules:            rules,
		},
	}
	return mw, ing
}

func workspaceFlags(ws []TunnelWorkspace) []string {
	out := make([]string, 0, len(ws))
	for _, w := range ws {
		out = append(out, "--workspace="+w.Flag())
	}
	return out
}

// PrivateNetworkManifests are the private network's objects as
// multi-document YAML, the Secrets left out.
func PrivateNetworkManifests(o PrivateNetworkOpts) ([]byte, error) {
	objs, err := privateNetworkObjects(o)
	if err != nil {
		return nil, err
	}
	return marshalDocs(objs)
}

// PrivateNetworkInForce reports whether Traefik's settings in the cluster
// carry the tunnel entry point.
func PrivateNetworkInForce(ctx context.Context, k *Kube) bool {
	return liveTunnel(k.liveTraefikConfig(ctx, traefikConfigRef())) != nil
}

// EnsurePrivateNetwork puts the private network's cluster half in place,
// or keeps it up to date. With turnOn it also adds Traefik's tunnel entry
// point, which restarts Traefik once; without, it does nothing on a server
// whose Traefik has no tunnel entry point, and never changes Traefik's
// settings (see the top of this file). Run it after ApplyTraefikACME and
// once the gateway runs: the read token's hash goes in its namespace.
func EnsurePrivateNetwork(ctx context.Context, k *Kube, o PrivateNetworkOpts, turnOn bool, log func(string)) error {
	if log == nil {
		log = func(string) {}
	}
	// Checked with a stand-in workspace first, so nothing is read from or
	// written to the cluster with settings that cannot work.
	probe := o
	probe.Workspaces = []TunnelWorkspace{{Name: gatewayNamespace, Gateway: "http://192.0.2.1", Range: netip.MustParsePrefix("100.96.1.0/24")}}
	if err := probe.check(); err != nil {
		return err
	}
	if err := k.waitForKind(ctx, schema.GroupVersion{Group: "helm.cattle.io", Version: "v1"}, "HelmChartConfig", log); err != nil {
		return err
	}
	live, err := k.readTraefikConfig(ctx, traefikConfigRef())
	if err != nil {
		return err
	}
	inForce := liveTunnel(live)
	if inForce == nil && !turnOn {
		return nil
	}
	if live == nil {
		return errors.New("Traefik has no Hatchyard settings yet, so the private network cannot be added to it. Run: sudo hatchyard upgrade, then try again")
	}
	if turnOn && inForce == nil {
		log("Setting up the private network (connectors and VPN)…")
	}
	if err := k.ensureTunnelSecrets(ctx); err != nil {
		return err
	}
	if o.Workspaces, err = k.tunnelWorkspaces(ctx); err != nil {
		return err
	}
	objs, err := privateNetworkObjects(o)
	if err != nil {
		return err
	}
	docs, err := marshalDocs(objs)
	if err != nil {
		return err
	}
	if err := k.applySystem(ctx, docs); err != nil {
		return err
	}
	// Before Traefik's settings name it: an entry point naming a missing
	// middleware breaks every route on it.
	if err := k.applySystemObject(ctx, tunnelEntryObject()); err != nil {
		return err
	}
	if !turnOn {
		return nil
	}
	var guard *CookieGuard
	if runsCookieGuard(live) {
		guard = &CookieGuard{}
	}
	_, u, err := k.traefikWithStamp(ctx, live, o.DNS, func(d *DNSChallenge) (*unstructured.Unstructured, error) {
		return traefikObject(o.Email, d, guard, stripAnnotation(live) != "", &traefikTunnel{TrustedIPs: o.PodRanges})
	})
	if err != nil {
		return err
	}
	if sameValues(live, u) {
		return nil
	}
	before := k.traefikGeneration(ctx)
	if err := k.applySystemObject(ctx, u); err != nil {
		return err
	}
	log("Opening Traefik's entry point for the private network; waiting for Traefik to restart…")
	if err := k.waitTraefikRollout(ctx, before); err != nil {
		return err
	}
	log("The private network is set up: connectors and VPN devices can reach this server on UDP " + strconv.Itoa(TunnelUDPPort) + ", or through " + TunnelConnectPrefix + o.Domain + " where UDP is blocked.")
	return nil
}

// tunnelWorkspaces are the workspaces the tunnel serves: the server's
// gateway, reached at its Service's address, with its /24. Each block is
// handed out once and kept in the ConfigMap tunnelRanges, so a device's
// address never changes. Hook: a shared server lists every placed
// workspace's gateway here.
func (k *Kube) tunnelWorkspaces(ctx context.Context) ([]TunnelWorkspace, error) {
	svc, err := k.typed.CoreV1().Services(gatewayNamespace).Get(ctx, gatewayService, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("could not find the gateway's Service %s/%s, which the private network reads its devices from: %s", gatewayNamespace, gatewayService, apiReason(err))
	}
	ip, err := netip.ParseAddr(svc.Spec.ClusterIP)
	if err != nil {
		return nil, fmt.Errorf("the gateway's Service %s/%s has no address yet; wait a minute, then run again", gatewayNamespace, gatewayService)
	}
	cms := k.typed.CoreV1().ConfigMaps(TunnelNamespace)
	cm, err := cms.Get(ctx, tunnelRanges, metav1.GetOptions{})
	exists := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("could not read the ConfigMap %s/%s: %s", TunnelNamespace, tunnelRanges, apiReason(err))
	}
	existing := map[string]netip.Prefix{}
	if exists {
		for ws, v := range cm.Data {
			p, err := netip.ParsePrefix(v)
			if err != nil {
				return nil, fmt.Errorf("the ConfigMap %s/%s gives workspace %s the block %q, which is not an address range. Hatchyard does not change it; fix it by hand", TunnelNamespace, tunnelRanges, ws, v)
			}
			existing[ws] = p
		}
	}
	alloc, err := tunnel.NewAllocator(existing)
	if err != nil {
		return nil, fmt.Errorf("the ConfigMap %s/%s is not usable: %v", TunnelNamespace, tunnelRanges, err)
	}
	block, err := alloc.Workspace(gatewayNamespace)
	if err != nil {
		return nil, err
	}
	if _, had := existing[gatewayNamespace]; !had {
		if !exists {
			cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: tunnelRanges, Namespace: TunnelNamespace, Labels: map[string]string{ManagedByLabel: "hatchyard"}}}
		}
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[gatewayNamespace] = block.String()
		if exists {
			_, err = cms.Update(ctx, cm, metav1.UpdateOptions{FieldManager: fieldManager})
		} else {
			_, err = cms.Create(ctx, cm, metav1.CreateOptions{FieldManager: fieldManager})
		}
		if err != nil {
			return nil, fmt.Errorf("could not save the private network's blocks in %s/%s: %s", TunnelNamespace, tunnelRanges, apiReason(err))
		}
	}
	port := int32(80)
	if len(svc.Spec.Ports) > 0 {
		port = svc.Spec.Ports[0].Port
	}
	return []TunnelWorkspace{{
		Name:    gatewayNamespace,
		Gateway: "http://" + netip.AddrPortFrom(ip, uint16(port)).String(),
		Range:   block,
	}}, nil
}

// ensureTunnelSecrets makes the tunnel's key and read token once, and
// writes the token's hash where the gateway reads it. An existing key or
// token is never replaced: a new key would cut every device off.
func (k *Kube) ensureTunnelSecrets(ctx context.Context) error {
	key, err := tunnel.GenerateKey()
	if err != nil {
		return fmt.Errorf("could not make the tunnel's key: %v", err)
	}
	if _, err := k.createSecretOnce(ctx, TunnelNamespace, tunnelKeySecret, tunnelKeyItem, base64.StdEncoding.EncodeToString(key[:])+"\n"); err != nil {
		return err
	}
	tok := make([]byte, tunnelTokenBytes)
	if _, err := rand.Read(tok); err != nil {
		return fmt.Errorf("could not make the tunnel's read token: %v", err)
	}
	token, err := k.createSecretOnce(ctx, TunnelNamespace, tunnelReadSecret, tunnelReadItem, hex.EncodeToString(tok))
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(token))
	hash := &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: TunnelReadHashSecret, Namespace: gatewayNamespace, Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		StringData: map[string]string{tunnelReadHashItem: hex.EncodeToString(sum[:])},
	}
	doc, err := marshalDocs([]any{hash})
	if err != nil {
		return err
	}
	return k.applySystem(ctx, doc)
}

// createSecretOnce creates the Secret ns/name holding value under item,
// unless it exists, and returns the value it holds.
func (k *Kube) createSecretOnce(ctx context.Context, ns, name, item, value string) (string, error) {
	secrets := k.typed.CoreV1().Secrets(ns)
	got, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		v, ok := got.Data[item]
		if !ok || len(v) == 0 {
			return "", fmt.Errorf("the Secret %s/%s has no %s. Hatchyard does not replace it; delete it to have a new one made (every connector and VPN device must then join again)", ns, name, item)
		}
		return string(v), nil
	}
	if !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("could not read the Secret %s/%s: %s", ns, name, apiReason(err))
	}
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{ManagedByLabel: "hatchyard"}},
		Data:       map[string][]byte{item: []byte(value)},
	}
	if _, err := secrets.Create(ctx, s, metav1.CreateOptions{FieldManager: fieldManager}); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return k.createSecretOnce(ctx, ns, name, item, value)
		}
		return "", fmt.Errorf("could not create the Secret %s/%s: %s", ns, name, apiReason(err))
	}
	return value, nil
}
