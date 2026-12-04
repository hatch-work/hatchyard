package generate

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/hatch-work/hatchyard/internal/recipes"
)

// podSecurity is the pod-level security context. Every pod gets seccomp
// RuntimeDefault. A recipe with a non-zero uid runs as that uid and group,
// must not run as root, and owns its volumes through fsGroup. uid 0 is
// allowed (pod security baseline allows it) and shown as "runs as root".
func podSecurity(r *recipes.Resolved) *corev1.PodSecurityContext {
	sc := &corev1.PodSecurityContext{
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if r.User != 0 {
		sc.RunAsNonRoot = ptr.To(true)
		sc.RunAsUser = ptr.To(r.User)
		sc.RunAsGroup = ptr.To(r.User)
		sc.FSGroup = ptr.To(r.User)
		sc.FSGroupChangePolicy = ptr.To(corev1.FSGroupChangeOnRootMismatch)
	}
	return sc
}

// containerSecurity is the container-level security context: never
// privileged, no privilege escalation, every capability dropped, and the
// root filesystem read-only when the recipe says readOnlyRoot. The only
// capability ever added is NET_BIND_SERVICE, for a root program on a port
// below 1024. A non-root program could not use it anyway (no privilege
// escalation and no ambient capabilities), so it does not get it.
func containerSecurity(r *recipes.Resolved) *corev1.SecurityContext {
	caps := &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
	for _, p := range r.Ports {
		if p.Port < 1024 && r.User == 0 {
			caps.Add = []corev1.Capability{"NET_BIND_SERVICE"}
			break
		}
	}
	sc := &corev1.SecurityContext{
		Privileged:               ptr.To(false),
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(r.ReadOnlyRoot),
		Capabilities:             caps,
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
	if r.User != 0 {
		sc.RunAsNonRoot = ptr.To(true)
	}
	return sc
}
