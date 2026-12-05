package cluster

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGatewaySentryDSN(t *testing.T) {
	dep := func(env ...corev1.EnvVar) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: gatewayName, Namespace: gatewayNamespace},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "gateway", Env: env}},
			}}},
		}
	}
	const dsn = "https://abc123@o1.ingest.example.com/42"
	for name, tc := range map[string]struct {
		k    *Kube
		want string
	}{
		"set": {k: func() *Kube { k, _ := appKube(dep(corev1.EnvVar{Name: "HATCHYARD_SENTRY_DSN", Value: dsn})); return k }(), want: dsn},
		"not set": {k: func() *Kube {
			k, _ := appKube(dep(corev1.EnvVar{Name: "HATCHYARD_DOMAIN", Value: "example.com"}))
			return k
		}()},
		"no gateway": {k: func() *Kube { k, _ := appKube(); return k }()},
	} {
		got, err := tc.k.GatewaySentryDSN(context.Background())
		if err != nil || got != tc.want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}
