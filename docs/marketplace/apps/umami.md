# Umami

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

Simple, privacy-friendly website analytics without cookies, with its data in Postgres.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/umami)
- Verified: no
- Version: 3.5.1
- Licence: MIT
- Category: Analytics

## What you get

- **Umami**: The app itself, in its own space in your workspace.
- **PostgreSQL**: The PostgreSQL database, for apps that require one.

## Setup

Automatic: Hatchyard does the first-run setup.

- **Umami**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.
- **PostgreSQL**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.25 CPU, 512 MB memory); medium (0.5 CPU, 1 GB memory); large (1 CPU, 2 GB memory). Hard limits: it cannot use more than the size you pick.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Umami (app); PostgreSQL (database): Its own copy, not shared with other apps, removed with it.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: Umami: yes, over HTTPS at `stats.<your domain>`; PostgreSQL: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.25 CPU, 512 MB memory; medium: 0.5 CPU, 1 GB memory; large: 1 CPU, 2 GB memory. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Umami: nothing between restarts (makes its own app secret, kept in the secret store); PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Umami**: `ghcr.io/umami-software/umami:3.5.1`, pinned by digest `sha256:3a7d6bc4a873db874c0674fd38cddb2507d416dc7beccacd19e2d196d02222a0`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1001; writable filesystem.
- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/umami-software/umami](https://github.com/umami-software/umami)
- Upstream docs: [https://umami.is/docs](https://umami.is/docs)
- Website: [https://umami.is](https://umami.is)
