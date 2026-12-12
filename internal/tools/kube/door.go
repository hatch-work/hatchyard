package kube

// The door Ingress (gateway.DoorCluster): one Ingress in the gateway's
// namespace that routes /.hatchyard/door/ on every private app's address
// to the gateway, with no middleware, above the app's own routes and the
// waker's. The cluster holds the same line as for the waker: the gateway's
// service account may write only this Ingress and the waker, and only
// with routes to the gateway (internal/cluster/gateway.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/ingress"
)

const (
	// DoorIngress is the door Ingress's name, in the waker's namespace.
	DoorIngress = "hatchyard-door"
	// doorPriority puts the door's routes above the waker's.
	doorPriority = "1000001"
)

var _ gateway.DoorCluster = Sleep{}

func doorPath() string {
	return "/apis/networking.k8s.io/v1/namespaces/" + wakerNamespace + "/ingresses/" + DoorIngress
}

// DoorHosts lists the hosts the door Ingress routes; none when it is absent.
func (s Sleep) DoorHosts(ctx context.Context) ([]string, error) {
	data, err := s.E.do(ctx, "GET", doorPath(), "", nil, "")
	if notFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ing struct {
		Spec ingressSpec `json:"spec"`
	}
	if err := json.Unmarshal(data, &ing); err != nil {
		return nil, fmt.Errorf("the cluster's answer was not understood")
	}
	var out []string
	for _, r := range ing.Spec.Rules {
		if r.Host != "" {
			out = append(out, r.Host)
		}
	}
	sort.Strings(out)
	return out, nil
}

// SetDoorHosts makes the door Ingress route exactly hosts' door paths to
// the gateway; with no hosts it is removed.
func (s Sleep) SetDoorHosts(ctx context.Context, hosts []string) error {
	if len(hosts) == 0 {
		_, err := s.E.do(ctx, "DELETE", doorPath(), "", nil, "")
		if notFound(err) {
			return nil
		}
		return err
	}
	body, err := DoorManifest(hosts, s.IngressClass, s.Wildcard)
	if err != nil {
		return err
	}
	q := url.Values{"fieldManager": {fieldManager}, "force": {"true"}}
	_, err = s.E.do(ctx, "PATCH", doorPath(), q.Encode(), body, "application/apply-patch+yaml")
	return err
}

// DoorManifest is the door Ingress for hosts, as JSON: one rule per host,
// /.hatchyard/door/ to the gateway's Service, HTTPS through the same
// certificate resolver as the apps' own Ingresses.
func DoorManifest(hosts []string, class, wildcard string) ([]byte, error) {
	if class == "" {
		class = "traefik"
	}
	hs := append([]string(nil), hosts...)
	sort.Strings(hs)
	var rules, tls []any
	for _, h := range hs {
		if !validHost(h) {
			return nil, fmt.Errorf("%q is not a host the door may route", h)
		}
		tls = append(tls, map[string]any{"hosts": []string{h}})
		rules = append(rules, map[string]any{
			"host": h,
			"http": map[string]any{"paths": []any{map[string]any{
				"path": model.DoorPrefix, "pathType": "Prefix",
				"backend": map[string]any{"service": map[string]any{"name": wakerService, "port": map[string]any{"number": 80}}},
			}}},
		})
	}
	ann := ingress.TLSAnnotations(wildcard, hs...)
	ann["traefik.ingress.kubernetes.io/router.priority"] = doorPriority
	return json.Marshal(map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "Ingress",
		"metadata": map[string]any{
			"name":        DoorIngress,
			"namespace":   wakerNamespace,
			"labels":      map[string]string{"app.kubernetes.io/managed-by": "hatchyard", "app.kubernetes.io/part-of": "hatchyard"},
			"annotations": ann,
		},
		"spec": map[string]any{
			"ingressClassName": class,
			"tls":              tls,
			"rules":            rules,
		},
	})
}
