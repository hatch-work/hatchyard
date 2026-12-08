# Postiz

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A social media scheduler with a shared calendar, post previews, comments, team review and AI help to write posts, with its data in Postgres, its queue in Valkey and its scheduled jobs in Temporal.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/postiz)
- Verified: no
- Version: 2.26.2
- Licence: AGPL-3.0-only
- Category: Web app

## What you get

- **Postiz**: The app itself, in its own space in your workspace.
- **PostgreSQL**: The PostgreSQL database, for apps that require one.
- **Valkey**: An in-memory key-value store and job queue, for apps that require one.
- **Temporal**: A workflow engine that runs scheduled and long-running jobs reliably, for apps that require one, with its data in its own PostgreSQL.

## Setup

Automatic: Hatchyard does the first-run setup.

- **Postiz**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.
- **PostgreSQL**: No first-run setup: it is ready when it starts.
- **Valkey**: No first-run setup: it is ready when it starts.
- **Temporal**: No first-run setup: it is ready when it starts.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (1 CPU, 2560 MB memory, 5 GB disk); medium (2 CPU, 4 GB memory, 20 GB disk); large (4 CPU, 8 GB memory, 50 GB disk). Hard limits: it cannot use more than the size you pick.
- **Keep signup closed**: Keep sign-up closed after the first account. Turn it off only while a teammate makes their account, since anyone who can open the app can then sign up. Default: `true`.
- **OpenAI API key** (`openai.api_key`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.
- **X app keys** (`social.x`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.
- **LinkedIn app keys** (`social.linkedin`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.
- **Facebook app keys** (`social.facebook`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.
- **Instagram app keys** (`social.instagram`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.
- **Threads app keys** (`social.threads`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.
- **YouTube app keys** (`social.youtube`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.
- **TikTok app keys** (`social.tiktok`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.
- **Pinterest app keys** (`social.pinterest`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.
- **Reddit app keys** (`social.reddit`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.
- **Mastodon app keys** (`social.mastodon`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Postiz (app); PostgreSQL (database): Its own copy, not shared with other apps, removed with it; Valkey (database): Its own copy, not shared with other apps, removed with it; Temporal (automation): Its own copy, not shared with other apps, removed with it.
- **Your credentials**: OpenAI API key `openai.api_key` (optional); X app keys `social.x` (optional); LinkedIn app keys `social.linkedin` (optional); Facebook app keys `social.facebook` (optional); Instagram app keys `social.instagram` (optional); Threads app keys `social.threads` (optional); YouTube app keys `social.youtube` (optional); TikTok app keys `social.tiktok` (optional); Pinterest app keys `social.pinterest` (optional); Reddit app keys `social.reddit` (optional); Mastodon app keys `social.mastodon` (optional). You pick which of your team's credentials at install; it goes into the secret store, never into settings.
- **Internet-facing**: Postiz: yes, over HTTPS at `social.<your domain>`; PostgreSQL: no, only reachable inside the workspace; Valkey: no, only reachable inside the workspace; Temporal: no, only reachable inside the workspace.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 1 CPU, 2560 MB memory, 5 GB disk; medium: 2 CPU, 4 GB memory, 20 GB disk; large: 4 CPU, 8 GB memory, 50 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Postiz: `/uploads`, 5 GB on small, 20 GB on medium, 50 GB on large; `/www/.cache`, 1 GB (makes its own jwt secret, kept in the secret store); PostgreSQL: `/var/lib/postgresql/data`, 2 GB on small, 10 GB on medium, 50 GB on large (makes its own password, kept in the secret store); Valkey: `/data`, 1 GB on small, 2 GB on medium, 5 GB on large (makes its own password, kept in the secret store); Temporal: nothing between restarts.
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Postiz**: `ghcr.io/gitroomhq/postiz-app:v2.26.2`, pinned by digest `sha256:0f9082b0f6f2d64baa779b625b844b35a3a7bd31b3453f1a30db41284f091087`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 100; writable filesystem.
- **PostgreSQL**: `docker.io/library/postgres:17.12`, pinned by digest `sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Valkey**: `docker.io/valkey/valkey:9.2.1`, pinned by digest `sha256:1b0f8bddc9e92cfb06880738844dcfab84133c7b6a4825f5379cfcd7b8d53c70`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 999; read-only filesystem.
- **Temporal**: `docker.io/temporalio/auto-setup:1.29.7`, pinned by digest `sha256:f14912b699cf73015ad5c4fc18d522d4b014db90e794039214dfb7c022c2644f`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/gitroomhq/postiz-app](https://github.com/gitroomhq/postiz-app)
- Upstream docs: [https://docs.postiz.com](https://docs.postiz.com)
- Website: [https://postiz.com](https://postiz.com)
