//go:build !linux

package cluster

import (
	"context"
	"testing"
)

func TestEnsureK3sNonLinux(t *testing.T) {
	_, err := EnsureK3s(context.Background(), func(string) {})
	if err == nil || err.Error() != "Installing Kubernetes needs Linux. On this machine, pass --kubeconfig for an existing cluster." {
		t.Fatalf("err = %v", err)
	}
}
