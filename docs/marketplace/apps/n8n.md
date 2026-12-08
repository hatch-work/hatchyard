# n8n

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A visual workflow builder that connects your apps and services, runs on a schedule or on a webhook, and keeps its data in Postgres.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/n8n)
- Verified: no
- Version: 3.4.5
- Licence: Sustainable Use License (source available, free for your own use; not open source)
- Category: Automation

## What you get

- **n8n**: The app itself, in its own space in your workspace.
- **PostgreSQL**: The PostgreSQL database, for apps that require one.

## Setup

Automatic: Hatchyard does the first-run setup.

- **n8n**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.
- **PostgreSQL**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.5 CPU, 1 GB memory, 2 GB disk); medium (1 CPU, 2 GB memory, 10 GB disk); large (2 CPU, 4 GB memory, 30 GB disk). Hard limits: it cannot use more than the size you pick.
- **Timezone**: The time zone schedules run in, such as Europe/Berlin. Default: `Etc/UTC`.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: n8n (app); PostgreSQL (database): Its own copy, not shared with other apps, removed with it.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: n8n: yes, over HTTPS at `flows.<your domain>`; PostgreSQL: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.5 CPU, 1 GB memory, 2 GB disk; medium: 1 CPU, 2 GB memory, 10 GB disk; large: 2 CPU, 4 GB memory, 30 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: n8n: `/home/node/.n8n`, 2 GB on small, 10 GB on medium, 30 GB on large (makes its own encryption key, kept in the secret store); PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **n8n**: `docker.io/n8nio/n8n:3.4.5`, pinned by digest `sha256:099941b764c43f6f3acd2683714fe32abb3a7eb3a2f3cb9ace1c7ad9bd0d668d`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/n8n-io/n8n](https://github.com/n8n-io/n8n)
- Upstream docs: [https://docs.n8n.io/hosting/](https://docs.n8n.io/hosting/)
- Website: [https://n8n.io](https://n8n.io)
