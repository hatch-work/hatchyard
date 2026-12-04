// Package generate turns a resolved recipe into the Kubernetes objects of
// one app. Every object is built in Go from typed fields, so no recipe or
// user value can change the structure of what is applied (Ruling E1 of
// docs/specs/2026-12-04-hatchyard-engine.md).
//
// For an app it makes: a ServiceAccount with no token, a ConfigMap of plain
// settings, a Secret of credentials and generated secrets, a
// PersistentVolumeClaim per volume, a Service (and a -preview Service for
// blue/green), a Deployment (recreate) or an Argo Rollout (blue/green), an
// Ingress per public host, and a NetworkPolicy; and for the top app of a
// namespace, a ResourceQuota and a LimitRange. Output is deterministic.
package generate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// Object is one generated Kubernetes object.
type Object = unstructured.Unstructured

// App is how the app is placed, beyond what the recipe says.
type App struct {
	// Dependency marks an app installed because another requires it. It
	// shares its consumer's namespace (Ruling E2) and gets no quota or
	// limit range of its own: the consumer's cover it.
	Dependency bool
	// Deps are the dependencies installed with this app, counted into the
	// namespace quota.
	Deps []*recipes.Resolved
	// IngressClass defaults to traefik.
	IngressClass string
}

// Label keys.
const (
	LabelApp        = "hatchyard.dev/app"
	LabelRecipe     = "hatchyard.dev/recipe"
	AnnotConfigHash = "hatchyard.dev/config-hash"
	// Names of the namespace-wide objects.
	QuotaName = "hatchyard"
)

var labelValueRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Generate builds the app's objects. r must come from recipes.Resolve.
func Generate(r *recipes.Resolved, app App) ([]Object, error) {
	if r == nil || r.Recipe == nil {
		return nil, fmt.Errorf("generate: no resolved recipe")
	}
	class := app.IngressClass
	if class == "" {
		class = "traefik"
	}
	labels := map[string]string{
		"app.kubernetes.io/name":       r.Recipe.Name,
		"app.kubernetes.io/instance":   r.App,
		"app.kubernetes.io/version":    labelValue(r.Recipe.Version),
		"app.kubernetes.io/managed-by": "hatchyard",
		LabelRecipe:                    r.Recipe.Name,
		LabelApp:                       r.App,
	}
	selector := map[string]string{LabelApp: r.App}

	var out []Object
	var addErr error
	add := func(o runtime.Object) {
		u, err := toObject(o)
		if err != nil && addErr == nil {
			addErr = err
		}
		out = append(out, u)
	}
	add(&corev1.ServiceAccount{
		TypeMeta:                     metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"},
		ObjectMeta:                   meta(r.App, r.Namespace, labels),
		AutomountServiceAccountToken: ptr.To(false),
	})

	plain, secret := map[string]string{}, map[string]string{}
	for _, e := range r.Env {
		if e.Secret {
			secret[e.Name] = e.Value
		} else {
			plain[e.Name] = e.Value
		}
	}
	for _, f := range r.Files {
		secret[f.Key] = f.Value
	}
	for k, v := range r.Secrets {
		secret["secret."+k] = v
	}
	if len(plain) > 0 {
		add(&corev1.ConfigMap{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
			ObjectMeta: meta(r.App+"-env", r.Namespace, labels),
			Data:       plain,
		})
	}
	if len(secret) > 0 {
		add(&corev1.Secret{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
			ObjectMeta: meta(r.App, r.Namespace, labels),
			Type:       corev1.SecretTypeOpaque,
			StringData: secret,
		})
	}
	for _, v := range r.Volumes {
		q, err := resource.ParseQuantity(v.Size)
		if err != nil {
			return nil, fmt.Errorf("volume %s size %q: %v", v.Name, v.Size, err)
		}
		add(&corev1.PersistentVolumeClaim{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
			ObjectMeta: meta(r.App+"-"+v.Name, r.Namespace, labels),
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: q}},
			},
		})
	}
	for _, s := range services(r, labels, selector) {
		add(s)
	}

	tmpl, err := podTemplate(r, labels, plain, secret)
	if err != nil {
		return nil, err
	}
	if r.Strategy == "bluegreen" {
		ro, err := rollout(r, labels, selector, tmpl)
		if err != nil {
			return nil, err
		}
		out = append(out, *ro)
	} else {
		add(&appsv1.Deployment{
			TypeMeta:   metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
			ObjectMeta: meta(r.App, r.Namespace, labels),
			Spec: appsv1.DeploymentSpec{
				Replicas:             ptr.To(int32(r.Replicas)),
				RevisionHistoryLimit: ptr.To(int32(3)),
				Selector:             &metav1.LabelSelector{MatchLabels: selector},
				Strategy:             appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
				Template:             tmpl,
			},
		})
	}
	for _, i := range ingresses(r, labels, class) {
		add(i)
	}
	add(networkPolicy(r, labels, selector))
	if !app.Dependency {
		q, lr, err := quota(r, app.Deps, labels)
		if err != nil {
			return nil, err
		}
		add(q)
		add(lr)
	}
	if addErr != nil {
		return nil, addErr
	}
	return out, nil
}

// YAML writes objects as one multi-document YAML stream for Kube.Apply.
func YAML(objs []Object) ([]byte, error) {
	var b strings.Builder
	for i, o := range objs {
		y, err := yaml.Marshal(o.Object)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			b.WriteString("---\n")
		}
		b.Write(y)
	}
	return []byte(b.String()), nil
}

func meta(name, ns string, labels map[string]string) metav1.ObjectMeta {
	l := make(map[string]string, len(labels))
	for k, v := range labels {
		l[k] = v
	}
	return metav1.ObjectMeta{Name: name, Namespace: ns, Labels: l}
}

// labelValue makes s a valid label value.
func labelValue(s string) string {
	s = labelValueRe.ReplaceAllString(s, "-")
	if len(s) > 63 {
		s = s[:63]
	}
	return strings.Trim(s, "-_.")
}

// configHash is a digest of every setting and secret, set on the pod
// template so a change restarts the pods.
func configHash(plain, secret map[string]string) string {
	h := sha256.New()
	for _, m := range []map[string]string{plain, secret} {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(h, "%d:%s=%d:%s\n", len(k), k, len(m[k]), m[k])
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func podTemplate(r *recipes.Resolved, labels map[string]string, plain, secret map[string]string) (corev1.PodTemplateSpec, error) {
	cpu, err := resource.ParseQuantity(r.CPU)
	if err != nil {
		return corev1.PodTemplateSpec{}, fmt.Errorf("cpu %q: %v", r.CPU, err)
	}
	mem, err := resource.ParseQuantity(r.Memory)
	if err != nil {
		return corev1.PodTemplateSpec{}, fmt.Errorf("memory %q: %v", r.Memory, err)
	}
	res := corev1.ResourceList{corev1.ResourceCPU: cpu, corev1.ResourceMemory: mem}

	c := corev1.Container{
		Name:            "app",
		Image:           r.Image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         r.Command,
		Args:            r.Args,
		Resources:       corev1.ResourceRequirements{Requests: res, Limits: res.DeepCopy()},
		SecurityContext: containerSecurity(r),
	}
	for _, p := range r.Ports {
		c.Ports = append(c.Ports, corev1.ContainerPort{Name: p.Name, ContainerPort: int32(p.Port), Protocol: corev1.ProtocolTCP})
	}
	for _, e := range r.Env {
		v := corev1.EnvVar{Name: e.Name}
		if e.Secret {
			v.ValueFrom = &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: r.App}, Key: e.Name}}
		} else {
			v.ValueFrom = &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: r.App + "-env"}, Key: e.Name}}
		}
		c.Env = append(c.Env, v)
	}

	var vols []corev1.Volume
	for _, v := range r.Volumes {
		name := "data-" + v.Name
		vols = append(vols, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: r.App + "-" + v.Name}}})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: v.Path})
	}
	for i, t := range r.Tmp {
		name := fmt.Sprintf("tmp-%d", i)
		vols = append(vols, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: t})
	}
	for i, f := range r.Files {
		name := fmt.Sprintf("cred-%d", i)
		vols = append(vols, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  r.App,
			Items:       []corev1.KeyToPath{{Key: f.Key, Path: "value"}},
			DefaultMode: ptr.To(int32(0o440)),
		}}})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: f.Path, SubPath: "value", ReadOnly: true})
	}

	if h := handler(r.Health); h != nil {
		interval := int32(r.IntervalSeconds)
		timeout := min(interval, 5)
		start := max((int32(r.StartSeconds)+interval-1)/interval, 1)
		c.StartupProbe = &corev1.Probe{ProbeHandler: *h, PeriodSeconds: interval, TimeoutSeconds: timeout, FailureThreshold: start}
		c.ReadinessProbe = &corev1.Probe{ProbeHandler: *h, PeriodSeconds: interval, TimeoutSeconds: timeout, FailureThreshold: 3}
		c.LivenessProbe = &corev1.Probe{ProbeHandler: *h, PeriodSeconds: interval, TimeoutSeconds: timeout, FailureThreshold: 3}
	}

	m := metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{AnnotConfigHash: configHash(plain, secret)}}
	return corev1.PodTemplateSpec{
		ObjectMeta: m,
		Spec: corev1.PodSpec{
			ServiceAccountName:           r.App,
			AutomountServiceAccountToken: ptr.To(false),
			EnableServiceLinks:           ptr.To(false),
			SecurityContext:              podSecurity(r),
			Containers:                   []corev1.Container{c},
			Volumes:                      vols,
		},
	}, nil
}

func handler(h recipes.Health) *corev1.ProbeHandler {
	switch {
	case h.HTTP != nil:
		return &corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: h.HTTP.Path, Port: intstr.FromString(h.HTTP.Port)}}
	case h.TCP != nil:
		return &corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString(h.TCP.Port)}}
	case len(h.Exec) > 0:
		return &corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: h.Exec}}
	}
	return nil
}

// rollout is the Argo Rollout for blue/green: the new version starts behind
// <app>-preview, is promoted to <app> once healthy, and the old one stays
// ten minutes for a quick rollback.
func rollout(r *recipes.Resolved, labels, selector map[string]string, tmpl corev1.PodTemplateSpec) (*Object, error) {
	t, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&tmpl)
	if err != nil {
		return nil, err
	}
	clean(t)
	m := meta(r.App, r.Namespace, labels)
	sel := map[string]any{}
	for k, v := range selector {
		sel[k] = v
	}
	lab := map[string]any{}
	for k, v := range m.Labels {
		lab[k] = v
	}
	return &Object{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Rollout",
		"metadata":   map[string]any{"name": m.Name, "namespace": m.Namespace, "labels": lab},
		"spec": map[string]any{
			"replicas":             int64(r.Replicas),
			"revisionHistoryLimit": int64(3),
			"selector":             map[string]any{"matchLabels": sel},
			"template":             t,
			"strategy": map[string]any{"blueGreen": map[string]any{
				"activeService":         r.App,
				"previewService":        r.App + "-preview",
				"autoPromotionEnabled":  true,
				"scaleDownDelaySeconds": int64(600),
			}},
		},
	}}, nil
}

// footprint is what one app may use at most: during a blue/green switch
// two copies run.
func footprint(r *recipes.Resolved) (cpu, mem, storage resource.Quantity, pods, pvcs int64, err error) {
	c, err := resource.ParseQuantity(r.CPU)
	if err != nil {
		return
	}
	m, err := resource.ParseQuantity(r.Memory)
	if err != nil {
		return
	}
	copies := int64(r.Replicas)
	if r.Strategy == "bluegreen" {
		copies *= 2
	}
	for range copies {
		cpu.Add(c)
		mem.Add(m)
	}
	for _, v := range r.Volumes {
		q, perr := resource.ParseQuantity(v.Size)
		if perr != nil {
			err = perr
			return
		}
		storage.Add(q)
	}
	return cpu, mem, storage, copies, int64(len(r.Volumes)), nil
}

// quota caps the namespace at what the app and its dependencies need, and
// the LimitRange caps any one container at the v1 bounds.
func quota(r *recipes.Resolved, deps []*recipes.Resolved, labels map[string]string) (*corev1.ResourceQuota, *corev1.LimitRange, error) {
	var cpu, mem, storage resource.Quantity
	var pods, pvcs int64
	for _, x := range append([]*recipes.Resolved{r}, deps...) {
		c, m, s, p, v, err := footprint(x)
		if err != nil {
			return nil, nil, fmt.Errorf("quota for %s: %v", x.App, err)
		}
		cpu.Add(c)
		mem.Add(m)
		storage.Add(s)
		pods += p
		pvcs += v
	}
	hard := corev1.ResourceList{
		corev1.ResourceRequestsCPU:            cpu,
		corev1.ResourceLimitsCPU:              cpu.DeepCopy(),
		corev1.ResourceRequestsMemory:         mem,
		corev1.ResourceLimitsMemory:           mem.DeepCopy(),
		corev1.ResourceRequestsStorage:        storage,
		corev1.ResourcePods:                   *resource.NewQuantity(pods, resource.DecimalSI),
		corev1.ResourcePersistentVolumeClaims: *resource.NewQuantity(pvcs, resource.DecimalSI),
	}
	q := &corev1.ResourceQuota{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ResourceQuota"},
		ObjectMeta: meta(QuotaName, r.Namespace, labels),
		Spec:       corev1.ResourceQuotaSpec{Hard: hard},
	}
	lr := &corev1.LimitRange{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "LimitRange"},
		ObjectMeta: meta(QuotaName, r.Namespace, labels),
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type:           corev1.LimitTypeContainer,
			Max:            corev1.ResourceList{corev1.ResourceCPU: recipes.MaxCPU, corev1.ResourceMemory: recipes.MaxMemory},
			Default:        corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
			DefaultRequest: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
		}}},
	}
	return q, lr, nil
}

// toObject converts a typed object, dropping the empty status and
// creationTimestamp fields the converter writes.
func toObject(o runtime.Object) (Object, error) {
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		return Object{}, err
	}
	clean(m)
	delete(m, "status")
	return Object{Object: m}, nil
}

// clean removes every nil creationTimestamp below m.
func clean(m map[string]any) {
	for k, v := range m {
		switch v := v.(type) {
		case nil:
			if k == "creationTimestamp" {
				delete(m, k)
			}
		case map[string]any:
			clean(v)
		case []any:
			for _, x := range v {
				if xm, ok := x.(map[string]any); ok {
					clean(xm)
				}
			}
		}
	}
}
