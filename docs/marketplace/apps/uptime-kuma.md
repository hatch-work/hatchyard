# Uptime Kuma

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

Self-hosted status pages and uptime checks.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/uptime-kuma)
- Verified: no
- Version: 2.5.13
- Licence: MIT
- Category: Monitoring

## What you get

- **Uptime Kuma**: The app itself, in its own space in your workspace.

## Setup

Manual: you finish the first-run setup yourself.

- **Uptime Kuma**: Manual first-run setup: it stays private, with no public address, until you finish its own setup page and publish it from the console.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (0.25 CPU, 256 MB memory, 1 GB disk); medium (0.5 CPU, 512 MB memory, 5 GB disk); large (1 CPU, 1 GB memory, 20 GB disk). Hard limits: it cannot use more than the size you pick.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: Uptime Kuma (app).
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Internet-facing**: Uptime Kuma: yes, over HTTPS at `status.<your domain>`.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 0.25 CPU, 256 MB memory, 1 GB disk; medium: 0.5 CPU, 512 MB memory, 5 GB disk; large: 1 CPU, 1 GB memory, 20 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: Uptime Kuma: `/app/data`, 1 GB on small, 5 GB on medium, 20 GB on large.
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **Uptime Kuma**: `docker.io/louislam/uptime-kuma:2.5.13-rootless`, pinned by digest `sha256:26b0f4875aba3fb320be37e797bf1f510c79354bf14e722d15146cb7fdf4de50`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/louislam/uptime-kuma](https://github.com/louislam/uptime-kuma)
- Upstream docs: [https://github.com/louislam/uptime-kuma/wiki](https://github.com/louislam/uptime-kuma/wiki)
