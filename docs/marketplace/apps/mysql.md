# MySQL

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

The MySQL database, long-term support line, for apps that require one. Not reachable from the internet.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/mysql)
- Verified: no
- Version: 8.4.13
- Licence: GPL-2.0-only
- Category: Database

## What you get

- **MySQL**: The app itself, in its own space in your workspace.

## Setup

Nothing to set up by hand.

- **MySQL**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.25 CPU, 512 MB memory, 2 GB disk); medium (1 CPU, 1 GB memory, 10 GB disk); large (2 CPU, 4 GB memory, 50 GB disk). Hard limits: it cannot use more than the size you pick.
- **User**: The database user apps connect as. Default: `app`.
- **Database**: The database created on first start. Default: `app`.
- **Buffer pool**: Memory, in MiB, MySQL keeps table data and indexes in. Keep it well under the size's memory. Default: `128`.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: MySQL (app).
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: MySQL: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.25 CPU, 512 MB memory, 2 GB disk; medium: 1 CPU, 1 GB memory, 10 GB disk; large: 2 CPU, 4 GB memory, 50 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: MySQL: `/var/lib/mysql`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **MySQL**: `docker.io/library/mysql:8.4.13`, pinned by digest `sha256:32e5836cf9530d670b55a27114f647c7d6bca27efacb87b47f83b41e7362c378`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/mysql/mysql-server](https://github.com/mysql/mysql-server)
- Upstream docs: [https://dev.mysql.com/doc/refman/8.4/en/](https://dev.mysql.com/doc/refman/8.4/en/)
- Website: [https://dev.mysql.com/downloads/mysql/](https://dev.mysql.com/downloads/mysql/)
