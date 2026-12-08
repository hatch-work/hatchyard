# Argo Rollouts

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

Blue/green releases for your applications: Argo Rollouts starts the new version beside the old one, waits until it is ready, then switches traffic and keeps the old version ready for a quick switch back.

- Kind: Platform tool
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/bundles/rollouts)
- Verified: no
- Version: 1.10.2
- Licence: Apache-2.0
- Category: Platform

## What you get

- **Argo Rollouts**: Installed once per workspace and shared by every app.

## Setup

Nothing to set up by hand.

- **First run**: Nothing to set up: it is ready when its pods are.

## What it can access

Worked out from the manifest, not taken from the publisher's word.

- **Network**: no public address: only reachable inside the workspace.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Secrets it makes**: none.
- **Outside its space**: nothing.
- **Backups**: it keeps nothing that needs a backup.
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified yet. It ships inside this Hatchyard release and passed the catalog's checks: a pinned chart, declared hosts, and tools that only reach their own secrets.

- **Installs**: the `argo-rollouts` Helm chart, version `2.43.12`, pinned, from `https://argoproj.github.io/argo-helm`.
- **Its own space**: kept apart from your other apps, and removed with it.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/argoproj/argo-rollouts](https://github.com/argoproj/argo-rollouts)
- Upstream docs: [https://argo-rollouts.readthedocs.io](https://argo-rollouts.readthedocs.io)
