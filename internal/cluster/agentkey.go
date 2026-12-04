package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// EnsureAgentKey makes the box's agent key when there is none: a new key,
// whose SHA-256 goes into the gateway's bootstrap Secret, and a restart of
// the gateway so it reads the hash and makes the key (with only the agent
// grant). haveKey says the box already holds an agent key file; when the
// Secret has a hash too, nothing changes and "" is returned. Otherwise the
// new key is returned once, for the caller to save; any earlier agent key
// stops working when the gateway restarts.
//
// The agent key is the only key that can read the credential values the
// console pushes for apps. It is made here, on the box, and never through
// the gateway's API, so the operator key the console holds cannot get one.
//
// rotate makes a new key even when both are there: for --rotate-agent-key,
// or when the gateway says the saved key is not its live agent key.
func EnsureAgentKey(ctx context.Context, k *Kube, haveKey, rotate bool) (string, error) {
	secrets := k.typed.CoreV1().Secrets(gatewayNamespace)
	got, err := secrets.Get(ctx, gatewayBootSecret, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("could not read the gateway's bootstrap secret: %w", err)
	}
	if !rotate && haveKey && sha256HexPattern.Match(got.Data[gatewayAgentKey]) {
		return "", nil
	}
	key, hash, err := newOperatorKey()
	if err != nil {
		return "", err
	}
	patch, _ := json.Marshal(map[string]any{"stringData": map[string]string{gatewayAgentKey: hash}})
	if _, err := secrets.Patch(ctx, gatewayBootSecret, types.StrategicMergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
		return "", fmt.Errorf("could not save the agent key's hash: %w", err)
	}
	restart, _ := json.Marshal(map[string]any{"spec": map[string]any{"template": map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{restartedAtAnnotation: time.Now().UTC().Format(time.RFC3339)},
	}}}})
	if _, err := k.typed.AppsV1().Deployments(gatewayNamespace).Patch(ctx, gatewayName, types.StrategicMergePatchType, restart, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
		return key, fmt.Errorf("saved the agent key's hash, but could not restart the gateway to read it: %w", err)
	}
	return key, nil
}
