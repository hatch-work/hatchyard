package backup

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// ResticImage is the restic image every backup pod runs, pinned by digest
// (Ruling B3). Changing it is a reviewed change to this line.
const ResticImage = "docker.io/restic/restic:0.20.0@sha256:93999df80d4ac6cb148e82d2ef1fe6a81996f17ff535e772723538211b31555a"

// Names on the box.
const (
	// Namespace holds the backup Secret and runs the pods that do not
	// read a volume (dumps, prune, checks).
	Namespace = "hatchyard-backups"
	// SecretName is the Secret with the target and repository key.
	SecretName = "hatchyard-backup"
	// RunSecretName is the copy of it a files pod in an item's namespace
	// reads; it lives only as long as the run.
	RunSecretName = "hatchyard-backup-run"
	// PolicyName is the NetworkPolicy that holds backup pods to DNS and
	// the target.
	PolicyName = "hatchyard-backup"
	// RoleLabel marks backup pods, for the policy and for clean-up.
	RoleLabel = "hatchyard.dev/role"
	RoleValue = "backup"

	resticUser = 65532
	resticBin  = "/usr/bin/restic"
	cacheDir   = "/cache"
	dataDir    = "/data"
	restoreDir = "/restore"
	scratchDir = "/scratch"
)

// mount is a volume a restic pod mounts at /data/<claim> (read-only) or
// /restore/<claim> (to restore into).
type mount struct {
	claim    string
	readOnly bool
}

// podSpec is one restic run.
type podSpec struct {
	ns     string
	args   []string
	secret string
	// user is the uid; 0 runs as root (only for an app that runs as root).
	user   int64
	stdin  bool
	mounts []mount
	// scratch is the size of an empty /scratch folder for a test restore,
	// or "" for none.
	scratch  string
	deadline time.Duration
}

func randomSuffix() string {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// pod is the restic pod for s: pinned image, read-only root, every
// capability dropped, no service account token, non-root unless s.user is
// 0, and the target's settings from s.secret.
func (s podSpec) pod() *corev1.Pod {
	env := []corev1.EnvVar{
		{Name: "RESTIC_CACHE_DIR", Value: cacheDir},
		{Name: "HOME", Value: "/tmp"},
	}
	for _, k := range secretKeys {
		env = append(env, corev1.EnvVar{Name: k, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: s.secret}, Key: k}}})
	}
	vols := []corev1.Volume{
		{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptrQ("2Gi")}}},
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptrQ("256Mi")}}},
	}
	mounts := []corev1.VolumeMount{{Name: "cache", MountPath: cacheDir}, {Name: "tmp", MountPath: "/tmp"}}
	for i, m := range s.mounts {
		name := "v" + string(rune('a'+i))
		vols = append(vols, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: m.claim, ReadOnly: m.readOnly}}})
		at := dataDir + "/" + m.claim
		if !m.readOnly {
			at = restoreDir + "/" + m.claim
		}
		mounts = append(mounts, corev1.VolumeMount{Name: name, MountPath: at, ReadOnly: m.readOnly})
	}
	if s.scratch != "" {
		vols = append(vols, corev1.Volume{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptrQ(s.scratch)}}})
		mounts = append(mounts, corev1.VolumeMount{Name: "scratch", MountPath: scratchDir})
	}
	sc := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr(false),
		ReadOnlyRootFilesystem:   ptr(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if s.user != 0 {
		sc.RunAsNonRoot = ptr(true)
		sc.RunAsUser = ptr(s.user)
		sc.RunAsGroup = ptr(s.user)
	} else {
		sc.RunAsUser = ptr(int64(0))
		// Root needs to read and restore files of any owner, and nothing
		// more; all three are in pod security baseline's allowed list.
		sc.Capabilities.Add = []corev1.Capability{"DAC_OVERRIDE", "CHOWN", "FOWNER"}
	}
	deadline := int64(s.deadline / time.Second)
	if deadline <= 0 {
		deadline = int64((6 * time.Hour) / time.Second)
	}
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hatchyard-backup-" + randomSuffix(),
			Namespace: s.ns,
			Labels:    map[string]string{RoleLabel: RoleValue, "app.kubernetes.io/managed-by": "hatchyard"},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: ptr(false),
			EnableServiceLinks:           ptr(false),
			ActiveDeadlineSeconds:        &deadline,
			SecurityContext:              &corev1.PodSecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Containers: []corev1.Container{{
				Name:            "restic",
				Image:           ResticImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         []string{resticBin},
				Args:            s.args,
				Env:             env,
				Stdin:           s.stdin,
				StdinOnce:       s.stdin,
				SecurityContext: sc,
				VolumeMounts:    mounts,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")},
				},
			}},
			Volumes: vols,
		},
	}
}

// egressPolicy holds backup pods in ns to cluster DNS and the target's
// addresses on its port, and lets nothing in.
func egressPolicy(ns string, ips []net.IP, port int) *networkingv1.NetworkPolicy {
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	dns := intstr.FromInt32(53)
	target := intstr.FromInt32(int32(port))
	var blocks []networkingv1.NetworkPolicyPeer
	seen := map[string]bool{}
	for _, ip := range ips {
		cidr := ip.String() + "/32"
		if ip.To4() == nil {
			cidr = ip.String() + "/128"
		}
		if !seen[cidr] {
			seen[cidr] = true
			blocks = append(blocks, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
		}
	}
	sort.Slice(blocks, func(i, j int) bool { return blocks[i].IPBlock.CIDR < blocks[j].IPBlock.CIDR })
	return &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: PolicyName, Namespace: ns,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "hatchyard"}},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{RoleLabel: RoleValue}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "kube-system"}},
						PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: &dns}, {Protocol: &tcp, Port: &dns}},
				},
				{To: blocks, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &target}}},
			},
		},
	}
}

func ptr[T any](v T) *T { return &v }

func ptrQ(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}
