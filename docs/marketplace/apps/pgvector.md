# PostgreSQL with vector search

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

The PostgreSQL 17 database with the pgvector extension for similarity search, for apps that require one. Not reachable from the internet.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/pgvector)
- Verified: no
- Version: 0.8.7
- Licence: PostgreSQL
- Category: Database

## What you get

- **PostgreSQL with vector search**: The app itself, in its own space in your workspace.

## Setup

Nothing to set up by hand.

- **PostgreSQL with vector search**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.25 CPU, 512 MB memory, 2 GB disk); medium (1 CPU, 1 GB memory, 10 GB disk); large (2 CPU, 4 GB memory, 50 GB disk). Hard limits: it cannot use more than the size you pick.
- **User**: The database user apps connect as. It owns the database, so the app can turn on the vector extension itself. Default: `app`.
- **Database**: The database created on first start. Default: `app`.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: PostgreSQL with vector search (app).
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: PostgreSQL with vector search: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.25 CPU, 512 MB memory, 2 GB disk; medium: 1 CPU, 1 GB memory, 10 GB disk; large: 2 CPU, 4 GB memory, 50 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: PostgreSQL with vector search: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **PostgreSQL with vector search**: `docker.io/pgvector/pgvector:0.8.7-pg17`, pinned by digest `sha256:b513c48566e4777cd3370451400000c78eda6a08131d68f4c31d4a76f27bd8fd`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/pgvector/pgvector](https://github.com/pgvector/pgvector)
- Upstream docs: [https://github.com/pgvector/pgvector#getting-started](https://github.com/pgvector/pgvector#getting-started)
