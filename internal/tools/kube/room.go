package kube

// The cluster side of the gateway's room check (gateway.RoomCluster):
// reads only. The schedulable nodes' allocatable CPU and memory, and the
// requests of every pod placed on them. The gateway's ClusterRole already
// allows get and list on nodes and pods (internal/cluster/gateway.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

// Room is gateway.RoomCluster over the Kubernetes API.
type Room struct {
	E *Executor
}

var _ gateway.RoomCluster = Room{}

// Room reads the server's room.
func (r Room) Room(ctx context.Context) (gateway.ServerRoom, error) {
	nodes, err := r.E.do(ctx, "GET", "/api/v1/nodes", "", nil, "")
	if err != nil {
		return gateway.ServerRoom{}, err
	}
	// Only pods on a node that have not finished hold room.
	q := "fieldSelector=" + url.QueryEscape("spec.nodeName!=,status.phase!=Succeeded,status.phase!=Failed")
	pods, err := r.E.do(ctx, "GET", "/api/v1/pods", q, nil, "")
	if err != nil {
		return gateway.ServerRoom{}, err
	}
	return parseRoom(nodes, pods)
}

type resourceList struct {
	CPU    string `json:"cpu"`
	Memory string `json:"memory"`
}

func (l resourceList) values() (cpuM, memB int64) {
	if q, err := resource.ParseQuantity(l.CPU); err == nil && l.CPU != "" {
		cpuM = q.MilliValue()
	}
	if q, err := resource.ParseQuantity(l.Memory); err == nil && l.Memory != "" {
		memB = q.Value()
	}
	return cpuM, memB
}

type podContainer struct {
	Resources struct {
		Requests resourceList `json:"requests"`
	} `json:"resources"`
}

func parseRoom(nodesJSON, podsJSON []byte) (gateway.ServerRoom, error) {
	var nodes struct {
		Items []struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Unschedulable bool `json:"unschedulable"`
			} `json:"spec"`
			Status struct {
				Allocatable resourceList `json:"allocatable"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(nodesJSON, &nodes); err != nil {
		return gateway.ServerRoom{}, fmt.Errorf("the cluster's answer about its nodes was not understood")
	}
	var pods struct {
		Items []struct {
			Metadata struct {
				Namespace string            `json:"namespace"`
				Labels    map[string]string `json:"labels"`
			} `json:"metadata"`
			Spec struct {
				NodeName       string         `json:"nodeName"`
				Containers     []podContainer `json:"containers"`
				InitContainers []podContainer `json:"initContainers"`
				Overhead       resourceList   `json:"overhead"`
			} `json:"spec"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(podsJSON, &pods); err != nil {
		return gateway.ServerRoom{}, fmt.Errorf("the cluster's answer about its pods was not understood")
	}
	room := gateway.ServerRoom{Placed: map[string]bool{}, Shared: map[string]bool{}}
	schedulable := map[string]bool{}
	for _, n := range nodes.Items {
		if n.Spec.Unschedulable {
			continue
		}
		schedulable[n.Metadata.Name] = true
		c, m := n.Status.Allocatable.values()
		room.AllocCPUm += c
		room.AllocMemB += m
	}
	for _, p := range pods.Items {
		if p.Spec.NodeName == "" || p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" {
			continue
		}
		room.Placed[p.Metadata.Namespace] = true
		if p.Metadata.Namespace == shareddb.Namespace {
			if in := p.Metadata.Labels["app.kubernetes.io/instance"]; in != "" {
				room.Shared[in] = true
			}
		}
		if !schedulable[p.Spec.NodeName] {
			continue
		}
		// What a pod holds is the larger of its containers together and
		// its largest init container, plus its overhead: the scheduler's
		// own sum.
		var cpu, mem int64
		for _, c := range p.Spec.Containers {
			c1, m1 := c.Resources.Requests.values()
			cpu += c1
			mem += m1
		}
		for _, c := range p.Spec.InitContainers {
			c1, m1 := c.Resources.Requests.values()
			cpu = max(cpu, c1)
			mem = max(mem, m1)
		}
		c1, m1 := p.Spec.Overhead.values()
		room.UsedCPUm += cpu + c1
		room.UsedMemB += mem + m1
	}
	return room, nil
}
