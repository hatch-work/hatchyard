package bundles_test

import (
	"context"
	"net/http"
	"slices"
	"testing"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
)

// The registry bundle is cluster-only: no hosts, no public health address,
// no Ingress. Its health check passes without any request (its setup job is
// the readiness check), and both credentials are shared for the engine.
func TestRegistryBundleIsInternal(t *testing.T) {
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := c.Get("registry")
	if err != nil {
		t.Fatal(err)
	}
	if !m.Internal() || len(m.Hosts) != 0 {
		t.Fatal("the registry must have no hosts and no health address")
	}
	if m.Install.Helm != nil || !slices.Equal(m.Install.Manifests, []string{"registry.yaml"}) {
		t.Errorf("install = %+v", m.Install)
	}
	for _, s := range []string{"push-password", "pull-password"} {
		if !slices.Contains(m.Shares, s) {
			t.Errorf("%s is not shared", s)
		}
	}
	if len(m.ClusterAccess) != 0 {
		t.Error("the registry needs no cluster access")
	}
	in := &bundles.Installer{Catalog: c, HTTP: &http.Client{Transport: refuse{t}}}
	if err := in.Health(context.Background(), "registry", bundles.Target{Domain: "example.com"}); err != nil {
		t.Errorf("health: %v", err)
	}
	gitea, _, _ := c.Get("gitea")
	if gitea.Internal() {
		t.Error("gitea is public")
	}
}

type refuse struct{ t *testing.T }

func (r refuse) RoundTrip(req *http.Request) (*http.Response, error) {
	r.t.Errorf("a cluster-only bundle's health check made a request to %s", req.URL)
	return nil, http.ErrHandlerTimeout
}
