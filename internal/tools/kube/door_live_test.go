//go:build live

package kube

import (
	"os"
	"testing"
)

// TestLiveDoorIngress writes the door Ingress for the gateway's live test
// of the door (gateway/door_live_test.go, which cannot import this
// package) to the file HATCHYARD_DOOR_INGRESS names.
func TestLiveDoorIngress(t *testing.T) {
	path := os.Getenv("HATCHYARD_DOOR_INGRESS")
	if path == "" {
		t.Skip("HATCHYARD_DOOR_INGRESS is not set")
	}
	b, err := DoorManifest([]string{"chat.example.com", "status.example.com"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}
