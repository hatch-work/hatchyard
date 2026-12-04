package kube

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
)

// appNamespaceRe and appIDRe are the shapes of an app's namespace and id,
// as internal/cluster has them.
var (
	appNamespaceRe = regexp.MustCompile(`^app-[a-z0-9]([a-z0-9-]{0,57}[a-z0-9])?$`)
	appIDRe        = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// AppNamespaceOwned checks that ns is the app's own namespace: named
// app-<name>, made by Hatchyard and labelled with the app's id. The setup
// proxy reaches an app only after this check (gateway.SetSetupNamespaceCheck).
func (e *Executor) AppNamespaceOwned(ctx context.Context, ns, appID string) error {
	if !appNamespaceRe.MatchString(ns) || reservedNamespace(ns) {
		return fmt.Errorf("%s is not an app namespace", ns)
	}
	if !appIDRe.MatchString(appID) {
		return fmt.Errorf("%q is not an app id", appID)
	}
	data, err := e.do(ctx, "GET", "/api/v1/namespaces/"+url.PathEscape(ns), "", nil, "")
	if err != nil {
		return fmt.Errorf("namespace %s could not be read", ns)
	}
	var got struct {
		Metadata struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(data, &got); err != nil || got.Metadata.Name != ns {
		return fmt.Errorf("the cluster's answer about namespace %s was not understood", ns)
	}
	if got.Metadata.Labels["app.kubernetes.io/managed-by"] != "hatchyard" || got.Metadata.Labels["hatchyard.dev/app-id"] != appID {
		return fmt.Errorf("namespace %s is not this app's", ns)
	}
	return nil
}
