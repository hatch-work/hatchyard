package kube

import (
	"encoding/json"
	"testing"
)

// The waker's and the door's tunnel Ingresses: on the tunnel entry point
// alone, the workspace's tunnel allow list their only middleware, routes
// to the gateway only; the public ones never name the tunnel.
func TestTunnelManifests(t *testing.T) {
	type ing struct {
		Metadata struct {
			Name, Namespace string
			Annotations     map[string]string
		}
		Spec struct {
			Rules []struct {
				Host string
				HTTP struct {
					Paths []struct {
						Path    string
						Backend struct{ Service struct{ Name string } }
					}
				}
			}
		}
	}
	for _, c := range []struct {
		name string
		make func(ws string) ([]byte, error)
		path string
	}{
		{"hatchyard-waker-tunnel", func(ws string) ([]byte, error) {
			return WakerTunnelManifest([]string{"wiki.example.com"}, ws, "", "")
		}, "/"},
		{"hatchyard-door-tunnel", func(ws string) ([]byte, error) {
			return DoorTunnelManifest([]string{"wiki.example.com"}, ws, "", "")
		}, "/.hatchyard/door/"},
	} {
		b, err := c.make("hatchyard")
		if err != nil {
			t.Fatal(err)
		}
		var got ing
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		ann := got.Metadata.Annotations
		if got.Metadata.Name != c.name || got.Metadata.Namespace != "hatchyard" {
			t.Fatalf("%s: %s/%s", c.name, got.Metadata.Namespace, got.Metadata.Name)
		}
		if ann["traefik.ingress.kubernetes.io/router.entrypoints"] != "tunnel" {
			t.Fatalf("%s: entry points %q", c.name, ann["traefik.ingress.kubernetes.io/router.entrypoints"])
		}
		if ann["traefik.ingress.kubernetes.io/router.middlewares"] != "hatchyard-tunnel-only-hatchyard@kubernetescrd" {
			t.Fatalf("%s: middlewares %q", c.name, ann["traefik.ingress.kubernetes.io/router.middlewares"])
		}
		if ann["traefik.ingress.kubernetes.io/router.tls.certresolver"] == "" {
			t.Fatalf("%s: no certificate", c.name)
		}
		if len(got.Spec.Rules) != 1 || got.Spec.Rules[0].HTTP.Paths[0].Path != c.path || got.Spec.Rules[0].HTTP.Paths[0].Backend.Service.Name != "hatchyard" {
			t.Fatalf("%s: rules %s", c.name, b)
		}
		for _, bad := range []string{"", "Team_A", "a,b", "hatchyard@kubernetescrd"} {
			if _, err := c.make(bad); err == nil {
				t.Fatalf("%s: workspace %q accepted", c.name, bad)
			}
		}
	}
	for _, mk := range []func() ([]byte, error){
		func() ([]byte, error) { return WakerManifest([]string{"wiki.example.com"}, "", "") },
		func() ([]byte, error) { return DoorManifest([]string{"wiki.example.com"}, "", "") },
	} {
		b, err := mk()
		if err != nil {
			t.Fatal(err)
		}
		var got ing
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		if got.Metadata.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"] != "websecure" {
			t.Fatalf("%s off the public entry point", got.Metadata.Name)
		}
	}
}
