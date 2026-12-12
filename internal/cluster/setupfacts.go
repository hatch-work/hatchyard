package cluster

// What the setup record on the data disk says about the cluster
// (internal/setuprecord): its one node's name and version, and which
// folder under k3s's storage holds each claim's volume.

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// K3sStorageDir is k3s's local-path storage folder.
const K3sStorageDir = "/var/lib/rancher/k3s/storage"

// ErrNotOneMachine is SetupFacts's answer for a cluster of more than one
// machine, whose volumes are not all on this server's data disk.
var ErrNotOneMachine = errors.New("a setup record holds a server of one machine only, since the volumes on other machines are not on this server's data disk")

// VolumeFolder is a claim and its volume's folder under K3sStorageDir.
type VolumeFolder struct {
	Namespace, Name, Folder, Size string
}

// SetupFacts is the cluster's one node's name and kubelet version, and
// the folder of every bound claim whose volume is under k3s's storage.
// A cluster of more than one node is refused: its data is not on one
// disk.
func (k *Kube) SetupFacts(ctx context.Context) (node, version string, vols []VolumeFolder, err error) {
	nodes, err := k.typed.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", "", nil, fmt.Errorf("could not list the cluster's nodes: %w", err)
	}
	if len(nodes.Items) != 1 {
		return "", "", nil, fmt.Errorf("this cluster has %d machines: %w", len(nodes.Items), ErrNotOneMachine)
	}
	node, version = nodes.Items[0].Name, nodes.Items[0].Status.NodeInfo.KubeletVersion
	pvs, err := k.typed.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", "", nil, fmt.Errorf("could not list the storage volumes: %w", err)
	}
	for _, pv := range pvs.Items {
		ref := pv.Spec.ClaimRef
		dir := volumeDir(pv)
		if ref == nil || dir == "" || path.Dir(dir) != K3sStorageDir {
			continue
		}
		size := ""
		if q, ok := pv.Spec.Capacity[corev1.ResourceStorage]; ok {
			size = q.String()
		}
		vols = append(vols, VolumeFolder{Namespace: ref.Namespace, Name: ref.Name, Folder: path.Base(dir), Size: size})
	}
	sort.Slice(vols, func(i, j int) bool {
		if vols[i].Namespace != vols[j].Namespace {
			return vols[i].Namespace < vols[j].Namespace
		}
		return vols[i].Name < vols[j].Name
	})
	return node, version, vols, nil
}

// volumeDir is the folder of a local-path volume (hostPath or local), or "".
func volumeDir(pv corev1.PersistentVolume) string {
	switch {
	case pv.Spec.HostPath != nil:
		return path.Clean(strings.TrimRight(pv.Spec.HostPath.Path, "/"))
	case pv.Spec.Local != nil:
		return path.Clean(strings.TrimRight(pv.Spec.Local.Path, "/"))
	}
	return ""
}
