// Package podsecurity checks a pod spec against the rules every pod
// Hatchyard runs must meet: pod security baseline, plus our own hardening.
// Bundle tests and the recipe generator's tests share it.
package podsecurity

import (
	"fmt"
	"strings"
)

// Options relax the checks where a caller has a reason.
type Options struct {
	// AllowRoot accepts a pod that may run as uid 0 (baseline allows it;
	// recipes say so with run.user: 0).
	AllowRoot bool
	// KeepDefaultCaps accepts a container that drops nothing (kaniko).
	KeepDefaultCaps bool
	// AllowedAdds are the capabilities a container may add.
	AllowedAdds []string
}

// Check returns one message per broken rule in spec, a pod spec decoded
// into plain maps (as from YAML or unstructured). The rules: no host
// namespaces, no hostPath, images pinned by digest, no privileged
// containers, allowPrivilegeEscalation false, capabilities drop ALL and add
// only AllowedAdds, seccomp RuntimeDefault, and non-root unless AllowRoot.
func Check(spec map[string]any, o Options) []string {
	var out []string
	bad := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	if spec["hostNetwork"] == true || spec["hostPID"] == true || spec["hostIPC"] == true {
		bad("host namespaces are not allowed")
	}
	for _, v := range List(spec["volumes"]) {
		if m, ok := v.(map[string]any); ok && m["hostPath"] != nil {
			bad("hostPath volumes are not allowed")
		}
	}
	psc, _ := spec["securityContext"].(map[string]any)
	seccompOK := Nested(psc, "seccompProfile", "type") == "RuntimeDefault"
	containers := append(List(spec["initContainers"]), List(spec["containers"])...)
	for _, c := range containers {
		ct, _ := c.(map[string]any)
		name, _ := ct["name"].(string)
		image, _ := ct["image"].(string)
		if !strings.Contains(image, "@sha256:") {
			bad("container %s image %q is not pinned by digest", name, image)
		}
		sc, _ := ct["securityContext"].(map[string]any)
		if sc["privileged"] == true {
			bad("container %s is privileged", name)
		}
		if sc["allowPrivilegeEscalation"] != false {
			bad("container %s must set allowPrivilegeEscalation: false", name)
		}
		drops := List(Nested(sc, "capabilities", "drop"))
		if !o.KeepDefaultCaps && (len(drops) != 1 || drops[0] != "ALL") {
			bad("container %s must drop ALL capabilities", name)
		}
		for _, a := range List(Nested(sc, "capabilities", "add")) {
			s, _ := a.(string)
			ok := false
			for _, allowed := range o.AllowedAdds {
				ok = ok || s == allowed
			}
			if !ok {
				bad("container %s adds capability %v", name, a)
			}
		}
		if !seccompOK && Nested(sc, "seccompProfile", "type") != "RuntimeDefault" {
			bad("container %s has no RuntimeDefault seccomp profile", name)
		}
		nonRoot := psc["runAsNonRoot"] == true || sc["runAsNonRoot"] == true
		if !nonRoot && asInt(sc["runAsUser"]) == 0 && asInt(psc["runAsUser"]) == 0 && !o.AllowRoot {
			bad("container %s may run as root", name)
		}
	}
	return out
}

// PodSpec returns the pod spec of a Pod, Job, CronJob, Deployment,
// ReplicaSet, StatefulSet, DaemonSet or Argo Rollout, or nil.
func PodSpec(doc map[string]any) map[string]any {
	s, _ := Nested(podTemplate(doc), "spec").(map[string]any)
	return s
}

// PodMeta returns the pod metadata of the same kinds as PodSpec (the
// Pod's own, or its template's), or nil.
func PodMeta(doc map[string]any) map[string]any {
	m, _ := Nested(podTemplate(doc), "metadata").(map[string]any)
	return m
}

// podTemplate is the part of doc that holds a pod's metadata and spec.
func podTemplate(doc map[string]any) any {
	switch doc["kind"] {
	case "Pod":
		return doc
	case "Job", "Deployment", "ReplicaSet", "StatefulSet", "DaemonSet", "Rollout":
		return Nested(doc, "spec", "template")
	case "CronJob":
		return Nested(doc, "spec", "jobTemplate", "spec", "template")
	}
	return nil
}

// Nested walks map keys.
func Nested(m any, path ...string) any {
	cur := m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}

// List is v as a list, or nil.
func List(v any) []any {
	l, _ := v.([]any)
	return l
}

func asInt(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}
