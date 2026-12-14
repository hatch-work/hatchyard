package podsecurity

import (
	"fmt"
	"slices"
)

// RestrictedLevel is the Kubernetes pod security level a template
// install's namespace enforces; Restricted checks a pod spec against it.
// BaselineLevel is the level below it.
const (
	RestrictedLevel = "restricted"
	BaselineLevel   = "baseline"
)

// The values the restricted level allows, from the Pod Security Standards.
var (
	// restrictedVolumes are the only volume types restricted allows.
	restrictedVolumes = []string{"configMap", "csi", "downwardAPI", "emptyDir", "ephemeral", "persistentVolumeClaim", "projected", "secret"}
	// restrictedAdds is the only capability restricted lets a container add.
	restrictedAdds = []string{"NET_BIND_SERVICE"}
	// safeSysctls are the sysctls baseline allows.
	safeSysctls = []string{"kernel.shm_rmid_forced", "net.ipv4.ip_local_port_range", "net.ipv4.ip_unprivileged_port_start",
		"net.ipv4.tcp_syncookies", "net.ipv4.ping_group_range", "net.ipv4.ip_local_reserved_ports", "net.ipv4.tcp_keepalive_time",
		"net.ipv4.tcp_fin_timeout", "net.ipv4.tcp_keepalive_intvl", "net.ipv4.tcp_keepalive_probes"}
	// seLinuxTypes are the SELinux types baseline allows ("" too).
	seLinuxTypes = []string{"", "container_t", "container_init_t", "container_kvm_t", "container_engine_t"}
	// strictProfiles are the seccomp and AppArmor profile types restricted
	// allows.
	strictProfiles = []string{"RuntimeDefault", "Localhost"}
)

// Restricted returns one plain message per rule of the Kubernetes pod
// security level restricted (baseline's rules included) that spec, a pod
// spec decoded into plain maps, breaks: each names the container and the
// setting to change. Unlike Check it does not ask for images pinned by
// digest: it is what the cluster itself would refuse.
func Restricted(spec map[string]any) []string {
	var out []string
	bad := func(format string, a ...any) { out = append(out, fmt.Sprintf(format, a...)) }
	for _, k := range []string{"hostNetwork", "hostPID", "hostIPC"} {
		if spec[k] == true {
			bad("the pod must not set %s: true", k)
		}
	}
	for _, v := range List(spec["volumes"]) {
		m, _ := v.(map[string]any)
		name, _ := m["name"].(string)
		for k := range m {
			if k != "name" && !slices.Contains(restrictedVolumes, k) {
				bad("volume %s is a %s volume; only %v volumes are allowed", name, k, restrictedVolumes)
			}
		}
	}
	psc, _ := spec["securityContext"].(map[string]any)
	if Nested(psc, "windowsOptions", "hostProcess") == true {
		bad("the pod must not set windowsOptions.hostProcess")
	}
	for _, s := range List(psc["sysctls"]) {
		if n, _ := Nested(s, "name").(string); !slices.Contains(safeSysctls, n) {
			bad("the pod sets sysctl %s, which is not allowed", n)
		}
	}
	if t, _ := Nested(psc, "seccompProfile", "type").(string); t != "" && !slices.Contains(strictProfiles, t) {
		bad("the pod's seccompProfile type must be RuntimeDefault, not %s", t)
	}
	if t, _ := Nested(psc, "appArmorProfile", "type").(string); t != "" && !slices.Contains(strictProfiles, t) {
		bad("the pod's appArmorProfile type must be RuntimeDefault, not %s", t)
	}
	out = append(out, seLinux("the pod", psc)...)
	if asInt(psc["runAsUser"]) == 0 && psc["runAsUser"] != nil {
		bad("the pod must not set runAsUser: 0 (root)")
	}
	podNonRoot := psc["runAsNonRoot"] == true
	podSeccomp := Nested(psc, "seccompProfile", "type") != nil

	containers := slices.Concat(List(spec["initContainers"]), List(spec["containers"]), List(spec["ephemeralContainers"]))
	for _, c := range containers {
		ct, _ := c.(map[string]any)
		name, _ := ct["name"].(string)
		who := "container " + name
		sc, _ := ct["securityContext"].(map[string]any)
		for _, p := range List(ct["ports"]) {
			if asInt(Nested(p, "hostPort")) != 0 {
				bad("%s must not set a hostPort", who)
			}
		}
		if sc["privileged"] == true {
			bad("%s must not be privileged", who)
		}
		if Nested(sc, "windowsOptions", "hostProcess") == true {
			bad("%s must not set windowsOptions.hostProcess", who)
		}
		if pm, _ := sc["procMount"].(string); pm != "" && pm != "Default" {
			bad("%s must not set procMount: %s", who, pm)
		}
		if sc["allowPrivilegeEscalation"] != false {
			bad("%s must set securityContext.allowPrivilegeEscalation: false", who)
		}
		if drops := List(Nested(sc, "capabilities", "drop")); !slices.Contains(drops, any("ALL")) {
			bad("%s must drop ALL capabilities (securityContext.capabilities.drop: [ALL])", who)
		}
		for _, a := range List(Nested(sc, "capabilities", "add")) {
			if s, _ := a.(string); !slices.Contains(restrictedAdds, s) {
				bad("%s adds capability %v; only NET_BIND_SERVICE may be added", who, a)
			}
		}
		switch nr, set := sc["runAsNonRoot"]; {
		case set && nr != true:
			bad("%s must not set runAsNonRoot: false", who)
		case !set && !podNonRoot:
			bad("%s must set securityContext.runAsNonRoot: true", who)
		}
		if sc["runAsUser"] != nil && asInt(sc["runAsUser"]) == 0 {
			bad("%s must not set runAsUser: 0 (root)", who)
		}
		switch t, _ := Nested(sc, "seccompProfile", "type").(string); {
		case t != "" && !slices.Contains(strictProfiles, t):
			bad("%s's seccompProfile type must be RuntimeDefault, not %s", who, t)
		case t == "" && !podSeccomp:
			bad("%s must set securityContext.seccompProfile.type: RuntimeDefault", who)
		}
		if t, _ := Nested(sc, "appArmorProfile", "type").(string); t != "" && !slices.Contains(strictProfiles, t) {
			bad("%s's appArmorProfile type must be RuntimeDefault, not %s", who, t)
		}
		out = append(out, seLinux(who, sc)...)
	}
	return out
}

// seLinux checks the seLinuxOptions of a pod or container security
// context against baseline.
func seLinux(who string, sc map[string]any) []string {
	o, _ := sc["seLinuxOptions"].(map[string]any)
	if o == nil {
		return nil
	}
	var out []string
	if t, _ := o["type"].(string); !slices.Contains(seLinuxTypes, t) {
		out = append(out, fmt.Sprintf("%s sets SELinux type %s, which is not allowed", who, t))
	}
	for _, k := range []string{"user", "role"} {
		if v, _ := o[k].(string); v != "" {
			out = append(out, fmt.Sprintf("%s must not set an SELinux %s", who, k))
		}
	}
	return out
}
