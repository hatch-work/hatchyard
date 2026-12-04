package templates

import (
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/ingress"
)

// DeployInput is what DeployFiles needs beyond the component.
type DeployInput struct {
	Name      string // the install's name
	Namespace string
	Host      string // the public hostname
	// Image is the image name without tag or digest; the Jenkins build
	// sets the digest on the ArgoCD application's kustomize images.
	Image string
	// Dir is the folder in the repository, such as deploy.
	Dir string
}

// sizes of a built component: cpu and memory limits, cpu request.
var builtSizes = map[string][3]string{
	"small":  {"250m", "256Mi", "25m"},
	"medium": {"1", "1Gi", "100m"},
	"large":  {"2", "2Gi", "250m"},
}

// DeployFiles writes the deploy/ folder of a built component in Go: a
// kustomization, an Argo Rollout (blue/green) or a Deployment (recreate),
// its Services and its Ingress with automatic TLS. ArgoCD deploys the
// folder; the files belong to the team after the first push, so a person
// or the AI may edit them like any other file in the repository.
//
// The container reads its settings from the Secret <component>-env, which
// Hatchyard writes on the box from the wiring and credentials (optional, so
// a component with no wiring still starts).
func DeployFiles(t *Template, c Component, in DeployInput) (map[string]string, error) {
	if !c.Built() {
		return nil, fmt.Errorf("component %s is not built", c.Name)
	}
	// A component with no expose is a background worker: a Deployment
	// that rolls, with no Service and no host.
	worker := c.Expose == nil
	size := c.Size
	if size == "" {
		size = "small"
	}
	sz := builtSizes[size]
	app := in.Name
	if strings.HasSuffix(in.Dir, "/"+c.Name) {
		app = in.Name + "-" + c.Name
	}
	labels := map[string]string{"app.kubernetes.io/name": app, "app.kubernetes.io/part-of": in.Name, "app.kubernetes.io/managed-by": "hatchyard"}
	selector := map[string]string{"app.kubernetes.io/name": app}
	replicas := c.Replicas
	if replicas == 0 {
		replicas = 1
	}
	var ports []corev1.ContainerPort
	var probe *corev1.Probe
	if !worker {
		ports = []corev1.ContainerPort{{Name: "http", ContainerPort: int32(c.Expose.Port)}}
		healthPath := "/"
		if c.Health != nil {
			healthPath = c.Health.Path
		}
		probe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: healthPath, Port: intstr.FromString("http")}}, PeriodSeconds: 10}
	}

	run := c.Run
	if run == nil {
		run = &ComponentRun{}
	}
	mounts := []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}
	vols := []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
	for i, d := range run.Tmp {
		if d == "/tmp" {
			continue
		}
		n := fmt.Sprintf("tmp-%d", i+1)
		mounts = append(mounts, corev1.VolumeMount{Name: n, MountPath: d})
		vols = append(vols, corev1.Volume{Name: n, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	}
	tmpl := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: labels},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: ptr.To(false),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr.To(true), RunAsUser: run.User,
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:    c.Name,
				Image:   in.Image,
				Ports:   ports,
				EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: c.Name + "-env"}, Optional: ptr.To(true)}}},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(run.ReadOnlyRoot),
					Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				ReadinessProbe: probe,
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(sz[2]), corev1.ResourceMemory: resource.MustParse(sz[1])},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(sz[0]), corev1.ResourceMemory: resource.MustParse(sz[1])},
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
	sel := map[string]any{}
	for k, v := range selector {
		sel[k] = v
	}
	md := map[string]any{"name": app, "labels": anyMap(labels)}
	strategy := t.Pipeline.StrategyOrDefault()
	var err2 error
	workload := "rollout.yaml"
	switch {
	case worker:
		workload = "deployment.yaml"
		err2 = put(workload, map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment", "metadata": md,
			"spec": map[string]any{
				"replicas": replicas, "revisionHistoryLimit": 3,
				"selector": map[string]any{"matchLabels": sel}, "template": tm,
			},
		})
	case strategy == "bluegreen":
		err2 = put(workload, map[string]any{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "Rollout", "metadata": md,
			"spec": map[string]any{
				"replicas": replicas, "revisionHistoryLimit": 3,
				"selector": map[string]any{"matchLabels": sel}, "template": tm,
				"strategy": map[string]any{"blueGreen": map[string]any{
					"activeService": app, "previewService": app + "-preview",
					"autoPromotionEnabled": true, "scaleDownDelaySeconds": 600,
				}},
			},
		})
	default:
		workload = "deployment.yaml"
		err2 = put(workload, map[string]any{
			"apiVersion": "apps/v1", "kind": "Deployment", "metadata": md,
			"spec": map[string]any{
				"replicas": replicas, "revisionHistoryLimit": 3,
				"selector": map[string]any{"matchLabels": sel}, "template": tm,
				"strategy": map[string]any{"type": "Recreate"},
			},
		})
	}
	if err2 != nil {
		return nil, err2
	}
	resources := []string{workload}
	if !worker {
		svc := func(name string) map[string]any {
			return map[string]any{
				"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": name, "labels": anyMap(labels)},
				"spec": map[string]any{"selector": sel, "ports": []any{map[string]any{"name": "http", "port": 80, "targetPort": "http"}}},
			}
		}
		services := []any{svc(app)}
		if strategy == "bluegreen" {
			services = append(services, svc(app+"-preview"))
		}
		var sb strings.Builder
		for i, s := range services {
			b, err := yaml.Marshal(s)
			if err != nil {
				return nil, err
			}
			if i > 0 {
				sb.WriteString("---\n")
			}
			sb.Write(b)
		}
		files[path.Join(in.Dir, "service.yaml")] = sb.String()
		ing, err := ingress.YAML(ingress.Build(ingress.Spec{Name: app, Labels: labels, Host: in.Host, Service: app, Port: 80, Class: "traefik"}))
		if err != nil {
			return nil, err
		}
		files[path.Join(in.Dir, "ingress.yaml")] = string(ing)
		resources = append(resources, "service.yaml", "ingress.yaml")
	}
	files[path.Join(in.Dir, "kustomization.yaml")] = fmt.Sprintf(`# Written by Hatchyard for the %s template; yours to edit.
# ArgoCD deploys this folder into %s. The Jenkins build sets the image it
# just built and scanned, by digest, on the ArgoCD application (kustomize
# images), so keep the image name in %s as it is.
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - %s
`, t.Name, in.Namespace, workload, strings.Join(resources, "\n  - "))
	return files, nil
}

func anyMap(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
