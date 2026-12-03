//go:build !linux

package cluster

import (
	"context"
	"errors"
)

// EnsureK3s can only install k3s on Linux.
func EnsureK3s(ctx context.Context, log func(string)) (kubeconfig string, err error) {
	return "", errors.New("Installing Kubernetes needs Linux. On this machine, pass --kubeconfig for an existing cluster.")
}
