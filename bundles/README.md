# Bundles

A bundle is one tool from the marketplace, packaged so `hatchyard add <name>` can install it on the cluster and the gateway can expose it to AI clients. Each bundle is a folder here:

```
bundles/<name>/
  hatchyard.yaml   the manifest: what to install, which secrets to generate, how to check health, which MCP tools to expose
  values.yaml      Helm values or manifest settings, templated with the install's domain and hosts
  setup.yaml       the job that runs once the tool is up: creates the service account and hands its token to the gateway
  tools.yaml       hand-written MCP tools, for operations not covered by the tool's OpenAPI description
```

The manifest format is defined in [docs/specs/2026-12-02-hatchyard-design.md](../docs/specs/2026-12-02-hatchyard-design.md). Bundles are installed from this repository only; a release of Hatchyard carries the bundles it was tested with.

## First version

| Bundle | Tool |
|---|---|
| `gitea` | Git hosting |
| `jenkins` | Builds, with the scan pipeline (gitleaks, semgrep, Trivy) and the per-install policy |
| `argocd` | Deployments to the cluster from Git |

None of them exist yet; this folder fills in as the design is implemented.
