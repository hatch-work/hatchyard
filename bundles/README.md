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

## What a bundle may install

- `install.manifests` are applied before the chart, so a Secret the chart's pods read is there when they start. They may not depend on the chart's CRDs: those kinds do not exist yet when the manifests are applied.
- Everything in `install.manifests` must live in the bundle's own namespace (the namespace is named after the bundle). Cluster-wide objects, such as a ClusterRole, a ClusterRoleBinding or an admission policy, are refused.
- `clusterAccess` is the only way to get access outside the bundle's namespace, and only from this list, which the installer owns. Each entry's objects are fixed in Hatchyard's code, where they are reviewed, and are removed with the bundle:

  | `clusterAccess` | What it grants |
  |---|---|
  | `app-pull-secrets` | Create an app's namespace, the pull Secret `gitea-registry` (type `kubernetes.io/dockerconfigjson`) in it, and point the namespace's `default` ServiceAccount at that Secret. Nothing else: an admission policy refuses any other Secret, any other ServiceAccount or change, pod security labels, and every namespace of Hatchyard, a bundle or Kubernetes. Needs Kubernetes 1.30 or newer. |

  The access goes to the bundle's controller ServiceAccount, which must be named after the bundle and live in the bundle's namespace: for Jenkins, `jenkins` in namespace `jenkins` (`system:serviceaccount:jenkins:jenkins`).

## First version

| Bundle | Tool |
|---|---|
| `gitea` | Git hosting |
| `jenkins` | Builds, with the scan pipeline (gitleaks, semgrep, Trivy) and the per-install policy |
| `argocd` | Deployments to the cluster from Git |
| `rollouts` | Argo Rollouts, so every deploy is blue/green |

None of them exist yet; this folder fills in as the design is implemented.
