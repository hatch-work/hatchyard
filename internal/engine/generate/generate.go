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
	"crypto/hmac"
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

	"github.com/hatch-work/hatchyard/internal/backup/iopod"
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
	// Wildcard is the stack's domain when wildcard certificates (DNS-01)
	// are on: hosts directly under it share that domain's one
	// certificate (internal/ingress). Empty means one per host.
	Wildcard string
	// NodeIPs are the node's own public IPv4 and IPv6 addresses (from
	// Node.status.addresses). Egress to them is denied: traffic from a pod
	// to its node never passes the cloud firewall.
	NodeIPs []string
	// UserNamespaces sets hostUsers: false, so root in the container is not
	// root on the node. It needs Kubernetes 1.33+ with containerd 2 (a
	// recent k3s) and is off until Hatchyard checks the stack supports it.
	UserNamespaces bool
	// SetupPort, when set, lets the gateway's pod reach this one port of
	// the app: the port of a manual setup, while the app waits for it, so
	// the gateway's private setup page can show it (gateway/setup.go).
	SetupPort int
	// Reach are the other apps this app may call inside the cluster, one
	// port each: the apps of its app stack it takes a value from (its
	// wires). ReachedBy are the apps that may call this app, each on one
	// of its ports. Each side's NetworkPolicy opens only its half, and a
	// peer is named by its namespace's app id label, which only the engine
	// sets, so a later app of the same name is not let in.
	Reach, ReachedBy []Peer
	// Shared names the shared database instances (shareddb: "postgres",
	// "mysql") the app holds a database on. Its NetworkPolicy may reach
	// each one's port in the data namespace; the instance's side is
	// SharedAccess.
	Shared []string
}

// Peer is another app, by id, and the port the traffic goes to.
type Peer struct {
	AppID string
	Port  int
}

// LabelAppID is the label of an app's namespace that holds the app's id
// (cluster.AppIDLabel), set only by the engine.
const LabelAppID = "hatchyard.dev/app-id"

// Label keys.
const (
	LabelApp        = "hatchyard.dev/app"
	LabelRecipe     = "hatchyard.dev/recipe"
	LabelRunsAsRoot = "hatchyard.dev/runs-as-root"
	AnnotConfigHash = "hatchyard.dev/config-hash"
	// Names of the namespace-wide objects.
	QuotaName = "hatchyard"
	// MaxName is the longest generated object name: a DNS label.
	MaxName = 63
)

// Names of an app's objects. Each suffix starts with a part no other
// starts with, so an app's objects and its dependencies'
// (recipes.DependencyApp: <app>-d-<alias>) never share a name.
func configMapName(app string) string     { return app + "-env" }
func previewName(app string) string       { return app + "-preview" }
func volumeName(app, vol string) string   { return app + "-v-" + vol }
func ingressName(app, port string) string { return app + "-h-" + port }

// domainIngressName names the Ingress of a domain of the app's own by a
// hash of the name, so it stays the same however the list is ordered.
func domainIngressName(app, host string) string {
	sum := sha256.Sum256([]byte(host))
	return app + "-x-" + hex.EncodeToString(sum[:5])
}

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
	if r.RunsAsRoot {
		labels[LabelRunsAsRoot] = "true"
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
	if !app.Dependency {
		add(namespace(r))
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
			ObjectMeta: meta(configMapName(r.App), r.Namespace, labels),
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
			ObjectMeta: meta(volumeName(r.App, v.Name), r.Namespace, labels),
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: q}},
			},
		})
	}
	for _, s := range services(r, labels, selector) {
		add(s)
	}

	tmpl, err := podTemplate(r, app, labels, plain, secret)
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
	for _, i := range ingresses(r, labels, class, app.Wildcard) {
		add(i)
	}
	np, err := networkPolicy(r, labels, selector, app)
	if err != nil {
		return nil, err
	}
	add(np)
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
	if err := CheckNames(out); err != nil {
		return nil, err
	}
	return out, nil
}

// CheckNames refuses object names that are too long or used twice by the
// same kind, across every set given: an app and the dependencies installed
// with it into one namespace. The engine calls it before applying.
func CheckNames(sets ...[]Object) error {
	seen := map[string]bool{}
	for _, objs := range sets {
		for _, o := range objs {
			name := o.GetName()
			if len(name) > MaxName {
				return fmt.Errorf("the %s name %s is longer than %d characters; choose a shorter app name", o.GetKind(), name, MaxName)
			}
			key := o.GetKind() + "/" + o.GetNamespace() + "/" + name
			if seen[key] {
				return fmt.Errorf("two objects would both be %s %s; choose another app name or alias", o.GetKind(), name)
			}
			seen[key] = true
		}
	}
	return nil
}

// namespace is the app's Namespace with pod security enforcing baseline
// and warning at restricted. cluster.EnsureNamespace sets the same enforce
// level; Kube.Apply refuses pod-security labels from bundles, so the
// engine creates this object through its own path.
func namespace(r *recipes.Resolved) *corev1.Namespace {
	return &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: r.Namespace, Labels: map[string]string{
			"pod-security.kubernetes.io/enforce": "baseline",
			"pod-security.kubernetes.io/warn":    "restricted",
			"pod-security.kubernetes.io/audit":   "restricted",
			"app.kubernetes.io/managed-by":       "hatchyard",
			LabelApp:                             r.App,
		}},
	}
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

// configHash is an HMAC of every setting and secret, keyed by the app's
// random install id, set on the pod template so a change restarts the pods.
// Without the key, someone who can read pods cannot test guesses of a
// low-entropy credential against it.
func configHash(key string, plain, secret map[string]string) string {
	h := hmac.New(sha256.New, []byte(key))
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

// minCPURequest is the least CPU an app container asks for.
var minCPURequest = resource.MustParse("10m")

// Requests is what an app of a size with these limits asks the scheduler
// for. A size's CPU and memory are its limits, for bursts; an app idles far
// below them, so asking for the whole size leaves a small server full of
// reserved but unused room, and the next app cannot start. CPU asks for a
// tenth of the limit (at least 10m): CPU is shared, and an app that needs
// more than it asked for still gets it while the server has it free.
// Memory asks for the size's reserve, what the app was measured to use with
// room to spare, or half the limit when the recipe has none: the server
// holds that room back, so the app is not the first evicted when memory
// runs short. A reserve above the limit is cut to the limit.
func Requests(cpu, mem resource.Quantity, reserve string) (resource.Quantity, resource.Quantity) {
	c := *resource.NewMilliQuantity(cpu.MilliValue()/10, resource.DecimalSI)
	if c.Cmp(minCPURequest) < 0 {
		c = minCPURequest.DeepCopy()
	}
	if c.Cmp(cpu) > 0 {
		c = cpu.DeepCopy()
	}
	m := *resource.NewQuantity(mem.Value()/2, resource.BinarySI)
	if q, err := resource.ParseQuantity(reserve); reserve != "" && err == nil && q.Sign() > 0 {
		m = q
	}
	if m.Cmp(mem) > 0 {
		m = mem.DeepCopy()
	}
	return c, m
}

func podTemplate(r *recipes.Resolved, app App, labels map[string]string, plain, secret map[string]string) (corev1.PodTemplateSpec, error) {
	cpu, err := resource.ParseQuantity(r.CPU)
	if err != nil {
		return corev1.PodTemplateSpec{}, fmt.Errorf("cpu %q: %v", r.CPU, err)
	}
	mem, err := resource.ParseQuantity(r.Memory)
	if err != nil {
		return corev1.PodTemplateSpec{}, fmt.Errorf("memory %q: %v", r.Memory, err)
	}
	eph, err := resource.ParseQuantity(r.Ephemeral)
	if err != nil {
		return corev1.PodTemplateSpec{}, fmt.Errorf("ephemeral %q: %v", r.Ephemeral, err)
	}
	limits := corev1.ResourceList{corev1.ResourceCPU: cpu, corev1.ResourceMemory: mem, corev1.ResourceEphemeralStorage: eph}
	reqCPU, reqMem := Requests(cpu, mem, r.Reserve)
	requests := corev1.ResourceList{corev1.ResourceCPU: reqCPU, corev1.ResourceMemory: reqMem, corev1.ResourceEphemeralStorage: eph.DeepCopy()}

	c := corev1.Container{
		Name:            "app",
		Image:           r.Image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         r.Command,
		Args:            r.Args,
		Resources:       corev1.ResourceRequirements{Requests: requests, Limits: limits},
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
				LocalObjectReference: corev1.LocalObjectReference{Name: configMapName(r.App)}, Key: e.Name}}
		}
		c.Env = append(c.Env, v)
	}

	var vols []corev1.Volume
	for _, v := range r.Volumes {
		name := "data-" + v.Name
		vols = append(vols, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: volumeName(r.App, v.Name)}}})
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: name, MountPath: v.Path})
	}
	for i, t := range r.Tmp {
		name := fmt.Sprintf("tmp-%d", i)
		// Every scratch directory is capped; together they also count
		// against the container's ephemeral-storage limit.
		vols = append(vols, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr.To(eph.DeepCopy())}}})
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

	if h := handler(r.Health, r.App); h != nil {
		interval := int32(r.IntervalSeconds)
		timeout := min(interval, 5)
		start := max((int32(r.StartSeconds)+interval-1)/interval, 1)
		c.StartupProbe = &corev1.Probe{ProbeHandler: *h, PeriodSeconds: interval, TimeoutSeconds: timeout, FailureThreshold: start}
		c.ReadinessProbe = &corev1.Probe{ProbeHandler: *h, PeriodSeconds: interval, TimeoutSeconds: timeout, FailureThreshold: 3}
		c.LivenessProbe = &corev1.Probe{ProbeHandler: *h, PeriodSeconds: interval, TimeoutSeconds: timeout, FailureThreshold: 3}
	}

	m := metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{AnnotConfigHash: configHash(r.InstallID, plain, secret)}}
	var hostUsers *bool
	if app.UserNamespaces {
		hostUsers = ptr.To(false)
	}
	return corev1.PodTemplateSpec{
		ObjectMeta: m,
		Spec: corev1.PodSpec{
			HostUsers:                    hostUsers,
			ServiceAccountName:           r.App,
			AutomountServiceAccountToken: ptr.To(false),
			EnableServiceLinks:           ptr.To(false),
			SecurityContext:              podSecurity(r),
			Containers:                   []corev1.Container{c},
			Volumes:                      vols,
		},
	}, nil
}

// handler is the probe of a health check. An HTTP check names the app
// (its Service's name, the host the bootstrap's requests carry too) in
// its Host header: without one the kubelet sends the pod's address, which
// an app that checks the Host header (Django's ALLOWED_HOSTS, for one)
// refuses, so the app never became ready.
func handler(h recipes.Health, app string) *corev1.ProbeHandler {
	switch {
	case h.HTTP != nil:
		return &corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: h.HTTP.Path, Port: intstr.FromString(h.HTTP.Port),
			HTTPHeaders: []corev1.HTTPHeader{{Name: "Host", Value: app}}}}
	case h.TCP != nil:
		return &corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromString(h.TCP.Port)}}
	case len(h.Exec) > 0:
		return &corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: h.Exec}}
	}
	return nil
}

// rollout is the Argo Rollout for blue/green: the new version starts behind
// <app>-preview, is promoted to <app> once healthy, and the old one stays
// recipes.ScaleDownDelaySeconds for requests in flight to finish.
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
				"previewService":        previewName(r.App),
				"autoPromotionEnabled":  true,
				"scaleDownDelaySeconds": int64(recipes.ScaleDownDelaySeconds),
				// Keep at most one old version scaled up. The quota has
				// room for two copies (footprint), so a release within the
				// delay waits at most that long for the old one to go.
				"scaleDownDelayRevisionLimit": int64(1),
			}},
		},
	}}, nil
}

// footprint is what one app may use at most: during a blue/green switch
// two copies run.
func footprint(r *recipes.Resolved) (cpu, mem, eph, storage resource.Quantity, pods, pvcs int64, err error) {
	c, err := resource.ParseQuantity(r.CPU)
	if err != nil {
		return
	}
	m, err := resource.ParseQuantity(r.Memory)
	if err != nil {
		return
	}
	e, err := resource.ParseQuantity(r.Ephemeral)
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
		eph.Add(e)
	}
	for _, v := range r.Volumes {
		q, perr := resource.ParseQuantity(v.Size)
		if perr != nil {
			err = perr
			return
		}
		storage.Add(q)
	}
	return cpu, mem, eph, storage, copies, int64(len(r.Volumes)), nil
}

// quota caps the namespace at what the app and its dependencies need, and
// the LimitRange caps any one container at the v1 bounds.
func quota(r *recipes.Resolved, deps []*recipes.Resolved, labels map[string]string) (*corev1.ResourceQuota, *corev1.LimitRange, error) {
	var cpu, mem, eph, storage resource.Quantity
	var pods, pvcs int64
	for _, x := range append([]*recipes.Resolved{r}, deps...) {
		c, m, e, s, p, v, err := footprint(x)
		if err != nil {
			return nil, nil, fmt.Errorf("quota for %s: %v", x.App, err)
		}
		cpu.Add(c)
		mem.Add(m)
		eph.Add(e)
		storage.Add(s)
		pods += p
		pvcs += v
	}
	hard := corev1.ResourceList{
		corev1.ResourceRequestsCPU:              cpu,
		corev1.ResourceLimitsCPU:                cpu.DeepCopy(),
		corev1.ResourceRequestsMemory:           mem,
		corev1.ResourceLimitsMemory:             mem.DeepCopy(),
		corev1.ResourceRequestsEphemeralStorage: eph,
		corev1.ResourceLimitsEphemeralStorage:   eph.DeepCopy(),
		corev1.ResourceRequestsStorage:          storage,
		corev1.ResourcePods:                     *resource.NewQuantity(pods, resource.DecimalSI),
		corev1.ResourcePersistentVolumeClaims:   *resource.NewQuantity(pvcs, resource.DecimalSI),
	}
	q := &corev1.ResourceQuota{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ResourceQuota"},
		ObjectMeta: meta(QuotaName, r.Namespace, labels),
		Spec:       corev1.ResourceQuotaSpec{Hard: hard},
	}
	keepIORoom(q, pvcs)
	return q, limitRange(r.Namespace, labels), nil
}

// keepIORoom adds room for one backup I/O pod (internal/backup/iopod) to
// a namespace quota whose apps have volumes: the pod that reads or
// restores their files runs in the namespace, beside the app, and would
// not fit a quota sized exactly to the app. The room is one small pod,
// so the quota still caps the namespace close to what the app needs. A
// namespace without volumes has no files to back up and gets no room.
func keepIORoom(q *corev1.ResourceQuota, pvcs int64) {
	if pvcs == 0 {
		return
	}
	iopod.AddRoom(q.Spec.Hard, iopod.Room(iopod.Resources()))
	q.Annotations = map[string]string{iopod.RoomAnnotation: iopod.RoomValue}
}

// limitRange caps any one container in ns at the v1 bounds.
func limitRange(ns string, labels map[string]string) *corev1.LimitRange {
	return &corev1.LimitRange{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "LimitRange"},
		ObjectMeta: meta(QuotaName, ns, labels),
		Spec: corev1.LimitRangeSpec{Limits: []corev1.LimitRangeItem{{
			Type: corev1.LimitTypeContainer,
			Max: corev1.ResourceList{corev1.ResourceCPU: recipes.MaxCPU, corev1.ResourceMemory: recipes.MaxMemory,
				corev1.ResourceEphemeralStorage: recipes.MaxEphemeral},
			Default: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi"),
				corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
			DefaultRequest: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi"),
				corev1.ResourceEphemeralStorage: resource.MustParse("1Gi")},
		}}},
	}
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
