package kube

import (
	"encoding/json"
	"strconv"
	"testing"
)

// The door Ingress routes only /.hatchyard/door/ on each host, to the
// gateway, above the waker, with no middleware of its own.
func TestDoorManifest(t *testing.T) {
	b, err := DoorManifest([]string{"b.example.com", "a.example.com"}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var ing struct {
		Metadata struct {
			Name, Namespace string
			Annotations     map[string]string
		}
		Spec struct {
			IngressClassName string `json:"ingressClassName"`
			TLS              []struct{ Hosts []string }
			Rules            []struct {
				Host string
				HTTP struct {
					Paths []struct {
						Path, PathType string
						Backend        struct {
							Service struct {
								Name string
								Port struct{ Number int }
							}
						}
					}
				}
			}
		}
	}
	if err := json.Unmarshal(b, &ing); err != nil {
		t.Fatal(err)
	}
	if ing.Metadata.Name != "hatchyard-door" || ing.Metadata.Namespace != "hatchyard" || ing.Spec.IngressClassName != "traefik" || len(ing.Spec.TLS) != 2 {
		t.Fatalf("door: %s", b)
	}
	door, _ := strconv.Atoi(ing.Metadata.Annotations["traefik.ingress.kubernetes.io/router.priority"])
	waker, _ := strconv.Atoi(wakerPriority)
	if door <= waker {
		t.Fatalf("priority %d not above the waker's %d", door, waker)
	}
	if _, ok := ing.Metadata.Annotations["traefik.ingress.kubernetes.io/router.middlewares"]; ok {
		t.Fatal("the door's pages carry a middleware")
	}
	if len(ing.Spec.Rules) != 2 || ing.Spec.Rules[0].Host != "a.example.com" {
		t.Fatalf("rules: %s", b)
	}
	for _, r := range ing.Spec.Rules {
		p := r.HTTP.Paths
		if len(p) != 1 || p[0].Path != "/.hatchyard/door/" || p[0].PathType != "Prefix" || p[0].Backend.Service.Name != "hatchyard" || p[0].Backend.Service.Port.Number != 80 {
			t.Fatalf("rule: %+v", r)
		}
	}
	for _, bad := range []string{"*.example.com", "a b.example.com", "localhost", ""} {
		if _, err := DoorManifest([]string{bad}, "", ""); err == nil {
			t.Errorf("host %q accepted", bad)
		}
	}
}
