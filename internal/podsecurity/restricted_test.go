package podsecurity

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const goodPod = `
securityContext:
  runAsNonRoot: true
  runAsUser: 10001
  seccompProfile: { type: RuntimeDefault }
containers:
  - name: web
    image: registry.example.com/web:1
    ports: [{ containerPort: 8080 }]
    securityContext:
      allowPrivilegeEscalation: false
      capabilities: { drop: [ALL], add: [NET_BIND_SERVICE] }
volumes:
  - { name: tmp, emptyDir: {} }
  - { name: data, persistentVolumeClaim: { claimName: data } }
`

func spec(t *testing.T, y string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := yaml.Unmarshal([]byte(y), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRestricted(t *testing.T) {
	if got := Restricted(spec(t, goodPod)); len(got) != 0 {
		t.Fatalf("a restricted pod is refused: %v", got)
	}
	cases := map[string]struct{ from, to, want string }{
		"no runAsNonRoot":   {"  runAsNonRoot: true\n", "", "container web must set securityContext.runAsNonRoot: true"},
		"root user":         {"runAsUser: 10001", "runAsUser: 0", "the pod must not set runAsUser: 0 (root)"},
		"escalation":        {"allowPrivilegeEscalation: false", "allowPrivilegeEscalation: true", "container web must set securityContext.allowPrivilegeEscalation: false"},
		"caps kept":         {"drop: [ALL], ", "", "container web must drop ALL capabilities"},
		"a cap added":       {"add: [NET_BIND_SERVICE]", "add: [NET_ADMIN]", "adds capability NET_ADMIN"},
		"no seccomp":        {"  seccompProfile: { type: RuntimeDefault }\n", "", "container web must set securityContext.seccompProfile.type: RuntimeDefault"},
		"unconfined":        {"type: RuntimeDefault", "type: Unconfined", "the pod's seccompProfile type must be RuntimeDefault, not Unconfined"},
		"hostPath":          {"emptyDir: {}", "hostPath: { path: /x }", "volume tmp is a hostPath volume"},
		"hostPort":          {"containerPort: 8080", "containerPort: 8080, hostPort: 80", "container web must not set a hostPort"},
		"host network":      {"securityContext:\n  runAsNonRoot", "hostNetwork: true\nsecurityContext:\n  runAsNonRoot", "the pod must not set hostNetwork: true"},
		"privileged":        {"allowPrivilegeEscalation: false", "allowPrivilegeEscalation: false\n      privileged: true", "container web must not be privileged"},
		"selinux user":      {"seccompProfile: { type: RuntimeDefault }", "seccompProfile: { type: RuntimeDefault }\n  seLinuxOptions: { user: system_u }", "the pod must not set an SELinux user"},
		"unsafe sysctl":     {"seccompProfile: { type: RuntimeDefault }", "seccompProfile: { type: RuntimeDefault }\n  sysctls: [{ name: kernel.msgmax, value: \"1\" }]", "sysctl kernel.msgmax"},
		"container nonroot": {"allowPrivilegeEscalation: false", "allowPrivilegeEscalation: false\n      runAsNonRoot: false", "container web must not set runAsNonRoot: false"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			y := strings.Replace(goodPod, c.from, c.to, 1)
			if y == goodPod {
				t.Fatal("the case changed nothing")
			}
			got := strings.Join(Restricted(spec(t, y)), "\n")
			if !strings.Contains(got, c.want) {
				t.Fatalf("got %q, want %q", got, c.want)
			}
		})
	}
}
