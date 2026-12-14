package kube

// The cluster side of sleeping apps (gateway.SleepCluster): read and scale
// an app's workloads, name its Ingress backends as Traefik counts them,
// and keep the one waker Ingress. Every call about an app first checks
// that the namespace is that app's own (AppNamespaceOwned). The cluster
// holds the same line on its side: the gateway's service account may
// scale only in app namespaces, and write only the waker Ingress, pointed
// only at the gateway (internal/cluster/gateway.go). The hosts of apps
// reached only through the private network are on a second waker Ingress,
// hatchyard-waker-tunnel, on the tunnel entry point behind the
// workspace's tunnel allow list, never on the public one.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/ingress"
	"github.com/hatch-work/hatchyard/internal/netpeers"
)

// middlewaresAnnotation names a router's middlewares.
const middlewaresAnnotation = "traefik.ingress.kubernetes.io/router.middlewares"

// The waker Ingress: its name and namespace, and the gateway's Service it
// points at. internal/cluster knows them by the same names.
const (
	WakerIngress = "hatchyard-waker"
	// WakerTunnelIngress routes the tunnel-only apps' hosts the same way,
	// on the tunnel entry point.
	WakerTunnelIngress = "hatchyard-waker-tunnel"
	wakerNamespace     = "hatchyard"
	wakerService       = "hatchyard"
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

// scalable are the workload kinds an app may have, by Kind: the
// collection path of each under a namespace.
var scalable = map[string]string{
	"Deployment":  "/apis/apps/v1/namespaces/%s/deployments",
	"StatefulSet": "/apis/apps/v1/namespaces/%s/statefulsets",
	// An app that upgrades blue/green runs as an Argo Rollout.
	"Rollout": "/apis/argoproj.io/v1alpha1/namespaces/%s/rollouts",
}

// workloadPath is the collection of kind in ns.
func workloadPath(kind, ns string) string {
	return fmt.Sprintf(scalable[kind], url.PathEscape(ns))
}

// Workloads lists the Deployments, StatefulSets and Argo Rollouts in the
// app's namespace. A cluster without Argo Rollouts (or a gateway not yet
// granted to read them) has none.
func (s Sleep) Workloads(ctx context.Context, ns, appID string) ([]gateway.Workload, error) {
	if err := s.E.AppNamespaceOwned(ctx, ns, appID); err != nil {
		return nil, err
	}
	var out []gateway.Workload
	for _, kind := range []string{"Deployment", "StatefulSet", "Rollout"} {
		data, err := s.E.do(ctx, "GET", workloadPath(kind, ns), "", nil, "")
		if kind == "Rollout" && (notFound(err) || forbidden(err)) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var ws []gateway.Workload
		if kind == "Rollout" {
			ws, err = parseRollouts(data)
		} else {
			ws, err = parseWorkloads(kind, data)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, ws...)
	}
	return out, nil
}

// parseRollouts reads a list of Argo Rollouts: each one's replicas, and
// whether it is Healthy with every replica it asks for ready.
func parseRollouts(data []byte) ([]gateway.Workload, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Replicas *int32 `json:"replicas"`
			} `json:"spec"`
			Status struct {
				Phase           string `json:"phase"`
				ReadyReplicas   int32  `json:"readyReplicas"`
				UpdatedReplicas int32  `json:"updatedReplicas"`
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
		ready := want == 0 || (st.Phase == "Healthy" && st.ReadyReplicas >= want && st.UpdatedReplicas >= want)
		out = append(out, gateway.Workload{Kind: "Rollout", Name: it.Metadata.Name, Replicas: want, Ready: ready})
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
	if _, ok := scalable[kind]; !ok {
		return fmt.Errorf("%s is not a kind of workload that sleeps", kind)
	}
	res := workloadPath(kind, ns)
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
	_, err := s.E.do(ctx, "PATCH", res+"/"+url.PathEscape(name)+"/scale", "", []byte(body), "application/merge-patch+json")
	return err
}

// RestartedAtAnnotation is the pod-template annotation Restart sets on a
// Deployment, as kubectl rollout restart sets kubectl.kubernetes.io/restartedAt.
const RestartedAtAnnotation = "hatchyard.dev/restartedAt"

// restartQuery names the gateway's field manager on a restart, so the
// restart is filed under hatchyard-gateway rather than under a name taken
// from the HTTP client. A restart is an update, not an apply, of a field no
// chart or app manifest renders, so a later server-side apply of the
// workload neither conflicts with it nor drops it.
var restartQuery = url.Values{"fieldManager": {fieldManager}}.Encode()

// Restart replaces the pods of one Deployment (a new restart annotation on
// its pod template: a rollout like any other) or Argo Rollout (its own
// restart, spec.restartAt), in the app's own namespace. The cluster lets
// the gateway change nothing else of a Rollout (internal/cluster/gateway.go).
func (s Sleep) Restart(ctx context.Context, ns, appID, kind, name string) error {
	if kind != "Deployment" && kind != "Rollout" {
		return fmt.Errorf("%s is not a kind of workload the gateway restarts", kind)
	}
	if err := needName("workload", name); err != nil {
		return err
	}
	if err := s.E.AppNamespaceOwned(ctx, ns, appID); err != nil {
		return err
	}
	at := time.Now().UTC().Format(time.RFC3339)
	path := workloadPath(kind, ns) + "/" + url.PathEscape(name)
	if kind == "Rollout" {
		// A merge patch: a custom resource takes no strategic merge.
		_, err := s.E.do(ctx, "PATCH", path, restartQuery, []byte(fmt.Sprintf(`{"spec":{"restartAt":%q}}`, at)), "application/merge-patch+json")
		return err
	}
	body := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{%q:%q}}}}}`, RestartedAtAnnotation, at)
	_, err := s.E.do(ctx, "PATCH", path, restartQuery, []byte(body), "application/strategic-merge-patch+json")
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

func wakerPath() string { return gatewayIngressPath(WakerIngress) }

// notFound reports whether err is the API's 404.
func notFound(err error) bool {
	var ue *gateway.UpstreamError
	return errors.As(err, &ue) && ue.Status == http.StatusNotFound
}

// forbidden reports whether err is the API's 403.
func forbidden(err error) bool {
	var ue *gateway.UpstreamError
	return errors.As(err, &ue) && ue.Status == http.StatusForbidden
}

// WakerHosts lists the hosts the waker routes; none when it is absent.
func (s Sleep) WakerHosts(ctx context.Context) ([]string, error) {
	return s.gatewayIngressHosts(ctx, wakerPath())
}

// SetWakerHosts makes the waker route exactly hosts to the gateway, with
// a route that outranks the apps' own; with no hosts it is removed.
func (s Sleep) SetWakerHosts(ctx context.Context, hosts []string) error {
	if len(hosts) == 0 {
		return s.deleteGatewayIngress(ctx, wakerPath())
	}
	body, err := WakerManifest(hosts, s.IngressClass, s.Wildcard)
	if err != nil {
		return err
	}
	return s.applyGatewayIngress(ctx, wakerPath(), body)
}

// TunnelWakerHosts lists the hosts the waker routes on the tunnel entry
// point and the workspace it routes them for; none when its Ingress is
// absent (tunnelIngressRoute).
func (s Sleep) TunnelWakerHosts(ctx context.Context) ([]string, string, error) {
	return s.tunnelIngressRoute(ctx, gatewayIngressPath(WakerTunnelIngress))
}

// SetTunnelWakerHosts makes the waker's tunnel Ingress route exactly
// hosts, the tunnel-only apps', behind workspace's tunnel allow list; with
// no hosts it is removed.
func (s Sleep) SetTunnelWakerHosts(ctx context.Context, workspace string, hosts []string) error {
	path := gatewayIngressPath(WakerTunnelIngress)
	if len(hosts) == 0 {
		return s.deleteGatewayIngress(ctx, path)
	}
	body, err := WakerTunnelManifest(hosts, workspace, s.IngressClass, s.Wildcard)
	if err != nil {
		return err
	}
	return s.applyGatewayIngress(ctx, path, body)
}

// gatewayIngressPath is one of the gateway's Ingresses, in its namespace.
func gatewayIngressPath(name string) string {
	return "/apis/networking.k8s.io/v1/namespaces/" + wakerNamespace + "/ingresses/" + name
}

// gatewayIngressHosts lists the hosts of one of the gateway's Ingresses,
// sorted; none when it is absent.
func (s Sleep) gatewayIngressHosts(ctx context.Context, path string) ([]string, error) {
	hosts, _, err := s.readGatewayIngress(ctx, path)
	return hosts, err
}

// tunnelIngressRoute lists the hosts of one of the gateway's tunnel
// Ingresses and the workspace it routes them for: its WorkspaceLabel,
// and "" when its entry point or middleware is not what that workspace
// gets (TunnelMiddleware), so the gateway writes it again.
func (s Sleep) tunnelIngressRoute(ctx context.Context, path string) ([]string, string, error) {
	hosts, meta, err := s.readGatewayIngress(ctx, path)
	if err != nil || hosts == nil {
		return hosts, "", err
	}
	ws := meta.Labels[WorkspaceLabel]
	if ws == "" || meta.Annotations[ingress.EntrypointsAnnotation] != netpeers.TunnelEntryPoint ||
		meta.Annotations[middlewaresAnnotation] != TunnelMiddleware(ws) {
		ws = ""
	}
	return hosts, ws, nil
}

// ingressMeta is what is read of an Ingress's metadata.
type ingressMeta struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
}

// readGatewayIngress reads one of the gateway's Ingresses: its hosts,
// sorted, and its metadata; no hosts when it is absent.
func (s Sleep) readGatewayIngress(ctx context.Context, path string) ([]string, ingressMeta, error) {
	data, err := s.E.do(ctx, "GET", path, "", nil, "")
	if notFound(err) {
		return nil, ingressMeta{}, nil
	}
	if err != nil {
		return nil, ingressMeta{}, err
	}
	var ing struct {
		Metadata ingressMeta `json:"metadata"`
		Spec     ingressSpec `json:"spec"`
	}
	if err := json.Unmarshal(data, &ing); err != nil {
		return nil, ingressMeta{}, fmt.Errorf("the cluster's answer was not understood")
	}
	var out []string
	for _, r := range ing.Spec.Rules {
		if r.Host != "" {
			out = append(out, r.Host)
		}
	}
	sort.Strings(out)
	return out, ing.Metadata, nil
}

// deleteGatewayIngress removes one of the gateway's Ingresses; gone
// already is fine.
func (s Sleep) deleteGatewayIngress(ctx context.Context, path string) error {
	_, err := s.E.do(ctx, "DELETE", path, "", nil, "")
	if notFound(err) {
		return nil
	}
	return err
}

// applyGatewayIngress writes one of the gateway's Ingresses.
func (s Sleep) applyGatewayIngress(ctx context.Context, path string, body []byte) error {
	q := url.Values{"fieldManager": {fieldManager}, "force": {"true"}}
	_, err := s.E.do(ctx, "PATCH", path, q.Encode(), body, "application/apply-patch+yaml")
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
	return gatewayIngress(gatewayRoute{name: WakerIngress, what: "waker", path: "/", priority: wakerPriority}, hosts, class, wildcard)
}

// WakerTunnelManifest is the waker's Ingress for tunnel-only apps' hosts:
// as WakerManifest, on the tunnel entry point alone, behind workspace's
// tunnel allow list.
func WakerTunnelManifest(hosts []string, workspace, class, wildcard string) ([]byte, error) {
	return gatewayIngress(gatewayRoute{name: WakerTunnelIngress, what: "waker", path: "/", priority: wakerPriority, workspace: workspace, tunnel: true}, hosts, class, wildcard)
}

// gatewayRoute is one of the gateway's Ingresses: its name, what it is
// called in a refusal, the path it routes on every host and its
// priority; tunnel puts it on the tunnel entry point behind workspace's
// tunnel allow list.
type gatewayRoute struct {
	name, what, path, priority string
	workspace                  string
	tunnel                     bool
}

// WorkspaceLabel names, on a tunnel Ingress of the gateway's, the
// workspace it routes for.
const WorkspaceLabel = "hatchyard.dev/workspace"

// TunnelMiddleware is how a tunnel Ingress of the gateway's names the
// tunnel allow list of workspace, in wakerNamespace.
func TunnelMiddleware(workspace string) string {
	return wakerNamespace + "-" + netpeers.TunnelAllowListName(workspace) + "@kubernetescrd"
}

// workspacePattern is a workspace key: a namespace name.
var workspacePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// gatewayIngress is one of the gateway's Ingresses for hosts, as JSON.
func gatewayIngress(r gatewayRoute, hosts []string, class, wildcard string) ([]byte, error) {
	if class == "" {
		class = "traefik"
	}
	hs := append([]string(nil), hosts...)
	sort.Strings(hs)
	var rules, tls []any
	for _, h := range hs {
		if !validHost(h) {
			return nil, fmt.Errorf("%q is not a host the %s may route", h, r.what)
		}
		tls = append(tls, map[string]any{"hosts": []string{h}})
		rules = append(rules, map[string]any{
			"host": h,
			"http": map[string]any{"paths": []any{map[string]any{
				"path": r.path, "pathType": "Prefix",
				"backend": map[string]any{"service": map[string]any{"name": wakerService, "port": map[string]any{"number": 80}}},
			}}},
		})
	}
	ann := ingress.TLSAnnotations(wildcard, hs...)
	ann["traefik.ingress.kubernetes.io/router.priority"] = r.priority
	labels := map[string]string{"app.kubernetes.io/managed-by": "hatchyard", "app.kubernetes.io/part-of": "hatchyard"}
	if r.tunnel {
		if !workspacePattern.MatchString(r.workspace) {
			return nil, fmt.Errorf("%q is not a workspace the %s may route for", r.workspace, r.what)
		}
		if r.workspace != wakerNamespace {
			// The cluster makes the workspace's tunnel allow list in the
			// workspace's namespace (cluster.TunnelAllowList), and these
			// Ingresses live in wakerNamespace and name it there: the two
			// agree only for the gateway of that namespace.
			return nil, fmt.Errorf("the private network's workspace %q is not this gateway's namespace %q, so the %s's tunnel routes are not written", r.workspace, wakerNamespace, r.what)
		}
		ann[ingress.EntrypointsAnnotation] = netpeers.TunnelEntryPoint
		ann[middlewaresAnnotation] = TunnelMiddleware(r.workspace)
		labels[WorkspaceLabel] = r.workspace
	}
	return json.Marshal(map[string]any{
		"apiVersion": "networking.k8s.io/v1",
		"kind":       "Ingress",
		"metadata": map[string]any{
			"name":        r.name,
			"namespace":   wakerNamespace,
			"labels":      labels,
			"annotations": ann,
		},
		"spec": map[string]any{
			"ingressClassName": class,
			"tls":              tls,
			"rules":            rules,
		},
	})
}
