package cluster

// In IP mode Hatchyard gets no certificates, and the server's ports 80 and
// 443 belong to the self-hoster: their own nginx or Caddy may take 443 for
// TLS and proxy to Hatchyard's doors. k3s's Traefik would hold both through
// servicelb (a svclb DaemonSet with host ports for every LoadBalancer
// Service), so in IP mode its Service is made a ClusterIP. servicelb then
// removes its svclb pods, and Traefik keeps working inside the cluster.
//
// The Traefik chart takes the Service type under service.spec.type in the
// chart k3s K3sVersion ships (traefik 41.x), and ignores service.type there.
// Older charts read service.type. Hatchyard uses a k3s that is already
// running as it is, whatever its version, so both are set; each chart
// ignores the key it does not know.

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	sigsyaml "sigs.k8s.io/yaml"
)

// svclbServiceLabel is the label k3s's servicelb puts on the svclb
// DaemonSet it runs for a LoadBalancer Service, naming that Service.
const svclbServiceLabel = "svccontroller.k3s.cattle.io/svcname"

type traefikIPValues struct {
	Service traefikService `json:"service"`
}

type traefikService struct {
	// Type is read by older Traefik charts.
	Type string `json:"type,omitempty"`
	// Spec is merged into the Service's spec by current charts.
	Spec traefikServiceSpec `json:"spec"`
}

type traefikServiceSpec struct {
	Type string `json:"type,omitempty"`
	// ExternalTrafficPolicy Local keeps the client's own address on
	// requests (TraefikACME); IP mode's ClusterIP takes none.
	ExternalTrafficPolicy string `json:"externalTrafficPolicy,omitempty"`
}

// TraefikIPMode returns the HelmChartConfig kube-system/traefik for IP mode:
// Traefik's Service as a ClusterIP, so servicelb leaves the server's ports
// 80 and 443 alone.
func TraefikIPMode() ([]byte, error) {
	ip := string(corev1.ServiceTypeClusterIP)
	return traefikHelmChartConfig(traefikIPValues{Service: traefikService{Type: ip, Spec: traefikServiceSpec{Type: ip}}})
}

// traefikHelmChartConfig wraps Traefik chart values in the HelmChartConfig
// k3s reads them from.
func traefikHelmChartConfig(values any) ([]byte, error) {
	vc, err := sigsyaml.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("could not build the Traefik settings: %v", err)
	}
	out, err := sigsyaml.Marshal(helmChartConfig{
		APIVersion: "helm.cattle.io/v1",
		Kind:       "HelmChartConfig",
		Metadata:   helmChartConfigMeta{Name: traefikName, Namespace: traefikNamespace},
		Spec:       helmChartConfigValues{ValuesContent: string(vc)},
	})
	if err != nil {
		return nil, fmt.Errorf("could not build the Traefik settings: %v", err)
	}
	return out, nil
}

// customTraefikIPNote is logged when someone else already set Traefik
// settings, which IP mode replaces.
const customTraefikIPNote = "Note: Traefik already had custom settings on this machine; Hatchyard replaces them so Traefik stays off ports 80 and 443. If you keep a traefik-config.yaml under /var/lib/rancher/k3s/server/manifests, remove it or k3s will undo this."

// ApplyTraefikIPMode applies TraefikIPMode to the cluster, then waits until
// Traefik no longer holds the server's ports 80 and 443: its Service exists
// and is neither a LoadBalancer nor a NodePort, and servicelb has removed
// its svclb DaemonSet. A Service that is not there yet does not count as
// done: on a fresh k3s, k3s creates it a little later, as a LoadBalancer.
func ApplyTraefikIPMode(ctx context.Context, k *Kube, log func(string)) error {
	if log == nil {
		log = func(string) {}
	}
	data, err := TraefikIPMode()
	if err != nil {
		return err
	}
	if err := k.waitForKind(ctx, schema.GroupVersion{Group: "helm.cattle.io", Version: "v1"}, "HelmChartConfig", log); err != nil {
		return err
	}
	obj := map[string]any{}
	if err := sigsyaml.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("could not read the Traefik settings: %v", err)
	}
	u := &unstructured.Unstructured{Object: obj}
	if managedByOthers(k.liveTraefikConfig(ctx, u)) {
		log(customTraefikIPNote)
	}
	if err := k.applySystemObject(ctx, u); err != nil {
		return err
	}
	return k.waitTraefikOffHostPorts(ctx, log)
}

// waitTraefikOffHostPorts waits up to k.rolloutWait for Traefik to let go
// of the server's ports 80 and 443.
func (k *Kube) waitTraefikOffHostPorts(ctx context.Context, log func(string)) error {
	deadline := time.Now().Add(k.rolloutWait)
	logged := false
	for {
		state, err := k.traefikPortState(ctx)
		if err == nil && state == traefikOffHostPorts {
			return nil
		}
		if !logged {
			log("Waiting for Traefik to let go of ports 80 and 443…")
			logged = true
		}
		if time.Now().After(deadline) {
			switch {
			case err != nil:
				return fmt.Errorf("could not tell whether Traefik let go of ports 80 and 443: %v", err)
			case state == traefikNoService:
				return fmt.Errorf("Traefik's Service did not appear within %s, so Hatchyard cannot tell whether Traefik will take ports 80 and 443. Check that k3s runs Traefik with: kubectl -n kube-system get service traefik, then run again", k.rolloutWait)
			}
			return fmt.Errorf("Traefik still holds ports 80 and 443 after %s. Check it with: kubectl -n kube-system get service traefik (its type should be ClusterIP) and kubectl get daemonsets -A -l %s=traefik (there should be none)", k.rolloutWait, svclbServiceLabel)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(k.poll):
		}
	}
}

// traefikPortStatus says where Traefik stands with the server's ports 80 and 443.
type traefikPortStatus int

const (
	// traefikNoService: Traefik's Service does not exist (yet).
	traefikNoService traefikPortStatus = iota
	// traefikOnHostPorts: the Service is a LoadBalancer or a NodePort,
	// or servicelb still runs a svclb DaemonSet for it.
	traefikOnHostPorts
	// traefikOffHostPorts: the Service exists, is neither, and no svclb
	// DaemonSet is left.
	traefikOffHostPorts
)

// traefikPortState reports where Traefik stands with the server's ports 80
// and 443.
func (k *Kube) traefikPortState(ctx context.Context) (traefikPortStatus, error) {
	svc, err := k.typed.CoreV1().Services(traefikNamespace).Get(ctx, traefikName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return traefikNoService, nil
	case err != nil:
		return 0, err
	case svc.Spec.Type == corev1.ServiceTypeLoadBalancer, svc.Spec.Type == corev1.ServiceTypeNodePort:
		return traefikOnHostPorts, nil
	}
	ds, err := k.typed.AppsV1().DaemonSets("").List(ctx, metav1.ListOptions{LabelSelector: svclbServiceLabel + "=" + traefikName})
	if err != nil {
		return 0, err
	}
	for _, d := range ds.Items {
		if d.DeletionTimestamp == nil {
			return traefikOnHostPorts, nil
		}
	}
	return traefikOffHostPorts, nil
}
