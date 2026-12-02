package bundles

import (
	"context"
	"time"
)

// Kube is what the installer needs from a Kubernetes cluster. The cluster
// package implements it; this package never imports cluster.
type Kube interface {
	// EnsureNamespace creates the namespace if it does not exist yet.
	EnsureNamespace(ctx context.Context, ns string) error
	// Apply applies multi-document YAML into ns with server-side apply,
	// field manager "hatchyard". Only namespaced kinds, plus the Namespace
	// ns itself, are allowed.
	Apply(ctx context.Context, ns string, manifests []byte) error
	// RunJob deletes any earlier Job of the same name, creates this one and
	// waits for it to complete. When the Job fails the error carries the
	// last 20 lines of its pod's log.
	RunJob(ctx context.Context, ns string, job []byte, timeout time.Duration) error
	// TakeSecret reads the given keys from a Secret and then deletes it. A
	// missing key is an error that names the key.
	TakeSecret(ctx context.Context, ns, name string, keys []string) (map[string]string, error)
	// DeleteNamespace deletes the namespace. A namespace that is already
	// gone is not an error.
	DeleteNamespace(ctx context.Context, ns string) error
	// DeletePVCs deletes every PersistentVolumeClaim in ns.
	DeletePVCs(ctx context.Context, ns string) error
}

// Helm is what the installer needs from Helm. The cluster package implements
// it with the Helm SDK; no helm binary is used.
type Helm interface {
	// UpgradeInstall installs the chart as release in ns when no release of
	// that name exists, and upgrades it otherwise. values is the rendered
	// values.yaml. It waits up to timeout for the release's resources to be
	// ready.
	UpgradeInstall(ctx context.Context, release, ns string, spec HelmSpec, values []byte, timeout time.Duration) error
	// Uninstall removes the release. A release that does not exist is not an
	// error.
	Uninstall(ctx context.Context, release, ns string) error
	// Status reports the chart version of the release and whether it is
	// deployed. A release that does not exist gives ("", false, nil).
	Status(ctx context.Context, release, ns string) (version string, deployed bool, err error)
}
