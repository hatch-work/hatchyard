package cluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/config"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/ingress"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/ports"
)

// Names of the gateway's objects. The gateway (internal/cli/serve.go) and
// the installer agree on these.
const (
	gatewayNamespace = "hatchyard"
	gatewayName      = "hatchyard-gateway"
	gatewayService   = "hatchyard"
	gatewayDataPVC   = "hatchyard-data"
	gatewayPolicyCM  = "hatchyard-policy"
	// gatewayPolicyAnnotation, on the gateway's pods, is the SHA-256 of
	// the policy they started with.
	gatewayPolicyAnnotation = "hatchyard.dev/policy-sha256"
	gatewayMasterSecret     = "hatchyard-master-key"
	gatewayMasterKey        = "key"
	gatewayBootSecret       = "hatchyard-bootstrap"
	gatewayBootKey          = "operator-key-sha256"
	gatewayAgentKey         = "agent-key-sha256"
	gatewayPort             = 8080
	// gatewaySetupPort is the setup proxy's own listener in IP mode.
	gatewaySetupPort = 8081
	// gatewaySetupPolicy keeps pods off the setup port in IP mode.
	gatewaySetupPolicy = "hatchyard-setup-port"
	gatewayUser        = 65532
	gatewayMasterBytes = 32
	gatewayKeyBytes    = 32
	gatewayKeyPrefix   = "hy_"
	// The waker of sleeping apps: one Ingress the gateway writes in its
	// own namespace (internal/tools/kube/sleep.go), the policy that holds
	// the gateway to it, and Traefik's request counts it reads.
	gatewayWaker = "hatchyard-waker"
	// The front door of private apps: one more Ingress the gateway writes
	// in its own namespace, routing /.hatchyard/door/ to itself.
	gatewayDoor = "hatchyard-door"
	// The waker's and the door's Ingresses for apps reached only through
	// the private network, on the tunnel entry point
	// (internal/tools/kube): held to the same rules.
	gatewayWakerTunnel = "hatchyard-waker-tunnel"
	gatewayDoorTunnel  = "hatchyard-door-tunnel"
	gatewaySleepPolicy = "hatchyard-gateway-sleep"
	// gatewayRestartPolicy holds the gateway's write of a Deployment to a
	// restart (restartPolicyObjects).
	gatewayRestartPolicy = "hatchyard-gateway-restart"
	// gatewayRestartAnnotation is the pod template annotation the
	// gateway's restart of a Deployment sets (tools/kube:
	// RestartedAtAnnotation and the kube.deployment_restart tool).
	gatewayRestartAnnotation = "hatchyard.dev/restartedAt"
	traefikMetricsURL        = "http://traefik-metrics.kube-system.svc:9100/metrics"
)

// healthPoll is how often WaitHealthy asks the gateway.
const healthPoll = 2 * time.Second

// healthRequestTimeout bounds one health check request.
const healthRequestTimeout = 10 * time.Second

// GatewayOpts configures the gateway Hatchyard installs. Image is the full
// image reference, such as ghcr.io/hatch-work/hatchyard:v0.2.0.
type GatewayOpts struct {
	Domain, Image, IngressClass string
	Policy                      []byte
	// IP is the server's address in IP mode, with Domain empty: the
	// gateway answers on ports of the server (internal/ports), with no
	// Ingress and no certificates. Empty means domain mode.
	IP string
	// Listen is config.ListenLocal (the default) or config.ListenPublic:
	// whether IP mode's ports open on 127.0.0.1 or on IP.
	Listen string
	// SentryDSN is HATCHYARD_SENTRY_DSN for the gateway: where it reports
	// scrubbed errors. Empty means it reports nowhere.
	SentryDSN string
	// Wildcard is Domain when wildcard certificates are on (DNS-01): the
	// gateway's names and the waker of sleeping apps use the domain's one
	// wildcard certificate. Empty means one certificate per name.
	Wildcard string
	// CookieZone is the cookie zone in force (HATCHYARD_COOKIE_ZONE), for
	// GET /api/install to report: set only once the cookie filter is on.
	// Empty means it is off.
	CookieZone string
}

var gatewayLabels = map[string]string{
	"app.kubernetes.io/name":       gatewayName,
	"app.kubernetes.io/managed-by": "hatchyard",
}

func gatewayLabelSet() map[string]string {
	out := make(map[string]string, len(gatewayLabels))
	for k, v := range gatewayLabels {
		out[k] = v
	}
	return out
}

func objMeta(name, ns string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: gatewayLabelSet()}
}

func ptr[T any](v T) *T { return &v }

// gatewayNamespaces is how many of gatewayObjects' first objects are
// namespaces, applied before the rest: the gateway's own, and in domain
// mode the build namespace, where the build queue's Role is.
func gatewayNamespaces(o GatewayOpts) int {
	if o.IP != "" {
		return 1
	}
	return 2
}

// gatewayObjects builds the gateway's objects, the Namespaces first.
func gatewayObjects(o GatewayOpts) ([]any, error) {
	ipMode := o.IP != ""
	if ipMode {
		if o.Domain != "" {
			return nil, errors.New("the gateway takes a domain or an IP address, not both")
		}
		ip, err := config.ValidateIP(o.IP)
		if err != nil {
			return nil, err
		}
		o.IP = ip
		if o.Listen == "" {
			o.Listen = config.ListenLocal
		}
		if err := config.ValidateListen(o.Listen); err != nil {
			return nil, err
		}
	} else {
		if o.Listen != "" {
			return nil, errors.New("--listen is only for a server with no domain (IP mode)")
		}
		if err := config.ValidateDomain(o.Domain); err != nil {
			return nil, err
		}
	}
	if o.Wildcard != "" && (ipMode || o.Wildcard != o.Domain) {
		return nil, fmt.Errorf("the wildcard certificate must be for the stack's own domain %q, not %q", o.Domain, o.Wildcard)
	}
	if strings.TrimSpace(o.Image) == "" || strings.ContainsAny(o.Image, " \t\r\n") {
		return nil, fmt.Errorf("the gateway image %q is not a valid image reference", o.Image)
	}
	if err := obs.CheckDSN(o.SentryDSN); err != nil {
		return nil, err
	}
	class := o.IngressClass
	if class == "" {
		class = "traefik"
	}
	host := "yard." + o.Domain
	// The setup proxy's host: a manual app's private setup page
	// (internal/gateway/setup.go). The gateway serves only that proxy there.
	setupHost := gateway.SetupHost(o.Domain)

	nsMeta := objMeta(gatewayNamespace, "")
	nsMeta.Labels[podSecurityEnforce] = "restricted"
	ns := &corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: nsMeta,
	}

	sa := &corev1.ServiceAccount{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
		ObjectMeta: objMeta(gatewayName, gatewayNamespace),
	}

	role := &rbacv1.ClusterRole{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRole"},
		ObjectMeta: objMeta(gatewayName, ""),
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{""}, Resources: []string{"namespaces", "pods"}, Verbs: []string{"get", "list"}},
			{APIGroups: []string{""}, Resources: []string{"pods/log"}, Verbs: []string{"get"}},
			{APIGroups: []string{"apps"}, Resources: []string{"deployments", "statefulsets"}, Verbs: []string{"get", "list"}},
			// A restart of a Deployment (kube.deployment_restart, and a
			// person's restart of an app): the policy hatchyard-gateway-
			// restart allows a write of the restart annotation only.
			{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"patch"}},
			{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"ingresses"}, Verbs: []string{"get", "list"}},
			// The health check reads the nodes' conditions (memory and
			// disk pressure, Ready): read only.
			{APIGroups: []string{""}, Resources: []string{"nodes"}, Verbs: []string{"get", "list"}},
			// What an app uses now, for the operator's tracking
			// (GET /api/apps/{id}/resources): read only.
			{APIGroups: []string{"metrics.k8s.io"}, Resources: []string{"pods"}, Verbs: []string{"get", "list"}},
			// An app that upgrades blue/green runs as an Argo Rollout: the
			// sleeper and the health check read it like a Deployment.
			{APIGroups: []string{"argoproj.io"}, Resources: []string{"rollouts"}, Verbs: []string{"get", "list"}},
			// The registry's image cleanup keeps every image a workload
			// names, also a Job's, a CronJob's and an old ReplicaSet's
			// (what a rollback starts again): read only.
			{APIGroups: []string{"apps"}, Resources: []string{"daemonsets", "replicasets"}, Verbs: []string{"get", "list"}},
			{APIGroups: []string{""}, Resources: []string{"replicationcontrollers"}, Verbs: []string{"get", "list"}},
			{APIGroups: []string{"batch"}, Resources: []string{"jobs", "cronjobs"}, Verbs: []string{"get", "list"}},
		},
	}

	if !ipMode {
		// Sleeping apps: scale an app's workloads, and nothing else about
		// them (the scale subresource holds only the replica count). The
		// policy below allows it only in an app's own namespace.
		role.Rules = append(role.Rules, rbacv1.PolicyRule{
			APIGroups: []string{"apps"}, Resources: []string{"deployments/scale", "statefulsets/scale"}, Verbs: []string{"patch"},
		}, rbacv1.PolicyRule{
			APIGroups: []string{"argoproj.io"}, Resources: []string{"rollouts/scale"}, Verbs: []string{"patch"},
		}, rbacv1.PolicyRule{
			// A person's restart of a blue/green app sets the Rollout's
			// spec.restartAt; the policy below allows nothing else, and
			// only in an app's own namespace.
			APIGroups: []string{"argoproj.io"}, Resources: []string{"rollouts"}, Verbs: []string{"patch"},
		})
	}

	binding := &rbacv1.ClusterRoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "ClusterRoleBinding"},
		ObjectMeta: objMeta(gatewayName, ""),
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: gatewayName},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: gatewayName, Namespace: gatewayNamespace}},
	}

	pvc := &corev1.PersistentVolumeClaim{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: objMeta(gatewayDataPVC, gatewayNamespace),
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}

	cm := &corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: objMeta(gatewayPolicyCM, gatewayNamespace),
		Data:       map[string]string{"policy.yaml": string(o.Policy)},
	}

	probe := func() *corev1.Probe {
		return &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path: "/healthz",
				Port: intstr.FromInt32(gatewayPort),
			}},
			PeriodSeconds:    10,
			FailureThreshold: 3,
		}
	}
	container := corev1.Container{
		Name:            "gateway",
		Image:           o.Image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Args:            []string{"serve"},
		Ports:           []corev1.ContainerPort{{Name: "http", ContainerPort: gatewayPort, Protocol: corev1.ProtocolTCP}},
		Env: []corev1.EnvVar{
			{Name: "HATCHYARD_LISTEN", Value: fmt.Sprintf(":%d", gatewayPort)},
			{Name: "HATCHYARD_DB", Value: "/var/lib/hatchyard/gateway.db"},
			{Name: "HATCHYARD_POLICY", Value: "/etc/hatchyard/policy.yaml"},
			{Name: "HATCHYARD_MASTER_KEY_FILE", Value: "/run/secrets/master/key"},
			// The stack's domain: the gateway refuses an app domain under it.
			{Name: "HATCHYARD_DOMAIN", Value: o.Domain},
			{Name: "HATCHYARD_BOOTSTRAP_KEY_SHA256", ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: gatewayBootSecret},
					Key:                  gatewayBootKey,
				},
			}},
			// The agent key's hash, set by hatchyard up on the box
			// (EnsureAgentKey); optional so a gateway starts without it.
			{Name: "HATCHYARD_AGENT_KEY_SHA256", ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: gatewayBootSecret},
					Key:                  gatewayAgentKey,
					Optional:             ptr(true),
				},
			}},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "data", MountPath: "/var/lib/hatchyard"},
			{Name: "master-key", MountPath: "/run/secrets/master", ReadOnly: true},
			{Name: "policy", MountPath: "/etc/hatchyard", ReadOnly: true},
			{Name: "tmp", MountPath: "/tmp"},
		},
		ReadinessProbe: probe(),
		LivenessProbe:  probe(),
		// The gateway idles near 25Mi and a few millicores: it asks for
		// about that, so it leaves room for apps, and the limits cover
		// bursts of requests.
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("20m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             ptr(true),
			RunAsUser:                ptr(int64(gatewayUser)),
			RunAsGroup:               ptr(int64(gatewayUser)),
			ReadOnlyRootFilesystem:   ptr(true),
			AllowPrivilegeEscalation: ptr(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
	if o.SentryDSN != "" {
		container.Env = append(container.Env, corev1.EnvVar{Name: "HATCHYARD_SENTRY_DSN", Value: o.SentryDSN})
	}
	if o.CookieZone != "" && !ipMode {
		container.Env = append(container.Env, corev1.EnvVar{Name: "HATCHYARD_COOKIE_ZONE", Value: o.CookieZone})
	}
	if ipMode {
		// No domain, so no host names: the setup proxy gets a listener of
		// its own, reached through its own port on the server, and the
		// links the gateway hands out use that port's address.
		container.Env = slices.DeleteFunc(container.Env, func(e corev1.EnvVar) bool { return e.Name == "HATCHYARD_DOMAIN" })
		bind := config.BindIP(config.ModeIP, o.IP, o.Listen)
		container.Env = append(container.Env,
			corev1.EnvVar{Name: "HATCHYARD_IP", Value: o.IP},
			corev1.EnvVar{Name: "HATCHYARD_SETUP_LISTEN", Value: fmt.Sprintf(":%d", gatewaySetupPort)},
			corev1.EnvVar{Name: "HATCHYARD_SETUP_URL", Value: ports.DoorURL(bind, ports.SetupPort)},
			// The server's address: the setup listener takes PROXY lines
			// only from the forwarder, which connects from the server.
			corev1.EnvVar{Name: "HATCHYARD_NODE_IP", ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "status.hostIP"},
			}},
		)
		container.Ports = append(container.Ports, corev1.ContainerPort{Name: "setup", ContainerPort: gatewaySetupPort, Protocol: corev1.ProtocolTCP})
	}
	podLabels := gatewayLabelSet()
	// The gateway reads the policy only when it starts, so the policy's
	// digest is in the pod template: a changed policy (such as a new
	// audit.retain_days) restarts the gateway, and the same one does not.
	policySum := sha256.Sum256(o.Policy)
	podAnnotations := map[string]string{gatewayPolicyAnnotation: hex.EncodeToString(policySum[:])}
	dep := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: objMeta(gatewayName, gatewayNamespace),
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(1)),
			// SQLite on a ReadWriteOnce volume: never two pods at once.
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": gatewayName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels, Annotations: podAnnotations},
				Spec: corev1.PodSpec{
					ServiceAccountName: gatewayName,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr(true),
						RunAsUser:      ptr(int64(gatewayUser)),
						RunAsGroup:     ptr(int64(gatewayUser)),
						FSGroup:        ptr(int64(gatewayUser)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{container},
					Volumes: []corev1.Volume{
						{Name: "data", VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: gatewayDataPVC},
						}},
						{Name: "master-key", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
							SecretName:  gatewayMasterSecret,
							Items:       []corev1.KeyToPath{{Key: gatewayMasterKey, Path: gatewayMasterKey}},
							DefaultMode: ptr(int32(0o400)),
						}}},
						// The policy, and the private network's read token
						// hash at TunnelReadHashPath when the private network
						// is set up (tunnel.go). Without that Secret the file
						// is missing, and the gateway refuses the tunnel's read.
						{Name: "policy", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
							{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: gatewayPolicyCM}}},
							{Secret: &corev1.SecretProjection{
								LocalObjectReference: corev1.LocalObjectReference{Name: TunnelReadHashSecret},
								Items:                []corev1.KeyToPath{{Key: tunnelReadHashItem, Path: tunnelReadHashRel}},
								Optional:             ptr(true),
							}},
						}}}},
						{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
				},
			},
		},
	}

	svc := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: objMeta(gatewayService, gatewayNamespace),
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app.kubernetes.io/name": gatewayName},
			Ports: []corev1.ServicePort{{
				Name: "http", Port: 80, TargetPort: intstr.FromInt32(gatewayPort), Protocol: corev1.ProtocolTCP,
			}},
		},
	}
	if ipMode {
		svc.Spec.Ports = append(svc.Spec.Ports, corev1.ServicePort{
			Name: "setup", Port: gatewaySetupPort, TargetPort: intstr.FromInt32(gatewaySetupPort), Protocol: corev1.ProtocolTCP,
		})
		// Pods may reach the gateway's API port, and nothing else: the
		// setup port is for the forwarder alone. It runs on the server's
		// own network, and k3s's policy controller always lets the server
		// reach its pods, so it needs no rule here.
		policy := &networkingv1.NetworkPolicy{
			TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
			ObjectMeta: objMeta(gatewaySetupPolicy, gatewayNamespace),
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": gatewayName}},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress: []networkingv1.NetworkPolicyIngressRule{{
					Ports: []networkingv1.NetworkPolicyPort{{
						Protocol: ptr(corev1.ProtocolTCP), Port: ptr(intstr.FromInt32(gatewayPort)),
					}},
				}},
			},
		}
		// IP mode has no building blocks yet, so no build queue: no build
		// namespace and no rights there.
		objs := []any{ns, sa}
		objs = append(objs, restartPolicyObjects()...) // before the grant it limits
		objs = append(objs, role, binding, pvc, cm, dep, svc, policy)
		return append(objs, portsObjects(o.Image, config.BindIP(config.ModeIP, o.IP, o.Listen))...), nil
	}

	ingMeta := objMeta(gatewayService, gatewayNamespace)
	ingMeta.Annotations = ingress.TLSAnnotations(o.Wildcard, host, setupHost)
	rule := func(h string) networkingv1.IngressRule {
		return networkingv1.IngressRule{
			Host: h,
			IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
				Paths: []networkingv1.HTTPIngressPath{{
					Path:     "/",
					PathType: ptr(networkingv1.PathTypePrefix),
					Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
						Name: gatewayService,
						Port: networkingv1.ServiceBackendPort{Number: 80},
					}},
				}},
			}},
		}
	}
	ing := &networkingv1.Ingress{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "Ingress"},
		ObjectMeta: ingMeta,
		Spec: networkingv1.IngressSpec{
			IngressClassName: ptr(class),
			TLS:              []networkingv1.IngressTLS{{Hosts: []string{host}}, {Hosts: []string{setupHost}}},
			Rules:            []networkingv1.IngressRule{rule(host), rule(setupHost)},
		},
	}

	// Sleeping apps: where the gateway reads Traefik's request counts, and
	// the class of its waker Ingress.
	dep.Spec.Template.Spec.Containers[0].Env = append(dep.Spec.Template.Spec.Containers[0].Env,
		corev1.EnvVar{Name: "HATCHYARD_TRAEFIK_METRICS", Value: traefikMetricsURL},
		corev1.EnvVar{Name: "HATCHYARD_INGRESS_CLASS", Value: class},
	)
	if o.Wildcard != "" {
		dep.Spec.Template.Spec.Containers[0].Env = append(dep.Spec.Template.Spec.Containers[0].Env,
			corev1.EnvVar{Name: "HATCHYARD_WILDCARD_ZONE", Value: o.Wildcard})
	}
	sleepObjs := sleepObjects()
	// The policy goes in before the grants it limits.
	objs := []any{ns, BuildNamespaceObject(), sa}
	objs = append(objs, restartPolicyObjects()...)
	objs = append(objs, sleepObjs[:2]...)
	objs = append(objs, role, binding)
	objs = append(objs, sleepObjs[2:]...)
	objs = append(objs, gatewayBuildObjects()...)
	return append(objs, pvc, cm, dep, svc, ing), nil
}

// sleepObjects are what lets the gateway put idle apps to sleep (and stop,
// start and restart an app a person asks for), and holds it to that: a
// ValidatingAdmissionPolicy and its binding (first), then a Role and its
// binding in the gateway's namespace for the waker Ingress. The policy,
// for requests of the gateway's service account only:
//
//   - a workload's replicas may change only in a namespace named app-...,
//     made by Hatchyard and labelled with an app's id: never the shared
//     databases (hatchyard-data), a building block or the cluster's own;
//   - an Argo Rollout may be written only there too, and only to restart
//     it: the whole object stays as it was apart from spec.restartAt (and
//     what the API server itself keeps: generation, managedFields,
//     resourceVersion, status). Its replicas change only through its
//     scale subresource, whose object holds nothing else;
//   - an Ingress may be written only as the waker, hatchyard/hatchyard-waker,
//     or the door, hatchyard/hatchyard-door, or their tunnel Ingresses
//     (hatchyard-waker-tunnel, hatchyard-door-tunnel), whose every route
//     goes to the gateway's own Service.
func sleepObjects() []any {
	sa := "system:serviceaccount:" + gatewayNamespace + ":" + gatewayName
	fail := admissionv1.Fail
	ruleAt := func(group, version string, ops []admissionv1.OperationType, resources ...string) admissionv1.NamedRuleWithOperations {
		return admissionv1.NamedRuleWithOperations{RuleWithOperations: admissionv1.RuleWithOperations{
			Operations: ops,
			Rule:       admissionv1.Rule{APIGroups: []string{group}, APIVersions: []string{version}, Resources: resources},
		}}
	}
	rule := func(group string, ops []admissionv1.OperationType, resources ...string) admissionv1.NamedRuleWithOperations {
		return ruleAt(group, "v1", ops, resources...)
	}
	policy := &admissionv1.ValidatingAdmissionPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "admissionregistration.k8s.io/v1", Kind: "ValidatingAdmissionPolicy"},
		ObjectMeta: objMeta(gatewaySleepPolicy, ""),
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionv1.MatchResources{ResourceRules: []admissionv1.NamedRuleWithOperations{
				rule("apps", []admissionv1.OperationType{admissionv1.Update}, "deployments/scale", "statefulsets/scale"),
				rule("networking.k8s.io", []admissionv1.OperationType{admissionv1.Create, admissionv1.Update}, "ingresses"),
				ruleAt("argoproj.io", "v1alpha1", []admissionv1.OperationType{admissionv1.Update}, "rollouts", "rollouts/scale"),
			}},
			MatchConditions: []admissionv1.MatchCondition{{
				Name:       "is-the-gateway",
				Expression: "request.userInfo.username == '" + sa + "'",
			}},
			Validations: []admissionv1.Validation{
				{
					Expression: "request.resource.resource == 'ingresses' || (namespaceObject.metadata.name.startsWith('app-') && " +
						"has(namespaceObject.metadata.labels) && 'hatchyard.dev/app-id' in namespaceObject.metadata.labels && " +
						"'app.kubernetes.io/managed-by' in namespaceObject.metadata.labels && " +
						"namespaceObject.metadata.labels['app.kubernetes.io/managed-by'] == 'hatchyard')",
					Message: "The gateway may stop and start workloads only in an app's own namespace.",
				},
				{
					Expression: "request.resource.resource != 'ingresses' || (object.metadata.namespace == '" + gatewayNamespace + "' && " +
						"object.metadata.name in " + celStrings(gatewayIngresses()) + " && !has(object.spec.defaultBackend) && has(object.spec.rules) && " +
						"object.spec.rules.all(r, has(r.http) && r.http.paths.all(p, has(p.backend.service) && " +
						"p.backend.service.name == '" + gatewayService + "')))",
					Message: "The gateway may write only its waker and door Ingresses, and only with routes to itself.",
				},
				{
					// The tunnel ones only on the tunnel entry point, behind
					// a tunnel allow list and nothing else; the public ones
					// only on the public entry point.
					Expression: "request.resource.resource != 'ingresses' || (" +
						"has(object.metadata.annotations) && '" + annEntrypoints + "' in object.metadata.annotations && " +
						"(object.metadata.name in " + celStrings([]string{gatewayWakerTunnel, gatewayDoorTunnel}) + " ? " +
						"(object.metadata.annotations['" + annEntrypoints + "'] == '" + TunnelEntryPoint + "' && " +
						"'" + annMiddlewares + "' in object.metadata.annotations && " +
						"object.metadata.annotations['" + annMiddlewares + "'].matches('^" + gatewayNamespace + "-tunnel-only-[a-z0-9-]+@kubernetescrd$')) : " +
						"object.metadata.annotations['" + annEntrypoints + "'] == '" + ingress.PublicEntryPoint + "'))",
					Message: "The gateway's tunnel Ingresses must be on the tunnel entry point behind a tunnel allow list, and its other Ingresses on the public entry point.",
				},
				{
					Expression: "request.resource.resource != 'rollouts' || " + celIsSubresource + " || (" +
						celSameObject + " && " + celSameExcept("object.spec", "oldObject.spec", "restartAt") + ")",
					Message: "The gateway may only restart a Rollout, never change what it runs.",
				},
			},
		},
	}
	policyBinding := &admissionv1.ValidatingAdmissionPolicyBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: "admissionregistration.k8s.io/v1", Kind: "ValidatingAdmissionPolicyBinding"},
		ObjectMeta: objMeta(gatewaySleepPolicy, ""),
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        gatewaySleepPolicy,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	wakerRole := &rbacv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
		ObjectMeta: objMeta(gatewayWaker, gatewayNamespace),
		Rules: []rbacv1.PolicyRule{
			// create cannot name its object; the policy does.
			{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"ingresses"}, Verbs: []string{"create"}},
			{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"ingresses"}, ResourceNames: gatewayIngresses(), Verbs: []string{"get", "patch", "delete"}},
		},
	}
	wakerBinding := &rbacv1.RoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
		ObjectMeta: objMeta(gatewayWaker, gatewayNamespace),
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: gatewayWaker},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: gatewayName, Namespace: gatewayNamespace}},
	}
	return []any{policy, policyBinding, wakerRole, wakerBinding}
}

// Traefik's Ingress annotations the policy checks.
const (
	annEntrypoints = ingress.EntrypointsAnnotation
	annMiddlewares = "traefik.ingress.kubernetes.io/router.middlewares"
)

// gatewayIngresses are the Ingresses the gateway may write, all in its own
// namespace.
func gatewayIngresses() []string {
	return []string{gatewayWaker, gatewayDoor, gatewayWakerTunnel, gatewayDoorTunnel}
}

// celStrings is a CEL list of names, each a plain name (no quote).
func celStrings(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = "'" + n + "'"
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// celIsSubresource says a request is for a subresource (scale).
const celIsSubresource = "(has(request.subResource) && request.subResource != '')"

// celSameObject says a write leaves the object as it was outside its spec
// (and status, which a write of the object itself cannot change): its
// kind, and its metadata apart from what the API server keeps.
var celSameObject = celSameExcept("object", "oldObject", "metadata", "spec", "status") + " && " +
	celSameExcept("object.metadata", "oldObject.metadata", "generation", "managedFields", "resourceVersion")

// celSameExcept is a CEL expression that says the maps (or objects) a and
// b hold the same keys with the same values, apart from the keys in skip:
// a whole comparison, so a field added later is held too.
func celSameExcept(a, b string, skip ...string) string {
	in := "false"
	if len(skip) > 0 {
		q := make([]string, len(skip))
		for i, k := range skip {
			q[i] = "'" + k + "'"
		}
		in = "k in [" + strings.Join(q, ", ") + "]"
	}
	return "(" + a + ".all(k, " + in + " || (k in " + b + " && " + a + "[k] == " + b + "[k])) && " +
		b + ".all(k, " + in + " || k in " + a + "))"
}

// celOrEmpty is p.f, or an empty map when p has no f.
func celOrEmpty(p, f string) string {
	return "(has(" + p + "." + f + ") ? " + p + "." + f + " : {})"
}

// restartPolicyObjects hold the gateway's cluster-wide right to patch a
// Deployment to a restart: a ValidatingAdmissionPolicy, for requests of
// the gateway's service account only, that lets a write of a Deployment
// change its pod template's restart annotation (hatchyard.dev/restartedAt)
// and nothing else. The kube.deployment_restart tool and a person's
// restart of an app both write only that annotation; the gateway never
// writes a Deployment otherwise (a sleep or a stop scales it through its
// scale subresource, held by hatchyard-gateway-sleep). Nothing else is
// limited: the agent and ArgoCD deploy under identities of their own.
// It is installed in IP mode too, where the grant is the same.
func restartPolicyObjects() []any {
	sa := "system:serviceaccount:" + gatewayNamespace + ":" + gatewayName
	fail := admissionv1.Fail
	tmeta, otmeta := celOrEmpty("object.spec.template", "metadata"), celOrEmpty("oldObject.spec.template", "metadata")
	policy := &admissionv1.ValidatingAdmissionPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "admissionregistration.k8s.io/v1", Kind: "ValidatingAdmissionPolicy"},
		ObjectMeta: objMeta(gatewayRestartPolicy, ""),
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionv1.MatchResources{ResourceRules: []admissionv1.NamedRuleWithOperations{{
				RuleWithOperations: admissionv1.RuleWithOperations{
					Operations: []admissionv1.OperationType{admissionv1.Update},
					Rule:       admissionv1.Rule{APIGroups: []string{"apps"}, APIVersions: []string{"v1"}, Resources: []string{"deployments"}},
				},
			}}},
			MatchConditions: []admissionv1.MatchCondition{{
				Name:       "is-the-gateway",
				Expression: "request.userInfo.username == '" + sa + "'",
			}},
			Validations: []admissionv1.Validation{{
				Expression: celIsSubresource + " || (" + celSameObject + " && " +
					celSameExcept("object.spec", "oldObject.spec", "template") + " && " +
					celSameExcept("object.spec.template", "oldObject.spec.template", "metadata") + " && " +
					celSameExcept(tmeta, otmeta, "annotations") + " && " +
					celSameExcept(celOrEmpty(tmeta, "annotations"), celOrEmpty(otmeta, "annotations"), gatewayRestartAnnotation) + ")",
				Message: "The gateway may only restart a Deployment, never change what it runs.",
			}},
		},
	}
	binding := &admissionv1.ValidatingAdmissionPolicyBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: "admissionregistration.k8s.io/v1", Kind: "ValidatingAdmissionPolicyBinding"},
		ObjectMeta: objMeta(gatewayRestartPolicy, ""),
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        gatewayRestartPolicy,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	return []any{policy, binding}
}

// marshalDocs writes objs as one multi-document YAML stream.
func marshalDocs(objs []any) ([]byte, error) {
	var buf bytes.Buffer
	for _, obj := range objs {
		b, err := sigsyaml.Marshal(obj)
		if err != nil {
			return nil, fmt.Errorf("could not build the gateway's manifests: %v", err)
		}
		buf.WriteString("---\n")
		buf.Write(b)
	}
	return buf.Bytes(), nil
}

// GatewayManifests returns the gateway's objects as multi-document YAML:
// the namespace hatchyard (pod security "restricted"), the build namespace
// (baseline) with the gateway's build Role there, its service account and
// cluster role, the data volume, the policy, the Deployment, the
// Service, and the Ingress for yard.<domain> and hatchyard-setup.<domain>.
func GatewayManifests(o GatewayOpts) ([]byte, error) {
	objs, err := gatewayObjects(o)
	if err != nil {
		return nil, err
	}
	return marshalDocs(objs)
}

// EnsureGateway installs or updates the gateway. The master encryption key
// is made once and never touched again. The first operator key is made
// once too: only its SHA-256 is stored, and the key itself is returned
// with created=true so it can be shown to the person exactly once. On
// later runs it returns "" and false.
//
// The gateway only turns the bootstrap hash into an operator key while its
// database has no operator key. So a printed key only works when the
// gateway database is new: if the bootstrap Secret was lost on an existing
// install, the key printed after it is recreated is not accepted, and the
// person adds another operator key with a key they still have.
func EnsureGateway(ctx context.Context, k *Kube, o GatewayOpts) (operatorKey string, created bool, err error) {
	objs, err := gatewayObjects(o)
	if err != nil {
		return "", false, err
	}
	nsDoc, err := marshalDocs(objs[:gatewayNamespaces(o)])
	if err != nil {
		return "", false, err
	}
	rest, err := marshalDocs(objs[gatewayNamespaces(o):])
	if err != nil {
		return "", false, err
	}
	if err := k.applySystem(ctx, nsDoc); err != nil {
		return "", false, err
	}
	if err := ensureMasterKey(ctx, k); err != nil {
		return "", false, err
	}
	operatorKey, created, err = ensureBootstrap(ctx, k)
	if err != nil {
		return "", false, err
	}
	if err := k.applySystem(ctx, rest); err != nil {
		// The key's hash is stored, so a rerun will not show the key
		// again. Hand it back anyway so the caller can still show it.
		return operatorKey, created, err
	}
	if o.IP != "" {
		if err := k.ensurePortTable(ctx, fixedDoors()); err != nil {
			return operatorKey, created, err
		}
	}
	return operatorKey, created, nil
}

// ensureMasterKey creates the master key Secret when it is absent. An
// existing one is never written, not even by an apply, so its data cannot
// be replaced.
func ensureMasterKey(ctx context.Context, k *Kube) error {
	secrets := k.typed.CoreV1().Secrets(gatewayNamespace)
	got, err := secrets.Get(ctx, gatewayMasterSecret, metav1.GetOptions{})
	if err == nil {
		if !validMasterKey(got.Data[gatewayMasterKey]) {
			return fmt.Errorf("The secret %s in namespace %s does not hold a %d-byte key (or %d hex characters) under %q. Hatchyard does not change it, because the gateway's stored tokens are encrypted with it.", gatewayMasterSecret, gatewayNamespace, gatewayMasterBytes, 2*gatewayMasterBytes, gatewayMasterKey)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("could not look up the gateway's master key secret: %w", err)
	}
	key := make([]byte, gatewayMasterBytes)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("could not make the gateway's master key: %v", err)
	}
	_, err = secrets.Create(ctx, &corev1.Secret{
		ObjectMeta: objMeta(gatewayMasterSecret, gatewayNamespace),
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{gatewayMasterKey: key},
	}, metav1.CreateOptions{FieldManager: fieldManager})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("could not save the gateway's master key: %w", err)
	}
	return nil
}

// validMasterKey accepts what gateway.LoadMasterKey accepts: 32 raw bytes,
// or 64 hex characters with surrounding white space.
func validMasterKey(b []byte) bool {
	if len(b) == gatewayMasterBytes {
		return true
	}
	t := strings.TrimSpace(string(b))
	if len(t) != 2*gatewayMasterBytes {
		return false
	}
	_, err := hex.DecodeString(t)
	return err == nil
}

var sha256HexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// newOperatorKey makes an operator key in the gateway's format ("hy_" and
// 32 random bytes in unpadded base64url) and its hex SHA-256, the same
// hash the gateway computes of a presented key (gateway.HashKey).
func newOperatorKey() (key, hash string, err error) {
	raw := make([]byte, gatewayKeyBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("could not make the operator key: %v", err)
	}
	key = gatewayKeyPrefix + base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(key))
	return key, hex.EncodeToString(sum[:]), nil
}

// ensureBootstrap creates the bootstrap Secret with the hash of a new
// operator key when it is absent, and returns the key. The key itself is
// never stored or logged.
func ensureBootstrap(ctx context.Context, k *Kube) (string, bool, error) {
	secrets := k.typed.CoreV1().Secrets(gatewayNamespace)
	got, err := secrets.Get(ctx, gatewayBootSecret, metav1.GetOptions{})
	if err == nil {
		if !sha256HexPattern.Match(got.Data[gatewayBootKey]) {
			return "", false, fmt.Errorf("The secret %s in namespace %s has no valid %s, so the gateway cannot start. Hatchyard did not change it. The operator key can only be recreated on a fresh install. On an existing install, create another operator key with a key you still have: hatchyard keys create --name operator2 --grant operator", gatewayBootSecret, gatewayNamespace, gatewayBootKey)
		}
		return "", false, nil
	}
	if !apierrors.IsNotFound(err) {
		return "", false, fmt.Errorf("could not look up the gateway's bootstrap secret: %w", err)
	}
	key, hash, err := newOperatorKey()
	if err != nil {
		return "", false, err
	}
	_, err = secrets.Create(ctx, &corev1.Secret{
		ObjectMeta: objMeta(gatewayBootSecret, gatewayNamespace),
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{gatewayBootKey: []byte(hash)},
	}, metav1.CreateOptions{FieldManager: fieldManager})
	if apierrors.IsAlreadyExists(err) {
		// Another run made it first; its key is the one that counts.
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("could not save the operator key's hash: %w", err)
	}
	return key, true, nil
}

// WaitHealthy polls GET url+"/healthz" until it answers 200 with the body
// "ok", or timeout passes.
func WaitHealthy(ctx context.Context, url string, timeout time.Duration) error {
	return waitHealthy(ctx, &http.Client{Timeout: healthRequestTimeout}, url, timeout, healthPoll)
}

func waitHealthy(ctx context.Context, client *http.Client, url string, timeout, interval time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	target := strings.TrimRight(url, "/") + "/healthz"
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if healthy(ctx, client, target) {
			return nil
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("The gateway at %s did not answer within %s.", url, timeout)
			}
			return fmt.Errorf("Stopped waiting for the gateway at %s.", url)
		case <-t.C:
		}
	}
}

// healthy reports whether one GET of target answers 200 "ok".
func healthy(ctx context.Context, client *http.Client, target string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return false
	}
	return resp.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == "ok"
}

// GatewaySentryDSN is the HATCHYARD_SENTRY_DSN the running gateway has, or ""
// when it has none or there is no gateway.
func (k *Kube) GatewaySentryDSN(ctx context.Context) (string, error) {
	dep, err := k.typed.AppsV1().Deployments(gatewayNamespace).Get(ctx, gatewayName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("could not read the gateway's settings: %w", err)
	}
	for _, c := range dep.Spec.Template.Spec.Containers {
		for _, e := range c.Env {
			if e.Name == "HATCHYARD_SENTRY_DSN" {
				return e.Value, nil
			}
		}
	}
	return "", nil
}

// GatewayExists reports whether the cluster already has a Hatchyard
// gateway: its Deployment, or its master key Secret (kept from an earlier
// install, whose database may still hold an operator key). The installer
// uses it to tell a new gateway from one installed earlier, perhaps from
// another machine.
func (k *Kube) GatewayExists(ctx context.Context) (bool, error) {
	_, err := k.typed.AppsV1().Deployments(gatewayNamespace).Get(ctx, gatewayName, metav1.GetOptions{})
	if err == nil {
		return true, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("could not check whether the cluster already runs a Hatchyard gateway: %w", err)
	}
	_, err = k.typed.CoreV1().Secrets(gatewayNamespace).Get(ctx, gatewayMasterSecret, metav1.GetOptions{})
	if err == nil {
		return true, nil
	}
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return false, fmt.Errorf("could not check whether the cluster already runs a Hatchyard gateway: %w", err)
}

// BootstrapHash returns the hex SHA-256 of the first operator key, as
// stored in the bootstrap Secret, or "" when there is no such Secret.
func (k *Kube) BootstrapHash(ctx context.Context) (string, error) {
	got, err := k.typed.CoreV1().Secrets(gatewayNamespace).Get(ctx, gatewayBootSecret, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("could not read the gateway's bootstrap secret: %w", err)
	}
	return strings.TrimSpace(string(got.Data[gatewayBootKey])), nil
}
