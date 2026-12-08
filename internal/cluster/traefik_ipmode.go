package cluster

// In IP mode Hatchyard gets no certificates, and the server's ports 80 and
// 443 belong to the self-hoster: their own nginx or Caddy may take 443 for
// TLS and proxy to Hatchyard's doors. k3s's Traefik would hold both through
// servicelb (a svclb DaemonSet with host ports for every LoadBalancer
// Service), so in IP mode its Service is made a ClusterIP. servicelb then
// removes its svclb pods, and Traefik keeps working inside the cluster.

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
	Type string `json:"type"`
}

// TraefikIPMode returns the HelmChartConfig kube-system/traefik for IP mode:
// Traefik's Service as a ClusterIP, so servicelb leaves the server's ports
// 80 and 443 alone.
func TraefikIPMode() ([]byte, error) {
	return traefikHelmChartConfig(traefikIPValues{Service: traefikService{Type: string(corev1.ServiceTypeClusterIP)}})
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
// Traefik no longer holds the server's ports 80 and 443: its Service is a
// ClusterIP and servicelb has removed its svclb DaemonSet. On a cluster
// with no Traefik there is nothing to wait for.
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
		held, err := k.traefikHoldsHostPorts(ctx)
		if err == nil && !held {
			return nil
		}
		if !logged {
			log("Waiting for Traefik to let go of ports 80 and 443…")
			logged = true
		}
		if time.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("could not tell whether Traefik let go of ports 80 and 443: %v", err)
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

// traefikHoldsHostPorts reports whether Traefik's Service is still a
// LoadBalancer or servicelb still runs a svclb DaemonSet for it.
func (k *Kube) traefikHoldsHostPorts(ctx context.Context) (bool, error) {
	svc, err := k.typed.CoreV1().Services(traefikNamespace).Get(ctx, traefikName, metav1.GetOptions{})
	switch {
	case err == nil && svc.Spec.Type == corev1.ServiceTypeLoadBalancer:
		return true, nil
	case err != nil && !apierrors.IsNotFound(err):
		return false, err
	}
	ds, err := k.typed.AppsV1().DaemonSets("").List(ctx, metav1.ListOptions{LabelSelector: svclbServiceLabel + "=" + traefikName})
	if err != nil {
		return false, err
	}
	for _, d := range ds.Items {
		if d.DeletionTimestamp == nil {
			return true, nil
		}
	}
	return false, nil
}
