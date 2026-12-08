package cluster

// IP mode's port forwarder in the cluster (internal/ports): its namespace,
// its pod on the host network, the port table it reads and the one right
// the gateway has over that table.

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/hatch-work/hatchyard/internal/ports"
)

const (
	// portsName names the forwarder's Deployment and service account.
	portsName = "hatchyard-ports"
	// portsGatewayRole is the Role that lets the gateway update the table.
	portsGatewayRole = "hatchyard-gateway-ports"
	// portsTableDir is where the table is mounted in the forwarder's pod.
	portsTableDir = "/etc/hatchyard-ports"
	// portsBinary is hatchyard in the gateway image (deploy/gateway/Dockerfile).
	portsBinary = "/usr/local/bin/hatchyard"
)

func portsMeta(name, ns string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{
		"app.kubernetes.io/name":       portsName,
		"app.kubernetes.io/managed-by": "hatchyard",
	}}
}

// fixedDoors are the port table's lines for the gateway and its setup
// proxy. The setup door sends the client's address first (PROXY line), so a
// setup session can be tied to the browser that opened it.
func fixedDoors() []ports.Entry {
	return []ports.Entry{
		{Port: ports.GatewayPort, Target: ports.ServiceTarget(gatewayService, gatewayNamespace, 80), Owner: ports.OwnerGateway},
		{Port: ports.SetupPort, Target: ports.ServiceTarget(gatewayService, gatewayNamespace, gatewaySetupPort), Owner: ports.OwnerSetup, Proxy: true},
	}
}

// portsObjects are the forwarder's objects, its Namespace first. bind is the
// one address its ports open on.
//
// The pod needs the host network to open ports on the server itself, and
// the host network needs the namespace's pod security level at privileged.
// So the pod carries every other limit itself: not root, no capabilities
// (ports above 1024 need none), a read-only file system, no privilege
// escalation, the runtime's seccomp profile and no service account token.
// It has no right in the cluster at all; it only reads its mounted table.
func portsObjects(image, bind string) []any {
	nsMeta := portsMeta(ports.Namespace, "")
	nsMeta.Labels[podSecurityEnforce] = "privileged"
	ns := &corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: nsMeta,
	}
	sa := &corev1.ServiceAccount{
		TypeMeta:                     metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
		ObjectMeta:                   portsMeta(portsName, ports.Namespace),
		AutomountServiceAccountToken: ptr(false),
	}
	// The gateway may read and update the port table, and nothing else
	// here: one ConfigMap, by name.
	role := &rbacv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "Role"},
		ObjectMeta: portsMeta(portsGatewayRole, ports.Namespace),
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{""}, Resources: []string{"configmaps"},
			ResourceNames: []string{ports.TableConfigMap}, Verbs: []string{"get", "update"},
		}},
	}
	binding := &rbacv1.RoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: "rbac.authorization.k8s.io/v1", Kind: "RoleBinding"},
		ObjectMeta: portsMeta(portsGatewayRole, ports.Namespace),
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: portsGatewayRole},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: gatewayName, Namespace: gatewayNamespace}},
	}
	container := corev1.Container{
		Name:            "ports",
		Image:           image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		// The binary itself, not the image's entrypoint script: that one
		// looks after the gateway's master key, which this pod has none of.
		Command:      []string{portsBinary},
		Args:         []string{"ports", "serve", "--bind", bind, "--table", portsTableDir + "/" + ports.TableKey},
		VolumeMounts: []corev1.VolumeMount{{Name: "table", MountPath: portsTableDir, ReadOnly: true}},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsNonRoot:             ptr(true),
			RunAsUser:                ptr(int64(gatewayUser)),
			RunAsGroup:               ptr(int64(gatewayUser)),
			ReadOnlyRootFilesystem:   ptr(true),
			AllowPrivilegeEscalation: ptr(false),
			Privileged:               ptr(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
	dep := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: portsMeta(portsName, ports.Namespace),
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr(int32(1)),
			// Two pods on the host network would want the same ports.
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": portsName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: portsMeta("", "").Labels},
				Spec: corev1.PodSpec{
					HostNetwork: true,
					// Cluster DNS on the host network, to find the Services.
					DNSPolicy:                    corev1.DNSClusterFirstWithHostNet,
					ServiceAccountName:           portsName,
					AutomountServiceAccountToken: ptr(false),
					EnableServiceLinks:           ptr(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot:   ptr(true),
						RunAsUser:      ptr(int64(gatewayUser)),
						RunAsGroup:     ptr(int64(gatewayUser)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{container},
					Volumes: []corev1.Volume{{Name: "table", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: ports.TableConfigMap},
						Items:                []corev1.KeyToPath{{Key: ports.TableKey, Path: ports.TableKey}},
					}}}},
				},
			},
		},
	}
	return []any{ns, sa, role, binding, dep}
}

// ensurePortTable writes fixed into the port table, keeping every other
// line (apps' ports, later). It updates with the table's resourceVersion,
// so a line the gateway wrote meanwhile is never lost: on a conflict it
// reads again and retries.
func (k *Kube) ensurePortTable(ctx context.Context, fixed []ports.Entry) error {
	cms := k.typed.CoreV1().ConfigMaps(ports.Namespace)
	for try := 0; try < 5; try++ {
		got, err := cms.Get(ctx, ports.TableConfigMap, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			cm := &corev1.ConfigMap{
				ObjectMeta: portsMeta(ports.TableConfigMap, ports.Namespace),
				Data:       map[string]string{ports.TableKey: ports.Render(fixed)},
			}
			_, err = cms.Create(ctx, cm, metav1.CreateOptions{FieldManager: fieldManager})
			if apierrors.IsAlreadyExists(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("could not write the port table: %w", err)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("could not read the port table: %w", err)
		}
		current, perr := ports.Parse(got.Data[ports.TableKey])
		if perr != nil {
			// A table nobody can read keeps no line worth keeping.
			current = nil
		}
		want := ports.Render(ports.Merge(current, fixed))
		if got.Data[ports.TableKey] == want {
			return nil
		}
		if got.Data == nil {
			got.Data = map[string]string{}
		}
		got.Data[ports.TableKey] = want
		_, err = cms.Update(ctx, got, metav1.UpdateOptions{FieldManager: fieldManager})
		if apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("could not update the port table: %w", err)
		}
		return nil
	}
	return fmt.Errorf("could not update the port table: it kept changing while Hatchyard wrote it. Run the same command again")
}
