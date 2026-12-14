package kube

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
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
		for _, bad := range []string{"", "Team_A", "a,b", "hatchyard@kubernetescrd", "team-a"} {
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

// The tunnel Ingresses are written only for the gateway's own namespace:
// the cluster makes the tunnel allow list in the workspace's namespace,
// and these name it in the gateway's.
func TestTunnelManifestsOnlyForTheGatewaysNamespace(t *testing.T) {
	_, err := WakerTunnelManifest([]string{"wiki.example.com"}, "team-a", "", "")
	if err == nil || !strings.Contains(err.Error(), "not this gateway's namespace") {
		t.Fatalf("%v", err)
	}
	s, api := newSleepAPI(t)
	if err := s.SetTunnelDoorHosts(context.Background(), "team-a", []string{"wiki.example.com"}); err == nil || len(api.ings) != 0 {
		t.Fatalf("written for another namespace: %v %v", err, api.ings)
	}
}

// A tunnel Ingress reads back its hosts and the workspace it routes for;
// one whose middleware or entry point was changed reads no workspace, so
// the gateway writes it again.
func TestTunnelIngressReadsItsWorkspace(t *testing.T) {
	s, api := newSleepAPI(t)
	ctx := context.Background()
	for _, c := range []struct {
		set  func([]string) error
		get  func() ([]string, string, error)
		name string
	}{
		{func(h []string) error { return s.SetTunnelWakerHosts(ctx, "hatchyard", h) }, func() ([]string, string, error) { return s.TunnelWakerHosts(ctx) }, "hatchyard-waker-tunnel"},
		{func(h []string) error { return s.SetTunnelDoorHosts(ctx, "hatchyard", h) }, func() ([]string, string, error) { return s.TunnelDoorHosts(ctx) }, "hatchyard-door-tunnel"},
	} {
		if hosts, ws, err := c.get(); err != nil || hosts != nil || ws != "" {
			t.Fatalf("absent: %v %q %v", hosts, ws, err)
		}
		if err := c.set([]string{"b.example.com", "a.example.com"}); err != nil {
			t.Fatal(err)
		}
		hosts, ws, err := c.get()
		if err != nil || !slices.Equal(hosts, []string{"a.example.com", "b.example.com"}) || ws != "hatchyard" {
			t.Fatalf("%s: %v %q %v", c.name, hosts, ws, err)
		}
		api.mu.Lock()
		api.ings[c.name] = []byte(strings.Replace(string(api.ings[c.name]), "hatchyard-tunnel-only-hatchyard@kubernetescrd", "hatchyard-other@kubernetescrd", 1))
		api.mu.Unlock()
		if _, ws, _ := c.get(); ws != "" {
			t.Fatalf("%s: a changed middleware still reads as %q", c.name, ws)
		}
		if err := c.set(nil); err != nil || api.ings[c.name] != nil {
			t.Fatalf("%s: not removed: %v", c.name, err)
		}
	}
}
