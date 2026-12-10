package kube

// The cluster side of an app's own logs (gateway.AppLogSource): its pods,
// and the log of their "app" container. Both calls first check that the
// namespace is the app's own (AppNamespaceOwned), so no other namespace
// (hatchyard-data, the gateway's own) is ever read. The pods are those
// labelled hatchyard.dev/app=<app name>: an instance the app installed
// for itself (a database) carries another name (<app>-d-<alias>), so its
// log is never read. The gateway's ClusterRole already allows get on
// pods/log (internal/cluster/gateway.go).
//
// Like the rest of this package it talks plain HTTPS to the API, with no
// client-go: the request is the one client-go's GetLogs sends,
// GET /api/v1/namespaces/<ns>/pods/<pod>/log?container=app&follow=true.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// appLabel is the label that names an app's own workloads and pods
// (engine/generate LabelApp).
const appLabel = "hatchyard.dev/app"

// maxLogRead bounds one read of a log that is not followed.
const maxLogRead = 16 << 20

// AppLogs is gateway.AppLogSource over the Kubernetes API.
type AppLogs struct {
	E *Executor
}

var _ gateway.AppLogSource = AppLogs{}

// AppPods lists the app's pods that run an "app" container.
func (l AppLogs) AppPods(ctx context.Context, ns, appID, name string) ([]gateway.AppPod, error) {
	if err := needName("app", name); err != nil {
		return nil, err
	}
	if err := l.E.AppNamespaceOwned(ctx, ns, appID); err != nil {
		return nil, err
	}
	q := url.Values{"labelSelector": {appLabel + "=" + name}}
	data, err := l.E.do(ctx, "GET", "/api/v1/namespaces/"+url.PathEscape(ns)+"/pods", q.Encode(), nil, "")
	if err != nil {
		return nil, err
	}
	return parseAppPods(data)
}

// parseAppPods reads a pod list: the pods with an "app" container, each
// running or not, and its restarts.
func parseAppPods(data []byte) ([]gateway.AppPod, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string  `json:"name"`
				DeletionTimestamp *string `json:"deletionTimestamp"`
			} `json:"metadata"`
			Spec struct {
				Containers []struct {
					Name string `json:"name"`
				} `json:"containers"`
			} `json:"spec"`
			Status struct {
				Phase             string `json:"phase"`
				ContainerStatuses []struct {
					Name         string `json:"name"`
					RestartCount int32  `json:"restartCount"`
					State        struct {
						Running *struct{} `json:"running"`
					} `json:"state"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("the cluster's answer was not understood")
	}
	var out []gateway.AppPod
	for _, it := range list.Items {
		has := false
		for _, c := range it.Spec.Containers {
			has = has || c.Name == gateway.AppLogContainer
		}
		if !has {
			continue
		}
		p := gateway.AppPod{Name: it.Metadata.Name}
		for _, cs := range it.Status.ContainerStatuses {
			if cs.Name == gateway.AppLogContainer {
				p.Restarts = cs.RestartCount
				p.Running = it.Status.Phase == "Running" && cs.State.Running != nil && it.Metadata.DeletionTimestamp == nil
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// PodLog opens the "app" container's log of one of the app's pods, each
// line led by its time.
func (l AppLogs) PodLog(ctx context.Context, ns, appID, pod string, o gateway.PodLogOptions) (io.ReadCloser, error) {
	if err := needName("pod", pod); err != nil {
		return nil, err
	}
	if err := l.E.AppNamespaceOwned(ctx, ns, appID); err != nil {
		return nil, err
	}
	return l.E.stream(ctx, "/api/v1/namespaces/"+url.PathEscape(ns)+"/pods/"+url.PathEscape(pod)+"/log", podLogQuery(o).Encode(), o.Follow)
}

// podLogQuery is the log request's query for o.
func podLogQuery(o gateway.PodLogOptions) url.Values {
	q := url.Values{"container": {gateway.AppLogContainer}, "timestamps": {"true"}}
	if o.Tail > 0 {
		q.Set("tailLines", strconv.Itoa(o.Tail))
	}
	switch {
	case !o.SinceTime.IsZero():
		q.Set("sinceTime", o.SinceTime.UTC().Format(time.RFC3339))
	case o.Since > 0:
		q.Set("sinceSeconds", strconv.Itoa(int((o.Since+time.Second-1)/time.Second)))
	}
	if o.Previous {
		q.Set("previous", "true")
	}
	if o.Follow {
		q.Set("follow", "true")
	} else {
		q.Set("limitBytes", strconv.Itoa(maxLogRead))
	}
	return q
}

// stream sends a GET and returns its body to read as it comes. A followed
// body has no time limit but ctx's: the executor's client gives up after a
// minute, which would cut a followed log.
func (e *Executor) stream(ctx context.Context, path, query string, follow bool) (io.ReadCloser, error) {
	token, err := os.ReadFile(e.tokenFile)
	if err != nil {
		return nil, fmt.Errorf("the service account token could not be read")
	}
	req, err := http.NewRequestWithContext(ctx, "GET", e.api+path+"?"+query, nil)
	if err != nil {
		return nil, err
	}
	obs.SetRequestHeader(req)
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	client := e.client
	if follow {
		c := *e.client
		c.Timeout = 0
		client = &c
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("the Kubernetes API could not be reached")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
		resp.Body.Close()
		return nil, &gateway.UpstreamError{Status: resp.StatusCode, Body: explain(resp.StatusCode, "GET", path, data)}
	}
	return resp.Body, nil
}
