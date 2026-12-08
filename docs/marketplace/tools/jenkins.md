# Jenkins

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

Builds and checks the code in your Gitea: secrets, vulnerable packages and code findings on every push; container images built in the cluster and handed to ArgoCD when the policy allows.

- Kind: Platform tool
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/bundles/jenkins)
- Verified: no
- Version: 2.580.3
- Licence: MIT
- Category: Platform

## What you get

- **Jenkins**: Installed once per workspace and shared by every app.

## Setup

Automatic: Hatchyard does the first-run setup.

- **First run**: Once its pods are ready, a setup job makes the limited accounts and keys the gateway uses (admin-basic). They stay in the gateway's secret store; your AI never sees them.
- **Settings**: Asked when you install it: skip\_orgs.

Asked at install:

- **Skip orgs** (`skip_orgs`)

## What it can access

Worked out from the manifest, not taken from the publisher's word.

- **Network**: internet-facing over HTTPS at `jenkins.<your domain>`, behind its own sign-in.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Secrets it makes**: `admin-password`, `scans-key (a gateway key that may only scans:report, registry:push)`; keys from its setup job: `admin-basic`. Kept in the gateway's secret store, never shown to your AI.
- **Outside its space**: `app-pull-secrets`: the only rights it has outside its own space.
- **Needs**: [Gitea](gitea.md), [ArgoCD](argocd.md), [Registry](registry.md), installed first.
- **Backups**: its data is in the workspace's encrypted backups.
- **AI tools**: 6 tools, listed with their inputs under Tools your AI gets. A key only reaches the ones its rights open.

## Security

Not verified yet. It ships inside this Hatchyard release and passed the catalog's checks: a pinned chart, declared hosts, and tools that only reach their own secrets.

- **Installs**: the `jenkins` Helm chart, version `5.8.44`, pinned, from `https://charts.jenkins.io`.
- **Its own space**: kept apart from your other apps, and removed with it. Only the hosts above are published.

## Tools your AI gets

6 tools: 4 read, 2 write.

Your AI reaches these through the workspace's AI gateway, at one MCP address. Each key gets only the rights you tick on Connect your AI, and every call is logged.

### Jenkins read (read)

Needs the right `jenkins:read`. 4 tools.

#### `jenkins.jobs_list`

List the jobs Jenkins knows (audit, build) and whether their last run passed.

No inputs.

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "jenkins.jobs_list",
    "arguments": {}
  }
}
```

#### `jenkins.builds_list`

Recent runs of a job, newest first, with their result.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `job` | string | required | The job: audit or build |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "jenkins.builds_list",
    "arguments": {
      "job": "<job>"
    }
  }
}
```

#### `jenkins.build_status`

One run of a job: result, how long it took, and what it was building.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `job` | string | required | The job: audit or build |
| `number` | integer | required | The run number |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "jenkins.build_status",
    "arguments": {
      "job": "<job>",
      "number": 1
    }
  }
}
```

#### `jenkins.build_log`

The console output of one run (the gateway returns at most 1 MiB).

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `job` | string | required | The job: audit or build |
| `number` | integer | required | The run number |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "jenkins.build_log",
    "arguments": {
      "job": "<job>",
      "number": 1
    }
  }
}
```

### Jenkins build (write)

Needs the right `jenkins:build`. 2 tools.

#### `jenkins.build_start`

Start the build job for a commit and return its queue\_id; the build pushes an image, scans it, and hands it to the repository's ArgoCD application (named &lt;org&gt;-&lt;repo&gt;, with dots and underscores as dashes, and created with source\_repo) when the policy allows.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `REF` | string | required | refs/heads/&lt;branch&gt; |
| `REPO_FULL_NAME` | string | required | org/repo on the Gitea |
| `SHA` | string | required | The commit, 40 hex characters |
| `context` | string | optional | The build context, a relative directory inside the repository (default the repository root, or .hatchyard/pipeline.yaml) |
| `dockerfile` | string | optional | The Dockerfile, a relative path inside the repository (default Dockerfile, or .hatchyard/pipeline.yaml) |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "jenkins.build_start",
    "arguments": {
      "REF": "<REF>",
      "REPO_FULL_NAME": "<REPO_FULL_NAME>",
      "SHA": "<SHA>",
      "context": "<context>",
      "dockerfile": "<dockerfile>"
    }
  }
}
```

#### `jenkins.build_wait`

Wait up to timeout\_seconds (default 50, at most 300) for a started build and return its result, build number and last 50 log lines, or state running, in which case call it again with the same id.

| Input | Type | Required | Description |
| --- | --- | --- | --- |
| `job` | string | optional | The job, default build; only with number |
| `number` | integer | optional | A run number to wait for instead of a queue\_id |
| `queue_id` | integer | optional | The queue\_id that build\_start returned |
| `timeout_seconds` | integer | optional | Seconds to wait in this call, default 50, at most 300 |

Example call:

```json
{
  "method": "tools/call",
  "params": {
    "name": "jenkins.build_wait",
    "arguments": {
      "job": "<job>",
      "number": 1,
      "queue_id": 1,
      "timeout_seconds": 1
    }
  }
}
```

## Links

- Source code: [https://github.com/jenkinsci/jenkins](https://github.com/jenkinsci/jenkins)
- Upstream docs: [https://www.jenkins.io/doc/](https://www.jenkins.io/doc/)

## Icon

[Logo: the Jenkins project, CC BY-SA 3.0](https://www.jenkins.io/)
