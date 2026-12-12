//go:build live

// The firewall live test checks, on a real server where hatchyard up
// installed k3s, that the Kubernetes ports are closed to other machines
// while the server itself and its pods still reach them
// (internal/cluster/firewall.go). "Another machine" is a network namespace
// on the server, joined to it by a veth pair with addresses of its own
// (198.51.100.0/30), that connects to the server's main address: to the
// firewall it is traffic from outside, on an interface that is not lo.
// It also checks that a pod cannot reach the cloud metadata service
// (169.254.169.254), even with a NetworkPolicy that allows all its
// outgoing traffic, while the server itself still can when the cloud has
// one.
// It needs root, Linux, iproute2, bash, and the server's k3s; it pulls
// curlimages/curl. Run it by hand on a throwaway server:
//
//	sudo HATCHYARD_LIVE_FIREWALL=1 go test -tags live -run '^TestLiveFirewall$' ./internal/livetest/ -v
package livetest

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/config"
)

const (
	fwNetns   = "hy-fw-live"
	fwHostEnd = "hyfw0"
	fwNsEnd   = "hyfw1"
	fwHostIP  = "198.51.100.1"
	fwNsIP    = "198.51.100.2"
	fwPodNS   = "hy-fw-live"
)

func TestLiveFirewall(t *testing.T) {
	if os.Getenv("HATCHYARD_LIVE_FIREWALL") != "1" {
		t.Skip("set HATCHYARD_LIVE_FIREWALL=1 to run the firewall live test (root, Linux, a server where hatchyard up installed k3s)")
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("the firewall live test needs Linux and root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	sh := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	kubectl := func(args ...string) string {
		t.Helper()
		return sh("k3s", append([]string{"kubectl", "--kubeconfig", cluster.K3sKubeconfig}, args...)...)
	}

	// 1. The rules are in place and kept after a restart.
	var allow []string
	if in, err := config.LoadInstall(config.Dir()); err == nil {
		allow = in.FirewallAllow
	}
	if err := cluster.NewHostFirewall(config.Dir(), allow).Check(ctx); err != nil {
		t.Fatalf("the firewall is not in place: %v", err)
	}

	// The server's main address: the source of its default route.
	nodeIP := ""
	f := strings.Fields(sh("ip", "-4", "route", "get", "192.0.2.1"))
	for i := 0; i+1 < len(f); i++ {
		if f[i] == "src" {
			nodeIP = f[i+1]
		}
	}
	if nodeIP == "" {
		t.Fatal("could not tell the server's main address from: ip -4 route get 192.0.2.1")
	}
	t.Logf("server address %s", nodeIP)

	// dial reports whether a TCP connection to ip:port opens, from the
	// namespace when inNS.
	dial := func(inNS bool, ip string, port int) bool {
		args := []string{"timeout", "5", "bash", "-c", fmt.Sprintf("exec 3<>/dev/tcp/%s/%d", ip, port)}
		if inNS {
			args = append([]string{"ip", "netns", "exec", fwNetns}, args...)
		}
		return exec.CommandContext(ctx, args[0], args[1:]...).Run() == nil
	}

	// 2. The server itself reaches its own ports on its main address (the
	// path hostNetwork pods take).
	for _, port := range []int{6443, 10250} {
		if !dial(false, nodeIP, port) {
			t.Fatalf("the server cannot reach its own port %d on %s", port, nodeIP)
		}
	}

	// 3. Another machine.
	exec.Command("ip", "netns", "del", fwNetns).Run()
	exec.Command("ip", "link", "del", fwHostEnd).Run()
	sh("ip", "netns", "add", fwNetns)
	t.Cleanup(func() {
		exec.Command("ip", "netns", "del", fwNetns).Run()
		exec.Command("ip", "link", "del", fwHostEnd).Run()
	})
	sh("ip", "link", "add", fwHostEnd, "type", "veth", "peer", "name", fwNsEnd)
	sh("ip", "link", "set", fwNsEnd, "netns", fwNetns)
	sh("ip", "addr", "add", fwHostIP+"/30", "dev", fwHostEnd)
	sh("ip", "link", "set", fwHostEnd, "up")
	sh("ip", "netns", "exec", fwNetns, "ip", "addr", "add", fwNsIP+"/30", "dev", fwNsEnd)
	sh("ip", "netns", "exec", fwNetns, "ip", "link", "set", fwNsEnd, "up")
	sh("ip", "netns", "exec", fwNetns, "ip", "link", "set", "lo", "up")
	sh("ip", "netns", "exec", fwNetns, "ip", "route", "add", "default", "via", fwHostIP)

	// It reaches the server: port 443 (Traefik) answers, unless the server
	// is in IP mode, where 22 (SSH) stands in.
	open := 443
	if !dial(false, nodeIP, open) {
		open = 22
	}
	if !dial(true, nodeIP, open) {
		t.Fatalf("the other machine cannot reach port %d of the server, so the test proves nothing", open)
	}
	// And not the Kubernetes ports.
	for _, port := range []int{6443, 10250, 10256} {
		if dial(true, nodeIP, port) {
			t.Errorf("another machine reaches port %d of the server", port)
		}
	}

	// 4. Pods reach the API through the kubernetes service, from the pod
	// network and from the host network.
	exec.Command("k3s", "kubectl", "--kubeconfig", cluster.K3sKubeconfig, "delete", "namespace", fwPodNS, "--wait=true").Run()
	kubectl("create", "namespace", fwPodNS)
	t.Cleanup(func() {
		exec.Command("k3s", "kubectl", "--kubeconfig", cluster.K3sKubeconfig, "delete", "namespace", fwPodNS, "--wait=false").Run()
	})
	svc := kubectl("get", "service", "kubernetes", "-n", "default", "-o", "jsonpath={.spec.clusterIP}")
	for _, c := range []struct{ name, overrides string }{
		{"pod-network", `{"spec":{"automountServiceAccountToken":false}}`},
		{"host-network", `{"spec":{"hostNetwork":true,"automountServiceAccountToken":false}}`},
	} {
		code := kubectl("run", "fw-"+c.name, "-n", fwPodNS, "--image=curlimages/curl:8.11.1", "--restart=Never", "--rm", "-i", "--quiet",
			"--overrides="+c.overrides, "--command", "--",
			"curl", "-sk", "--max-time", "10", "-o", "/dev/null", "-w", "%{http_code}", "https://"+svc+"/version")
		// Any HTTP answer means the API was reached; with no credentials
		// it may be 401 or 403.
		if code != "200" && code != "401" && code != "403" {
			t.Errorf("a %s pod could not reach the API at %s: %q", c.name, svc, code)
		}
	}

	// 5. The cloud metadata service: the server reaches it, when the cloud
	// has one; a pod never does, not even one whose NetworkPolicy allows
	// all its outgoing traffic (kube-router then ACCEPTs it in FORWARD,
	// which the mangle table's drop does not depend on).
	const metadata = "http://169.254.169.254/"
	hc := &http.Client{Timeout: 5 * time.Second}
	// cloud-init names the cloud it found; one that is not a local or
	// container source has a metadata service.
	cloudID := ""
	if b, err := os.ReadFile("/run/cloud-init/cloud-id"); err == nil {
		cloudID = strings.TrimSpace(string(b))
	}
	hasMetadata := cloudID != "" && cloudID != "none" && cloudID != "lxd" && !strings.HasPrefix(cloudID, "nocloud")
	if resp, err := hc.Get(metadata); err == nil {
		resp.Body.Close()
		t.Logf("the server reaches the metadata service (HTTP %d)", resp.StatusCode)
	} else if hasMetadata {
		t.Errorf("the server (cloud %q) cannot reach its metadata service: %v", cloudID, err)
	} else {
		t.Logf("this server has no metadata service it can reach (%v); a pod's refusal below proves less", err)
	}
	policy := exec.CommandContext(ctx, "k3s", "kubectl", "--kubeconfig", cluster.K3sKubeconfig, "apply", "-n", fwPodNS, "-f", "-")
	policy.Stdin = strings.NewReader(`apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: all-egress
spec:
  podSelector: {}
  policyTypes: [Egress]
  egress:
    - to:
        - ipBlock:
            cidr: 0.0.0.0/0
`)
	if out, err := policy.CombinedOutput(); err != nil {
		t.Fatalf("kubectl apply the NetworkPolicy: %v\n%s", err, out)
	}
	// dropped counts the packets the metadata chains have dropped, so the
	// pod's failure is shown to be their work and not, say, a server with
	// no metadata service.
	dropped := func() int64 {
		t.Helper()
		var n int64
		for _, chain := range []string{cluster.MetadataChain, cluster.MetadataForwardChain} {
			for _, line := range strings.Split(sh("iptables", "-w", "-t", "mangle", "-L", chain, "-v", "-x", "-n"), "\n") {
				f := strings.Fields(line)
				if len(f) > 2 && f[2] == "DROP" {
					var pkts int64
					if _, err := fmt.Sscan(f[0], &pkts); err == nil {
						n += pkts
					}
				}
			}
		}
		return n
	}
	before := dropped()
	got := kubectl("run", "fw-metadata", "-n", fwPodNS, "--image=curlimages/curl:8.11.1", "--restart=Never", "--rm", "-i", "--quiet",
		`--overrides={"spec":{"automountServiceAccountToken":false}}`, "--command", "--",
		"sh", "-c", "curl -s --max-time 5 -o /dev/null -w '%{http_code}' "+metadata+" || echo ' unreachable'")
	if !strings.Contains(got, "unreachable") {
		t.Errorf("a pod reached the cloud metadata service: %q", got)
	}
	if after := dropped(); after <= before {
		t.Errorf("the metadata chains dropped nothing while the pod tried (%d packets before, %d after)", before, after)
	}
}
