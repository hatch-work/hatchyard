//go:build linux

package cluster

import "context"

// EnsureK3s returns the path of the k3s kubeconfig. When k3s is already
// running it returns at once; otherwise it installs k3s K3sVersion from the
// checksum-verified install script, which needs root, and waits for the
// API to answer. log receives progress and the installer's output.
func EnsureK3s(ctx context.Context, log func(string)) (kubeconfig string, err error) {
	return newK3sSetup().ensure(ctx, log)
}
