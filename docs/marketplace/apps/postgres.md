# PostgreSQL

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

The PostgreSQL database, for apps that require one. Not reachable from the internet.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/postgres)
- Verified: yes
- Version: 17.12
- Licence: PostgreSQL
- Category: Database

## What you get

- **PostgreSQL**: The app itself, in its own space in your workspace.

## Setup

Nothing to set up by hand.

- **PostgreSQL**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.25 CPU, 256 MB memory, 2 GB disk); medium (1 CPU, 1 GB memory, 10 GB disk); large (2 CPU, 4 GB memory, 50 GB disk). Hard limits: it cannot use more than the size you pick.
- **User**: The database user apps connect as. Default: `app`.
- **Database**: The database created on first start. Default: `app`.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: PostgreSQL (app).
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: PostgreSQL: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.25 CPU, 256 MB memory, 2 GB disk; medium: 1 CPU, 1 GB memory, 10 GB disk; large: 2 CPU, 4 GB memory, 50 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Verified: reviewed by Hatch Work and shipped inside this Hatchyard release. It runs the project's own image, pinned by digest, as its own non-root user.

- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/postgres/postgres](https://github.com/postgres/postgres)
- Upstream docs: [https://www.postgresql.org/docs/17/](https://www.postgresql.org/docs/17/)
- Website: [https://www.postgresql.org](https://www.postgresql.org)
