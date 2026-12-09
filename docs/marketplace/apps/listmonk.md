# listmonk

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A newsletter and mailing list manager for large lists, with sign-up forms, templates, campaigns and open and click counts, with its data in Postgres.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/listmonk)
- Verified: no
- Version: 6.2.0
- Licence: AGPL-3.0-only
- Category: Email

## What you get

- **listmonk**: The app itself, in its own space in your workspace.
- **PostgreSQL**: The PostgreSQL database, for apps that require one.

## Setup

Nothing to set up by hand.

- **listmonk**: No first-run setup: it is ready when it starts.
- **PostgreSQL**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.25 CPU, 256 MB memory, 2 GB disk); medium (0.5 CPU, 512 MB memory, 10 GB disk); large (1 CPU, 1 GB memory, 30 GB disk). Hard limits: it cannot use more than the size you pick.
- **Timezone**: Your time zone, such as Europe/Berlin. Default: `Etc/UTC`.
- **Admin user**: The admin's user name, made at the first start. Default: `admin`.
- **Admin password**: The admin's password, at least 12 characters. Used only at the first start; change it later in listmonk. Secret, sent write-only and never shown again.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: listmonk (app); PostgreSQL (database): Your app's database, included in your workspace's backups.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Secrets you choose**: `admin_password`, sent write-only and never shown again.
- **Internet-facing**: listmonk: yes, over HTTPS at `lists.<your domain>`; PostgreSQL: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.25 CPU, 256 MB memory, 2 GB disk; medium: 0.5 CPU, 512 MB memory, 10 GB disk; large: 1 CPU, 1 GB memory, 30 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: listmonk: `/listmonk/uploads`, 2 GB on small, 10 GB on medium, 30 GB on large; PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **listmonk**: `docker.io/listmonk/listmonk:v6.2.0`, pinned by digest `sha256:f535d59e14991337a9f2d570273685378ae86b0d7698c3e00da444e3bc205286`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; read-only filesystem.
- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/knadh/listmonk](https://github.com/knadh/listmonk)
- Upstream docs: [https://listmonk.app/docs/](https://listmonk.app/docs/)
- Website: [https://listmonk.app](https://listmonk.app)
