# ArgoCD

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

Deploys your applications to the cluster from Git: ArgoCD keeps what runs equal to what the repository says, every deploy is blue/green, and the gateway lets an AI create, sync and watch applications.

- Kind: Platform tool
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/bundles/argocd)
- Verified: no
- Version: 3.1.0
- Licence: Apache-2.0
- Category: Platform

## What you get

- **ArgoCD**: Installed once per workspace and shared by every app.

## Setup

Automatic: Hatchyard does the first-run setup.

- **First run**: Once its pods are ready, a setup job makes the limited accounts and keys the gateway uses (api-token, ci-token). They stay in the gateway's secret store; your AI never sees them.

## What it can access

Worked out from the manifest, not taken from the publisher's word.

- **Network**: internet-facing over HTTPS at `argocd.<your domain>`, behind its own sign-in.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Secrets it makes**: keys from its setup job: `api-token`, `ci-token`. Kept in the gateway's secret store, never shown to your AI.
- **Shares**: `ci-token`, with the platform tools that need it. Each belongs to its own limited account.
- **Outside its space**: nothing.
- **Needs**: [Gitea](gitea.md), [Argo Rollouts](rollouts.md), installed first.
- **Backups**: it keeps nothing that needs a backup.
- **AI tools**: 11 tools, listed with their inputs under Tools your AI gets. A key only reaches the ones its rights open.

## Security

Not verified yet. It ships inside this Hatchyard release and passed the catalog's checks: a pinned chart, declared hosts, and tools that only reach their own secrets.

- **Installs**: the `argo-cd` Helm chart, version `8.3.0`, pinned, from `https://argoproj.github.io/argo-helm`.
- **Its own space**: kept apart from your other apps, and removed with it. Only the hosts above are published.

## Tools your AI gets

11 tools: 3 read, 8 write.

Your AI reaches these through the workspace's AI gateway, at one MCP address. Each key gets only the rights you tick on Connect your AI, and every call is logged.

### ArgoCD read (read)

Needs the right `argocd:read`. 3 tools.

#### `argocd.app_list`

List the applications ArgoCD manages with their sync and health state.

No inputs.

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_list",
    "arguments": {}
  }
}
```

#### `argocd.app_get`

One application in detail: where it deploys from, where to, and whether what runs matches the repository.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_get",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

#### `argocd.app_history`

List an application's past deployments newest first with their ids, revisions and dates, and whether auto-sync is on.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_history",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

### ArgoCD deploy (write)

Needs the right `argocd:deploy`. 7 tools.

#### `argocd.app_create`

Create an application that runs one commit of a Git repository's manifests (plain YAML or kustomize), with its images by digest, in a namespace of a project whose destinations already allow it (never the default project), with automatic sync on and pruning off. Only the change queue creates applications: an AI's call is refused. Ask for a change instead (changes.request); it goes live once approved.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | A short name, lower-case letters, digits and dashes |
| `namespace` | string | required | The namespace to deploy into; the project must allow it |
| `path` | string | required | The folder inside the repository, for example deploy |
| `project` | string | required | The ArgoCD project that limits what the application may deploy. It must exist already, may not be the default project, and its destinations must already cover the namespace |
| `repo_url` | string | required | The https Git URL of the repository with the manifests |
| `revision` | string | required | The full 40-character commit to run; never a branch |
| `change` | integer | optional | The change that puts it live |
| `images` | array of string | optional | The images it runs, each name@sha256:digest |
| `source_repo` | string | optional | The Gitea repository whose pushes the build pipeline (the build queue, or Jenkins where installed) deploys to this application, as org/repo. The pipeline only updates an application marked with exactly its own repository and named &lt;org&gt;-&lt;repo&gt; (&lt;org&gt;-&lt;repo&gt;-&lt;component&gt; for a component), dots and underscores written as dashes. Leave it out for an application the pipeline must never touch. |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_create",
    "arguments": {
      "name": "<name>",
      "namespace": "<namespace>",
      "path": "<path>",
      "project": "<project>",
      "repo_url": "<repo_url>",
      "revision": "<revision>",
      "change": 1,
      "images": ["<images>"],
      "source_repo": "<source_repo>"
    }
  }
}
```

#### `argocd.app_sync`

Tell ArgoCD to apply the repository's current state to the cluster now.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_sync",
    "arguments": {
      "name": "<name>"
    }
  }
}
```

#### `argocd.deploy_and_wait`

Sync an application that exists and wait until it is healthy, up to timeout\_seconds (default 50, at most 600); if the state is in progress, call it again with the same arguments. It never creates an application: make one first with app\_create.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |
| `timeout_seconds` | integer | optional | Seconds to wait in this call, default 50, at most 600 |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.deploy_and_wait",
    "arguments": {
      "name": "<name>",
      "timeout_seconds": 1
    }
  }
}
```

#### `argocd.app_rollback`

Only the change queue rolls back: an AI's call is refused; ask for a rollback change instead (changes.request, kind rollback). Redeploy an earlier deployment by its id from app\_history; this switches auto-sync off for the application, which the result says. For an application with a blue/green Rollout this is the switch back: the old version starts beside the live one and takes traffic once it is ready (within the Rollout's scale-down delay, 30 seconds for Hatchyard's own, it is still running and takes traffic at once).

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `id` | integer | required | The deployment id from app\_history |
| `name` | string | required | The application name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_rollback",
    "arguments": {
      "id": 1,
      "name": "<name>"
    }
  }
}
```

#### `argocd.app_autosync`

Turn an application's automatic sync on or off; with it on, ArgoCD applies every new commit by itself.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `enabled` | boolean | required | true to turn auto-sync on, false to turn it off |
| `name` | string | required | The application name |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_autosync",
    "arguments": {
      "enabled": false,
      "name": "<name>"
    }
  }
}
```

#### `argocd.app_promote`

Promote now: for an application that uses a blue/green Rollout, switch traffic to the new version without waiting for its automatic promotion (ArgoCD's promote-full action on the Rollout).

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |
| `rollout` | string | optional | The Rollout's name, only needed when the application has more than one |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_promote",
    "arguments": {
      "name": "<name>",
      "rollout": "<rollout>"
    }
  }
}
```

#### `argocd.app_abort`

Abort a rollout that is in progress: traffic stays on the version that was live and the new version is scaled down. It does nothing once the new version is live; use app\_history and app\_rollback to go back after that.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |
| `rollout` | string | optional | The Rollout's name, only needed when the application has more than one |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_abort",
    "arguments": {
      "name": "<name>",
      "rollout": "<rollout>"
    }
  }
}
```

### ArgoCD admin (write)

Needs the right `argocd:admin`. 1 tool.

#### `argocd.app_delete`

Remove an application from ArgoCD. What it deployed stays in the cluster unless cascade is asked for; with cascade, the application is gone only once what it ran has stopped.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `name` | string | required | The application name |
| `cascade` | boolean | optional | Also delete what it deployed (default false) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "argocd.app_delete",
    "arguments": {
      "name": "<name>",
      "cascade": false
    }
  }
}
```

## Links

- Source code: [https://github.com/argoproj/argo-cd](https://github.com/argoproj/argo-cd)
- Upstream docs: [https://argo-cd.readthedocs.io](https://argo-cd.readthedocs.io)
