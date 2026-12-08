package argocd

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// The blue/green operations. Argo Rollouts' own actions are reached through
// ArgoCD's resource actions API, so the gateway needs no cluster access: the
// same token that syncs applications runs them.

type rolloutArgs struct {
	Name    string `json:"name"`
	Rollout string `json:"rollout"`
}

type rolloutRef struct {
	Group, Version, Kind, Name, Namespace string
}

// rollouts lists the Rollouts an application owns, from its resource tree.
func (c *client) rollouts(ctx context.Context, app string) ([]rolloutRef, error) {
	status, data, err := c.do(ctx, "GET", "/api/v1/applications/"+url.PathEscape(app)+"/resource-tree", nil)
	if err != nil {
		return nil, err
	}
	if status == 404 {
		return nil, fmt.Errorf("application %s was not found in ArgoCD", app)
	}
	var tree struct {
		Nodes []struct {
			Group     string `json:"group"`
			Version   string `json:"version"`
			Kind      string `json:"kind"`
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(data, &tree); err != nil {
		return nil, fmt.Errorf("ArgoCD answered with something that is not a resource tree")
	}
	var out []rolloutRef
	for _, n := range tree.Nodes {
		if n.Group == "argoproj.io" && n.Kind == "Rollout" {
			v := n.Version
			if v == "" {
				v = "v1alpha1"
			}
			out = append(out, rolloutRef{Group: n.Group, Version: v, Kind: n.Kind, Name: n.Name, Namespace: n.Namespace})
		}
	}
	return out, nil
}

func pickRollout(app string, all []rolloutRef, want string) (rolloutRef, error) {
	names := make([]string, len(all))
	for i, r := range all {
		names[i] = r.Name
	}
	sort.Strings(names)
	if want != "" {
		for _, r := range all {
			if r.Name == want {
				return r, nil
			}
		}
		return rolloutRef{}, fmt.Errorf("application %s has no Rollout named %s (it has: %s)", app, want, orNone(names))
	}
	switch len(all) {
	case 0:
		return rolloutRef{}, fmt.Errorf("application %s has no Rollout, so it does not deploy blue/green; its deploy folder needs a Rollout in place of the Deployment", app)
	case 1:
		return all[0], nil
	}
	return rolloutRef{}, fmt.Errorf("application %s has several Rollouts (%s); say which with the rollout argument", app, strings.Join(names, ", "))
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

// rolloutAction runs one ArgoCD resource action (promote-full, abort) on the
// application's Rollout.
//
// It uses the V2 endpoint, POST .../resource/actions/v2 with the whole
// request as one JSON object. The older endpoint (.../resource/actions, the
// action name as a JSON string body and the resource in the query) is
// deprecated, and ArgoCD 3.1's RunResourceAction drops the action name when
// it hands the request on to RunResourceActionV2, so every call there fails
// with "error getting Lua resource action: built-in script does not exist"
// (the nightly live test of 2026-12-08). ArgoCD 3.1 and later serve V2.
func (c *client) rolloutAction(ctx context.Context, a rolloutArgs, action, message string) (json.RawMessage, error) {
	all, err := c.rollouts(ctx, a.Name)
	if err != nil {
		return nil, err
	}
	r, err := pickRollout(a.Name, all, a.Rollout)
	if err != nil {
		return nil, err
	}
	body := map[string]string{
		"name":         a.Name,
		"namespace":    r.Namespace,
		"resourceName": r.Name,
		"group":        r.Group,
		"version":      r.Version,
		"kind":         r.Kind,
		"action":       action,
	}
	status, _, err := c.do(ctx, "POST", "/api/v1/applications/"+url.PathEscape(a.Name)+"/resource/actions/v2", body)
	if err != nil {
		return nil, err
	}
	if status == 404 {
		return nil, fmt.Errorf("ArgoCD did not find application %s or its Rollout %s, or it is older than 3.1 and cannot run Rollout actions this way", a.Name, r.Name)
	}
	return json.Marshal(map[string]any{"name": a.Name, "rollout": r.Name, "namespace": r.Namespace, "action": action, "message": message})
}

// keepFor says how long the old version is kept after a switch, read from the
// Rollout's own scaleDownDelaySeconds (Argo Rollouts' default is 30 seconds
// when it is not set). If the Rollout cannot be read it says so generally.
func (c *client) keepFor(ctx context.Context, app string, r rolloutRef) string {
	q := url.Values{}
	q.Set("namespace", r.Namespace)
	q.Set("resourceName", r.Name)
	q.Set("group", r.Group)
	q.Set("version", r.Version)
	q.Set("kind", r.Kind)
	status, data, err := c.do(ctx, "GET", "/api/v1/applications/"+url.PathEscape(app)+"/resource?"+q.Encode(), nil)
	if err != nil || status != 200 {
		return "a while (the Rollout's scale-down delay)"
	}
	var res struct {
		Manifest string `json:"manifest"`
	}
	var ro struct {
		Spec struct {
			Strategy struct {
				BlueGreen struct {
					ScaleDownDelaySeconds *int64 `json:"scaleDownDelaySeconds"`
				} `json:"blueGreen"`
			} `json:"strategy"`
		} `json:"spec"`
	}
	if json.Unmarshal(data, &res) != nil || json.Unmarshal([]byte(res.Manifest), &ro) != nil {
		return "a while (the Rollout's scale-down delay)"
	}
	secs := int64(30)
	if v := ro.Spec.Strategy.BlueGreen.ScaleDownDelaySeconds; v != nil {
		secs = *v
	}
	switch {
	case secs%60 == 0 && secs >= 120:
		return fmt.Sprintf("%d minutes", secs/60)
	case secs == 60:
		return "1 minute"
	}
	return fmt.Sprintf("%d seconds", secs)
}
