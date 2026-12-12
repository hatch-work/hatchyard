package cluster

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSetupFactsMapsClaimsToFolders(t *testing.T) {
	pv := func(name, p string, ref *corev1.ObjectReference) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PersistentVolumeSpec{
			Capacity:               corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			ClaimRef:               ref,
			PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: p}},
		}}
	}
	k, _ := appKube(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "server-1"}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{KubeletVersion: "v1.37.2+k3s1"}}},
		pv("pvc-b", "/var/lib/rancher/k3s/storage/pvc-b_app-blog_data", &corev1.ObjectReference{Namespace: "app-blog", Name: "data"}),
		pv("pvc-a", "/var/lib/rancher/k3s/storage/pvc-a_hatchyard_hatchyard-data/", &corev1.ObjectReference{Namespace: "hatchyard", Name: "hatchyard-data"}),
		pv("elsewhere", "/mnt/other/pvc-c", &corev1.ObjectReference{Namespace: "x", Name: "y"}),
		pv("released", "/var/lib/rancher/k3s/storage/pvc-d", nil),
	)
	node, ver, vols, err := k.SetupFacts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if node != "server-1" || ver != "v1.37.2+k3s1" {
		t.Fatalf("node %q %q", node, ver)
	}
	want := []VolumeFolder{
		{Namespace: "app-blog", Name: "data", Folder: "pvc-b_app-blog_data", Size: "1Gi"},
		{Namespace: "hatchyard", Name: "hatchyard-data", Folder: "pvc-a_hatchyard_hatchyard-data", Size: "1Gi"},
	}
	if !reflect.DeepEqual(vols, want) {
		t.Fatalf("vols = %+v", vols)
	}
}

func TestSetupFactsRefusesSeveralNodes(t *testing.T) {
	k, _ := appKube(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a"}}, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "b"}})
	if _, _, _, err := k.SetupFacts(context.Background()); err == nil {
		t.Fatal("two nodes accepted")
	}
}
