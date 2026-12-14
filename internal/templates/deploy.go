package templates

import (
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/ingress"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// DeployInput is what DeployFiles needs beyond the component.
type DeployInput struct {
	Name      string // the install's name
	App       string // the objects' name, which is the ArgoCD application's
	Namespace string
	// Image is the image name without tag or digest; the Jenkins build
	// sets the digest on the ArgoCD application's kustomize images.
	Image string
	// Dir is the folder in the repository, such as deploy.
	Dir string
}

// builtSize is what a built component of one size may use: cpu and memory
// are its limits, for bursts; request and memRequest are what it asks for,
// close to what it uses when idle, as the recipe generator does (a tenth of
// the CPU, half the memory). Ephemeral storage asks for its limit.
type builtSize struct{ cpu, memory, request, memRequest, ephemeral string }

var builtSizes = map[string]builtSize{
	"small":  {"250m", "256Mi", "25m", "128Mi", "1Gi"},
	"medium": {"1", "1Gi", "100m", "512Mi", "2Gi"},
	"large":  {"2", "2Gi", "200m", "1Gi", "4Gi"},
}

// BuiltSize is what a built component of the named size may use: its CPU
// and memory limits. ok is false for a size there is none of.
func BuiltSize(size string) (cpu, memory string, ok bool) {
	sz, ok := builtSizes[size]
	return sz.cpu, sz.memory, ok
}

// BuiltRequest is what a built component of the named size asks the
// scheduler for: its CPU and memory requests. ok is false for a size there
// is none of.
func BuiltRequest(size string) (cpu, memory string, ok bool) {
	sz, ok := builtSizes[size]
	return sz.request, sz.memRequest, ok
}

// The workload's file in a built component's deploy folder.
const (
	DeploymentFile = "deployment.yaml"
	RolloutFile    = "rollout.yaml"
)

// tmpLimit caps each writable empty folder, so a pod cannot fill the
// node's disk through one.
const tmpLimit = "256Mi"

// DeployFiles writes the deploy/ folder of a built component in Go: a
// kustomization, an Argo Rollout (blue/green) or a Deployment (recreate, or
// rolling for a worker), its Services and a README. ArgoCD deploys the
// folder within the install's AppProject; the files belong to the team
// after the first push. The Ingresses are not in the folder: Hatchyard
// owns every public host (HostIngresses, Ruling T10).
//
// The pod is hardened like the recipe generator's (internal/engine/generate
// security.go): seccomp RuntimeDefault, never root, never privileged, every
// capability dropped, sized ephemeral storage and empty folders, readiness
// and liveness checks. It reads its settings from the Secret
// <component>-env, written on the box (optional, so a component with
// nothing wired still starts), then the team's own variables from
// <component>-vars (optional, so it starts before any is saved).
func DeployFiles(t *Template, c Component, in DeployInput) (map[string]string, error) {
	if !c.Built() {
		return nil, fmt.Errorf("component %s is not built", c.Name)
	}
	worker := c.Expose == nil
	size := c.Size
	if size == "" {
		size = "small"
	}
	sz := builtSizes[size]
	app := in.App
	if app == "" {
		app = in.Name
	}
	labels := map[string]string{"app.kubernetes.io/name": app, "app.kubernetes.io/part-of": in.Name, "app.kubernetes.io/managed-by": "hatchyard"}
	selector := map[string]string{"app.kubernetes.io/name": app}
	replicas := max(c.Replicas, 1)

	var ports []corev1.ContainerPort
	var ready, live *corev1.Probe
	if !worker {
		ports = []corev1.ContainerPort{{Name: "http", ContainerPort: int32(c.Expose.Port), Protocol: corev1.ProtocolTCP}}
		get := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/", Port: intstr.FromString("http")}}
		switch h := c.Health; {
		case h != nil && h.TCP:
			get = corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString("http")}}
		case h != nil:
			get.HTTPGet.Path = h.Path
		}
		ready = &corev1.Probe{ProbeHandler: get, PeriodSeconds: 10, TimeoutSeconds: 5, FailureThreshold: 3}
		live = &corev1.Probe{ProbeHandler: get, InitialDelaySeconds: 30, PeriodSeconds: 20, TimeoutSeconds: 5, FailureThreshold: 6}
	}

	run := c.Run
	if run == nil {
		run = &ComponentRun{}
	}
	empty := func() corev1.VolumeSource {
		return corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(resource.MustParse(tmpLimit))}}
	}
	mounts := []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}
	vols := []corev1.Volume{{Name: "tmp", VolumeSource: empty()}}
	for i, d := range run.Tmp {
		if d == "/tmp" {
			continue
		}
		n := fmt.Sprintf("tmp-%d", i+1)
		mounts = append(mounts, corev1.VolumeMount{Name: n, MountPath: d})
		vols = append(vols, corev1.Volume{Name: n, VolumeSource: empty()})
	}
	podSec := &corev1.PodSecurityContext{
		RunAsNonRoot:   ptr.To(true),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if run.User != nil {
		podSec.RunAsUser, podSec.RunAsGroup, podSec.FSGroup = ptr.To(*run.User), ptr.To(*run.User), ptr.To(*run.User)
		podSec.FSGroupChangePolicy = ptr.To(corev1.FSGroupChangeOnRootMismatch)
	}
	tmpl := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: labels},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: ptr.To(false),
			EnableServiceLinks:           ptr.To(false),
			SecurityContext:              podSec,
			Containers: []corev1.Container{{
				Name:  c.Name,
				Image: in.Image,
				Ports: ports,
				EnvFrom: []corev1.EnvFromSource{
					{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: c.Name + "-env"}, Optional: ptr.To(true)}},
					// The team's own variables (Environment): optional,
					// so the app starts before any is saved; a restart
					// loads what was saved. Hatchyard never changes it.
					{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: model.EnvSecretName(c.Name)}, Optional: ptr.To(true)}},
				},
				SecurityContext: &corev1.SecurityContext{
					Privileged:               ptr.To(false),
					AllowPrivilegeEscalation: ptr.To(false),
					ReadOnlyRootFilesystem:   ptr.To(run.ReadOnlyRoot),
					RunAsNonRoot:             ptr.To(true),
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				ReadinessProbe: ready,
				LivenessProbe:  live,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse(sz.request), corev1.ResourceMemory: resource.MustParse(sz.memRequest),
						corev1.ResourceEphemeralStorage: resource.MustParse(sz.ephemeral),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse(sz.cpu), corev1.ResourceMemory: resource.MustParse(sz.memory),
						corev1.ResourceEphemeralStorage: resource.MustParse(sz.ephemeral),
					},
				},
				VolumeMounts: mounts,
			}},
			Volumes: vols,
		},
	}
	tm, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&tmpl)
	if err != nil {
		return nil, err
	}
	if md, ok := tm["metadata"].(map[string]any); ok {
		delete(md, "creationTimestamp")
	}

	files := map[string]string{}
	put := func(name string, obj any) error {
		b, err := yaml.Marshal(obj)
		if err != nil {
			return err
		}
		files[path.Join(in.Dir, name)] = string(b)
		return nil
	}
	sel := anyMap(selector)
	md := map[string]any{"name": app, "labels": anyMap(labels)}
	strategy := t.Pipeline.StrategyOrDefault()
	spec := map[string]any{"replicas": replicas, "revisionHistoryLimit": 3, "selector": map[string]any{"matchLabels": sel}, "template": tm}
	workload := DeploymentFile
	obj := map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": md, "spec": spec}
	switch {
	case worker:
	case strategy == "bluegreen":
		workload = RolloutFile
		obj["apiVersion"], obj["kind"] = "argoproj.io/v1alpha1", "Rollout"
		spec["strategy"] = map[string]any{"blueGreen": map[string]any{
			"activeService": app, "previewService": app + "-preview",
			"autoPromotionEnabled": true, "scaleDownDelaySeconds": recipes.ScaleDownDelaySeconds,
			"scaleDownDelayRevisionLimit": 1,
		}}
	default:
		spec["strategy"] = map[string]any{"type": "Recreate"}
	}
	if err := put(workload, obj); err != nil {
		return nil, err
	}
	resources := []string{workload}
	if !worker {
		svc := func(name string) map[string]any {
			return map[string]any{
				"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": name, "labels": anyMap(labels)},
				"spec": map[string]any{"selector": sel, "ports": []any{map[string]any{"name": "http", "port": 80, "targetPort": "http", "protocol": "TCP"}}},
			}
		}
		services := []any{svc(app)}
		if strategy == "bluegreen" {
			services = append(services, svc(app+"-preview"))
		}
		var docs []string
		for _, s := range services {
			b, err := yaml.Marshal(s)
			if err != nil {
				return nil, err
			}
			docs = append(docs, string(b))
		}
		files[path.Join(in.Dir, "service.yaml")] = strings.Join(docs, "---\n")
		resources = append(resources, "service.yaml")
	}
	files[path.Join(in.Dir, "kustomization.yaml")] = fmt.Sprintf(`# Written by Hatchyard for the %s template; yours to edit.
# ArgoCD deploys this folder into %s, within the install's AppProject:
# only Deployments, Rollouts, Services, ConfigMaps and volume claims, in
# this namespace. Public hosts are not set here: see README.md. The Jenkins build sets the image it just
# built and scanned, by digest, on the ArgoCD application (kustomize
# images), so keep the image name in %s as it is.
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - %s
`, t.Name, in.Namespace, workload, strings.Join(resources, "\n  - "))
	files[path.Join(in.Dir, "README.md")] = fmt.Sprintf(deployReadme, in.Namespace)
	return files, nil
}

// deployReadme is the deploy/ folder's README.
const deployReadme = `# deploy

ArgoCD deploys this folder into %s. It is yours: change replicas,
probes or sizes with a commit, and the next build deploys it.

ArgoCD accepts only Deployments, Rollouts, Services, ConfigMaps and
volume claims here. An Ingress added to this folder is refused.

## Adding a domain

Public addresses belong to Hatchyard, not to this folder, so no commit
can take another app's address. To add a domain, use the Domains page
of the console, or ask your AI ("add shop.example.com to this app").
Hatchyard checks the name is free, creates the Ingress and gets its
certificate. Never add a host in deploy/.
`

// HostIngresses returns the Ingresses for a built component's public
// hosts, the stack's own first: one per host, to the Service app on port
// 80, with automatic TLS. Hatchyard applies them itself after checking
// the hosts; they are not in Git, and the install's AppProject refuses an
// Ingress from Git (Ruling T10). They carry no ArgoCD tracking label, so
// ArgoCD never prunes them.
func HostIngresses(install, app string, hosts []string) (string, error) {
	var docs []string
	for _, ing := range HostIngressObjects(install, app, hosts, "traefik", "") {
		b, err := ingress.YAML(ing)
		if err != nil {
			return "", err
		}
		docs = append(docs, string(b))
	}
	return strings.Join(docs, "---\n"), nil
}

// HostIngressObjects is HostIngresses as objects, with the stack's ingress
// class: what the agent applies after checking the hosts again.
func HostIngressObjects(install, app string, hosts []string, class, wildcard string) []*networkingv1.Ingress {
	labels := map[string]string{"app.kubernetes.io/name": app, "app.kubernetes.io/part-of": install, "app.kubernetes.io/managed-by": "hatchyard"}
	var out []*networkingv1.Ingress
	for i, h := range hosts {
		name := app
		if i > 0 {
			name = fmt.Sprintf("%s-%d", app, i+1)
		}
		out = append(out, ingress.Build(ingress.Spec{Name: name, Labels: labels, Host: h, Service: app, Port: 80, Class: class, Wildcard: wildcard}))
	}
	return out
}

func anyMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
