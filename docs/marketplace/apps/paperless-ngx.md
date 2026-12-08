# Paperless-ngx

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A document archive that reads your scans and PDFs, makes their text searchable, and files them by tags, correspondents and types.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/paperless-ngx)
- Verified: no
- Version: 3.5.1
- Licence: GPL-3.0-only
- Category: Documents

## What you get

- **Paperless-ngx**: The app itself, in its own space in your workspace.
- **PostgreSQL**: The PostgreSQL database, for apps that require one.
- **Valkey**: An in-memory key-value store and job queue, for apps that require one.

## Setup

Automatic: Hatchyard does the first-run setup.

- **Paperless-ngx**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.
- **PostgreSQL**: No first-run setup: it is ready when it starts.
- **Valkey**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (1 CPU, 2 GB memory, 10 GB disk); medium (2 CPU, 4 GB memory, 30 GB disk); large (4 CPU, 8 GB memory, 100 GB disk). Hard limits: it cannot use more than the size you pick.
- **Timezone**: Your time zone, such as Europe/Berlin. Default: `UTC`.
- **Ocr language**: The language most of your documents are in. The image carries these five; others need root at start, which this recipe does not allow. Default: `eng`.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Paperless-ngx (app); PostgreSQL (database): Its own copy, not shared with other apps, removed with it; Valkey (database): Its own copy, not shared with other apps, removed with it.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: Paperless-ngx: yes, over HTTPS at `docs.<your domain>`; PostgreSQL: no, only reachable inside the workspace; Valkey: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 1 CPU, 2 GB memory, 10 GB disk; medium: 2 CPU, 4 GB memory, 30 GB disk; large: 4 CPU, 8 GB memory, 100 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Paperless-ngx: `/usr/src/paperless/media`, 10 GB on small, 30 GB on medium, 100 GB on large; `/usr/src/paperless/data`, 2 GB; `/usr/src/paperless/consume`, 2 GB (makes its own secret key, first password, kept in the secret store); PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store); Valkey: `/data`, 1 GB on small, 2 GB on medium, 5 GB on large (makes its own password, kept in the secret store).
- **AI tools**: Paperless-ngx offers its API (/api/schema/?format=json) to your AI as tools through the gateway.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Paperless-ngx**: `ghcr.io/paperless-ngx/paperless-ngx:3.5.1`, pinned by digest `sha256:8508853b8a0f8394074260957d0be186c8c64f346973b24a7583de4580f306b9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Valkey**: `docker.io/valkey/valkey:9.2.1`, pinned by digest `sha256:1b0f8bddc9e92cfb06880738844dcfab84133c7b6a4825f5379cfcd7b8d53c70`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

Paperless-ngx offers its own API (/api/schema/?format=json) as tools. They are read from the running app when it is installed, so they are listed in the workspace, not here.

## Links

- Source code: [https://github.com/paperless-ngx/paperless-ngx](https://github.com/paperless-ngx/paperless-ngx)
- Upstream docs: [https://docs.paperless-ngx.com](https://docs.paperless-ngx.com)
- Website: [https://docs.paperless-ngx.com](https://docs.paperless-ngx.com)
