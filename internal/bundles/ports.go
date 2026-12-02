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
