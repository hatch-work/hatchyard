package cli

import (
	"fmt"
	"os"
	"strconv"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/hatch-work/hatchyard/internal/builds"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// newBuildQueue is the gateway's build queue, talking to the cluster with
// the gateway's service account (in-cluster, or the --kube-* flags).
// HATCHYARD_BUILD_CONCURRENCY sets how many builds run at once (1 or 2).
func newBuildQueue(g *gateway.Gateway, st *store.Store, api, tokenFile, caFile, domain, blockOn string) (*builds.Service, error) {
	var cfg *rest.Config
	if api == "" {
		c, err := rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("the build queue could not reach the cluster: %v", err)
		}
		cfg = c
	} else {
		cfg = &rest.Config{Host: api, BearerTokenFile: tokenFile, TLSClientConfig: rest.TLSClientConfig{CAFile: caFile}}
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("the build queue could not reach the cluster: %v", err)
	}
	conc := 0
	if v := os.Getenv("HATCHYARD_BUILD_CONCURRENCY"); v != "" {
		if conc, err = strconv.Atoi(v); err != nil || conc < 1 || conc > builds.MaxConcurrency {
			return nil, fmt.Errorf("HATCHYARD_BUILD_CONCURRENCY must be 1 or %d", builds.MaxConcurrency)
		}
	}
	return builds.New(g, st, client, builds.Config{Domain: domain, BlockOn: blockOn, Concurrency: conc, OnEnd: g.NoteBuildEnd, InstallID: g.InstallID()})
}
