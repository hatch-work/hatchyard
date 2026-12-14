// Package argocd is the gateway's composite ArgoCD operations: deploy_and_wait
// syncs an application that exists and waits until it is healthy; app_create
// makes one, only in a project that already allows its namespace; history,
// rollback, auto-sync, delete and the Rollout actions. The bundle's
// tools.yaml declares them with upstream kind "argocd" (the installer fills
// in the host); the single-call tools (list, get, sync) are plain http
// upstreams.
package argocd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/obs"
)

const (
	defaultTimeout = 50 * time.Second
	maxTimeout     = 600 * time.Second
	maxBody        = 1 << 20
)

var (
	namePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	// systemNamespaces are never deploy targets through the gateway.
	systemNamespaces = map[string]bool{"kube-system": true, "kube-public": true, "kube-node-lease": true, "hatchyard": true, "hatchyard-backups": true, "argocd": true, "gitea": true, "jenkins": true}
)

// Executor runs kind "argocd" upstreams: {kind: argocd, op: deploy_and_wait,
// url: <argocd base url>, auth: {secret: api-token}}.
type Executor struct {
	// HTTP is the client; nil means a client that never follows redirects.
	HTTP *http.Client
	// Poll is how often the application is read while waiting; 0 means 5 s.
	Poll time.Duration
	// URLs, when set, returns the public https URLs of what runs in a
	// namespace (the Ingress hosts). deploy_and_wait adds them to its result;
	// a failure here never fails a deploy.
	URLs func(ctx context.Context, namespace string) ([]string, error)
}

// Kind is "argocd".
func (*Executor) Kind() string { return "argocd" }

type deployArgs struct {
	Name      string `json:"name"`
	RepoURL   string `json:"repo_url"`
	Path      string `json:"path"`
	Namespace string `json:"namespace"`
	Revision  string `json:"revision"`
	// Project is the ArgoCD project (app_create); never the default one.
	Project string `json:"project"`
	// SourceRepo marks the application as this Gitea org/repo's, for the
	// build pipeline (annotation hatchyard.dev/source-repo).
	SourceRepo string `json:"source_repo"`
	// Images are the images the application runs, each image@sha256:digest
	// (app_create): kustomize sets them in its manifests.
	Images []string `json:"images"`
	// Change is the change that puts the application live, for its
	// annotation (app_create).
	Change  int64 `json:"change"`
	Timeout int   `json:"timeout_seconds"`
	// OldTimeout is the former name of the argument.
	OldTimeout int `json:"timeout"`
}

// validateWait checks deploy_and_wait's arguments: a name and a timeout.
func (a *deployArgs) validateWait() error {
	if !namePattern.MatchString(a.Name) || len(a.Name) > 63 {
		return fmt.Errorf("name must be lower-case letters, digits and dashes, at most 63 characters")
	}
	a.timeout()
	return nil
}

func (a *deployArgs) timeout() {
	if a.Timeout <= 0 {
		a.Timeout = a.OldTimeout
	}
	if a.Timeout <= 0 {
		a.Timeout = int(defaultTimeout.Seconds())
	}
	if time.Duration(a.Timeout)*time.Second > maxTimeout {
		a.Timeout = int(maxTimeout.Seconds())
	}
}

// AnnotationSourceRepo marks an application as one repository's.
const AnnotationSourceRepo = "hatchyard.dev/source-repo"

// AnnotationChange is the change that last put an application live;
// AnnotationDeployedSHA the commit its images were built from.
const (
	AnnotationChange      = "hatchyard.dev/change"
	AnnotationDeployedSHA = "hatchyard.dev/deployed-sha"
)

var (
	commitPattern      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	pinnedImagePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*@sha256:[0-9a-f]{64}$`)
)

// maxImages is how many images one application may be given.
const maxImages = 20

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// validate checks app_create's arguments.
func (a *deployArgs) validate() error {
	if !namePattern.MatchString(a.Name) || len(a.Name) > 63 {
		return fmt.Errorf("name must be lower-case letters, digits and dashes, at most 63 characters")
	}
	if a.SourceRepo != "" && (!repoPattern.MatchString(a.SourceRepo) || len(a.SourceRepo) > 200) {
		return fmt.Errorf("source_repo must be a Gitea repository as org/repo")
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
	// An application runs exactly what a change put live: one commit, and
	// its images by digest. Never a branch, which would move with every
	// push.
	if !commitPattern.MatchString(a.Revision) {
		return fmt.Errorf("revision must be the full 40-character commit to run: an application runs only what a change put live, never a branch")
	}
	if len(a.Images) > maxImages {
		return fmt.Errorf("images may list at most %d images", maxImages)
	}
	for _, im := range a.Images {
		if !pinnedImagePattern.MatchString(im) || len(im) > 300 {
			return fmt.Errorf("each image must be name@sha256:digest, by its 64-character digest")
		}
	}
	if a.Change < 0 {
		return fmt.Errorf("change must be the number of the change that puts it live")
	}
	if a.Project == "" || a.Project == "default" {
		return fmt.Errorf("project must name an ArgoCD project that allows namespace %s; the default project allows nothing", a.Namespace)
	}
	if !namePattern.MatchString(a.Project) || len(a.Project) > 63 {
		return fmt.Errorf("project must be an ArgoCD project name: lower-case letters, digits and dashes, at most 63 characters")
	}
	a.timeout()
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
	base := strings.TrimRight(up.URL, "/")
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	c := &client{exec: e, base: base, token: secret}
	switch up.Op {
	case "deploy_and_wait":
		var a deployArgs
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		if err := a.validateWait(); err != nil {
			return nil, err
		}
		return c.deployAndWait(ctx, a)
	case "app_create":
		var a deployArgs
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		if err := a.validate(); err != nil {
			return nil, err
		}
		return c.create(ctx, a)
	case "app_history", "app_rollback", "app_autosync", "app_sync":
		var a appArgs
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		if !namePattern.MatchString(a.Name) || len(a.Name) > 63 {
			return nil, fmt.Errorf("name must be the application name: lower-case letters, digits and dashes")
		}
		switch up.Op {
		case "app_history":
			return c.history(ctx, a.Name)
		case "app_sync":
			return c.syncApp(ctx, a.Name)
		case "app_rollback":
			// ArgoCD numbers deployments from 0: the first one is id 0.
			if a.ID == nil || *a.ID < 0 {
				return nil, fmt.Errorf("id must be a deployment id from argocd.app_history")
			}
			return c.rollback(ctx, a.Name, *a.ID)
		default:
			if a.Enabled == nil {
				return nil, fmt.Errorf("enabled must be true or false")
			}
			return c.autosync(ctx, a.Name, *a.Enabled)
		}
	case "app_delete":
		var a deleteArgs
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		if !namePattern.MatchString(a.Name) || len(a.Name) > 63 {
			return nil, fmt.Errorf("name must be the application name: lower-case letters, digits and dashes")
		}
		return c.deleteApp(ctx, a.Name, a.Cascade != nil && *a.Cascade)
	case "app_promote", "app_abort":
		var a rolloutArgs
		if err := decodeArgs(raw, &a); err != nil {
			return nil, err
		}
		if !namePattern.MatchString(a.Name) || len(a.Name) > 63 {
			return nil, fmt.Errorf("name must be the application name: lower-case letters, digits and dashes")
		}
		if a.Rollout != "" && (!namePattern.MatchString(a.Rollout) || len(a.Rollout) > 63) {
			return nil, fmt.Errorf("rollout must be a Rollout name: lower-case letters, digits and dashes")
		}
		if up.Op == "app_promote" {
			return c.rolloutAction(ctx, a, "promote-full", "traffic switched to the new version now; the previous version is kept for a quick switch back")
		}
		return c.rolloutAction(ctx, a, "abort", "rollout aborted; traffic stays on the version that was live")
	}
	return nil, fmt.Errorf("the argocd executor has no operation %q", up.Op)
}

func decodeArgs(raw json.RawMessage, into any) error {
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, into); err != nil {
			return fmt.Errorf("arguments must be a JSON object: %v", err)
		}
	}
	return nil
}

type appArgs struct {
	Name string `json:"name"`
	// ID is a pointer so a missing id is told apart from id 0, ArgoCD's
	// first deployment.
	ID      *int  `json:"id"`
	Enabled *bool `json:"enabled"`
}

type deleteArgs struct {
	Name    string `json:"name"`
	Cascade *bool  `json:"cascade"`
}

// deleteApp removes an application. With cascade ArgoCD deletes what it
// deployed first, in the foreground: the application goes only once that is
// gone, pods included. Without it only the application goes.
//
// ArgoCD 3.1 refuses a propagation policy when cascade is false ("cannot set
// propagation policy when cascading is disabled"), and reads a missing
// cascade as true, so the query is built here rather than from a fixed
// template: cascade=false alone, or cascade=true with the foreground policy.
func (c *client) deleteApp(ctx context.Context, name string, cascade bool) (json.RawMessage, error) {
	q := url.Values{}
	q.Set("cascade", strconv.FormatBool(cascade))
	if cascade {
		q.Set("propagationPolicy", "foreground")
	}
	status, _, err := c.do(ctx, "DELETE", "/api/v1/applications/"+url.PathEscape(name)+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if status == 404 {
		// A 404, so callers can tell "already gone" from a failure.
		return nil, &gateway.UpstreamError{Status: 404, Body: fmt.Sprintf("there is no application %q; argocd.app_list shows the ones that exist", name)}
	}
	note := "The application is removed from ArgoCD; what it deployed keeps running in the cluster."
	if cascade {
		note = "ArgoCD is deleting what the application deployed; the application itself goes once that has stopped."
	}
	return json.Marshal(map[string]any{"name": name, "deleted": true, "cascade": cascade, "note": note})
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
	obs.SetRequestHeader(req)
	req.Header.Set("Accept", "application/json")
	// ArgoCD refuses a change without a JSON content type (415), even a
	// DELETE with no body.
	if body != nil || method != "GET" {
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
		OperationState struct {
			Phase string `json:"phase"`
		} `json:"operationState"`
		Health struct {
			Status string `json:"status"`
		} `json:"health"`
		Sync struct {
			Status   string `json:"status"`
			Revision string `json:"revision"`
		} `json:"sync"`
	} `json:"status"`
}

// application is the ArgoCD application a validated deployArgs asks for.
// With makeNamespace ArgoCD creates the namespace when missing (only for a
// project that may hold Namespaces; a template's namespace is made by
// Hatchyard and its project may not).
func application(a deployArgs, makeNamespace bool) map[string]any {
	opts := []string{"RespectIgnoreDifferences=true"}
	if makeNamespace {
		opts = append([]string{"CreateNamespace=true"}, opts...)
	}
	meta := map[string]any{"name": a.Name}
	ann := map[string]string{}
	if a.SourceRepo != "" {
		ann[AnnotationSourceRepo] = a.SourceRepo
	}
	if a.Change > 0 {
		ann[AnnotationChange] = strconv.FormatInt(a.Change, 10)
	}
	if len(a.Images) > 0 {
		ann[AnnotationDeployedSHA] = a.Revision
	}
	if len(ann) > 0 {
		meta["annotations"] = ann
	}
	source := map[string]any{"repoURL": a.RepoURL, "path": a.Path, "targetRevision": a.Revision}
	if len(a.Images) > 0 {
		var ims []string
		for _, im := range a.Images {
			name, _, _ := strings.Cut(im, "@")
			ims = append(ims, name+"="+im)
		}
		source["kustomize"] = map[string]any{"images": ims}
	}
	return map[string]any{
		"metadata": meta,
		"spec": map[string]any{
			"project":           a.Project,
			"source":            source,
			"destination":       map[string]any{"server": "https://kubernetes.default.svc", "namespace": a.Namespace},
			"syncPolicy":        map[string]any{"automated": map[string]any{"prune": false, "selfHeal": true}, "syncOptions": opts},
			"ignoreDifferences": []map[string]any{{"group": "", "kind": "Service", "jsonPointers": []string{"/spec/selector"}}},
		},
	}
}

// mayMakeNamespaces reports whether a project's cluster-wide kinds include
// Namespace.
func mayMakeNamespaces(project []byte) bool {
	var p struct {
		Spec struct {
			Cluster []struct {
				Group string `json:"group"`
				Kind  string `json:"kind"`
			} `json:"clusterResourceWhitelist"`
		} `json:"spec"`
	}
	if json.Unmarshal(project, &p) != nil {
		return false
	}
	for _, k := range p.Spec.Cluster {
		if k.Group == "" && k.Kind == "Namespace" {
			return true
		}
	}
	return false
}

// inCluster is the only cluster applications deploy to.
const inCluster = "https://kubernetes.default.svc"

// covers reports whether a project's destinations allow namespace on this
// cluster. Only exact names count: a pattern such as "*" or "app-*" is not
// taken as permission, so a project that names everything is refused.
func covers(project []byte, namespace string) bool {
	var p struct {
		Spec struct {
			Destinations []struct {
				Server    string `json:"server"`
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"destinations"`
		} `json:"spec"`
	}
	if json.Unmarshal(project, &p) != nil {
		return false
	}
	for _, d := range p.Spec.Destinations {
		onCluster := d.Server == inCluster || (d.Server == "" && d.Name == "in-cluster")
		if onCluster && d.Namespace == namespace {
			return true
		}
	}
	return false
}

// create makes the application, once: the project must exist and name the
// namespace among its destinations, and an application already there with
// the same project, repository, namespace and source repository is fine (a
// retry); one with others is refused.
func (c *client) create(ctx context.Context, a deployArgs) (json.RawMessage, error) {
	status, project, err := c.do(ctx, "GET", "/api/v1/projects/"+url.PathEscape(a.Project), nil)
	if err != nil {
		return nil, err
	}
	if status == 404 {
		return nil, fmt.Errorf("ArgoCD has no project called %s; it must exist before an application can use it", a.Project)
	}
	if !covers(project, a.Namespace) {
		return nil, fmt.Errorf("project %s does not allow namespace %s; an application may only deploy where its project already allows", a.Project, a.Namespace)
	}
	// ArgoCD answers 403 for an application that does not exist unless the
	// request names a project; with it, 404.
	path := "/api/v1/applications/" + url.PathEscape(a.Name) + "?project=" + url.QueryEscape(a.Project)
	status, existing, err := c.do(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	if status != 404 {
		var cur struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
			Spec struct {
				Project string `json:"project"`
				Source  struct {
					RepoURL string `json:"repoURL"`
				} `json:"source"`
				Destination struct {
					Namespace string `json:"namespace"`
				} `json:"destination"`
			} `json:"spec"`
		}
		json.Unmarshal(existing, &cur)
		if cur.Spec.Project != a.Project || cur.Spec.Source.RepoURL != a.RepoURL || cur.Spec.Destination.Namespace != a.Namespace ||
			cur.Metadata.Annotations[AnnotationSourceRepo] != a.SourceRepo {
			return nil, fmt.Errorf("ArgoCD already has an application called %s that deploys something else; choose another name", a.Name)
		}
		return json.Marshal(map[string]any{"name": a.Name, "created": false, "project": a.Project, "namespace": a.Namespace})
	}
	// validate=false: the repository may still be empty (a template install
	// makes the application before its first push); the project still limits
	// where it deploys.
	if _, _, err := c.do(ctx, "POST", "/api/v1/applications?validate=false", application(a, mayMakeNamespaces(project))); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"name": a.Name, "created": true, "project": a.Project, "namespace": a.Namespace})
}

func (c *client) deployAndWait(ctx context.Context, a deployArgs) (json.RawMessage, error) {
	path := "/api/v1/applications/" + url.PathEscape(a.Name)
	status, existing, err := c.do(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	created := false // kept in the answer for callers that read it
	if status == 404 {
		return nil, fmt.Errorf("there is no application %q; create it first with argocd.app_create, in a project that allows its namespace", a.Name)
	}
	// A second call after a wait ran out finds the sync still running and
	// only waits for it.
	var cur appStatus
	json.Unmarshal(existing, &cur)
	syncing := cur.Status.OperationState.Phase == "Running"
	restored := map[string]any{} // what restoreDeployed says, for the answer
	if a.Namespace == "" {
		var dst struct {
			Spec struct {
				Destination struct {
					Namespace string `json:"namespace"`
				} `json:"destination"`
			} `json:"spec"`
		}
		json.Unmarshal(existing, &dst)
		a.Namespace = dst.Spec.Destination.Namespace
	}
	if !syncing {
		// A sync ArgoCD started by itself after the read above (automatic
		// sync, right after app_create or a push) refuses this one with
		// "another operation is already in progress". That sync applies the
		// same repository, so it is waited for, not reported as a failure
		// (the nightly live test of 2026-12-08).
		_, _, err := c.do(ctx, "POST", path+"/sync", map[string]any{"prune": false})
		if err != nil && !operationRunning(err) {
			return nil, err
		}
		if err == nil {
			// This sync applies the spec, undoing a rollback. (A running
			// operation may be the rollback itself: then nothing changes.)
			var doc appDoc
			json.Unmarshal(existing, &doc)
			c.restoreDeployed(ctx, a.Name, doc.Metadata.Annotations, restored)
		}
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
			out := map[string]any{"state": "healthy", "name": a.Name, "created": created, "health": "Healthy", "sync": "Synced", "revision": last.Status.Sync.Revision, "namespace": a.Namespace}
			// A Rollout is only Healthy once the new version is promoted, so
			// reaching here means traffic is on it.
			if ros, err := c.rollouts(ctx, a.Name); err == nil && len(ros) > 0 {
				out["blue_green"] = true
				out["message"] = "new version live; previous version kept for " + c.keepFor(ctx, a.Name, ros[0]) + " for instant switch-back (argocd.app_history, then argocd.app_rollback)"
			}
			if c.exec.URLs != nil {
				if urls, err := c.exec.URLs(ctx, a.Namespace); err == nil && len(urls) > 0 {
					out["urls"] = urls
				}
			}
			maps.Copy(out, restored)
			return json.Marshal(out)
		}
		if last.Status.Health.Status == "Degraded" {
			return nil, fmt.Errorf("application %s is Degraded after the sync; read argocd.app_get for the resources that failed", a.Name)
		}
		if time.Now().After(deadline) {
			out := map[string]any{
				"state": "in progress", "name": a.Name, "created": created, "namespace": a.Namespace,
				"health": orUnknown(last.Status.Health.Status), "sync": orUnknown(last.Status.Sync.Status),
				"hint": "call deploy_and_wait again with the same arguments to keep waiting; it will not create or sync twice",
			}
			maps.Copy(out, restored)
			return json.Marshal(out)
		}
		select {
		case <-ctx.Done():
			return nil, context.DeadlineExceeded
		case <-time.After(poll):
		}
	}
}

// operationRunning reports whether ArgoCD refused a sync because another
// operation on the application is still running.
func operationRunning(err error) bool {
	var ue *gateway.UpstreamError
	return errors.As(err, &ue) && ue.Status >= 400 && ue.Status < 500 &&
		strings.Contains(ue.Body, "another operation is already in progress")
}

func orUnknown(s string) string {
	if s == "" {
		return "Unknown"
	}
	return s
}

// appDoc is the part of an application the history, rollback and auto-sync
// tools read.
type appDoc struct {
	Metadata struct {
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Source     appSource `json:"source"`
		SyncPolicy struct {
			Automated *json.RawMessage `json:"automated"`
		} `json:"syncPolicy"`
	} `json:"spec"`
	Status struct {
		History []struct {
			ID              int       `json:"id"`
			Revision        string    `json:"revision"`
			DeployedAt      string    `json:"deployedAt"`
			DeployStartedAt string    `json:"deployStartedAt"`
			Source          appSource `json:"source"`
		} `json:"history"`
	} `json:"status"`
}

type appSource struct {
	RepoURL string `json:"repoURL"`
}

// deployedSHA is the annotation a build sets to the commit an application
// runs (the Jenkins build's deploy step and the gateway's build queue).
const deployedSHA = "hatchyard.dev/deployed-sha"

// sourceRepoNote names the Gitea repository an application deploys
// (templates.SourceRepoAnnotation).
const sourceRepoNote = "hatchyard.dev/source-repo"

// rolledBackFrom keeps, while a rollback runs an earlier deployment, the
// commit the application's spec deploys: the deployed-sha the first
// rollback since the last build replaced. Syncing the spec again (app_sync,
// deploy_and_wait, or auto-sync turned on) runs that commit once more, so
// deployed-sha is set back to it and this annotation removed
// (restoreDeployed). A build removes it too, as it names its own commit.
const rolledBackFrom = "hatchyard.dev/rolled-back-from"

var shaPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// rolledBackSHA is what the deployed-sha annotation must say after a
// rollback to revision: the revision itself when the application deploys
// from its own repository (its git revision is then the commit that was
// built), else nothing, so no tool names a commit that is not running.
func rolledBackSHA(repoURL, sourceRepo, revision string) string {
	if !shaPattern.MatchString(revision) || sourceRepo == "" {
		return ""
	}
	u, err := url.Parse(repoURL)
	if err != nil {
		return ""
	}
	path := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
	if !strings.HasSuffix(strings.ToLower(path), "/"+strings.ToLower(sourceRepo)) {
		return ""
	}
	return revision
}

func (c *client) readApp(ctx context.Context, name string) (appDoc, error) {
	var doc appDoc
	status, data, err := c.do(ctx, "GET", "/api/v1/applications/"+url.PathEscape(name), nil)
	if err != nil {
		return doc, err
	}
	if status == 404 {
		return doc, fmt.Errorf("there is no application %q; argocd.app_list shows the ones that exist", name)
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return doc, fmt.Errorf("ArgoCD's answer was not understood")
	}
	return doc, nil
}

func (a *appDoc) autoSync() bool {
	r := a.Spec.SyncPolicy.Automated
	return r != nil && string(*r) != "null"
}

func (c *client) history(ctx context.Context, name string) (json.RawMessage, error) {
	doc, err := c.readApp(ctx, name)
	if err != nil {
		return nil, err
	}
	deploys := make([]map[string]any, 0, len(doc.Status.History))
	// Newest first: ArgoCD lists oldest first.
	for i := len(doc.Status.History) - 1; i >= 0; i-- {
		h := doc.Status.History[i]
		deploys = append(deploys, map[string]any{"id": h.ID, "revision": h.Revision, "deployed_at": h.DeployedAt, "deploy_started_at": h.DeployStartedAt})
	}
	return json.Marshal(map[string]any{"name": name, "auto_sync": doc.autoSync(), "history": deploys})
}

// setAutoSync turns an application's automated sync on or off.
func (c *client) setAutoSync(ctx context.Context, name string, on bool) error {
	automated := "null"
	if on {
		automated = `{"prune":false,"selfHeal":true}`
	}
	patch := `{"spec":{"syncPolicy":{"automated":` + automated + `}}}`
	_, _, err := c.do(ctx, "PATCH", "/api/v1/applications/"+url.PathEscape(name), map[string]any{"patch": patch, "patchType": "merge"})
	return err
}

func (c *client) autosync(ctx context.Context, name string, on bool) (json.RawMessage, error) {
	doc, err := c.readApp(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := c.setAutoSync(ctx, name, on); err != nil {
		return nil, err
	}
	note := "Auto-sync is now off: the cluster only changes when argocd.app_sync runs."
	if on {
		note = "Auto-sync is now on (self-heal on, pruning off): ArgoCD applies new commits to the cluster by itself."
	}
	out := map[string]any{"name": name, "auto_sync": on, "note": note}
	if on {
		// Auto-sync applies the spec, undoing a rollback.
		c.restoreDeployed(ctx, name, doc.Metadata.Annotations, out)
	}
	return json.Marshal(out)
}

// syncApp tells ArgoCD to apply the application's spec now (pruning off).
// That undoes a rollback, so the deployed-sha a rollback changed is set
// back to the commit the spec deploys.
func (c *client) syncApp(ctx context.Context, name string) (json.RawMessage, error) {
	doc, err := c.readApp(ctx, name)
	if err != nil {
		return nil, err
	}
	status, data, err := c.do(ctx, "POST", "/api/v1/applications/"+url.PathEscape(name)+"/sync", map[string]any{"prune": false})
	if err != nil {
		return nil, err
	}
	if status == 404 {
		return nil, fmt.Errorf("there is no application %q; argocd.app_list shows the ones that exist", name)
	}
	var started appStatus
	json.Unmarshal(data, &started)
	out := map[string]any{"name": name, "sync": "started", "note": "ArgoCD is applying the repository's current state; argocd.app_get or argocd.deploy_and_wait shows when it is done."}
	if p := started.Status.OperationState.Phase; p != "" {
		out["phase"] = p
	}
	c.restoreDeployed(ctx, name, doc.Metadata.Annotations, out)
	return json.Marshal(out)
}

// restoreDeployed undoes what a rollback did to the deployed-sha
// annotation, once the spec is applied again: it names the commit the spec
// deploys (rolledBackFrom) and the rollback's note goes. notes are the
// application's annotations as read before; out is the tool's answer.
func (c *client) restoreDeployed(ctx context.Context, name string, notes map[string]string, out map[string]any) {
	spec, ok := notes[rolledBackFrom]
	if !ok {
		return
	}
	if err := c.annotate(ctx, name, spec, ""); err != nil {
		out["warning"] = "The application's " + deployedSHA + " annotation could not be set back to " + spec + ", the commit its spec deploys, and may name a commit that no longer runs."
		return
	}
	if spec != "" {
		out["deployed_sha"] = spec
	}
}

// annotate sets the deployed-sha and rolled-back-from annotations; an empty
// value removes one (a merge patch removes a key set to null).
func (c *client) annotate(ctx context.Context, name, deployed, from string) error {
	value := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}
	patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{deployedSHA: value(deployed), rolledBackFrom: value(from)}}})
	_, _, err := c.do(ctx, "PATCH", "/api/v1/applications/"+url.PathEscape(name), map[string]any{"patch": string(patch), "patchType": "merge"})
	return err
}

// rollback redeploys a deployment from the history. ArgoCD refuses a rollback
// while automated sync is on, so it is switched off first and the result says so.
func (c *client) rollback(ctx context.Context, name string, id int) (json.RawMessage, error) {
	doc, err := c.readApp(ctx, name)
	if err != nil {
		return nil, err
	}
	revision, repoURL, found := "", "", false
	for _, h := range doc.Status.History {
		if h.ID == id {
			revision, repoURL, found = h.Revision, h.Source.RepoURL, true
		}
	}
	if repoURL == "" {
		repoURL = doc.Spec.Source.RepoURL
	}
	if !found {
		return nil, fmt.Errorf("application %s has no deployment with id %d; argocd.app_history lists the ids", name, id)
	}
	disabled := doc.autoSync()
	if disabled {
		if err := c.setAutoSync(ctx, name, false); err != nil {
			return nil, err
		}
	}
	if _, _, err := c.do(ctx, "POST", "/api/v1/applications/"+url.PathEscape(name)+"/rollback", map[string]any{"id": id, "prune": false}); err != nil {
		if disabled {
			return nil, fmt.Errorf("the rollback failed and auto-sync is now off for %s (turn it back on with argocd.app_autosync): %v", name, err)
		}
		return nil, err
	}
	out := map[string]any{"name": name, "rolled_back_to": id, "revision": revision, "auto_sync": false}
	// A build wrote the commit it deployed on the application; after a
	// rollback that commit no longer runs. Say the one that does, or
	// nothing when the revision is not the built repository's commit, and
	// keep the commit the spec deploys so a later sync can say it again.
	notes := doc.Metadata.Annotations
	was := notes[deployedSHA]
	spec, earlier := notes[rolledBackFrom]
	if !earlier {
		spec = was // the first rollback since the last build
	}
	if was != "" || spec != "" {
		now := rolledBackSHA(repoURL, notes[sourceRepoNote], revision)
		keep := spec
		if keep == now {
			keep = "" // it runs what the spec deploys: nothing to restore later
		}
		if now != was || keep != notes[rolledBackFrom] {
			if err := c.annotate(ctx, name, now, keep); err != nil {
				out["warning"] = "Rolled back, but the application's " + deployedSHA + " annotation could not be updated and still names " + was + ", which no longer runs."
			} else if now != "" {
				out["deployed_sha"] = now
			}
		}
	}
	if disabled {
		out["note"] = "Rolled back. Auto-sync is now OFF for " + name + ", because ArgoCD refuses a rollback while it is on and would otherwise undo it; turn it back on with argocd.app_autosync (enabled true) or push the fix and run argocd.app_sync."
	} else {
		out["note"] = "Rolled back. Auto-sync was already off; use argocd.app_sync after fixing the repository, or argocd.app_autosync to turn it on."
	}
	return json.Marshal(out)
}
