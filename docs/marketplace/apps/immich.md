# Immich

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A photo and video library with phone backup, albums, sharing, a map and a timeline, with its database and job queue alongside it.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/immich)
- Verified: no
- Version: 3.4.2
- Licence: AGPL-3.0-only
- Category: Photos

## What you get

- **Immich**: The app itself, in its own space in your workspace.
- **PostgreSQL for Immich**: The PostgreSQL database Immich publishes for itself, with the VectorChord and pgvecto.rs vector search extensions.
- **Valkey**: An in-memory key-value store and job queue, for apps that require one.

## Setup

Automatic: Hatchyard does the first-run setup.

- **Immich**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.
- **PostgreSQL for Immich**: No first-run setup: it is ready when it starts.
- **Valkey**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (1 CPU, 2 GB memory, 20 GB disk); medium (2 CPU, 4 GB memory, 50 GB disk); large (4 CPU, 8 GB memory, 100 GB disk). Hard limits: it cannot use more than the size you pick.
- **Timezone**: The time zone for photos whose own data has none, and for scheduled jobs, such as Europe/Berlin. Default: `Etc/UTC`.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Immich (app); PostgreSQL for Immich (database): Its own copy, not shared with other apps, removed with it; Valkey (database): Its own copy, not shared with other apps, removed with it.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: Immich: yes, over HTTPS at `photos.<your domain>`; PostgreSQL for Immich: no, only reachable inside the workspace; Valkey: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 1 CPU, 2 GB memory, 20 GB disk; medium: 2 CPU, 4 GB memory, 50 GB disk; large: 4 CPU, 8 GB memory, 100 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Immich: `/data`, 20 GB on small, 50 GB on medium, 100 GB on large; PostgreSQL for Immich: `/var/lib/postgresql/data`, 5 GB on small, 10 GB on medium, 30 GB on large (makes its own password, kept in the secret store); Valkey: `/data`, 1 GB on small, 2 GB on medium, 5 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Immich**: `ghcr.io/immich-app/immich-server:v3.4.2`, pinned by digest `sha256:fc880c1bf665b4aab1e74c15e56ab871225989cd546536e6b77e771869af06bd`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **PostgreSQL for Immich**: `ghcr.io/immich-app/postgres:14-vectorchord0.4.3-pgvectors0.2.0`, pinned by digest `sha256:bcf63357191b76a916ae5eb93464d65c07511da41e3bf7a8416db519b40b1c23`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; writable filesystem.
- **Valkey**: `docker.io/valkey/valkey:9.2.1`, pinned by digest `sha256:1b0f8bddc9e92cfb06880738844dcfab84133c7b6a4825f5379cfcd7b8d53c70`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/immich-app/immich](https://github.com/immich-app/immich)
- Upstream docs: [https://docs.immich.app](https://docs.immich.app)
- Website: [https://immich.app](https://immich.app)
