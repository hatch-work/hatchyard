package bundles

import (
	"context"
	"errors"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// TakeSecret's errors. ErrSecretNotFound: there is no such Secret.
// ErrSecretNotDeleted: the values were read and are returned, but the Secret
// could not be deleted afterwards.
var (
	ErrSecretNotFound   = errors.New("the secret does not exist")
	ErrSecretNotDeleted = errors.New("the secret was read but not deleted")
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
	// Delete deletes every object named in the multi-document YAML from
	// ns, by kind and name, with background propagation. The same kinds as
	// Apply are allowed, except the Namespace itself. An object that is
	// already gone is not an error.
	Delete(ctx context.Context, ns string, manifests []byte) error
	// RunJob deletes any earlier Job of the same name, creates this one and
	// waits for it to complete. When the Job fails the error carries the
	// last 20 lines of its pod's log.
	RunJob(ctx context.Context, ns string, job []byte, timeout time.Duration) error
	// TakeSecret reads the given keys from a Secret and then deletes it. A
	// missing key is an error that names the key. A missing Secret wraps
	// ErrSecretNotFound. When the delete fails the values are returned with
	// an error wrapping ErrSecretNotDeleted.
	TakeSecret(ctx context.Context, ns, name string, keys []string) (map[string]string, error)
	// DeleteNamespace deletes the namespace. A namespace that is already
	// gone is not an error.
	DeleteNamespace(ctx context.Context, ns string) error
	// DeletePVCs deletes every PersistentVolumeClaim in ns.
	DeletePVCs(ctx context.Context, ns string) error
	// RestartWorkloads rolls every Deployment and StatefulSet in ns, as
	// kubectl rollout restart does, so their pods read Secrets afresh.
	RestartWorkloads(ctx context.Context, ns string) error
	// ApplyClusterAccess grants the bundle each named cluster-wide
	// capability, never touching a namespace in protected, and deletes any
	// it was granted before that is not named any more. An unknown
	// capability, or a cluster too old to limit it, is an error and nothing
	// is applied.
	ApplyClusterAccess(ctx context.Context, bundle string, caps, protected []string) error
	// DeleteClusterAccess deletes every cluster-wide capability granted to
	// the bundle. Nothing to delete is not an error.
	DeleteClusterAccess(ctx context.Context, bundle string) error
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

// Gateway is what the installer needs from the gateway's operator API:
// exactly this subset of *client.Client, so the real client is the
// implementation.
type Gateway interface {
	// RegisterBundle registers or replaces a bundle's tools and scopes.
	RegisterBundle(ctx context.Context, b model.Bundle) error
	// DeleteBundle unregisters a bundle; client.ErrNotFound when absent.
	DeleteBundle(ctx context.Context, name string) error
	// PutSecret stores a bundle secret.
	PutSecret(ctx context.Context, bundle, name string, value []byte) error
	// GetSecret reads a bundle secret; client.ErrNotFound when absent.
	GetSecret(ctx context.Context, bundle, name string) ([]byte, error)
	// DeleteSecret removes a bundle secret.
	DeleteSecret(ctx context.Context, bundle, name string) error
	// CreateKey makes a client key and returns its plain value once.
	CreateKey(ctx context.Context, name string, grants []string) (string, model.Key, error)
	// RevokeKey revokes a key; client.ErrNotFound when it never existed.
	RevokeKey(ctx context.Context, name string) error
	// ListKeys lists every key, revoked ones too, without their values.
	ListKeys(ctx context.Context) ([]model.Key, error)
}
