package backup

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"sort"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/hatch-work/hatchyard/internal/backup/iopod"
)

// ResticImage is the restic image every backup pod runs, pinned by digest
// (Ruling B3). Changing it is a reviewed change to this line. It is
// Alpine-based, so it also carries the busybox tar the I/O pods use.
const ResticImage = "docker.io/restic/restic:0.20.0@sha256:93999df80d4ac6cb148e82d2ef1fe6a81996f17ff535e772723538211b31555a"

// Names on the box.
const (
	// Namespace is the backup namespace: the only place the target's
	// credentials and the repository key exist on the box, and the only
	// place restic runs. It is fenced (FenceNamespace): Pod Security
	// restricted, no Roles or RoleBindings, every pod's network denied
	// but for the bucket during a run.
	Namespace = "hatchyard-backups"
	// SecretName is the Secret with the target, the repository key and
	// the stack id.
	SecretName = "hatchyard-backup"
	// SetupSecretName is the Secret setup tries a target and key with
	// before it replaces SecretName; it is deleted right after.
	SetupSecretName = "hatchyard-backup-setup"
	// PolicyName is, in Namespace, the NetworkPolicy that lets restic
	// reach the bucket's addresses for one run (deleted after it) and, in
	// an item's namespace, the one that holds I/O pods to no network.
	PolicyName = "hatchyard-backup"
	// FencePolicyName denies every pod in Namespace all traffic; the run
	// policy opens the bucket's addresses on top of it.
	FencePolicyName = "hatchyard-backup-fence"
	// RoleLabel marks backup pods, for the policies and for clean-up.
	RoleLabel = "hatchyard.dev/role"
	RoleValue = "backup"

	resticUser = 65532
	resticBin  = "/usr/bin/restic"
	cacheDir   = "/cache"
	dataDir    = "/data"
	// filesName is the name of a files item's tar in its snapshot.
	filesName = "files.tar"
	// podLife is how long a backup pod may live: the longest run.
	podLife = 6 * 60 * 60
)

// TrustedNamespaces hold the service accounts that may reach the backup
// namespace: Kubernetes' own, the gateway's, Argo CD's (which manages the
// cluster by design; spec section 5) and Argo Rollouts' (the rollouts
// platform bundle, on every stack). Any other service account that can
// read Secrets or start pods there stops backups.
//
// Rollouts is trusted, not narrowed, because its rights cannot be cut out
// of one namespace: Kubernetes RBAC has no deny rule, and the controller
// needs, in every app namespace, to create ReplicaSets and Jobs, update
// pods and read Secrets, so its chart gives it those cluster-wide (the
// chart's namespaced install would only watch its own namespace, which
// breaks every blue/green app). With those rights it can already read the
// gateway's master key in namespace hatchyard and every app's Secrets, so
// keeping it out of the backup namespace alone would protect nothing. The
// namespace holds only the bundle's controller: bundles install into a
// namespace named after them, apps and templates into app-<name>.
var TrustedNamespaces = []string{"kube-system", "kube-public", "kube-node-lease", "hatchyard", "argocd", "rollouts", Namespace}

// mount is a volume an I/O pod mounts at /data/<dir>.
type mount struct {
	claim string
	dir   string
}

func randomSuffix() string {
	b := make([]byte, 5)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b)
}

func hardened(user int64) *corev1.SecurityContext {
	sc := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr(false),
		ReadOnlyRootFilesystem:   ptr(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if user != 0 {
		sc.RunAsNonRoot = ptr(true)
		sc.RunAsUser = ptr(user)
		sc.RunAsGroup = ptr(user)
	} else {
		sc.RunAsUser = ptr(int64(0))
		// Root needs to read and restore files of any owner, and nothing
		// more; all three are in pod security baseline's allowed list.
		sc.Capabilities.Add = []corev1.Capability{"DAC_OVERRIDE", "CHOWN", "FOWNER"}
	}
	return sc
}

func basePod(ns, container string, sc *corev1.SecurityContext) *corev1.Pod {
	life := int64(podLife)
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hatchyard-backup-" + randomSuffix(),
			Namespace: ns,
			Labels:    map[string]string{RoleLabel: RoleValue, "app.kubernetes.io/managed-by": "hatchyard"},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: ptr(false),
			EnableServiceLinks:           ptr(false),
			ActiveDeadlineSeconds:        &life,
			SecurityContext:              &corev1.PodSecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Containers: []corev1.Container{{
				Name:            container,
				Image:           ResticImage,
				ImagePullPolicy: corev1.PullIfNotPresent,
				// It waits; the agent runs each command in it over exec,
				// so the streams go through the API server, not a log.
				Command:         []string{"sleep", "21600"},
				SecurityContext: sc,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("1Gi")},
				},
			}},
			Volumes: []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptrQ("256Mi")}}}},
		},
	}
}

// sessionPod is the restic pod of one run, in the backup namespace: the
// target's settings from secret, non-root, and the bucket's host pinned to
// the addresses its network policy allows (hosts), so restic needs no DNS.
func sessionPod(secret string, hosts []corev1.HostAlias) *corev1.Pod {
	p := basePod(Namespace, "restic", hardened(resticUser))
	ct := &p.Spec.Containers[0]
	ct.Env = []corev1.EnvVar{{Name: "RESTIC_CACHE_DIR", Value: cacheDir}, {Name: "HOME", Value: "/tmp"}}
	for _, k := range secretKeys {
		ct.Env = append(ct.Env, corev1.EnvVar{Name: k, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: k}}})
	}
	p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptrQ("2Gi")}}})
	ct.VolumeMounts = []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}, {Name: "cache", MountPath: cacheDir}}
	p.Spec.HostAliases = hosts
	return p
}

// ioPod reads (or, with write, restores) an item's volumes in the item's
// own namespace. It holds no credential and no key and has no network: it
// only runs tar, and the stream goes to and from the restic pod through
// the agent.
func ioPod(ns string, user int64, mounts []mount, write bool) *corev1.Pod {
	p := basePod(ns, "io", hardened(user))
	ct := &p.Spec.Containers[0]
	// Small, and the same size the app's quota keeps room for
	// (generate.quota), so the pod fits next to the app.
	ct.Resources = iopod.Resources()
	ct.VolumeMounts = []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}
	for i, m := range mounts {
		name := "v" + string(rune('a'+i))
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
			ClaimName: m.claim, ReadOnly: !write}}})
		ct.VolumeMounts = append(ct.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: dataDir + "/" + m.dir, ReadOnly: !write})
	}
	return p
}

// runPolicy lets the backup namespace's pods reach the bucket's addresses
// on its port, for one run, and nothing else: no DNS (the pod's
// hostAliases name the bucket) and nothing in. The fence policy denies the
// rest.
func runPolicy(ips []net.IP, port int) *networkingv1.NetworkPolicy {
	tcp := corev1.ProtocolTCP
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
		ObjectMeta: metav1.ObjectMeta{Name: PolicyName, Namespace: Namespace,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "hatchyard"}},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{RoleLabel: RoleValue}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Egress:      []networkingv1.NetworkPolicyEgressRule{{To: blocks, Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &target}}}},
		},
	}
}

// ioPolicy holds the backup pods in an item's namespace to no network at
// all. It has the name the run policy had there before backups stopped
// running restic in item namespaces, so it replaces that one.
func ioPolicy(ns string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: PolicyName, Namespace: ns,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "hatchyard"}},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{RoleLabel: RoleValue}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		},
	}
}

func ptr[T any](v T) *T { return &v }

func ptrQ(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}
