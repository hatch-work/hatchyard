package kube

// The cluster side of sleeping apps (gateway.SleepCluster): read and scale
// an app's workloads, name its Ingress backends as Traefik counts them,
// and keep the one waker Ingress. Every call about an app first checks
// that the namespace is that app's own (AppNamespaceOwned). The cluster
// holds the same line on its side: the gateway's service account may
// scale only in app namespaces, and write only the waker Ingress, pointed
// only at the gateway (internal/cluster/gateway.go).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/ingress"
)

// The waker Ingress: its name and namespace, and the gateway's Service it
// points at. internal/cluster knows them by the same names.
const (
	WakerIngress   = "hatchyard-waker"
	wakerNamespace = "hatchyard"
	wakerService   = "hatchyard"
	// wakerPriority puts the waker's routes above every app's own.
	wakerPriority = "1000000"
	fieldManager  = "hatchyard-gateway"
)

// Sleep is gateway.SleepCluster over the Kubernetes API.
type Sleep struct {
	E *Executor
	// IngressClass is the waker's class ("traefik" when empty).
	IngressClass string
	// Wildcard is the stack's domain when wildcard certificates are on;
	// empty when each name has its own certificate.
	Wildcard string
}

var _ gateway.SleepCluster = Sleep{}

// scalable are the workload kinds an app may have, by Kind.
var scalable = map[string]string{"Deployment": "deployments", "StatefulSet": "statefulsets"}

// Workloads lists the Deployments and StatefulSets in the app's namespace.
func (s Sleep) Workloads(ctx context.Context, ns, appID string) ([]gateway.Workload, error) {
	if err := s.E.AppNamespaceOwned(ctx, ns, appID); err != nil {
		return nil, err
	}
	var out []gateway.Workload
	for _, kind := range []string{"Deployment", "StatefulSet"} {
		data, err := s.E.do(ctx, "GET", "/apis/apps/v1/namespaces/"+url.PathEscape(ns)+"/"+scalable[kind], "", nil, "")
		if err != nil {
			return nil, err
		}
		ws, err := parseWorkloads(kind, data)
		if err != nil {
			return nil, err
		}
		out = append(out, ws...)
	}
	return out, nil
}

// parseWorkloads reads a list of Deployments or StatefulSets: each one's
// replicas, and whether every replica it asks for is ready on its newest
// version.
func parseWorkloads(kind string, data []byte) ([]gateway.Workload, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name       string `json:"name"`
				Generation int64  `json:"generation"`
			} `json:"metadata"`
			Spec struct {
				Replicas *int32 `json:"replicas"`
			} `json:"spec"`
			Status struct {
				ObservedGeneration int64 `json:"observedGeneration"`
				Replicas           int32 `json:"replicas"`
				ReadyReplicas      int32 `json:"readyReplicas"`
				UpdatedReplicas    int32 `json:"updatedReplicas"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("the cluster's answer was not understood")
	}
	out := make([]gateway.Workload, 0, len(list.Items))
	for _, it := range list.Items {
		want := int32(1)
		if it.Spec.Replicas != nil {
			want = *it.Spec.Replicas
		}
		st := it.Status
		ready := want == 0 || (st.ObservedGeneration >= it.Metadata.Generation && st.ReadyReplicas >= want && st.UpdatedReplicas >= want)
		out = append(out, gateway.Workload{Kind: kind, Name: it.Metadata.Name, Replicas: want, Ready: ready})
	}
	return out, nil
}

// Scale sets one workload's replicas through its scale subresource, which
// changes nothing else.
func (s Sleep) Scale(ctx context.Context, ns, appID, kind, name string, replicas int32) error {
	res, ok := scalable[kind]
	if !ok {
		return fmt.Errorf("%s is not a kind of workload that sleeps", kind)
	}
	if err := needName("workload", name); err != nil {
		return err
	}
	if replicas < 0 || replicas > 100 {
		return fmt.Errorf("%d replicas is out of range", replicas)
	}
	if err := s.E.AppNamespaceOwned(ctx, ns, appID); err != nil {
		return err
	}
	body := fmt.Sprintf(`{"spec":{"replicas":%d}}`, replicas)
	_, err := s.E.do(ctx, "PATCH", "/apis/apps/v1/namespaces/"+url.PathEscape(ns)+"/"+res+"/"+url.PathEscape(name)+"/scale", "", []byte(body), "application/merge-patch+json")
	return err
}

// IngressServices names the services of the app's Ingress backends as
// Traefik's Ingress provider does: "<namespace>-<service>-<port>", the
// port by number or by name.
func (s Sleep) IngressServices(ctx context.Context, ns, appID string) ([]string, error) {
	if err := s.E.AppNamespaceOwned(ctx, ns, appID); err != nil {
		return nil, err
	}
	data, err := s.E.do(ctx, "GET", "/apis/networking.k8s.io/v1/namespaces/"+url.PathEscape(ns)+"/ingresses", "", nil, "")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Spec ingressSpec `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("the cluster's answer was not understood")
	}
	seen := map[string]bool{}
	add := func(b *ingressBackend) {
		if b == nil || b.Service == nil || b.Service.Name == "" {
			return
		}
		port := b.Service.Port.Name
		if port == "" {
			port = strconv.Itoa(int(b.Service.Port.Number))
		}
		seen[traefikName(ns+"-"+b.Service.Name+"-"+port)] = true
	}
	for _, it := range list.Items {
		add(it.Spec.DefaultBackend)
		for _, r := range it.Spec.Rules {
			if r.HTTP == nil {
				continue
			}
			for _, p := range r.HTTP.Paths {
				add(&p.Backend)
			}
		}
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

// traefikName is Traefik's own clean-up of a service name: anything but a
// letter, a digit or "-" becomes "-".
func traefikName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, s)
}

type ingressBackend struct {
	Service *struct {
		Name string `json:"name"`
		Port struct {
			Name   string `json:"name,omitempty"`
			Number int32  `json:"number,omitempty"`
		} `json:"port"`
	} `json:"service,omitempty"`
}

type ingressSpec struct {
	DefaultBackend *ingressBackend `json:"defaultBackend,omitempty"`
	Rules          []struct {
		Host string `json:"host"`
		HTTP *struct {
			Paths []struct {
				Backend ingressBackend `json:"backend"`
			} `json:"paths"`
		} `json:"http,omitempty"`
	} `json:"rules"`
}

func wakerPath() string {
	return "/apis/networking.k8s.io/v1/namespaces/" + wakerNamespace + "/ingresses/" + WakerIngress
}

// notFound reports whether err is the API's 404.
func notFound(err error) bool {
	var ue *gateway.UpstreamError
	return errors.As(err, &ue) && ue.Status == http.StatusNotFound
}

// WakerHosts lists the hosts the waker routes; none when it is absent.
func (s Sleep) WakerHosts(ctx context.Context) ([]string, error) {
	data, err := s.E.do(ctx, "GET", wakerPath(), "", nil, "")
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

// SetWakerHosts makes the waker route exactly hosts to the gateway, with
// a route that outranks the apps' own; with no hosts it is removed.
func (s Sleep) SetWakerHosts(ctx context.Context, hosts []string) error {
	if len(hosts) == 0 {
		_, err := s.E.do(ctx, "DELETE", wakerPath(), "", nil, "")
		if notFound(err) {
			return nil
		}
		return err
	}
	body, err := WakerManifest(hosts, s.IngressClass, s.Wildcard)
	if err != nil {
		return err
	}
	q := url.Values{"fieldManager": {fieldManager}, "force": {"true"}}
	_, err = s.E.do(ctx, "PATCH", wakerPath(), q.Encode(), body, "application/apply-patch+yaml")
	return err
}

// validHost reports whether h is a host the waker may route: a plain
// DNS name, no wildcard.
func validHost(h string) bool {
	if len(h) == 0 || len(h) > 253 || strings.Contains(h, "*") {
		return false
	}
	for _, l := range strings.Split(h, ".") {
		if !namePattern.MatchString(l) || len(l) > 63 || strings.Contains(l, ".") {
			return false
		}
	}
	return strings.Contains(h, ".")
}

// WakerManifest is the waker Ingress for hosts, as JSON: one rule per
// host, "/" to the gateway's Service, HTTPS through the same certificate
// resolver as the apps' own Ingresses: the wildcard certificate of
// wildcard when it covers every host, else one certificate per host.
func WakerManifest(hosts []string, class, wildcard string) ([]byte, error) {
	if class == "" {
		class = "traefik"
	}
	hs := append([]string(nil), hosts...)
	sort.Strings(hs)
	var rules, tls []any
	for _, h := range hs {
		if !validHost(h) {
			return nil, fmt.Errorf("%q is not a host the waker may route", h)
		}
		tls = append(tls, map[string]any{"hosts": []string{h}})
		rules = append(rules, map[string]any{
			"host": h,
			"http": map[string]any{"paths": []any{map[string]any{
				"path": "/", "pathType": "Prefix",
				"backend": map[string]any{"service": map[string]any{"name": wakerService, "port": map[string]any{"number": 80}}},
			}}},
		})
	}
	ann := ingress.TLSAnnotations(wildcard, hs...)
	ann["traefik.ingress.kubernetes.io/router.priority"] = wakerPriority
	return json.Marshal(map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "Ingress",
		"metadata": map[string]any{
			"name":        WakerIngress,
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
