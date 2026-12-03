# Hatchyard

> **Status: the stack installs, but it has not yet been tested end to end on a real box.** Expect rough edges. The design is in [docs/specs/2026-12-02-hatchyard-design.md](docs/specs/2026-12-02-hatchyard-design.md).

Hatchyard installs a development stack on your own server and puts one gateway in front of it, so the AI you already use can operate it. You pick the tools from a marketplace of bundles: Git hosting, builds with security scans, deployments to Kubernetes. Your AI connects once, through MCP, and can create repositories, push code, run builds and deploy, with the permissions you grant and a log of every call.

## Get started

One Linux box, one line. **Not live yet.** For now, follow the [install guide](docs/install.md).

```sh
curl -fsSL https://hatchyard.dev/install.sh | sh
```

The installer puts Kubernetes (k3s) on the box, unless you point it at a cluster you already have, then installs the gateway and the bundles you choose.

## The command

Everything is one binary, `hatchyard`:

| Command | What it does |
|---|---|
| `hatchyard up` | Install the stack on this machine. `--kubeconfig <path>` uses an existing cluster instead of installing k3s. |
| `hatchyard add <bundle>` | Install a bundle from the marketplace, for example `hatchyard add gitea`. |
| `hatchyard remove <bundle>` | Remove a bundle. Its data is kept unless you pass `--purge`. |
| `hatchyard keys create --name <client> --grant gitea:read,write` | Make a key for an AI client with the permissions listed. |
| `hatchyard status` | What is installed, what is healthy, and the last calls. |
| `hatchyard upgrade [bundle]` | Upgrade a bundle, or the gateway when no name is given. |
| `hatchyard connect <bundle>` | Connect a tool you already run, instead of installing one. |
| `hatchyard secrets` | Store or remove a bundle's token. |
| `hatchyard logs` | Show the audit log of every call. |
| `hatchyard serve` | Run the gateway. The installer runs this for you inside the cluster. |

Step by step: [Install Hatchyard](docs/install.md).

## Connecting your AI

The gateway is one HTTPS endpoint, `/mcp`, with a bearer key per client. In Claude, Claude Code or any MCP client, add the gateway as an MCP server: the URL and the key. Your AI then sees the tools your key is allowed to use, nothing else. Every call is logged. See [Connect your AI](docs/connect-your-ai.md). The tool tokens (the Gitea admin token, the Jenkins token, the cluster credentials) stay inside the gateway, encrypted, and are never handed to the client.

## Bundles in the first version

| Bundle | What you get |
|---|---|
| `gitea` | Git hosting with pull requests, issues and a package registry. |
| `jenkins` | Builds, with the scan pipeline built in: secrets in the repository (gitleaks), code findings (semgrep), vulnerable packages in the image (Trivy). A policy file per install says whether findings block or warn. |
| `argocd` | Deployments to the cluster from Git. |

More bundles follow. A bundle is a folder under [bundles/](bundles/) with a manifest; see that folder's README.

## Hatchyard and Hatch

[Hatch](https://hatchwork.dev) is an app that runs on Hatchyard: its assistant builds and deploys through the same gateway any other client uses. Hatchyard works without Hatch, for anyone who already has an AI and wants infrastructure it can operate.

## Licence

AGPL-3.0. See [LICENSE](LICENSE). You may run it yourself for any purpose; if you offer it to others as a hosted service, you share your changes.
