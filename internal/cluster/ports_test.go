package cluster

import (
	"context"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/hatch-work/hatchyard/internal/ports"
)

func ipGatewayOpts(listen string) GatewayOpts {
	o := testGatewayOpts()
	o.Domain, o.IP, o.Listen = "", "203.0.113.10", listen
	return o
}

func envOf(c corev1.Container) map[string]string {
	out := map[string]string{}
	for _, e := range c.Env {
		out[e.Name] = e.Value
	}
	return out
}

// IP mode: no Ingress (so no certificates and no https redirect), the
// gateway's setup listener, and the forwarder with every limit but the
// host network.
func TestGatewayManifestsIPMode(t *testing.T) {
	docs, order := gatewayDocs(t, ipGatewayOpts("local"))
	for _, k := range order {
		if strings.HasPrefix(k, "Ingress/") {
			t.Fatalf("IP mode made an Ingress: %v", order)
		}
	}
	for k, raw := range docs {
		if strings.Contains(string(raw), "letsencrypt") || strings.Contains(string(raw), "certresolver") || strings.Contains(string(raw), "redirect") {
			t.Fatalf("%s mentions certificates or a redirect:\n%s", k, raw)
		}
	}

	var dep appsv1.Deployment
	decodeDoc(t, docs, "Deployment/hatchyard-gateway", &dep)
	env := envOf(dep.Spec.Template.Spec.Containers[0])
	if _, ok := env["HATCHYARD_DOMAIN"]; ok {
		t.Fatal("IP mode set HATCHYARD_DOMAIN")
	}
	if env["HATCHYARD_IP"] != "203.0.113.10" || env["HATCHYARD_SETUP_LISTEN"] != ":8081" || env["HATCHYARD_SETUP_URL"] != "http://127.0.0.1:8081" {
		t.Fatalf("env %v", env)
	}
	var svc corev1.Service
	decodeDoc(t, docs, "Service/hatchyard", &svc)
	if len(svc.Spec.Ports) != 2 || svc.Spec.Ports[1].Port != 8081 || svc.Spec.Ports[1].TargetPort.IntVal != 8081 {
		t.Fatalf("service ports %+v", svc.Spec.Ports)
	}

	var ns corev1.Namespace
	decodeDoc(t, docs, "Namespace/hatchyard-ports", &ns)
	if ns.Labels["pod-security.kubernetes.io/enforce"] != "privileged" {
		t.Fatalf("namespace labels %v", ns.Labels)
	}
	var fwd appsv1.Deployment
	decodeDoc(t, docs, "Deployment/hatchyard-ports", &fwd)
	spec := fwd.Spec.Template.Spec
	if !spec.HostNetwork || spec.DNSPolicy != corev1.DNSClusterFirstWithHostNet || spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken {
		t.Fatalf("pod spec %+v", spec)
	}
	if spec.HostPID || spec.HostIPC || fwd.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatalf("pod spec %+v", spec)
	}
	c := spec.Containers[0]
	sc := c.SecurityContext
	if sc == nil || !*sc.RunAsNonRoot || *sc.RunAsUser == 0 || !*sc.ReadOnlyRootFilesystem || *sc.AllowPrivilegeEscalation || *sc.Privileged ||
		len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" || len(sc.Capabilities.Add) != 0 || sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("container security %+v", sc)
	}
	if strings.Join(c.Command, " ") != "/usr/local/bin/hatchyard" || strings.Join(c.Args, " ") != "ports serve --bind 127.0.0.1 --table /etc/hatchyard-ports/ports" || len(c.Ports) != 0 {
		t.Fatalf("args %v ports %v", c.Args, c.Ports)
	}
	var sa corev1.ServiceAccount
	decodeDoc(t, docs, "ServiceAccount/hatchyard-ports", &sa)
	if sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
		t.Fatal("the forwarder's service account mounts a token")
	}

	// The gateway may get and update the one table, and nothing else.
	var role rbacv1.Role
	decodeDoc(t, docs, "Role/hatchyard-gateway-ports", &role)
	if len(role.Rules) != 1 || strings.Join(role.Rules[0].Resources, ",") != "configmaps" ||
		strings.Join(role.Rules[0].ResourceNames, ",") != "ports" || strings.Join(role.Rules[0].Verbs, ",") != "get,update" {
		t.Fatalf("role %+v", role.Rules)
	}
	var rb rbacv1.RoleBinding
	decodeDoc(t, docs, "RoleBinding/hatchyard-gateway-ports", &rb)
	if rb.Namespace != "hatchyard-ports" || len(rb.Subjects) != 1 || rb.Subjects[0].Name != "hatchyard-gateway" || rb.Subjects[0].Namespace != "hatchyard" {
		t.Fatalf("binding %+v", rb)
	}
	// The forwarder's namespace comes before its objects.
	nsAt, depAt := -1, -1
	for i, k := range order {
		switch k {
		case "Namespace/hatchyard-ports":
			nsAt = i
		case "Deployment/hatchyard-ports":
			depAt = i
		}
	}
	if nsAt < 0 || nsAt > depAt {
		t.Fatalf("order %v", order)
	}
}

func TestGatewayManifestsIPModePublic(t *testing.T) {
	docs, _ := gatewayDocs(t, ipGatewayOpts("public"))
	var fwd, gw appsv1.Deployment
	decodeDoc(t, docs, "Deployment/hatchyard-ports", &fwd)
	decodeDoc(t, docs, "Deployment/hatchyard-gateway", &gw)
	if got := strings.Join(fwd.Spec.Template.Spec.Containers[0].Args, " "); got != "ports serve --bind 203.0.113.10 --table /etc/hatchyard-ports/ports" {
		t.Fatalf("args %q", got)
	}
	if env := envOf(gw.Spec.Template.Spec.Containers[0]); env["HATCHYARD_SETUP_URL"] != "http://203.0.113.10:8081" {
		t.Fatalf("env %v", env)
	}
}

func TestGatewayManifestsIPModeRefusals(t *testing.T) {
	for name, o := range map[string]GatewayOpts{
		"both":          func() GatewayOpts { o := ipGatewayOpts("local"); o.Domain = "example.com"; return o }(),
		"every address": func() GatewayOpts { o := ipGatewayOpts("local"); o.IP = "0.0.0.0"; return o }(),
		"bad listen":    ipGatewayOpts("all"),
		"listen domain": func() GatewayOpts { o := testGatewayOpts(); o.Listen = "public"; return o }(),
	} {
		if _, err := GatewayManifests(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Domain mode keeps its Ingress and makes nothing of IP mode.
func TestGatewayManifestsDomainModeUnchanged(t *testing.T) {
	docs, order := gatewayDocs(t, testGatewayOpts())
	var ing networkingv1.Ingress
	decodeDoc(t, docs, "Ingress/hatchyard", &ing)
	for _, k := range order {
		if strings.Contains(k, "hatchyard-ports") {
			t.Fatalf("domain mode made %s", k)
		}
	}
	var dep appsv1.Deployment
	decodeDoc(t, docs, "Deployment/hatchyard-gateway", &dep)
	env := envOf(dep.Spec.Template.Spec.Containers[0])
	if env["HATCHYARD_DOMAIN"] != "example.com" || env["HATCHYARD_IP"] != "" || env["HATCHYARD_SETUP_LISTEN"] != "" {
		t.Fatalf("env %v", env)
	}
}

func TestEnsurePortTableKeepsOtherLines(t *testing.T) {
	ctx := context.Background()
	typed := fake.NewClientset()
	k := newKube(typed, nil, nil)
	if err := k.ensurePortTable(ctx, fixedDoors()); err != nil {
		t.Fatal(err)
	}
	cm, err := typed.CoreV1().ConfigMaps(ports.Namespace).Get(ctx, ports.TableConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := ports.Parse(cm.Data[ports.TableKey])
	if err != nil || len(got) != 2 || got[0].Port != 8080 || got[0].Target != "hatchyard.hatchyard.svc.cluster.local:80" ||
		got[1].Port != 8081 || !got[1].Proxy || got[1].Target != "hatchyard.hatchyard.svc.cluster.local:8081" {
		t.Fatalf("table %+v %v", got, err)
	}
	// An app's line the gateway wrote stays when up runs again.
	app := ports.Entry{Port: 9000, Target: "web.app-blog.svc.cluster.local:80", Owner: "app/0123/http"}
	cm.Data[ports.TableKey] = ports.Render(append(got, app))
	if _, err := typed.CoreV1().ConfigMaps(ports.Namespace).Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := k.ensurePortTable(ctx, fixedDoors()); err != nil {
		t.Fatal(err)
	}
	cm, _ = typed.CoreV1().ConfigMaps(ports.Namespace).Get(ctx, ports.TableConfigMap, metav1.GetOptions{})
	if !strings.Contains(cm.Data[ports.TableKey], app.String()) {
		t.Fatalf("the app's line was lost:\n%s", cm.Data[ports.TableKey])
	}
}

func fakeProbe(routeLocalnet map[string]string, rules string, rulesErr error) loopbackProbe {
	return loopbackProbe{
		glob: func(string) ([]string, error) {
			var out []string
			for f := range routeLocalnet {
				out = append(out, f)
			}
			return out, nil
		},
		readFile: func(p string) ([]byte, error) { return []byte(routeLocalnet[p] + "\n"), nil },
		rules:    func(context.Context) (string, error) { return rules, rulesErr },
	}
}

// What kube-proxy (iptables mode) writes for localhost NodePorts.
const kubeProxyRules = `*filter
:INPUT ACCEPT [0:0]
:KUBE-FIREWALL - [0:0]
-A INPUT -j KUBE-FIREWALL
-A KUBE-FIREWALL ! -s 127.0.0.0/8 -d 127.0.0.0/8 -m comment --comment "block incoming localnet connections" -m conntrack ! --ctstate RELATED,ESTABLISHED,DNAT -j DROP
COMMIT
`

func TestLoopbackGuard(t *testing.T) {
	ctx := context.Background()
	off := map[string]string{"/proc/sys/net/ipv4/conf/all/route_localnet": "0", "/proc/sys/net/ipv4/conf/eth0/route_localnet": "0"}
	on := map[string]string{"/proc/sys/net/ipv4/conf/all/route_localnet": "0", "/proc/sys/net/ipv4/conf/eth0/route_localnet": "1"}
	// route_localnet off everywhere: the kernel drops it; no rule needed.
	if err := fakeProbe(off, "", errors.New("never asked")).check(ctx); err != nil {
		t.Fatalf("off: %v", err)
	}
	if err := fakeProbe(on, kubeProxyRules, nil).check(ctx); err != nil {
		t.Fatalf("kube-proxy's rule: %v", err)
	}
	if err := fakeProbe(on, "-A INPUT ! -s 127.0.0.0/8 -d 127.0.0.0/8 -j DROP\n", nil).check(ctx); err != nil {
		t.Fatalf("the documented rule: %v", err)
	}
	for name, rules := range map[string]string{
		"none":            "*filter\nCOMMIT\n",
		"chain not used":  strings.Replace(kubeProxyRules, "-A INPUT -j KUBE-FIREWALL\n", "", 1),
		"accept not drop": strings.Replace(kubeProxyRules, "-j DROP", "-j ACCEPT", 1),
		"not negated":     strings.Replace(kubeProxyRules, "! -s 127.0.0.0/8", "-s 127.0.0.0/8", 1),
	} {
		if err := fakeProbe(on, rules, nil).check(ctx); !errors.Is(err, ErrNoLoopbackGuard) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := fakeProbe(on, "", errors.New("no iptables")).check(ctx); err == nil || errors.Is(err, ErrNoLoopbackGuard) {
		t.Fatalf("a failed read: %v", err)
	}
	if err := fakeProbe(nil, "", nil).check(ctx); err == nil {
		t.Fatal("no /proc was taken as safe")
	}
	// wait gives up after its time with the plain reason.
	if err := fakeProbe(on, "", nil).wait(ctx, 30e6, 10e6); !errors.Is(err, ErrNoLoopbackGuard) {
		t.Fatalf("wait: %v", err)
	}
}
