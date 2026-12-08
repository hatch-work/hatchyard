# Vaultwarden

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A light password manager that works with the common open-source password manager apps and browser extensions, with its data in Postgres.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/vaultwarden)
- Verified: no
- Version: 1.37.5
- Licence: AGPL-3.0-only
- Category: Security

## What you get

- **Vaultwarden**: The app itself, in its own space in your workspace.
- **PostgreSQL**: The PostgreSQL database, for apps that require one.

## Setup

Nothing to set up by hand.

- **Vaultwarden**: No first-run setup: it is ready when it starts.
- **PostgreSQL**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.25 CPU, 256 MB memory, 1 GB disk); medium (0.5 CPU, 512 MB memory, 5 GB disk); large (1 CPU, 1 GB memory, 20 GB disk). Hard limits: it cannot use more than the size you pick.
- **Enable signup**: Let anyone who reaches the page make an account. Leave it off and invite people from the admin page instead. Default: `false`.
- **Smtp security**: How it connects to your mail provider: starttls (usually port 587), force\_tls (usually port 465) or off. Default: `starttls`.
- **Admin token**: The password for the admin page at /admin, where you invite people. A long random phrase, or an Argon2 hash made with: vaultwarden hash. Secret, sent write-only and never shown again.
- **Outgoing mail (SMTP)** (`smtp`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Vaultwarden (app); PostgreSQL (database): Its own copy, not shared with other apps, removed with it.
- **Your credentials**: Outgoing mail (SMTP) `smtp` (optional). You pick which of your team's credentials at install; it goes into the secret store, never into settings.
- **Secrets you choose**: `admin_token`, sent write-only and never shown again.
- **Internet-facing**: Vaultwarden: yes, over HTTPS at `vault.<your domain>`; PostgreSQL: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.25 CPU, 256 MB memory, 1 GB disk; medium: 0.5 CPU, 512 MB memory, 5 GB disk; large: 1 CPU, 1 GB memory, 20 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Vaultwarden: `/data`, 1 GB on small, 5 GB on medium, 20 GB on large; PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Vaultwarden**: `docker.io/vaultwarden/server:1.37.5`, pinned by digest `sha256:4fe17f415f90087377d37c755e0ea3cf189dcc6794e49cdd2a9adbb4937d9e1f`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; read-only filesystem.
- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/dani-garcia/vaultwarden](https://github.com/dani-garcia/vaultwarden)
- Upstream docs: [https://github.com/dani-garcia/vaultwarden/wiki](https://github.com/dani-garcia/vaultwarden/wiki)
