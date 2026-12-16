package build

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"path"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

const (
	// Namespace is where every build and scan runs. It holds no standing
	// credential: each build's short-lived registry token and git token
	// live in a Secret owned by its Job.
	Namespace = cluster.BuildNamespace
	// NetworkPolicyName is the build namespace's NetworkPolicy for every
	// pod in it.
	NetworkPolicyName = "build-egress"
	// GiteaPolicyName is the NetworkPolicy that also lets a build of the
	// stack's own Gitea (label LabelGit: gitea) reach Gitea's web port.
	GiteaPolicyName = "build-gitea"
	// LabelGit marks a pod that clones from the stack's Gitea. Only Job
	// sets it, for a Request with Internal.
	LabelGit = "hatchyard.dev/git"
	// giteaNamespace and giteaPort are where the gitea building block's
	// web server listens (Service gitea-http, port 3000).
	giteaNamespace = "gitea"
	giteaPort      = 3000
	// QuotaName is the build namespace's ResourceQuota.
	QuotaName = "builds"

	// GitImage clones the commit. alpine/git v2.54.1.
	GitImage = "alpine/git:v2.54.1@sha256:27279f417b0d0f6267fe22468fb12ecc2dd84783e6b44a6642d1c31f61e174b7"
	// KanikoImage builds and pushes. kaniko executor v1.23.2, the release
	// the Jenkins bundle's build pod uses.
	KanikoImage = "gcr.io/kaniko-project/executor:v1.23.2@sha256:9e69fd4330ec887829c780f5126dd80edc663df6def362cd22e79bcdf00ac53f"
	// TrivyImage scans the pushed image. trivy 0.77.0.
	TrivyImage = "aquasec/trivy:0.77.0@sha256:6c905f47039ccead7e05e9c452b9a880e02d5a410d7eb6b70fa71fd9f7f54a36"

	labelRole  = "hatchyard.dev/role"
	labelBuild = "hatchyard.dev/build"
	roleBuild  = "image-build"
	roleScan   = "image-scan"

	// workspace is the shared volume the clone writes and kaniko reads.
	workspace = "/workspace"
	// srcDir is the checkout inside the workspace.
	srcDir = workspace + "/src"
	// tokenFile is where the clone container, and only it, finds the git
	// token.
	tokenDir  = "/git-token"
	tokenFile = tokenDir + "/token"
	// Keys of the per-build Secret.
	keyDockerConfig = "config.json"
	keyGitToken     = "token"
	// terminationLog is where kaniko writes the pushed digest
	// (--digest-file); the kubelet hands it back as the container's
	// termination message.
	terminationLog = "/dev/termination-log"
	// gitUser is the user name sent with a git token. Git hosts read the
	// token as the password and accept any user name with it.
	gitUser = "x-access-token"
	// cloneUID runs the clone and scan containers; the pod's fsGroup is the
	// same, so the git token (mode 0440, group fsGroup) is readable to it.
	cloneUID = 65532
)

// KanikoCaps are the only capabilities kaniko keeps: it unpacks base
// image layers as root and must set owners (CHOWN, FOWNER), write files it
// does not own (DAC_OVERRIDE) and run RUN steps as the image's USER
// (SETUID, SETGID). Everything else is dropped, NET_RAW and MKNOD included.
// Without FSETID, a setgid bit on a file whose group is not root may be
// cleared when kaniko unpacks it.
var KanikoCaps = []corev1.Capability{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETUID", "SETGID"}

// cloneScript fetches exactly one commit, at depth 1, and checks that the
// context and Dockerfile are inside the checkout. Every input comes from the
// environment, never from the script text. Symlinks are checked out as
// plain files, so no path in the repository can point out of it, and only
// https is allowed as a git transport, except that a build of the stack's
// own Gitea (ALLOW_HTTP=1, set only by Job for an Internal request, whose
// URL Validate pinned to GiteaCloneBase) may use plain http inside the
// cluster. A token that is mounted but cannot be read stops the clone with
// a plain message.
const cloneScript = `set -eu
export HOME=/tmp
git config --global protocol.allow never
git config --global protocol.https.allow always
if [ "${ALLOW_HTTP:-}" = 1 ]; then git config --global protocol.http.allow always; fi
git config --global core.symlinks false
git config --global init.defaultBranch main
git config --global advice.detachedHead false
if [ -e "$TOKEN_FILE" ]; then
  if ! token=$(cat "$TOKEN_FILE"); then
    echo "the git token is mounted but cannot be read" >&2
    exit 1
  fi
  if [ -z "$token" ]; then
    echo "the git token is empty" >&2
    exit 1
  fi
  basic=$(printf '%s:%s' "$GIT_USER" "$token" | base64 | tr -d '\n')
  unset token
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
func NamespaceObject() *corev1.Namespace { return cluster.BuildNamespaceObject() }

// GiteaNetworkPolicy adds one way out for the pods of builds of the stack's
// own Gitea (label LabelGit: gitea): Gitea's web port, in namespace gitea.
// NetworkPolicies add up, so these pods keep everything NetworkPolicy
// gives and nothing else. The label is on the pod, so kaniko's RUN steps
// can reach that port too: Gitea's web server, which the internet reaches
// at its public name anyway. The git token is mounted in the clone
// container only.
func GiteaNetworkPolicy() *networkingv1.NetworkPolicy {
	tcp := corev1.ProtocolTCP
	port := intstr.FromInt32(giteaPort)
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: GiteaPolicyName, Namespace: Namespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{LabelGit: "gitea"}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{{
				To: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": giteaNamespace}},
					PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "gitea"}},
				}},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}},
			}},
		},
	}
}

// Quota bounds the build namespace to about two builds at once.
func Quota() *corev1.ResourceQuota {
	q := resource.MustParse
	return &corev1.ResourceQuota{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ResourceQuota"},
		ObjectMeta: metav1.ObjectMeta{Name: QuotaName, Namespace: Namespace},
		Spec: corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{
			corev1.ResourcePods:                     q("4"),
			corev1.ResourceLimitsCPU:                q("6"),
			corev1.ResourceLimitsMemory:             q("8Gi"),
			corev1.ResourceLimitsEphemeralStorage:   q("30Gi"),
			corev1.ResourceRequestsEphemeralStorage: q("10Gi"),
			corev1.ResourceSecrets:                  q("20"),
		}},
	}
}

// NetworkPolicy is the build namespace's policy: nothing comes in; out goes
// DNS to the cluster's resolver, the in-cluster registry on 5000, and the
// public internet on 80 and 443 (base images, package mirrors, the git
// host, the vulnerability database). Every private, loopback, link-local
// and metadata range is excepted, and so is each of the node's own
// addresses (nodeIPs), so a build reaches no other pod, the node's Traefik,
// the Kubernetes API, the gateway or 169.254.169.254, whatever its git
// host's name resolves to.
//
// A NetworkPolicy cannot name hosts, so "the git host and public
// registries" is enforced as "the public internet": the clone container
// fetches only the validated URL, and kaniko pulls the Dockerfile's bases.
func NetworkPolicy(nodeIPs []string) (*networkingv1.NetworkPolicy, error) {
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	port := func(p corev1.Protocol, n int) networkingv1.NetworkPolicyPort {
		v := intstr.FromInt32(int32(n))
		return networkingv1.NetworkPolicyPort{Protocol: &p, Port: &v}
	}
	nsSel := func(ns string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": ns}}
	}
	v4, v6, err := exceptLists(nodeIPs)
	if err != nil {
		return nil, err
	}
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
	}, nil
}

// exceptLists splits the refused ranges by family, leaving out ranges
// another listed range already holds, and adds each node address as a
// single host.
func exceptLists(nodeIPs []string) (v4, v6 []string, err error) {
	all := append(append([]netip.Prefix(nil), neverPrefixes...), privatePrefixes...)
	for _, s := range nodeIPs {
		a, perr := netip.ParseAddr(s)
		if perr != nil {
			return nil, nil, fmt.Errorf("node address %q is not an IP address", s)
		}
		a = a.Unmap()
		all = append(all, netip.PrefixFrom(a, a.BitLen()))
	}
	for i, p := range all {
		inside := false
		for j, q := range all {
			if i != j && q.Addr().Is4() == p.Addr().Is4() && q.Contains(p.Addr()) && (q.Bits() < p.Bits() || (q.Bits() == p.Bits() && j < i)) {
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
	return v4, v6, nil
}

// dockerConfig is a config.json that hands a registry token for the
// in-cluster registry to kaniko or trivy as a bearer token (registrytoken).
func dockerConfig(registryToken string) []byte {
	b, _ := json.Marshal(map[string]any{"auths": map[string]any{
		cluster.RegistryHost: map[string]string{"registrytoken": registryToken},
	}})
	return b
}

// credsSecretName is the per-build (or per-scan) credential Secret.
func credsSecretName(job string) string { return job + "-creds" }

// CredsSecret holds one Job's short-lived registry token, and the git token
// when there is one. It is owned by its Job, so it goes when the Job goes,
// also when the agent stops in between.
func CredsSecret(job *batchv1.Job, registryToken, gitToken string) *corev1.Secret {
	data := map[string][]byte{keyDockerConfig: dockerConfig(registryToken)}
	if gitToken != "" {
		data[keyGitToken] = []byte(gitToken)
	}
	t := true
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name: credsSecretName(job.Name), Namespace: Namespace,
			Labels: map[string]string{labelRole: job.Labels[labelRole], labelBuild: job.Labels[labelBuild]},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "Job", Name: job.Name, UID: job.UID,
				Controller: &t, BlockOwnerDeletion: &t,
			}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
}

// podBase is what every build and scan pod shares.
func podBase() corev1.PodSpec {
	f := false
	grace := int64(10)
	gid := int64(cloneUID)
	return corev1.PodSpec{
		RestartPolicy:                 corev1.RestartPolicyNever,
		AutomountServiceAccountToken:  &f,
		EnableServiceLinks:            &f,
		TerminationGracePeriodSeconds: &grace,
		SecurityContext: &corev1.PodSecurityContext{
			FSGroup:        &gid,
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
	}
}

// jobFor wraps a pod spec in a suspended Job: the builder adds the Job's
// credential Secret, owned by the Job, before it lets the Job start.
func jobFor(name, role string, deadline int64, spec corev1.PodSpec) *batchv1.Job {
	zero := int32(0)
	ttl := int32(600)
	t := true
	labels := map[string]string{labelRole: role, labelBuild: name}
	podLabels := map[string]string{labelRole: role, labelBuild: name}
	return &batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			Suspend:                 &t,
			BackoffLimit:            &zero,
			ActiveDeadlineSeconds:   &deadline,
			TTLSecondsAfterFinished: &ttl,
			Template:                corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: podLabels}, Spec: spec},
		},
	}
}

// nonRoot is the security context of the clone and scan containers.
func nonRoot() *corev1.SecurityContext {
	f, t := false, true
	uid := int64(cloneUID)
	return &corev1.SecurityContext{
		RunAsUser:                &uid,
		RunAsGroup:               &uid,
		RunAsNonRoot:             &t,
		AllowPrivilegeEscalation: &f,
		ReadOnlyRootFilesystem:   &t,
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

func emptyDir(name, size string) corev1.Volume {
	s := resource.MustParse(size)
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &s}}}
}

// credsVolume mounts one key of the Job's credential Secret.
func credsVolume(volume, job, key, path string, mode int32) corev1.Volume {
	return corev1.Volume{Name: volume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
		SecretName:  credsSecretName(job),
		Items:       []corev1.KeyToPath{{Key: key, Path: path}},
		DefaultMode: &mode,
	}}}
}

// Job is the build Job for a validated request r, named build. It is
// created suspended; withToken mounts the git token into the clone
// container only.
func Job(r Request, build string, withToken bool) *batchv1.Job {
	q := resource.MustParse
	f := false

	cloneMounts := []corev1.VolumeMount{
		{Name: "workspace", MountPath: workspace},
		{Name: "tmp", MountPath: "/tmp"},
	}
	volumes := []corev1.Volume{
		emptyDir("workspace", "4Gi"),
		emptyDir("tmp", "64Mi"),
		credsVolume("docker-config", build, keyDockerConfig, "config.json", 0o400),
	}
	if withToken {
		cloneMounts = append(cloneMounts, corev1.VolumeMount{Name: "git-token", MountPath: tokenDir, ReadOnly: true})
		volumes = append(volumes, credsVolume("git-token", build, keyGitToken, "token", 0o440))
	}

	user := gitUser
	if r.GitUser != "" {
		user = r.GitUser
	}
	env := []corev1.EnvVar{
		{Name: "REPO_URL", Value: r.Repo},
		{Name: "REF", Value: r.Ref},
		{Name: "CONTEXT_DIR", Value: r.ContextDir},
		{Name: "DOCKERFILE", Value: r.Dockerfile},
		{Name: "SRC", Value: srcDir},
		{Name: "TOKEN_FILE", Value: tokenFile},
		{Name: "GIT_USER", Value: user},
		{Name: "GIT_TERMINAL_PROMPT", Value: "0"},
	}
	if r.Internal {
		env = append(env, corev1.EnvVar{Name: "ALLOW_HTTP", Value: "1"})
	}
	clone := corev1.Container{
		Name:            "clone",
		Image:           GitImage,
		Command:         []string{"/bin/sh", "-c", cloneScript},
		Env:             env,
		SecurityContext: nonRoot(),
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: q("20m"), corev1.ResourceMemory: q("64Mi"), corev1.ResourceEphemeralStorage: q("256Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: q("1"), corev1.ResourceMemory: q("512Mi"), corev1.ResourceEphemeralStorage: q("1Gi")},
		},
		VolumeMounts: cloneMounts,
	}

	// kaniko runs as root inside its own container with KanikoCaps and
	// nothing else; it is never privileged and cannot escalate. It mounts
	// the build's registry token and the workspace, never the git token.
	kaniko := corev1.Container{
		Name:  "kaniko",
		Image: KanikoImage,
		Args: append([]string{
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
		}, buildArgFlags(r.BuildArgs)...),
		Env: []corev1.EnvVar{{Name: "DOCKER_CONFIG", Value: "/kaniko/.docker"}},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &f,
			Privileged:               &f,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: KanikoCaps},
		},
		// A build asks for a little CPU, so it starts even on a busy
		// server, and uses up to its limit while the server has it free.
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: q("200m"), corev1.ResourceMemory: q("1Gi"), corev1.ResourceEphemeralStorage: q("2Gi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: q("2"), corev1.ResourceMemory: q("3Gi"), corev1.ResourceEphemeralStorage: q("10Gi")},
		},
		TerminationMessagePath:   terminationLog,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "workspace", MountPath: workspace},
			{Name: "docker-config", MountPath: "/kaniko/.docker", ReadOnly: true},
		},
	}

	spec := podBase()
	spec.InitContainers = []corev1.Container{clone}
	spec.Containers = []corev1.Container{kaniko}
	spec.Volumes = volumes
	job := jobFor(build, roleBuild, int64(r.Timeout.Seconds()), spec)
	if r.Internal {
		job.Spec.Template.Labels[LabelGit] = "gitea"
	}
	return job
}

// buildArgFlags are kaniko's --build-arg flags for NAME=value pairs, one
// argument each.
func buildArgFlags(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		out = append(out, "--build-arg="+a)
	}
	return out
}

// ScanJob scans image@digest with trivy (vulnerabilities and secrets, every
// severity). Findings never fail the Job: it writes their counts as its
// termination message and the list to its log (see scanreport.go), and
// the reader decides under the install's policy whether they block. The
// Job fails only when the scan cannot run. Pulling the image by digest with
// a token for its own repository also proves the digest is the one this
// build pushed there.
func ScanJob(name, imageRef string, deadline int64) *batchv1.Job {
	q := resource.MustParse
	trivy := corev1.Container{
		Name:    "trivy",
		Image:   TrivyImage,
		Command: []string{"/bin/sh", "-c", scanScript, "scan", imageRef},
		Env: []corev1.EnvVar{
			{Name: "DOCKER_CONFIG", Value: "/creds"},
			{Name: "HOME", Value: "/tmp"},
			{Name: "HATCHYARD_LETTERS", Value: scanLettersTemplate},
			{Name: "HATCHYARD_VULNS", Value: scanVulnsTemplate},
		},
		TerminationMessagePath:   terminationLog,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		SecurityContext:          nonRoot(),
		Resources: corev1.ResourceRequirements{
			// trivy downloads its vulnerability database into /tmp on each
			// scan, which alone is over 1 GiB unpacked: the pod's scratch
			// limit (the sum of its containers') must hold all of /tmp.
			Requests: corev1.ResourceList{corev1.ResourceCPU: q("100m"), corev1.ResourceMemory: q("512Mi"), corev1.ResourceEphemeralStorage: q("1Gi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: q("1"), corev1.ResourceMemory: q("2Gi"), corev1.ResourceEphemeralStorage: q("4Gi")},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: "tmp", MountPath: "/tmp"},
			{Name: "docker-config", MountPath: "/creds", ReadOnly: true},
		},
	}
	spec := podBase()
	spec.Containers = []corev1.Container{trivy}
	spec.Volumes = []corev1.Volume{
		emptyDir("tmp", "4Gi"),
		credsVolume("docker-config", name, keyDockerConfig, "config.json", 0o440),
	}
	return jobFor(name, roleScan, deadline, spec)
}

// scanName is the scan Job of a build.
func scanName(build string) string { return strings.Replace(build, "build-", "scan-", 1) }
