//go:build live

package cluster

import (
	"os"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"
)

// TestLiveDoorTraefikObjects writes what hatchyard up applies for Traefik
// on a server with a domain (the door strip's ConfigMap and Middleware,
// then Traefik's settings) to the file HATCHYARD_DOOR_TRAEFIK names, for
// the gateway's live test of the door (gateway/door_live_test.go), which
// cannot import this package.
func TestLiveDoorTraefikObjects(t *testing.T) {
	path := os.Getenv("HATCHYARD_DOOR_TRAEFIK")
	if path == "" {
		t.Skip("HATCHYARD_DOOR_TRAEFIK is not set")
	}
	var docs []string
	for _, o := range doorStripObjects() {
		b, err := sigsyaml.Marshal(o.Object)
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, string(b))
	}
	settings, err := TraefikACME("live@example.com", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	docs = append(docs, string(settings))
	if err := os.WriteFile(path, []byte(strings.Join(docs, "\n---\n")), 0o600); err != nil {
		t.Fatal(err)
	}
}
