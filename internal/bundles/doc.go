// Package bundles reads bundle manifests (bundles/<name>/hatchyard.yaml),
// validates them, and installs, upgrades and removes bundles on the cluster:
// the Helm chart or manifests, the generated secrets, the setup job that
// creates the tool's service account and hands its token to the gateway, and
// the health check that says when the bundle is ready. The manifest format is
// defined in docs/specs.
package bundles
