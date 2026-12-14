package generate

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/hatch-work/hatchyard/internal/podsecurity"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// TemplateQuota is what a template install's built components may use at
// most, from the template (blue/green copies included).
type TemplateQuota struct {
	CPU, Memory, Ephemeral string
	Pods                   int
}

// TemplatePolicyName names the namespace-wide NetworkPolicy of a template
// install.
const TemplatePolicyName = "hatchyard-template"

// TemplateGuards are a template install's namespace-wide objects (Ruling T9
// of the templates spec): a ResourceQuota for the built components plus
// each recipe component's own share, the LimitRange recipe apps get, and a
// NetworkPolicy over every pod in the namespace. The built components are
// deployed by ArgoCD from a repository the team owns, so the policy selects
// every pod rather than a label a commit could change: pods may talk to
// each other inside the namespace, Traefik may reach the exposed ports,
// and egress is the internet and cluster DNS but none of the blocked ranges
// or the node's own addresses. NetworkPolicies add up, so a recipe
// component's own, narrower policy still applies to it as well.
func TemplateGuards(ns, install string, q TemplateQuota, deps []*recipes.Resolved, ports []int, nodeIPs []string) ([]Object, error) {
	labels := map[string]string{"app.kubernetes.io/managed-by": "hatchyard", "app.kubernetes.io/part-of": install, LabelApp: install}
	var cpu, mem, eph, storage resource.Quantity
	for _, v := range []struct {
		s string
		q *resource.Quantity
	}{{q.CPU, &cpu}, {q.Memory, &mem}, {q.Ephemeral, &eph}} {
		if v.s == "" {
			continue
		}
		x, err := resource.ParseQuantity(v.s)
		if err != nil {
			return nil, fmt.Errorf("the template's quota %q: %v", v.s, err)
		}
		v.q.Add(x)
	}
	pods, pvcs := int64(q.Pods), int64(0)
	for _, d := range deps {
		c, m, e, s, p, v, err := footprint(d)
		if err != nil {
			return nil, fmt.Errorf("quota for %s: %v", d.App, err)
		}
		cpu.Add(c)
		mem.Add(m)
		eph.Add(e)
		storage.Add(s)
		pods += p
		pvcs += v
	}
	hard := corev1.ResourceList{
		corev1.ResourceRequestsCPU:              cpu,
		corev1.ResourceLimitsCPU:                cpu.DeepCopy(),
		corev1.ResourceRequestsMemory:           mem,
		corev1.ResourceLimitsMemory:             mem.DeepCopy(),
		corev1.ResourceRequestsEphemeralStorage: eph,
		corev1.ResourceLimitsEphemeralStorage:   eph.DeepCopy(),
		corev1.ResourceRequestsStorage:          storage,
		corev1.ResourcePods:                     *resource.NewQuantity(pods, resource.DecimalSI),
		corev1.ResourcePersistentVolumeClaims:   *resource.NewQuantity(pvcs, resource.DecimalSI),
	}
	quota := &corev1.ResourceQuota{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ResourceQuota"},
		ObjectMeta: meta(QuotaName, ns, labels),
		Spec:       corev1.ResourceQuotaSpec{Hard: hard},
	}
	keepIORoom(quota, pvcs)

	v4, v6, err := blockedRanges(nodeIPs)
	if err != nil {
		return nil, err
	}
	sameNamespace := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{}}
	system := func(app, key string) networkingv1.NetworkPolicyPeer {
		return networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": systemNamespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{key: app}},
		}
	}
	in := []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{sameNamespace}}}
	var open []networkingv1.NetworkPolicyPort
	seen := map[int]bool{}
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("port %d is not a port", p)
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		open = append(open, networkingv1.NetworkPolicyPort{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(int32(p)))})
	}
	if len(open) > 0 {
		in = append(in, networkingv1.NetworkPolicyIngressRule{From: []networkingv1.NetworkPolicyPeer{system(traefikLabel, "app.kubernetes.io/name")}, Ports: open})
	}
	dns := intstr.FromInt32(53)
	policy := &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: meta(TemplatePolicyName, ns, labels),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     in,
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{To: []networkingv1.NetworkPolicyPeer{sameNamespace}},
				{To: []networkingv1.NetworkPolicyPeer{system(dnsLabel, "k8s-app")}, Ports: []networkingv1.NetworkPolicyPort{
					{Protocol: ptr.To(corev1.ProtocolUDP), Port: &dns}, {Protocol: ptr.To(corev1.ProtocolTCP), Port: &dns},
				}},
				{To: []networkingv1.NetworkPolicyPeer{
					{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: v4}},
					{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: v6}},
				}},
			},
		},
	}
	var out []Object
	for _, o := range []runtime.Object{quota, limitRange(ns, labels), policy} {
		u, err := toObject(o)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}

// TemplateNamespaceLabels are the labels of a template install's namespace,
// set through cluster.EnsureAppNamespace: pod security enforcing
// restricted. The team's own deploy/ files can change its pods, so the
// namespace, not only Hatchyard's files, keeps them non-root with no
// extra privileges. Every pod Hatchyard runs there meets it
// (TestTemplatePodsAreRestricted); an existing namespace whose running
// pods do not stays at baseline (cluster.EnsureAppNamespace).
func TemplateNamespaceLabels(install string) map[string]string {
	return map[string]string{
		"pod-security.kubernetes.io/enforce": podsecurity.RestrictedLevel,
		"pod-security.kubernetes.io/warn":    podsecurity.RestrictedLevel,
		"pod-security.kubernetes.io/audit":   podsecurity.RestrictedLevel,
		"app.kubernetes.io/managed-by":       "hatchyard",
		LabelApp:                             install,
	}
}

// EnvSecret is a built component's Secret <component>-env, with values
// already resolved on the box.
func EnvSecret(ns, install, name string, data map[string]string) (Object, error) {
	labels := map[string]string{"app.kubernetes.io/managed-by": "hatchyard", "app.kubernetes.io/part-of": install}
	return toObject(&corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: meta(name, ns, labels),
		Type:       corev1.SecretTypeOpaque,
		StringData: data,
	})
}

// IngressObject converts an Ingress for the engine's apply path.
func IngressObject(ing *networkingv1.Ingress) (Object, error) {
	return toObject(ing)
}
