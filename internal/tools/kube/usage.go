package kube

// The cluster side of an app's resources (gateway.AppUsage): what the pods
// of a namespace use now, from the metrics API (metrics.k8s.io, served by
// k3s' metrics-server). Reads only; the gateway's ClusterRole allows get
// and list on pod metrics (internal/cluster/gateway.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// Usage is gateway.AppUsage over the Kubernetes API.
type Usage struct {
	E *Executor
}

var _ gateway.AppUsage = Usage{}

// NamespaceUsage sums what the pods of namespace use now: CPU in
// millicores and memory (working set) in bytes. A namespace with no pod,
// such as a sleeping app's, uses nothing.
func (u Usage) NamespaceUsage(ctx context.Context, namespace string) (cpuM, memB int64, err error) {
	b, err := u.E.do(ctx, "GET", "/apis/metrics.k8s.io/v1beta1/namespaces/"+url.PathEscape(namespace)+"/pods", "", nil, "")
	if err != nil {
		return 0, 0, err
	}
	return parseUsage(b)
}

func parseUsage(b []byte) (cpuM, memB int64, err error) {
	var list struct {
		Items []struct {
			Containers []struct {
				Usage resourceList `json:"usage"`
			} `json:"containers"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return 0, 0, fmt.Errorf("the cluster's answer about what its pods use was not understood")
	}
	for _, p := range list.Items {
		for _, c := range p.Containers {
			c1, m1 := c.Usage.values()
			cpuM += c1
			memB += m1
		}
	}
	return cpuM, memB, nil
}
