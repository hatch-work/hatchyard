package kube

// The cluster side of the gateway's health check (gateway.HealthCluster):
// reads only. An app's workloads as the sleeper reads them, the nodes'
// conditions, and the shared database instances in hatchyard-data. The
// gateway's ClusterRole allows get and list on these and nothing more
// (internal/cluster/gateway.go).

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// Health is gateway.HealthCluster over the Kubernetes API.
type Health struct {
	E *Executor
}

var _ gateway.HealthCluster = Health{}

// Workloads lists the app's Deployments and StatefulSets, after checking
// ns is the app's own.
func (h Health) Workloads(ctx context.Context, ns, appID string) ([]gateway.Workload, error) {
	return Sleep{E: h.E}.Workloads(ctx, ns, appID)
}

// Nodes reads each node's Ready, MemoryPressure and DiskPressure
// conditions. The kubelet sets the pressure conditions when the node runs
// short (its eviction thresholds, about 90% used), so they are there
// without metrics-server.
func (h Health) Nodes(ctx context.Context) ([]gateway.NodeHealth, error) {
	data, err := h.E.do(ctx, "GET", "/api/v1/nodes", "", nil, "")
	if err != nil {
		return nil, err
	}
	return parseNodes(data)
}

func parseNodes(data []byte) ([]gateway.NodeHealth, error) {
	var list struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Status struct {
				Conditions []struct {
					Type   string `json:"type"`
					Status string `json:"status"`
				} `json:"conditions"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, fmt.Errorf("the cluster's answer was not understood")
	}
	out := make([]gateway.NodeHealth, 0, len(list.Items))
	for _, it := range list.Items {
		n := gateway.NodeHealth{Name: it.Metadata.Name}
		for _, c := range it.Status.Conditions {
			on := c.Status == "True"
			switch c.Type {
			case "Ready":
				n.Ready = on
			case "MemoryPressure":
				n.MemoryPressure = on
			case "DiskPressure":
				n.DiskPressure = on
			}
		}
		out = append(out, n)
	}
	return out, nil
}

// DataInstances lists the Deployments and StatefulSets in hatchyard-data:
// the server's shared database instances.
func (h Health) DataInstances(ctx context.Context) ([]gateway.Workload, error) {
	var out []gateway.Workload
	for _, kind := range []string{"Deployment", "StatefulSet"} {
		data, err := h.E.do(ctx, "GET", "/apis/apps/v1/namespaces/"+shareddb.Namespace+"/"+scalable[kind], "", nil, "")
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
