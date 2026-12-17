package bundles_test

import (
	"context"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/registryauth"
)

// The registry bundle is cluster-only: internal: true, no hosts, no public
// health address, no Ingress. Its health check passes without any request
// (its setup job is the readiness check).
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
		t.Fatal("the registry must be internal with no hosts")
	}
	if m.Install.Helm != nil || !slices.Equal(m.Install.Manifests, []string{"registry.yaml"}) {
		t.Errorf("install = %+v", m.Install)
	}
	if !slices.Equal(m.Shares, []string{"pull-password"}) || len(m.ClusterAccess) != 0 {
		t.Error("the registry shares only the pull password (for the Jenkins pull Secret) and needs no cluster access")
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

// The registry runs token auth: it trusts the certificate derived from the
// seed, names the gateway's token endpoint as its realm, lets the gateway's
// pods in for the image cleanup (the only tokens that grant delete) and
// holds no password.
func TestRegistryRendersTokenAuth(t *testing.T) {
	const seed = "Seed0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWX"
	raw, err := fs.ReadFile(bundlesfs.FS, "registry/registry.yaml")
	if err != nil {
		t.Fatal(err)
	}
	out, err := bundles.Render("registry.yaml", raw, bundles.Data{
		Domain: "example.com",
		Secrets: func(name string) (string, error) {
			t.Errorf("registry.yaml read the secret %s", name)
			return "", nil
		},
		RegistryCert: func() (string, error) { return registryauth.CertPEM(seed) },
	})
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	cert, _ := registryauth.CertPEM(seed)
	certLine := strings.ReplaceAll(strings.TrimSpace(cert), "\n", `\n`)
	for _, want := range []string{
		"realm: https://yard.example.com" + registryauth.TokenPath,
		"service: " + registryauth.Service,
		"issuer: " + registryauth.Issuer,
		"rootcertbundle: /token/token.crt",
		"signingalgorithms: [EdDSA]",
		"kubernetes.io/metadata.name: hatchyard-build",
		"delete:\n        enabled: true",
		"app.kubernetes.io/name: hatchyard-gateway",
		certLine,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("registry.yaml lacks %q", want)
		}
	}
	for _, never := range []string{seed, "PullPassword", "htpasswd", "REGISTRY_STORAGE_DELETE_ENABLED"} {
		if strings.Contains(text, never) {
			t.Errorf("registry.yaml holds %q", never)
		}
	}
}

func TestInternalIsSaidNotInferred(t *testing.T) {
	cases := map[string]string{
		"internal with hosts":   "internal: true\nhealth:\n  http: https://{{ .Host }}/\nhosts:\n  - { name: a, service: a, port: 80 }\n",
		"public without health": "",
	}
	for name, extra := range cases {
		data := "name: a\nversion: 1.0.0\nrevision: 1\nsummary: The a tool.\ninstall: {}\n" + extra
		_, err := bundles.NewCatalog(fstest.MapFS{"a/hatchyard.yaml": {Data: []byte(data)}})
		if err == nil || !strings.Contains(err.Error(), bundles.RuleInternalShape) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

type refuse struct{ t *testing.T }

func (r refuse) RoundTrip(req *http.Request) (*http.Response, error) {
	r.t.Errorf("a cluster-only bundle's health check made a request to %s", req.URL)
	return nil, http.ErrHandlerTimeout
}

// The rollouts controller is internal and has no tools, so add skips the
// web check and the gateway registration (the gateway refuses a bundle with
// neither tools nor grant-only scopes).
func TestRolloutsIsInternalWithoutTools(t *testing.T) {
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := c.Get("rollouts")
	if err != nil {
		t.Fatal(err)
	}
	if !m.Internal() || len(m.Hosts) != 0 || m.Tools.OpenAPI != nil || m.Tools.Custom != "" || len(m.GrantOnly) != 0 {
		t.Fatal("rollouts must be internal with no hosts and no tools")
	}
}
