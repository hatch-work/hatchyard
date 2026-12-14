package gateway

// The release invariant (change queue, H3): what a customer's app runs
// moves only when a change goes live. ArgoCD's tools that would make an
// application or move it to another deployment (app_create, app_rollback)
// are refused unless the gateway's own release makes the call: it marks
// its context with withReleaseCap, which no MCP caller can set.

import (
	"context"
	"net/http"
	"slices"
)

// releaseOnlyTools are the ArgoCD tools only a release may call.
var releaseOnlyTools = []string{"argocd.app_create", "argocd.app_rollback"}

// releaseCapKey marks a context as the change queue's release.
type releaseCapKey struct{}

// withReleaseCap is ctx as the release's: release-only tools may run.
func withReleaseCap(ctx context.Context) context.Context {
	return context.WithValue(ctx, releaseCapKey{}, true)
}

// hasReleaseCap reports whether ctx is the release's.
func hasReleaseCap(ctx context.Context) bool {
	v, _ := ctx.Value(releaseCapKey{}).(bool)
	return v
}

// guardRelease refuses a release-only tool called outside a release.
func guardRelease(ctx context.Context, tool string) error {
	if !slices.Contains(releaseOnlyTools, tool) || hasReleaseCap(ctx) {
		return nil
	}
	if tool == "argocd.app_rollback" {
		return refuse(http.StatusForbidden, "Rolling back goes through the change queue: ask for a rollback change (changes.request with kind rollback and rollback_to, the live change to put back). It goes live once approved.")
	}
	return refuse(http.StatusForbidden, "Only the change queue makes ArgoCD applications, so what runs moves only when a change goes live. Install a template (templates.install) or publish the code (sites.publish), and the change it opens goes live once approved.")
}
