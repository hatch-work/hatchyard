package console

// The gateway's own tool groups: apps (see, install and remove apps) and
// builds (the build queue: a push to a repository in Gitea builds it as
// short-lived jobs, clone, kaniko, trivy, then the ArgoCD deploy). Neither
// is a building block of the catalog, so the console counts and documents
// them with the gateway's tools, and never draws them as platform tools.

import (
	"encoding/json"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// gatewayBundles are the tool groups the gateway gives by itself.
var gatewayBundles = []string{"apps", "builds"}

// gatewayOwnBundle is the definition of one of the gateway's own tool
// groups, without handlers.
func gatewayOwnBundle(name string) (gateway.Bundle, bool) {
	switch name {
	case "apps":
		return gateway.AppsBundle(nil), true
	case "builds":
		return buildsBundle(), true
	}
	return gateway.Bundle{}, false
}

// buildsBundle is the build queue's tools as the gateway registers them
// (builds.Service.Bundle), for the marketplace's counts and tool pages.
// The console keeps this copy, without handlers, so it does not link the
// gateway's Kubernetes client; TestBuildsBundleMatchesTheGateway keeps it
// equal to the gateway's.
func buildsBundle() gateway.Bundle {
	schema := func(s string) json.RawMessage { return json.RawMessage(s) }
	id := `{"type":"object","properties":{"id":{"type":"integer","description":"The build's id, from builds.start or builds.list"}},"required":["id"]}`
	return gateway.Bundle{
		Name: "builds",
		Tools: []gateway.Tool{
			{Name: "builds.list", Description: "Recent builds, newest first, of one repository or of all: state (queued, running, succeeded, failed, cancelled), commit, image, application and what happened.",
				InputSchema: schema(`{"type":"object","properties":{"repo":{"type":"string","description":"org/repo on the Gitea; leave out for every repository"},"limit":{"type":"integer","description":"How many, at most 100 (default 20)"}}}`)},
			{Name: "builds.get", Description: "One build: its state, phase, image digest, application, what happened, and the last 50 lines of its log.",
				InputSchema: schema(id)},
			{Name: "builds.log", Description: "The log of one build: the clone, kaniko and trivy output (the end of it, at most 256 KiB), with its tokens taken out.",
				InputSchema: schema(id)},
			{Name: "builds.start", Description: "Build a commit of a repository on the Gitea by hand: build the image, push it and scan it. It goes live through the commit's change (opened as you, or the one already open for the commit), which puts it on the repository's ArgoCD application (named <org>-<repo>, with dots and underscores written --d- and --u-). " + model.ChangeWaitsNote + " Returns the build's id for builds.wait and the change's number.",
				InputSchema: schema(`{"type":"object","properties":{` +
					`"repo":{"type":"string","description":"org/repo on the Gitea"},` +
					`"commit":{"type":"string","description":"The commit, 40 hex characters; default the head of the default branch"},` +
					`"ref":{"type":"string","description":"refs/heads/<branch>, for the record; default the default branch"},` +
					`"component":{"type":"string","description":"One component of .hatchyard/pipeline.yaml; default all of them"},` +
					`"dockerfile":{"type":"string","description":"The Dockerfile, a relative path in the repository (default .hatchyard/pipeline.yaml, or Dockerfile)"},` +
					`"context":{"type":"string","description":"The build context, a relative directory (default .hatchyard/pipeline.yaml, or the root)"}},"required":["repo"]}`)},
			{Name: "builds.wait", Description: "Wait up to timeout_seconds (default 50, at most 300) for a build and return its result, digest, application and last 50 log lines, or state running, in which case call it again with the same id. A Jenkins build (a negative id, from builds.list or apps.get) is waited for the same way.",
				InputSchema: schema(`{"type":"object","properties":{"id":{"type":"integer","description":"The build's id; negative for a Jenkins build"},"timeout_seconds":{"type":"integer","description":"Seconds to wait in this call, default 50, at most 300"}},"required":["id"]}`)},
			{Name: "builds.cancel", Description: "Cancel a build: a queued one at once, a running one within seconds (its Job is deleted). A build that has ended is left as it is.",
				InputSchema: schema(id)},
		},
		Scopes: map[string][]string{
			"read":  {"builds.list", "builds.get", "builds.log"},
			"build": {"builds.start", "builds.wait", "builds.cancel"},
		},
	}
}
