# Activepieces

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A no-code automation builder with hundreds of ready-made connectors, AI steps and webhooks, with its data in Postgres and its job queue in Valkey.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/activepieces)
- Verified: no
- Version: 0.94.0-hotfix.1
- Licence: MIT (community edition; some features are paid, under a commercial licence)
- Category: Automation

## What you get

- **Activepieces**: The app itself, in its own space in your workspace.
- **PostgreSQL with vector search**: The PostgreSQL 17 database with the pgvector extension for similarity search, for apps that require one.
- **Valkey**: An in-memory key-value store and job queue, for apps that require one.

## Setup

Automatic: Hatchyard does the first-run setup.

- **Activepieces**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.
- **PostgreSQL with vector search**: No first-run setup: it is ready when it starts.
- **Valkey**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (1 CPU, 2 GB memory); medium (2 CPU, 4 GB memory); large (4 CPU, 8 GB memory). Hard limits: it cannot use more than the size you pick.
- **Concurrency**: How many flow runs it works on at once. Each one can use up to 1 GB of memory, so raise it only with a bigger size. Default: `1`.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Activepieces (app); PostgreSQL with vector search (database): Its own copy, not shared with other apps, removed with it; Valkey (database): Its own copy, not shared with other apps, removed with it.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: Activepieces: yes, over HTTPS at `automate.<your domain>`; PostgreSQL with vector search: no, only reachable inside the workspace; Valkey: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 1 CPU, 2 GB memory; medium: 2 CPU, 4 GB memory; large: 4 CPU, 8 GB memory. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Activepieces: `/usr/src/app/cache`, 5 GB (makes its own encryption key, jwt secret, kept in the secret store); PostgreSQL with vector search: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store); Valkey: `/data`, 1 GB on small, 2 GB on medium, 5 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Activepieces**: `ghcr.io/activepieces/activepieces:0.94.0-hotfix.1`, pinned by digest `sha256:a5c27a6de7f3de4ba0192f43a0e6860f83254fb43b2bf5ab83965c44cc97d132`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **PostgreSQL with vector search**: `docker.io/pgvector/pgvector:0.8.7-pg17`, pinned by digest `sha256:b513c48566e4777cd3370451400000c78eda6a08131d68f4c31d4a76f27bd8fd`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Valkey**: `docker.io/valkey/valkey:9.2.1`, pinned by digest `sha256:1b0f8bddc9e92cfb06880738844dcfab84133c7b6a4825f5379cfcd7b8d53c70`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/activepieces/activepieces](https://github.com/activepieces/activepieces)
- Upstream docs: [https://www.activepieces.com/docs](https://www.activepieces.com/docs)
- Website: [https://www.activepieces.com](https://www.activepieces.com)
