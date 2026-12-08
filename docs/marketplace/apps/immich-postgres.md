# PostgreSQL for Immich

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

The PostgreSQL database Immich publishes for itself, with the VectorChord and pgvecto.rs vector search extensions. Not reachable from the internet.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/immich-postgres)
- Verified: no
- Version: 14
- Licence: PostgreSQL
- Category: Database

## What you get

- **PostgreSQL for Immich**: The app itself, in its own space in your workspace.

## Setup

Nothing to set up by hand.

- **PostgreSQL for Immich**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.5 CPU, 1 GB memory, 5 GB disk); medium (1 CPU, 2 GB memory, 10 GB disk); large (2 CPU, 4 GB memory, 30 GB disk). Hard limits: it cannot use more than the size you pick.
- **User**: The database user apps connect as. Default: `immich`.
- **Database**: The database created on first start. Default: `immich`.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: PostgreSQL for Immich (app).
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: PostgreSQL for Immich: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.5 CPU, 1 GB memory, 5 GB disk; medium: 1 CPU, 2 GB memory, 10 GB disk; large: 2 CPU, 4 GB memory, 30 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: PostgreSQL for Immich: `/var/lib/postgresql/data`, 5 GB on small, 10 GB on medium, 30 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **PostgreSQL for Immich**: `ghcr.io/immich-app/postgres:14-vectorchord0.4.3-pgvectors0.2.0`, pinned by digest `sha256:bcf63357191b76a916ae5eb93464d65c07511da41e3bf7a8416db519b40b1c23`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; writable filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/immich-app/base-images/tree/main/postgres](https://github.com/immich-app/base-images/tree/main/postgres)
- Upstream docs: [https://docs.immich.app/administration/postgres-standalone](https://docs.immich.app/administration/postgres-standalone)
- Website: [https://github.com/immich-app/base-images](https://github.com/immich-app/base-images)
