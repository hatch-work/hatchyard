//go:build live

package build

import (
	"context"
	"os"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// The live builds run on the stack's own machine (the agent's place: it
// reads registries.yaml and the registry volume's disk), with the registry
// bundle installed, as root:
//
//	KUBECONFIG=/etc/rancher/k3s/k3s.yaml \
//	HATCHYARD_GATEWAY_URL=https://yard.<domain> HATCHYARD_KEY=<operator key> \
//	go test -tags live -run TestLive -v ./internal/engine/build/
//
// TestLiveBuild builds docker-library/hello-world's amd64 image (FROM
// scratch, one file), with kaniko holding only KanikoCaps, and scans it.
// TestLivePrivateBuild clones a private repository with a token; set
// HATCHYARD_BUILD_PRIVATE_REPO, _REF, _TOKEN and _HOST (it expects a
// Dockerfile at the repository root).
func liveBuilder(t *testing.T) *Builder {
	t.Helper()
	kubeconfig, url, key := os.Getenv("KUBECONFIG"), os.Getenv("HATCHYARD_GATEWAY_URL"), os.Getenv("HATCHYARD_KEY")
	if kubeconfig == "" || url == "" || key == "" {
		t.Skip("set KUBECONFIG, HATCHYARD_GATEWAY_URL and HATCHYARD_KEY to run the live builds")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	c, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The node's addresses, found as the engine finds them, so the build's
	// egress blocks the server itself.
	b, err := NewBuilder(context.Background(), c, client.New(url, key), "critical")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("node addresses blocked: %v", b.NodeIPs)
	return b
}

func liveRun(t *testing.T, b *Builder, req Request) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	digest, logs, err := b.Build(ctx, req)
	t.Logf("logs:\n%s", logs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseDigest(digest); err != nil {
		t.Fatal(err)
	}
	t.Logf("pushed and scanned %s", digest)
}

func TestLiveBuild(t *testing.T) {
	liveRun(t, liveBuilder(t), Request{
		Repo:       "https://github.com/docker-library/hello-world.git",
		Ref:        "522bcd2faf422c60b9d20e64d7cd6d56600aec97",
		ContextDir: "amd64",
		Dockerfile: "amd64/Dockerfile",
		Image:      "registry.registry.svc.cluster.local:5000/livetest/hello-world:522bcd2faf42",
		Timeout:    10 * time.Minute,
	})
}

func TestLivePrivateBuild(t *testing.T) {
	repo, ref, token, host := os.Getenv("HATCHYARD_BUILD_PRIVATE_REPO"), os.Getenv("HATCHYARD_BUILD_PRIVATE_REF"),
		os.Getenv("HATCHYARD_BUILD_PRIVATE_TOKEN"), os.Getenv("HATCHYARD_BUILD_PRIVATE_HOST")
	if repo == "" || ref == "" || token == "" || host == "" {
		t.Skip("set HATCHYARD_BUILD_PRIVATE_REPO, _REF, _TOKEN and _HOST to run the private build")
	}
	liveRun(t, liveBuilder(t), Request{
		Repo: repo, Ref: ref, GitToken: token, GitTokenHost: host,
		Image:   "registry.registry.svc.cluster.local:5000/livetest/private:" + ref[:12],
		Timeout: 15 * time.Minute,
	})
}
