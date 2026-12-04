package generate

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// Where Traefik and cluster DNS run on k3s.
const (
	systemNamespace = "kube-system"
	traefikLabel    = "traefik"
	dnsLabel        = "kube-dns"
)

// privateV4 and privateV6 are the ranges an app may not reach: cluster pod
// and service ranges, private networks, link-local (169.254.169.254, the
// metadata address) and loopback. Section 6 of the engine spec.
var (
	privateV4 = []string{"10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"}
	privateV6 = []string{"::1/128", "fc00::/7", "fe80::/10"}
)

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
		out = append(out, mk(r.App+"-preview"))
	}
	return out
}

// ingresses routes https://<host>/ to the app's Service for each public
// port, with a Let's Encrypt certificate from Traefik: the same shape as
// the bundles' hosts (internal/bundles/ingress.go).
func ingresses(r *recipes.Resolved, labels map[string]string, class string) []*networkingv1.Ingress {
	var out []*networkingv1.Ingress
	for _, h := range r.Hosts {
		m := meta(r.App+"-"+h.Port, r.Namespace, labels)
		m.Annotations = map[string]string{
			"traefik.ingress.kubernetes.io/router.tls.certresolver": "letsencrypt",
			"traefik.ingress.kubernetes.io/router.entrypoints":      "websecure",
		}
		out = append(out, &networkingv1.Ingress{
			TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"},
			ObjectMeta: m,
			Spec: networkingv1.IngressSpec{
				IngressClassName: ptr.To(class),
				TLS:              []networkingv1.IngressTLS{{Hosts: []string{h.Host}}},
				Rules: []networkingv1.IngressRule{{
					Host: h.Host,
					IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path:     "/",
							PathType: ptr.To(networkingv1.PathTypePrefix),
							Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
								Name: r.App, Port: networkingv1.ServiceBackendPort{Number: int32(h.Number)},
							}},
						}},
					}},
				}},
			},
		})
	}
	return out
}

// networkPolicy denies ingress except from pods in the same namespace (the
// app and the dependencies installed with it) and from Traefik to the
// public ports. Egress may reach those pods, cluster DNS and the internet,
// but no private, cluster, link-local or loopback range: so not the
// gateway, other namespaces, the Kubernetes service or the metadata
// address.
func networkPolicy(r *recipes.Resolved, labels, selector map[string]string) *networkingv1.NetworkPolicy {
	sameNamespace := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
	system := func(app string, key string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": systemNamespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{key: app}},
		}
	}
	ingress := []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{sameNamespace}}}
	if len(r.Hosts) > 0 {
		var ports []networkingv1.NetworkPolicyPort
		for _, h := range r.Hosts {
			ports = append(ports, networkingv1.NetworkPolicyPort{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(int32(h.Number)))})
		}
		ingress = append(ingress, networkingv1.NetworkPolicyIngressRule{
			From:  []networkingv1.NetworkPolicyPeer{system(traefikLabel, "app.kubernetes.io/name")},
			Ports: ports,
		})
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
			{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: privateV4}},
			{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: privateV6}},
		}},
	}
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: meta(r.App, r.Namespace, labels),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: selector},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     ingress,
			Egress:      egress,
		},
	}
}
