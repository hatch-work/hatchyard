package generate

import (
	"fmt"
	"regexp"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// sharedEgress is the egress rule to one shared database instance: its
// pods in the data namespace, on its one port.
func sharedEgress(name string) (networkingv1.NetworkPolicyEgressRule, error) {
	in, ok := shareddb.ByName(name)
	if !ok {
		return networkingv1.NetworkPolicyEgressRule{}, fmt.Errorf("there is no shared database instance %q", name)
	}
	return networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": shareddb.Namespace}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{LabelApp: in.Name}},
		}},
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(int32(in.Port)))}},
	}, nil
}

// SharedAccessName is the name of the NetworkPolicy that lets the app with
// id appID reach the shared instance.
func SharedAccessName(instance, appID string) string { return instance + "-app-" + appID }

// SharedAccess is the NetworkPolicy, in the data namespace, that lets the
// pods of app (the app's name, its pods' hatchyard.dev/app) in the
// namespace of the app with id appID reach the shared instance's port.
// It carries the app's id, so removing the app takes it away; nothing
// else may reach the instance (its own NetworkPolicy lets in only its own
// namespace).
func SharedAccess(instance, appID, app string) (Object, error) {
	in, ok := shareddb.ByName(instance)
	if !ok {
		return Object{}, fmt.Errorf("there is no shared database instance %q", instance)
	}
	if !appIDRe.MatchString(appID) {
		return Object{}, fmt.Errorf("%q is not an app id", appID)
	}
	if !podAppRe.MatchString(app) {
		return Object{}, fmt.Errorf("%q is not an app name", app)
	}
	labels := map[string]string{
		"app.kubernetes.io/managed-by": "hatchyard",
		LabelAppID:                     appID,
		LabelApp:                       in.Name,
	}
	np := &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: meta(SharedAccessName(in.Name, appID), shareddb.Namespace, labels),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{LabelApp: in.Name}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{LabelAppID: appID}},
					PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{LabelApp: app}},
				}},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(intstr.FromInt32(int32(in.Port)))}},
			}},
		},
	}
	return toObject(np)
}

// podAppRe is an app's (or dependency's) name, a DNS label.
var podAppRe = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
