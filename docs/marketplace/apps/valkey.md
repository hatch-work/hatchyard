# Valkey

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

An in-memory key-value store and job queue, for apps that require one. Not reachable from the internet.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/valkey)
- Verified: no
- Version: 9.2.1
- Licence: BSD-3-Clause
- Category: Database

## What you get

- **Valkey**: The app itself, in its own space in your workspace.

## Setup

Nothing to set up by hand.

- **Valkey**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (100m CPU, 128 MB memory, 1 GB disk); medium (0.25 CPU, 512 MB memory, 2 GB disk); large (0.5 CPU, 1 GB memory, 5 GB disk). Hard limits: it cannot use more than the size you pick.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Valkey (app).
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: Valkey: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 100m CPU, 128 MB memory, 1 GB disk; medium: 0.25 CPU, 512 MB memory, 2 GB disk; large: 0.5 CPU, 1 GB memory, 5 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Valkey: `/data`, 1 GB on small, 2 GB on medium, 5 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Valkey**: `docker.io/valkey/valkey:9.2.1`, pinned by digest `sha256:1b0f8bddc9e92cfb06880738844dcfab84133c7b6a4825f5379cfcd7b8d53c70`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/valkey-io/valkey](https://github.com/valkey-io/valkey)
- Upstream docs: [https://valkey.io/docs/](https://valkey.io/docs/)
- Website: [https://valkey.io](https://valkey.io)
