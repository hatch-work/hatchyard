// Package argocd is the gateway's composite ArgoCD operation: deploy_and_wait
// creates an application if it is missing, syncs it and waits until it is
// healthy. The bundle's tools.yaml declares it with upstream kind "argocd"
// (the installer fills in the host); the single-call tools (list, get, create,
// sync, delete) are plain http upstreams there. Only the multi-step one needs Go.
package argocd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

const (
	defaultTimeout = 300 * time.Second
	maxTimeout     = 600 * time.Second
	maxBody        = 1 << 20
)

var (
	namePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	// systemNamespaces are never deploy targets through the gateway.
	systemNamespaces = map[string]bool{"kube-system": true, "kube-public": true, "kube-node-lease": true, "hatchyard": true, "argocd": true, "gitea": true, "jenkins": true}
)

// Executor runs kind "argocd" upstreams: {kind: argocd, op: deploy_and_wait,
// url: <argocd base url>, auth: {secret: api-token}}.
type Executor struct {
	// HTTP is the client; nil means a client that never follows redirects.
	HTTP *http.Client
	// Poll is how often the application is read while waiting; 0 means 5 s.
	Poll time.Duration
}

// Kind is "argocd".
func (*Executor) Kind() string { return "argocd" }

type deployArgs struct {
	Name      string `json:"name"`
	RepoURL   string `json:"repo_url"`
	Path      string `json:"path"`
	Namespace string `json:"namespace"`
	Revision  string `json:"revision"`
	Timeout   int    `json:"timeout"`
}

func (a *deployArgs) validate() error {
	if !namePattern.MatchString(a.Name) || len(a.Name) > 63 {
		return fmt.Errorf("name must be lower-case letters, digits and dashes, at most 63 characters")
	}
	u, err := url.Parse(a.RepoURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("repo_url must be an https Git URL")
	}
	if a.Path == "" {
		a.Path = "."
	}
	if strings.HasPrefix(a.Path, "/") || strings.Contains(a.Path, "..") {
		return fmt.Errorf("path must be a folder inside the repository, without .. or a leading slash")
	}
	if !namePattern.MatchString(a.Namespace) || systemNamespaces[a.Namespace] {
		return fmt.Errorf("namespace %q is not one applications may deploy into", a.Namespace)
	}
	if a.Revision == "" {
		a.Revision = "main"
	}
	if strings.ContainsAny(a.Revision, " \t\n") || len(a.Revision) > 200 {
		return fmt.Errorf("revision must be a branch or tag name")
	}
	if a.Timeout <= 0 {
		a.Timeout = int(defaultTimeout.Seconds())
	}
	if time.Duration(a.Timeout)*time.Second > maxTimeout {
		a.Timeout = int(maxTimeout.Seconds())
	}
	return nil
}

// Invoke runs the op. The secret is the ArgoCD account token.
func (e *Executor) Invoke(ctx context.Context, upstream json.RawMessage, secret string, raw json.RawMessage) (json.RawMessage, error) {
	var up struct {
		Op  string `json:"op"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(upstream, &up); err != nil {
		return nil, fmt.Errorf("the argocd upstream is not valid: %v", err)
	}
	if up.Op != "deploy_and_wait" {
		return nil, fmt.Errorf("the argocd executor has no operation %q", up.Op)
	}
	base := strings.TrimRight(up.URL, "/")
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	var a deployArgs
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("arguments must be a JSON object: %v", err)
		}
	}
	if err := a.validate(); err != nil {
		return nil, err
	}
	c := &client{exec: e, base: base, token: secret}
	return c.deployAndWait(ctx, a)
}

type client struct {
	exec  *Executor
	base  string
	token string
}

var noRedirects = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 60 * time.Second}

// do sends one request; non-2xx becomes UpstreamError with the token scrubbed.
func (c *client) do(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	h := c.exec.HTTP
	if h == nil {
		h = noRedirects
	}
	resp, err := h.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, context.DeadlineExceeded
		}
		return 0, nil, fmt.Errorf("ArgoCD could not be reached")
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if c.token != "" {
		data = bytes.ReplaceAll(data, []byte(c.token), []byte("[redacted]"))
	}
	if resp.StatusCode == 404 {
		return 404, data, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := string(data)
		if r := []rune(msg); len(r) > 500 {
			msg = string(r[:500])
		}
		return resp.StatusCode, nil, &gateway.UpstreamError{Status: resp.StatusCode, Body: msg}
	}
	return resp.StatusCode, data, nil
}

type appStatus struct {
	Status struct {
		Health struct {
			Status string `json:"status"`
		} `json:"health"`
		Sync struct {
			Status   string `json:"status"`
			Revision string `json:"revision"`
		} `json:"sync"`
	} `json:"status"`
}

func (c *client) deployAndWait(ctx context.Context, a deployArgs) (json.RawMessage, error) {
	path := "/api/v1/applications/" + url.PathEscape(a.Name)
	status, _, err := c.do(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	created := false
	if status == 404 {
		app := map[string]any{
			"metadata": map[string]any{"name": a.Name},
			"spec": map[string]any{
				"project":     "default",
				"source":      map[string]any{"repoURL": a.RepoURL, "path": a.Path, "targetRevision": a.Revision},
				"destination": map[string]any{"server": "https://kubernetes.default.svc", "namespace": a.Namespace},
				"syncPolicy":  map[string]any{"automated": map[string]any{"prune": false, "selfHeal": true}, "syncOptions": []string{"CreateNamespace=true"}},
			},
		}
		if _, _, err := c.do(ctx, "POST", "/api/v1/applications", app); err != nil {
			return nil, err
		}
		created = true
	}
	if _, _, err := c.do(ctx, "POST", path+"/sync", map[string]any{"prune": false}); err != nil {
		return nil, err
	}
	poll := c.exec.Poll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	deadline := time.Now().Add(time.Duration(a.Timeout) * time.Second)
	last := appStatus{}
	for {
		_, data, err := c.do(ctx, "GET", path, nil)
		if err != nil {
			return nil, err
		}
		json.Unmarshal(data, &last)
		if last.Status.Health.Status == "Healthy" && last.Status.Sync.Status == "Synced" {
			return json.Marshal(map[string]any{"name": a.Name, "created": created, "health": "Healthy", "sync": "Synced", "revision": last.Status.Sync.Revision, "namespace": a.Namespace})
		}
		if last.Status.Health.Status == "Degraded" {
			return nil, fmt.Errorf("application %s is Degraded after the sync; read argocd.app_get for the resources that failed", a.Name)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("application %s did not become healthy within %d seconds (last seen: health %s, sync %s)", a.Name, a.Timeout, orUnknown(last.Status.Health.Status), orUnknown(last.Status.Sync.Status))
		}
		select {
		case <-ctx.Done():
			return nil, context.DeadlineExceeded
		case <-time.After(poll):
		}
	}
}

func orUnknown(s string) string {
	if s == "" {
		return "Unknown"
	}
	return s
}
