package kube

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

func TestAppNamespacesNeedAnAppsGrant(t *testing.T) {
	e, log := newExec(t, "")
	before := len(*log)
	for _, op := range []string{"pod_logs", "workloads_list", "ingress_hosts", "deployment_restart"} {
		for _, key := range []gateway.Key{{Name: "none"}, {Name: "kube-only", Grants: []string{"kube:read", "kube:restart"}}} {
			ctx := gateway.WithKey(context.Background(), key)
			_, err := e.Invoke(ctx, json.RawMessage(`{"kind":"kube","op":"`+op+`"}`), "", json.RawMessage(`{"namespace":"app-chat","pod":"chat-0","name":"chat"}`))
			if err == nil || !strings.Contains(err.Error(), "apps grant") {
				t.Fatalf("%s with %s: %v", op, key.Name, err)
			}
		}
	}
	if len(*log) != before {
		t.Fatal("a refused call reached the cluster")
	}
	// An apps grant opens it.
	ctx := gateway.WithKey(context.Background(), gateway.Key{Name: "ops-ai", Grants: []string{"kube:read", "apps:read"}})
	if err := appNamespaceAllowed(ctx, "app-chat"); err != nil {
		t.Fatal(err)
	}
	// Other namespaces are as before.
	if err := appNamespaceAllowed(context.Background(), "gitea"); err != nil {
		t.Fatal(err)
	}
}
