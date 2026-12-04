package build

import (
	"encoding/base64"
	"encoding/json"
	"net/netip"
	"path"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

const (
	// Namespace is where every build runs. It holds the registry's push
	// credential and nothing else of value: no app secrets.
	Namespace = "hatchyard-build"
	// PushSecret holds kaniko's config.json with the registry push user.
	PushSecret = "registry-push"
	// PushUser is the registry's push user (see bundles/registry).
	PushUser = "push"
	// NetworkPolicyName is the build namespace's one NetworkPolicy.
	NetworkPolicyName = "build-egress"

	// GitImage clones the commit. alpine/git v2.54.1.
	GitImage = "alpine/git:v2.54.1@sha256:27279f417b0d0f6267fe22468fb12ecc2dd84783e6b44a6642d1c31f61e174b7"
	// KanikoImage builds and pushes. kaniko executor v1.23.2, the release
	// the Jenkins bundle's build pod uses.
	KanikoImage = "gcr.io/kaniko-project/executor:v1.23.2@sha256:9e69fd4330ec887829c780f5126dd80edc663df6def362cd22e79bcdf00ac53f"

	labelRole  = "hatchyard.dev/role"
	labelBuild = "hatchyard.dev/build"
	roleBuild  = "image-build"

	// workspace is the shared volume the clone writes and kaniko reads.
	workspace = "/workspace"
	// srcDir is the checkout inside the workspace.
	srcDir = workspace + "/src"
	// tokenDir is where the clone container, and only it, mounts the git
	// token.
	tokenDir = "/git-token"
	// terminationLog is where kaniko writes the pushed digest
	// (--digest-file); the kubelet hands it back as the container's
	// termination message.
	terminationLog = "/dev/termination-log"
	// gitUser is the user name sent with a git token. Git hosts read the
	// token as the password and accept any user name with it.
	gitUser = "x-access-token"
	// cloneUID runs the clone container.
	cloneUID = 65532
)

// cloneScript fetches exactly one commit, at depth 1, and checks that the
// context and Dockerfile are inside the checkout. Every input comes from the
// environment, never from the script text. Symlinks are checked out as
// plain files, so no path in the repository can point out of it, and only
// https is allowed as a git transport.
const cloneScript = `set -eu
export HOME=/tmp
git config --global protocol.allow never
git config --global protocol.https.allow always
git config --global core.symlinks false
git config --global init.defaultBranch main
git config --global advice.detachedHead false
if [ -s ` + tokenDir + `/token ]; then
  basic=$(printf '%s:%s' "$GIT_USER" "$(cat ` + tokenDir + `/token)" | base64 | tr -d '\n')
  export GIT_CONFIG_COUNT=2
  export GIT_CONFIG_KEY_0=http.extraHeader GIT_CONFIG_VALUE_0="Authorization: Basic $basic"
  # The header goes to the repository's host only: no redirects.
  export GIT_CONFIG_KEY_1=http.followRedirects GIT_CONFIG_VALUE_1=false
fi
git init -q "$SRC"
cd "$SRC"
git remote add origin "$REPO_URL"
git fetch -q --depth 1 --no-tags origin "$REF"
git checkout -q FETCH_HEAD
got=$(git rev-parse HEAD)
if [ "$got" != "$REF" ]; then
  echo "the repository gave commit $got, not $REF" >&2
  exit 1
fi
rm -rf .git
ctx=$(realpath "$SRC/$CONTEXT_DIR")
df=$(realpath "$SRC/$DOCKERFILE")
case "$ctx/" in "$SRC"/*) ;; *) echo "the build context is outside the repository" >&2; exit 1 ;; esac
case "$df" in "$SRC"/*) ;; *) echo "the Dockerfile is outside the repository" >&2; exit 1 ;; esac
if [ ! -d "$ctx" ]; then echo "the build context $CONTEXT_DIR is not a directory in the commit" >&2; exit 1; fi
if [ ! -f "$df" ]; then echo "the Dockerfile $DOCKERFILE is not a file in the commit" >&2; exit 1; fi
echo "checked out $REF"
`

// NamespaceObject is the build namespace: pod security baseline enforced.
func NamespaceObject() *corev1.Namespace {
	return &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{
			Name: Namespace,
			Labels: map[string]string{
				"pod-security.kubernetes.io/enforce": "baseline",
				"app.kubernetes.io/managed-by":       "hatchyard",
			},
		},
	}
}

// NetworkPolicy is the build namespace's policy: nothing comes in; out goes
// DNS to the cluster's resolver, the in-cluster registry on 5000, and the
// public internet on 80 and 443 (base images, package mirrors, the git
// host). Every private, loopback, link-local and metadata range is
// excepted, so a build reaches no other pod, node, the Kubernetes API, the
// gateway or 169.254.169.254, whatever its git host's name resolves to.
//
// A NetworkPolicy cannot name hosts, so "the git host and public
// registries" is enforced as "the public internet": the clone container
// fetches only the validated URL, and kaniko pulls the Dockerfile's bases.
func NetworkPolicy() *networkingv1.NetworkPolicy {
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	port := func(p corev1.Protocol, n int) networkingv1.NetworkPolicyPort {
		v := intstr.FromInt32(int32(n))
		return networkingv1.NetworkPolicyPort{Protocol: &p, Port: &v}
	}
	nsSel := func(ns string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns}}
	}
	v4, v6 := exceptLists()
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: NetworkPolicyName, Namespace: Namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress:     []networkingv1.NetworkPolicyIngressRule{},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: nsSel("kube-system"),
						PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-dns"}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{port(udp, 53), port(tcp, 53)},
				},
				{
					To: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: nsSel(cluster.RegistryNamespace),
						PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "registry"}},
					}},
					Ports: []networkingv1.NetworkPolicyPort{port(tcp, cluster.RegistryPort)},
				},
				{
					To: []networkingv1.NetworkPolicyPeer{
						{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: v4}},
						{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: v6}},
					},
					Ports: []networkingv1.NetworkPolicyPort{port(tcp, 443), port(tcp, 80)},
				},
			},
		},
	}
}

// exceptLists splits the refused ranges by family, leaving out ranges
// another listed range already holds.
func exceptLists() (v4, v6 []string) {
	all := append(append([]netip.Prefix(nil), neverPrefixes...), privatePrefixes...)
	for i, p := range all {
		inside := false
		for j, q := range all {
			if i != j && q.Bits() < p.Bits() && q.Contains(p.Addr()) && q.Addr().Is4() == p.Addr().Is4() {
				inside = true
				break
			}
		}
		if inside {
			continue
		}
		if p.Addr().Is4() {
			v4 = append(v4, p.String())
		} else {
			v6 = append(v6, p.String())
		}
	}
	return v4, v6
}

// PushSecretObject is kaniko's config.json with the registry push user.
func PushSecretObject(pushPassword string) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: PushSecret, Namespace: Namespace},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{"config.json": dockerConfig(PushUser, pushPassword)},
	}
}

// dockerConfig is a config.json for the in-cluster registry.
func dockerConfig(user, password string) []byte {
	auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	b, _ := json.Marshal(map[string]any{"auths": map[string]any{
		cluster.RegistryHost: map[string]string{"username": user, "password": password, "auth": auth},
	}})
	return b
}

// tokenSecretName is the build's git token Secret.
func tokenSecretName(build string) string { return build + "-git" }

// TokenSecretObject holds one build's git token.
func TokenSecretObject(build, token string) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name: tokenSecretName(build), Namespace: Namespace,
			Labels: map[string]string{labelRole: roleBuild, labelBuild: build},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{"token": []byte(token)},
	}
}

// Job is the build Job for a validated request r, named build. withToken
// mounts the git token Secret into the clone container.
func Job(r Request, build string, withToken bool) *batchv1.Job {
	q := resource.MustParse
	f := false
	t := true
	zero := int32(0)
	deadline := int64(r.Timeout.Seconds())
	ttl := int32(600)
	grace := int64(10)
	cloneUser := int64(cloneUID)
	labels := map[string]string{labelRole: roleBuild, labelBuild: build}

	cloneMounts := []corev1.VolumeMount{
		{Name: "workspace", MountPath: workspace},
		{Name: "tmp", MountPath: "/tmp"},
	}
	volumes := []corev1.Volume{
		{Name: "workspace", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr(q("4Gi"))}}},
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr(q("64Mi"))}}},
		{Name: "docker-config", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  PushSecret,
			Items:       []corev1.KeyToPath{{Key: "config.json", Path: "config.json"}},
			DefaultMode: ptr(int32(0o400)),
		}}},
	}
	if withToken {
		cloneMounts = append(cloneMounts, corev1.VolumeMount{Name: "git-token", MountPath: tokenDir, ReadOnly: true})
		volumes = append(volumes, corev1.Volume{Name: "git-token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  tokenSecretName(build),
			DefaultMode: ptr(int32(0o440)),
		}}})
	}

	clone := corev1.Container{
		Name:    "clone",
		Image:   GitImage,
		Command: []string{"/bin/sh", "-c", cloneScript},
		Env: []corev1.EnvVar{
			{Name: "REPO_URL", Value: r.Repo},
			{Name: "REF", Value: r.Ref},
			{Name: "CONTEXT_DIR", Value: r.ContextDir},
			{Name: "DOCKERFILE", Value: r.Dockerfile},
			{Name: "SRC", Value: srcDir},
			{Name: "GIT_USER", Value: gitUser},
			{Name: "GIT_TERMINAL_PROMPT", Value: "0"},
		},
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:                &cloneUser,
			RunAsGroup:               &cloneUser,
			RunAsNonRoot:             &t,
			AllowPrivilegeEscalation: &f,
			ReadOnlyRootFilesystem:   &t,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: q("100m"), corev1.ResourceMemory: q("128Mi"), corev1.ResourceEphemeralStorage: q("256Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: q("1"), corev1.ResourceMemory: q("512Mi"), corev1.ResourceEphemeralStorage: q("1Gi")},
		},
		VolumeMounts: cloneMounts,
	}

	// kaniko runs as root inside its own container with the runtime's
	// default capabilities and no more (it unpacks base image layers and
	// changes file owners); it is never privileged and cannot escalate.
	// It mounts the push credential and the workspace, never the git token.
	kaniko := corev1.Container{
		Name:  "kaniko",
		Image: KanikoImage,
		Args: []string{
			"--context=dir://" + path.Join(srcDir, r.ContextDir),
			"--dockerfile=" + path.Join(srcDir, r.Dockerfile),
			"--destination=" + r.Image,
			"--digest-file=" + terminationLog,
			"--insecure-registry=" + cluster.RegistryHost,
			"--label=org.opencontainers.image.source=" + r.Repo,
			"--label=org.opencontainers.image.revision=" + r.Ref,
			"--push-retry=2",
			"--image-fs-extract-retry=2",
			"--verbosity=info",
		},
		Env: []corev1.EnvVar{{Name: "DOCKER_CONFIG", Value: "/kaniko/.docker"}},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &f,
			Privileged:               &f,
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: q("500m"), corev1.ResourceMemory: q("1Gi"), corev1.ResourceEphemeralStorage: q("2Gi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: q("2"), corev1.ResourceMemory: q("3Gi"), corev1.ResourceEphemeralStorage: q("10Gi")},
		},
		TerminationMessagePath:   terminationLog,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "workspace", MountPath: workspace},
			{Name: "docker-config", MountPath: "/kaniko/.docker", ReadOnly: true},
		},
	}

	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: build, Namespace: Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            &zero,
			ActiveDeadlineSeconds:   &deadline,
			TTLSecondsAfterFinished: &ttl,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                 corev1.RestartPolicyNever,
					AutomountServiceAccountToken:  &f,
					EnableServiceLinks:            &f,
					TerminationGracePeriodSeconds: &grace,
					SecurityContext: &corev1.PodSecurityContext{
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					InitContainers: []corev1.Container{clone},
					Containers:     []corev1.Container{kaniko},
					Volumes:        volumes,
				},
			},
		},
	}
}

func ptr[T any](v T) *T { return &v }
