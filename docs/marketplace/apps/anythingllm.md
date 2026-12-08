# AnythingLLM

<!-- Made from the shipped manifests by TestMarketplaceDocsUpToDate. Do not edit by hand:
     HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate -->

A private AI workspace that answers questions from your own documents and websites, with chat, agents and per-workspace document sets, using the AI model you choose.

- Kind: App
- Publisher: [Hatch Work](https://github.com/hatch-work/hatchyard/tree/main/recipes/anythingllm)
- Verified: no
- Version: 1.20.0
- Licence: MIT
- Category: AI

## What you get

- **AnythingLLM**: The app itself, in its own space in your workspace.

## Setup

Automatic: Hatchyard does the first-run setup.

- **AnythingLLM**: Automatic first-run setup: Hatchyard runs it inside the workspace before the app gets a public address. It makes the admin login, which the console shows you once.

Asked at install:

- **Name**: lower-case letters, digits and dashes, starting with a letter. It becomes part of the app's address.
- **Size**: small (1 CPU, 2 GB memory, 10 GB disk); medium (2 CPU, 4 GB memory, 30 GB disk); large (4 CPU, 8 GB memory, 100 GB disk). Hard limits: it cannot use more than the size you pick.
- **OpenAI API key** (`openai.api_key`), optional: you pick which of your team's credentials it uses. It goes into the secret store, never into settings.

## What it can access

Worked out from the recipe, not taken from the publisher's word.

- **Installs**: AnythingLLM (app).
- **Your credentials**: OpenAI API key `openai.api_key` (optional). You pick which of your team's credentials at install; it goes into the secret store, never into settings.
- **Internet-facing**: AnythingLLM: yes, over HTTPS at `<app name>.<your domain>`.
- **Network**: can reach the internet. Cannot reach your other apps, the workspace's own services, private networks or the cloud metadata address.
- **Resources**: small: 1 CPU, 2 GB memory, 10 GB disk; medium: 2 CPU, 4 GB memory, 30 GB disk; large: 4 CPU, 8 GB memory, 100 GB disk. Hard limits: it cannot use more than the size you pick.
- **Data it keeps**: AnythingLLM: `/app/server/storage`, 10 GB on small, 30 GB on medium, 100 GB on large (makes its own jwt secret, sig key, sig salt, kept in the secret store).
- **AI tools**: none. It offers your AI no tools.

## Security

Not verified. It has not been through the verified review yet. Hatchyard's validator still checked it, and it gets the same hardening as everything else in your workspace.

- **AnythingLLM**: `docker.io/mintplexlabs/anythingllm:1.20.0`, pinned by digest `sha256:3e2b7bc8eb0f73a130fc575f1372bd4e7189e399a63c037497fc183c141fc0ae`; not scanned yet: no scan of this digest is recorded; release CI will add a Trivy result; runs as uid 1000; writable filesystem.
- **Every app**: every Linux capability dropped, no privilege escalation, seccomp on, no Kubernetes token, CPU and memory limits, its own space.

## Tools your AI gets

None. It offers your AI no tools of its own; in a workspace, your AI can still see and manage it through the gateway's apps tools.

## Links

- Source code: [https://github.com/Mintplex-Labs/anything-llm](https://github.com/Mintplex-Labs/anything-llm)
- Upstream docs: [https://docs.anythingllm.com](https://docs.anythingllm.com)
- Website: [https://anythingllm.com](https://anythingllm.com)
