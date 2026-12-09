# Ghost

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A publishing platform for a blog or newsletter, with members, email newsletters and paid subscriptions, and its data in MySQL.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/ghost)
- Verified: no
- Version: 6.81.2
- Licence: MIT
- Category: CMS

## What you get

- **Ghost**: The app itself, in its own space in your workspace.
- **MySQL**: The MySQL database, long-term support line, for apps that require one.

## Setup

Automatic: Hatchyard does the first-run setup.

- **Ghost**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.
- **MySQL**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.5 CPU, 1 GB memory, 2 GB disk); medium (1 CPU, 2 GB memory, 10 GB disk); large (2 CPU, 4 GB memory, 30 GB disk). Hard limits: it cannot use more than the size you pick.
- **Device verification**: Email staff a code when they sign in from a new device. Turn it on only once mail works, or staff cannot sign in. Default: `false`.
- **Smtp tls**: Connect to your mail provider over TLS from the start (usually port 465). Off uses STARTTLS (usually port 587). Default: `false`.
- **Outgoing mail (SMTP)** (`smtp`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Ghost (app); MySQL (database): Your app's database, included in your workspace's backups.
- **Your credentials**: Outgoing mail (SMTP) `smtp` (optional). You pick which of your team's credentials at install; it goes into the secret store, never into settings.
- **Internet-facing**: Ghost: yes, over HTTPS at `blog.<your domain>`; MySQL: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.5 CPU, 1 GB memory, 2 GB disk; medium: 1 CPU, 2 GB memory, 10 GB disk; large: 2 CPU, 4 GB memory, 30 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Ghost: `/var/lib/ghost/content`, 2 GB on small, 10 GB on medium, 30 GB on large; MySQL: `/var/lib/mysql`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Ghost**: `docker.io/library/ghost:6.81.2`, pinned by digest `sha256:887997f410d2faed15c941ce4d6bea3c44567aedd705b3b71bd8d39f9070c4ae`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **MySQL**: `docker.io/library/mysql:8.4.13`, pinned by digest `sha256:32e5836cf9530d670b55a27114f647c7d6bca27efacb87b47f83b41e7362c378`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/TryGhost/Ghost](https://github.com/TryGhost/Ghost)
- Upstream docs: [https://docs.ghost.org](https://docs.ghost.org)
- Website: [https://ghost.org](https://ghost.org)
