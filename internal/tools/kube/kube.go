// Package kube is the gateway's small set of cluster verbs: list namespaces and
// workloads, read a pod's log, restart a deployment. It talks to the Kubernetes
// API over plain HTTPS with the gateway pod's service-account token, so there is
// no client-go and no kubeconfig; the ClusterRole the installer grants is the
// whole surface.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/obs"
)

const (
	// DefaultAPI is the in-cluster API address.
	DefaultAPI = "https://kubernetes.default.svc"
	// DefaultTokenFile and DefaultCAFile are where a pod finds its service account.
	DefaultTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	DefaultCAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	maxTail          = 2000
	maxBody          = 1 << 20
)

var namePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// reservedNamespace reports whether a namespace is one the gateway must never
// change: the cluster's own, the gateway's, and default. The ClusterRole the
// installer grants cannot exclude namespaces, so the tool does.
func reservedNamespace(ns string) bool {
	return ns == "hatchyard" || ns == "hatchyard-backups" || ns == "default" || strings.HasPrefix(ns, "kube-")
}

// Executor runs kind "kube" upstreams.
type Executor struct {
	api       string
	tokenFile string
	client    *http.Client
}

// New makes an executor for the API at apiURL, authenticating with the token
// in tokenFile (re-read on every call, since the kubelet rotates it) and
// trusting caFile when given.
func New(apiURL, tokenFile, caFile string, client *http.Client) (*Executor, error) {
	if apiURL == "" {
		apiURL = DefaultAPI
	}
	if tokenFile == "" {
		tokenFile = DefaultTokenFile
	}
	if _, err := os.Stat(tokenFile); err != nil {
		return nil, fmt.Errorf("the service account token %s is not readable: the kube tools need to run inside the cluster", tokenFile)
	}
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
		if caFile != "" {
			pem, err := os.ReadFile(caFile)
			if err != nil {
				return nil, fmt.Errorf("the cluster certificate %s could not be read: %v", caFile, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("the cluster certificate %s is not valid", caFile)
			}
			client.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
		}
	}
	return &Executor{api: strings.TrimRight(apiURL, "/"), tokenFile: tokenFile, client: client}, nil
}

// Kind is "kube".
func (*Executor) Kind() string { return "kube" }

// Bundle is the built-in kube bundle: five tools, two scopes.
func Bundle() gateway.Bundle {
	up := func(op string) json.RawMessage { return json.RawMessage(`{"kind":"kube","op":"` + op + `"}`) }
	nsProp := `"namespace":{"type":"string","description":"The namespace"}`
	return gateway.Bundle{
		Name: "kube",
		Tools: []gateway.Tool{
			{Name: "kube.namespaces_list", Description: "List the cluster's namespaces with their age.", InputSchema: json.RawMessage(`{"type":"object"}`), Upstream: up("namespaces_list")},
			{Name: "kube.workloads_list", Description: "List the deployments, stateful sets and pods in a namespace with their readiness.", InputSchema: json.RawMessage(`{"type":"object","properties":{` + nsProp + `},"required":["namespace"]}`), Upstream: up("workloads_list")},
			{Name: "kube.pod_logs", Description: "Read the last lines of a pod's log (at most 2000 lines).", InputSchema: json.RawMessage(`{"type":"object","properties":{` + nsProp + `,"pod":{"type":"string"},"container":{"type":"string","description":"Only when the pod has several"},"tail":{"type":"integer","description":"How many lines, default 200"}},"required":["namespace","pod"]}`), Upstream: up("pod_logs")},
			{Name: "kube.deployment_restart", Description: "Restart a deployment by rolling its pods, the way kubectl rollout restart does.", InputSchema: json.RawMessage(`{"type":"object","properties":{` + nsProp + `,"name":{"type":"string","description":"The deployment"}},"required":["namespace","name"]}`), Upstream: up("deployment_restart")},
			{Name: "kube.ingress_hosts", Description: "List the public URLs of what runs in an application namespace, from its Ingress hosts.", InputSchema: json.RawMessage(`{"type":"object","properties":{` + nsProp + `},"required":["namespace"]}`), Upstream: up("ingress_hosts")},
		},
		Scopes: map[string][]string{
			"read":    {"kube.namespaces_list", "kube.workloads_list", "kube.pod_logs", "kube.ingress_hosts"},
			"restart": {"kube.deployment_restart"},
		},
	}
}

type args struct {
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	Container string `json:"container"`
	Name      string `json:"name"`
	Tail      int    `json:"tail"`
}

// Invoke runs one op. The secret parameter is unused: the token comes from the
// service account file.
func (e *Executor) Invoke(ctx context.Context, upstream json.RawMessage, _ string, raw json.RawMessage) (json.RawMessage, error) {
	var up struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(upstream, &up); err != nil {
		return nil, fmt.Errorf("the kube upstream is not valid: %v", err)
	}
	var a args
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("arguments must be a JSON object: %v", err)
		}
	}
	if err := appNamespaceAllowed(ctx, a.Namespace); err != nil {
		return nil, err
	}
	switch up.Op {
	case "namespaces_list":
		return e.namespaces(ctx)
	case "workloads_list":
		if err := needName("namespace", a.Namespace); err != nil {
			return nil, err
		}
		return e.workloads(ctx, a.Namespace)
	case "ingress_hosts":
		if err := needName("namespace", a.Namespace); err != nil {
			return nil, err
		}
		if systemNamespace(a.Namespace) {
			return nil, fmt.Errorf("%s is one of the stack's own namespaces, not an application's; its addresses are not listed here", a.Namespace)
		}
		urls, err := e.IngressURLs(ctx, a.Namespace)
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"namespace": a.Namespace, "urls": urls})
	case "pod_logs":
		if err := needName("namespace", a.Namespace); err != nil {
			return nil, err
		}
		if err := needName("pod", a.Pod); err != nil {
			return nil, err
		}
		// The stack's own logs can carry tokens, addresses and other
		// workspaces' requests; the ClusterRole cannot exclude namespaces,
		// so the tool does.
		if systemNamespace(a.Namespace) || reservedNamespace(a.Namespace) {
			return nil, fmt.Errorf("%s is one of the stack's own namespaces, not an application's; its logs are not shown here. Ask for logs from an application namespace (see kube.namespaces_list)", a.Namespace)
		}
		return e.podLogs(ctx, a)
	case "deployment_restart":
		if err := needName("namespace", a.Namespace); err != nil {
			return nil, err
		}
		if err := needName("name", a.Name); err != nil {
			return nil, err
		}
		if reservedNamespace(a.Namespace) {
			return nil, fmt.Errorf("%s is not a namespace the gateway may change; only application namespaces can be restarted", a.Namespace)
		}
		return e.restart(ctx, a.Namespace, a.Name)
	}
	return nil, fmt.Errorf("the kube tools have no operation %q", up.Op)
}

// appNamespaceAllowed refuses a recipe app's namespace (app-<name>) to a
// key without a grant on the apps bundle: an app's pods may log the
// credentials bound to it, and the kube tools could otherwise read them.
func appNamespaceAllowed(ctx context.Context, ns string) error {
	if !strings.HasPrefix(ns, "app-") {
		return nil
	}
	if k, ok := gateway.KeyFromContext(ctx); ok && gateway.CanSeeApps(k) {
		return nil
	}
	return fmt.Errorf("%s is an app's namespace; this key needs an apps grant (apps:read) to look into it", ns)
}

func needName(field, v string) error {
	if v == "" {
		return fmt.Errorf("the argument %q is required", field)
	}
	if !namePattern.MatchString(v) || len(v) > 253 {
		return fmt.Errorf("%q is not a valid Kubernetes name for %s", v, field)
	}
	return nil
}

// get and patch are the two request shapes; both map non-2xx to UpstreamError
// in plain words and never include the token.
func (e *Executor) do(ctx context.Context, method, path, query string, body []byte, contentType string) ([]byte, error) {
	token, err := os.ReadFile(e.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("the service account token could not be read")
	}
	u := e.api + path
	if query != "" {
		u += "?" + query
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return nil, err
	}
	obs.SetRequestHeader(req)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	req.Header.Set("Accept", "application/json")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, context.DeadlineExceeded
		}
		return nil, fmt.Errorf("the Kubernetes API could not be reached")
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &gateway.UpstreamError{Status: resp.StatusCode, Body: explain(resp.StatusCode, method, path, data)}
	}
	return data, nil
}

// explain turns a Kubernetes error into one sentence a person understands.
func explain(status int, method, path string, data []byte) string {
	what := "reach " + path
	parts := strings.Split(strings.Trim(path, "/"), "/")
	// .../namespaces/<ns>/<resource>[/<name>[/log]]
	for i, p := range parts {
		if p == "namespaces" && i+2 < len(parts) {
			res := parts[i+2]
			if len(parts) > i+4 && parts[i+4] == "log" {
				res = "pods/log"
			}
			verb := map[string]string{"GET": "read", "PATCH": "change", "POST": "create", "DELETE": "delete"}[method]
			what = fmt.Sprintf("%s %s in namespace %s", verb, res, parts[i+1])
		}
	}
	switch status {
	case 401:
		return "the gateway's service account is not accepted by the cluster"
	case 403:
		return "the gateway's service account may not " + what
	case 404:
		return "the cluster has no such " + what[strings.LastIndex(what, " ")+1:] + " (" + what + ")"
	}
	var st struct {
		Message string `json:"message"`
	}
	json.Unmarshal(data, &st)
	msg := st.Message
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300])
	}
	return fmt.Sprintf("the cluster answered %d trying to %s: %s", status, what, msg)
}

type meta struct {
	Name              string `json:"name"`
	CreationTimestamp string `json:"creationTimestamp"`
}

func age(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return "-"
	}
	d := time.Since(t)
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func (e *Executor) namespaces(ctx context.Context) (json.RawMessage, error) {
	data, err := e.do(ctx, "GET", "/api/v1/namespaces", "", nil, "")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Metadata meta `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("the cluster's answer was not understood")
	}
	out := make([]map[string]string, 0, len(list.Items))
	for _, it := range list.Items {
		if appNamespaceAllowed(ctx, it.Metadata.Name) != nil {
			continue // an app's namespace, for keys with an apps grant only
		}
		out = append(out, map[string]string{"name": it.Metadata.Name, "age": age(it.Metadata.CreationTimestamp)})
	}
	return json.Marshal(out)
}

type workload struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Ready    string `json:"ready"`
	Restarts int    `json:"restarts,omitempty"`
	Age      string `json:"age"`
}

func (e *Executor) workloads(ctx context.Context, ns string) (json.RawMessage, error) {
	var out []workload
	for _, kind := range []struct{ kind, path string }{{"Deployment", "/apis/apps/v1/namespaces/%s/deployments"}, {"StatefulSet", "/apis/apps/v1/namespaces/%s/statefulsets"}} {
		data, err := e.do(ctx, "GET", fmt.Sprintf(kind.path, url.PathEscape(ns)), "", nil, "")
		if err != nil {
			return nil, err
		}
		var list struct {
			Items []struct {
				Metadata meta `json:"metadata"`
				Spec     struct {
					Replicas *int `json:"replicas"`
				} `json:"spec"`
				Status struct {
					ReadyReplicas int `json:"readyReplicas"`
				} `json:"status"`
			} `json:"items"`
		}
		if err := json.Unmarshal(data, &list); err != nil {
			return nil, fmt.Errorf("the cluster's answer was not understood")
		}
		for _, it := range list.Items {
			want := 1
			if it.Spec.Replicas != nil {
				want = *it.Spec.Replicas
			}
			out = append(out, workload{Kind: kind.kind, Name: it.Metadata.Name, Ready: fmt.Sprintf("%d/%d", it.Status.ReadyReplicas, want), Age: age(it.Metadata.CreationTimestamp)})
		}
	}
	data, err := e.do(ctx, "GET", "/api/v1/namespaces/"+url.PathEscape(ns)+"/pods", "", nil, "")
	if err != nil {
		return nil, err
	}
	var pods struct {
		Items []struct {
			Metadata meta `json:"metadata"`
			Status   struct {
				Phase             string `json:"phase"`
				ContainerStatuses []struct {
					Ready        bool `json:"ready"`
					RestartCount int  `json:"restartCount"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &pods); err != nil {
		return nil, fmt.Errorf("the cluster's answer was not understood")
	}
	for _, p := range pods.Items {
		restarts := 0
		for _, c := range p.Status.ContainerStatuses {
			restarts += c.RestartCount
		}
		out = append(out, workload{Kind: "Pod", Name: p.Metadata.Name, Ready: p.Status.Phase, Restarts: restarts, Age: age(p.Metadata.CreationTimestamp)})
	}
	if out == nil {
		out = []workload{}
	}
	return json.Marshal(out)
}

// systemNamespace reports whether ns is the cluster's, the gateway's or the
// namespace of a bundle in the catalog (each bundle installs into one named
// after it).
func systemNamespace(ns string) bool {
	if ns == "hatchyard" || strings.HasPrefix(ns, "kube-") {
		return true
	}
	_, err := fs.Stat(bundlesfs.FS, path.Join(ns, "hatchyard.yaml"))
	return err == nil
}

// IngressURLs returns a URL for every host of every Ingress rule in a
// namespace, sorted and without repeats: https when the Ingress has a TLS
// entry for the host, http when it has none. An empty list when there are
// no Ingresses.
func (e *Executor) IngressURLs(ctx context.Context, ns string) ([]string, error) {
	data, err := e.do(ctx, "GET", "/apis/networking.k8s.io/v1/namespaces/"+url.PathEscape(ns)+"/ingresses", "", nil, "")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Spec struct {
				Rules []struct {
					Host string `json:"host"`
				} `json:"rules"`
				TLS []struct {
					Hosts []string `json:"hosts"`
				} `json:"tls"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("the cluster's answer was not understood")
	}
	secure := map[string]bool{} // host -> some Ingress terminates TLS for it
	for _, it := range list.Items {
		for _, r := range it.Spec.Rules {
			if r.Host == "" || strings.Contains(r.Host, "*") {
				continue
			}
			if _, seen := secure[r.Host]; !seen {
				secure[r.Host] = false // listed, even with no TLS
			}
			for _, t := range it.Spec.TLS {
				if len(t.Hosts) == 0 || slices.Contains(t.Hosts, r.Host) {
					secure[r.Host] = true
				}
			}
		}
	}
	urls := []string{}
	for h, tls := range secure {
		if tls {
			urls = append(urls, "https://"+h)
		} else {
			urls = append(urls, "http://"+h)
		}
	}
	sort.Strings(urls)
	return urls, nil
}

// IngressHosts returns every host of every Ingress rule in the cluster,
// wildcards included, sorted and once each: the hosts a new app's address
// must not be (gateway.SetHostsInUse).
func (e *Executor) IngressHosts(ctx context.Context) ([]string, error) {
	data, err := e.do(ctx, "GET", "/apis/networking.k8s.io/v1/ingresses", "", nil, "")
	if err != nil {
		return nil, err
	}
	var list struct {
		Items []struct {
			Spec struct {
				Rules []struct {
					Host string `json:"host"`
				} `json:"rules"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("the cluster's answer was not understood")
	}
	hosts := []string{}
	for _, it := range list.Items {
		for _, r := range it.Spec.Rules {
			if r.Host != "" && !slices.Contains(hosts, r.Host) {
				hosts = append(hosts, r.Host)
			}
		}
	}
	sort.Strings(hosts)
	return hosts, nil
}

func (e *Executor) podLogs(ctx context.Context, a args) (json.RawMessage, error) {
	tail := a.Tail
	if tail <= 0 {
		tail = 200
	}
	if tail > maxTail {
		tail = maxTail
	}
	q := url.Values{"tailLines": {strconv.Itoa(tail)}}
	if a.Container != "" {
		if err := needName("container", a.Container); err != nil {
			return nil, err
		}
		q.Set("container", a.Container)
	}
	data, err := e.do(ctx, "GET", "/api/v1/namespaces/"+url.PathEscape(a.Namespace)+"/pods/"+url.PathEscape(a.Pod)+"/log", q.Encode(), nil, "")
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"pod": a.Pod, "namespace": a.Namespace, "lines": tail, "log": string(data)})
}

func (e *Executor) restart(ctx context.Context, ns, name string) (json.RawMessage, error) {
	patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"hatchyard.dev/restartedAt":%q}}}}}`, time.Now().UTC().Format(time.RFC3339))
	if _, err := e.do(ctx, "PATCH", "/apis/apps/v1/namespaces/"+url.PathEscape(ns)+"/deployments/"+url.PathEscape(name), restartQuery, []byte(patch), "application/strategic-merge-patch+json"); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string{"restarted": name, "namespace": ns, "note": "the pods are being replaced one by one; check kube.workloads_list in a minute"})
}
