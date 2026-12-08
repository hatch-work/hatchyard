# Temporal

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A workflow engine that runs scheduled and long-running jobs reliably, for apps that require one, with its data in its own PostgreSQL. Not reachable from the internet.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/temporal)
- Verified: no
- Version: 1.29.7
- Licence: MIT
- Category: Automation

## What you get

- **Temporal**: The app itself, in its own space in your workspace.
- **PostgreSQL**: The PostgreSQL database, for apps that require one.

## Setup

Nothing to set up by hand.

- **Temporal**: No first-run setup: it is ready when it starts.
- **PostgreSQL**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.5 CPU, 512 MB memory); medium (1 CPU, 1 GB memory); large (2 CPU, 2 GB memory). Hard limits: it cannot use more than the size you pick.
- **Retention**: How long finished jobs stay in the history before they are deleted, in hours, such as 72h. Applies when the namespace is first made. Default: `72h`.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Temporal (app); PostgreSQL (database): Its own copy, not shared with other apps, removed with it.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: Temporal: no, only reachable inside the workspace; PostgreSQL: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.5 CPU, 512 MB memory; medium: 1 CPU, 1 GB memory; large: 2 CPU, 2 GB memory. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Temporal: nothing between restarts; PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Temporal**: `docker.io/temporalio/auto-setup:1.29.7`, pinned by digest `sha256:f14912b699cf73015ad5c4fc18d522d4b014db90e794039214dfb7c022c2644f`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/temporalio/temporal](https://github.com/temporalio/temporal)
- Upstream docs: [https://docs.temporal.io/self-hosted-guide](https://docs.temporal.io/self-hosted-guide)
- Website: [https://temporal.io](https://temporal.io)
