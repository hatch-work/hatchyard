//go:build live

package build

import (
	"context"
	"os"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// TestLiveBuild builds docker-library/hello-world's amd64 image (FROM
// scratch, one file) on a real cluster with the registry bundle installed,
// and checks that a digest comes back. Opt in with the build tag and point
// it at the cluster and the registry's push password:
//
//	KUBECONFIG=/etc/rancher/k3s/k3s.yaml \
//	HATCHYARD_REGISTRY_PUSH_PASSWORD=<registry/push-password from the gateway> \
//	go test -tags live -run TestLiveBuild -v ./internal/engine/build/
func TestLiveBuild(t *testing.T) {
	kubeconfig := os.Getenv("KUBECONFIG")
	push := os.Getenv("HATCHYARD_REGISTRY_PUSH_PASSWORD")
	if kubeconfig == "" || push == "" {
		t.Skip("set KUBECONFIG and HATCHYARD_REGISTRY_PUSH_PASSWORD to run the live build")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatal(err)
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	b := &Builder{Client: client, PushPassword: push}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	digest, logs, err := b.Build(ctx, Request{
		Repo:       "https://github.com/docker-library/hello-world.git",
		Ref:        "522bcd2faf422c60b9d20e64d7cd6d56600aec97",
		ContextDir: "amd64",
		Dockerfile: "amd64/Dockerfile",
		Image:      "registry.registry.svc.cluster.local:5000/livetest/hello-world:522bcd2faf42",
		Timeout:    10 * time.Minute,
	})
	t.Logf("logs:\n%s", logs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseDigest(digest); err != nil {
		t.Fatal(err)
	}
	t.Logf("pushed %s", digest)
}
