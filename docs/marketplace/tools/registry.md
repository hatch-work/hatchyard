# Registry

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A private container registry inside the cluster, for the images Hatchyard builds from source. It has no public address.

- Kind: Platform tool
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/bundles/registry)
- Verified: no
- Version: 3.1.3
- Licence: Apache-2.0
- Category: Platform

## What you get

- **Registry**: Installed once per workspace and shared by every app.

## Setup

Automatic: Hatchyard does the first-run setup.

- **First run**: Once its pods are ready, a setup job makes the limited accounts and keys the gateway uses (). They stay in the gateway's secret store; your AI never sees them.

## What it can access

Worked out from the manifest, not taken from the publisher's word.

- **Network**: no public address: only reachable inside the workspace.
- **Your credentials**: none. It asks for no keys or passwords of yours.
- **Secrets it makes**: `pull-password`. Kept in the gateway's secret store, never shown to your AI.
- **Shares**: `pull-password`, with the platform tools that need it. Each belongs to its own limited account.
- **Outside its space**: nothing.
- **Extra rights**: `push`: a key may be given this right without any tool; the gateway checks it itself.
- **Backups**: its data is in the workspace's encrypted backups.
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified yet. It ships inside this Hatchyard release and passed the catalog's checks: a pinned chart, declared hosts, and tools that only reach their own secrets.

- **Its own space**: kept apart from your other apps, and removed with it.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/distribution/distribution](https://github.com/distribution/distribution)
- Upstream docs: [https://distribution.github.io/distribution/](https://distribution.github.io/distribution/)
