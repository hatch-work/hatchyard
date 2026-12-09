# Langflow

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A visual builder for AI agents and flows, where you connect models, prompts, tools and your data as blocks, then run them from its API, with its data in Postgres.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/langflow)
- Verified: no
- Version: 1.13.5
- Licence: MIT
- Category: AI

## What you get

- **Langflow**: The app itself, in its own space in your workspace.
- **PostgreSQL**: The PostgreSQL database, for apps that require one.

## Setup

Nothing to set up by hand.

- **Langflow**: No first-run setup: it is ready when it starts.
- **PostgreSQL**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (1 CPU, 2 GB memory, 5 GB disk); medium (2 CPU, 4 GB memory, 20 GB disk); large (4 CPU, 8 GB memory, 50 GB disk). Hard limits: it cannot use more than the size you pick.
- **Admin user**: The superuser's name, made at the first start. Default: `admin`.
- **Admin password**: The superuser's password, at least 12 characters. Used only at the first start; change it later in Langflow. Secret, sent write-only and never shown again.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Langflow (app); PostgreSQL (database): Your app's database, included in your workspace's backups.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Secrets you choose**: `admin_password`, sent write-only and never shown again.
- **Internet-facing**: Langflow: yes, over HTTPS at `<app name>.<your domain>`; PostgreSQL: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 1 CPU, 2 GB memory, 5 GB disk; medium: 2 CPU, 4 GB memory, 20 GB disk; large: 4 CPU, 8 GB memory, 50 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Langflow: `/app/data`, 5 GB on small, 20 GB on medium, 50 GB on large (makes its own secret key, kept in the secret store); PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Langflow**: `docker.io/langflowai/langflow:1.13.5`, pinned by digest `sha256:9d27b8a0020b9220185abf1d521213616d0aef8fae6cc79dafbcd0fa93fead9e`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/langflow-ai/langflow](https://github.com/langflow-ai/langflow)
- Upstream docs: [https://docs.langflow.org](https://docs.langflow.org)
- Website: [https://www.langflow.org](https://www.langflow.org)
