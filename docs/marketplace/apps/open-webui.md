# Open WebUI

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A chat interface for OpenAI-compatible models, with history kept in Postgres.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/open-webui)
- Verified: no
- Version: 0.13.5
- Licence: Open WebUI License (BSD-3-Clause with a branding clause)
- Category: AI

## What you get

- **Open WebUI**: The app itself, in its own space in your workspace.
- **PostgreSQL**: The PostgreSQL database, for apps that require one.

## Setup

Automatic: Hatchyard does the first-run setup.

- **Open WebUI**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.
- **PostgreSQL**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.5 CPU, 1 GB memory, 2 GB disk); medium (1 CPU, 2 GB memory, 10 GB disk); large (2 CPU, 4 GB memory, 30 GB disk). Hard limits: it cannot use more than the size you pick.
- **Openai base url**: An OpenAI-compatible API. Default: `https://api.openai.com/v1`.
- **Enable signup**: Let people create their own accounts. The first account is the admin. Default: `false`.
- **Default models**: The model new chats start with. Default: `gpt-4.1-mini`.
- **OpenAI API key** (`openai.api_key`): you pick which of your team's credentials it uses. It goes into the secret store, never into settings.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Open WebUI (app); PostgreSQL (database): Its own copy, not shared with other apps, removed with it.
- **Your credentials**: OpenAI API key `openai.api_key`. You pick which of your team's credentials at install; it goes into the secret store, never into settings.
- **Internet-facing**: Open WebUI: yes, over HTTPS at `<app name>.<your domain>`; PostgreSQL: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.5 CPU, 1 GB memory, 2 GB disk; medium: 1 CPU, 2 GB memory, 10 GB disk; large: 2 CPU, 4 GB memory, 30 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Open WebUI: `/app/backend/data`, 2 GB on small, 10 GB on medium, 30 GB on large (makes its own session key, kept in the secret store); PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. Part of it runs as root, and only listings whose every part runs as its own user can be verified. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Open WebUI**: `ghcr.io/open-webui/open-webui:v0.13.5`, pinned by digest `sha256:e0dc5a8bf5c71cadf339d1e7b9408b357da75fb2854f82cad57a1609fadf2a22`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as root; writable filesystem.
- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

Part of this runs as root inside its container because the upstream image needs it. Hatchyard still applies everything above, but a flaw there is more serious than in an app that runs as its own user.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/open-webui/open-webui](https://github.com/open-webui/open-webui)
- Upstream docs: [https://docs.openwebui.com](https://docs.openwebui.com)
