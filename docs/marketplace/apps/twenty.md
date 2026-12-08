# Twenty

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A customer relationship manager for contacts, companies and deals, with custom fields, views, tasks, notes and workflows, with its data in Postgres and its job queue in Valkey.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/twenty)
- Verified: no
- Version: 2.67.0
- Licence: AGPL-3.0 (some features are paid, under a commercial licence)
- Category: Project-management

## What you get

- **Twenty**: The app itself, in its own space in your workspace.
- **PostgreSQL**: The PostgreSQL database, for apps that require one.
- **Valkey**: An in-memory key-value store and job queue, for apps that require one.

## Setup

Automatic: Hatchyard does the first-run setup.

- **Twenty**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.
- **PostgreSQL**: No first-run setup: it is ready when it starts.
- **Valkey**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (1 CPU, 2 GB memory, 5 GB disk); medium (2 CPU, 4 GB memory, 20 GB disk); large (4 CPU, 8 GB memory, 50 GB disk). Hard limits: it cannot use more than the size you pick.
- **Email driver**: smtp sends email (invites, password resets) through the outgoing mail credential you bind; logger only writes them to the log. Default: `logger`.
- **Outgoing mail (SMTP)** (`smtp`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Twenty (app); PostgreSQL (database): Its own copy, not shared with other apps, removed with it; Valkey (database): Its own copy, not shared with other apps, removed with it.
- **Your credentials**: Outgoing mail (SMTP) `smtp` (optional). You pick which of your team's credentials at install; it goes into the secret store, never into settings.
- **Internet-facing**: Twenty: yes, over HTTPS at `crm.<your domain>`; PostgreSQL: no, only reachable inside the workspace; Valkey: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 1 CPU, 2 GB memory, 5 GB disk; medium: 2 CPU, 4 GB memory, 20 GB disk; large: 4 CPU, 8 GB memory, 50 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Twenty: `/app/packages/twenty-server/.local-storage`, 5 GB on small, 20 GB on medium, 50 GB on large (makes its own encryption key, app secret, kept in the secret store); PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store); Valkey: `/data`, 1 GB on small, 2 GB on medium, 5 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Twenty**: `docker.io/twentycrm/twenty:v2.67.0`, pinned by digest `sha256:7e65ad8af74b3ede622595d68c180519ad3152054854a47bcefd2bfb7ce0fb29`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Valkey**: `docker.io/valkey/valkey:9.2.1`, pinned by digest `sha256:1b0f8bddc9e92cfb06880738844dcfab84133c7b6a4825f5379cfcd7b8d53c70`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/twentyhq/twenty](https://github.com/twentyhq/twenty)
- Upstream docs: [https://docs.twenty.com](https://docs.twenty.com)
- Website: [https://twenty.com](https://twenty.com)
