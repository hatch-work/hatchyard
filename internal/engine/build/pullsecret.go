package build

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/hatch-work/hatchyard/internal/cluster"
)

// PullSecretName is the pull Secret the engine puts in each app namespace
// that runs an image built here.
const PullSecretName = "hatchyard-registry"

var (
	namespaceRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	passwordRe  = regexp.MustCompile(`^[A-Za-z0-9]{16,128}$`)
)

// basicDockerConfig is a config.json with a user and password for the
// in-cluster registry; the runtime trades them at the gateway's token
// endpoint for a pull-only token.
func basicDockerConfig(user, password string) []byte {
	auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	b, _ := json.Marshal(map[string]any{"auths": map[string]any{
		cluster.RegistryHost: map[string]string{"username": user, "password": password, "auth": auth},
	}})
	return b
}

// PullSecret renders the kubernetes.io/dockerconfigjson Secret that lets
// pods in namespace pull from the in-cluster registry as its pull user
// (cluster.RegistryPullUser). That user can only get pull tokens: it cannot
// push or delete. The engine creates it in every app namespace that runs a
// built image and lists it in the pods' imagePullSecrets.
//
// On k3s the node's containerd reaches the registry through the mirror in
// registries.yaml (see internal/cluster/registries.go), which carries the
// same read credential, because containerd gives a pod's pull credentials
// only to the registry named in the image and not to a mirror. The Secret
// keeps the pod spec right for any runtime that talks to the registry by
// its name.
func PullSecret(namespace, pullPassword string) (*corev1.Secret, error) {
	if !namespaceRe.MatchString(namespace) {
		return nil, fmt.Errorf("%q is not a namespace name", namespace)
	}
	if !passwordRe.MatchString(pullPassword) {
		return nil, errors.New("the registry pull password is not one Hatchyard made")
	}
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name: PullSecretName, Namespace: namespace,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "hatchyard"},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: basicDockerConfig(cluster.RegistryPullUser, pullPassword)},
	}, nil
}
