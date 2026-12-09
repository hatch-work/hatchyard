# Hatchyard

> **Status: early, and in use.** [v0.1.0](https://github.com/hatch-work/hatchyard/releases/tag/v0.1.0) is out. The whole stack runs end to end on a real server, and the hosted console is live at [hatchyard.dev](https://hatchyard.dev). Expect rough edges. The design is in [docs/specs](docs/specs/).

Hatchyard puts a complete development stack on a server you own and gives your AI one door into it. Pick a template and you get a working project: its own Git repository, scanned builds, blue/green deploys and your domain with HTTPS. The AI you already use connects once, through MCP, and can change code, build and deploy, with only the permissions you grant and a log of every call.

It is free to self-host. You can also order a ready server from the hosted console.

## Get started

On a fresh Ubuntu 22.04 or 24.04 server with ports 80 and 443 open: 2 CPUs and 4 GB of memory at least for the gateway and apps, and 4 CPUs and 8 GB to run every building block with builds. Leave 10 GB of disk free, or 25 GB with builds. `up` checks all of this before it installs anything. It installs no building blocks: each is installed when a setup that needs it is deployed from the console, or when you run `hatchyard add`, so a server that runs only ready-made apps never has any.

```sh
curl -fsSL https://github.com/hatch-work/hatchyard/releases/latest/download/install.sh | sh -s -- --domain example.com --email you@example.com
```

That downloads the latest release, checks it, and runs `hatchyard up`. `up` installs Kubernetes (k3s) on the box, or uses your cluster if you pass `--kubeconfig`, then puts in the gateway and the tools you choose. No domain? Pass the server's IP address, `--ip 203.0.113.10`: Hatchyard then answers on ports of the server (127.0.0.1 by default), and the reverse proxy and TLS in front are yours to set up; see [IP address only](docs/install.md#ip-address-only).

The full guide, including how to check a release's signature: [Install Hatchyard](docs/install.md). To see it all work, follow the [demo](docs/demo.md).

## What you get

- **Templates.** Start from a whole stack, not a blank server: **Website with a build** or **Web app with a database** today. Each one creates the repository, the build pipeline and the deploy, and asks only for what it needs.
- **Building blocks.** The tools (`gitea`, `jenkins`, `argocd`, `rollouts`, `registry`) and apps from recipes (`postgres`, `uptime-kuma`, `open-webui`). A recipe is one short YAML file; anyone can [write one](docs/writing-a-recipe.md).
- **Builds with scans.** Every push is built inside the cluster (kaniko, no Docker socket) and checked for leaked secrets (gitleaks), code findings (semgrep) and vulnerable packages (Trivy). A [policy file](docs/policy.md) says whether findings block or warn. See [Builds](docs/builds.md).
- **Blue/green deploys.** Argo CD and Argo Rollouts start the new version beside the old one and move traffic only when it is healthy.
- **One AI gateway.** One MCP address with a key per client. Your AI sees only the tools its key allows. Tool tokens stay inside the gateway, encrypted, and are never handed to the client. See [Connect your AI](docs/connect-your-ai.md).
- **Backups.** Encrypted on your server before they leave it, with restic, so you can restore with or without Hatchyard.
- **The console.** A web console for teams: workspaces shared by the team; Admin, Developer and Contributor roles; a credential vault; one overview across every workspace; and a public [marketplace](https://hatchyard.dev/marketplace) where every template, app and tool lists the AI tools it adds. Run your own with `hatchyard console`; see [The console](docs/console.md).

## The command

Everything is one binary, `hatchyard`:

| Command | What it does |
|---|---|
| `hatchyard up` | Install the stack on this machine. `--kubeconfig <path>` uses an existing cluster instead of installing k3s. |
| `hatchyard add <tool>` | Install a tool, for example `hatchyard add gitea`. |
| `hatchyard remove <tool>` | Uninstall a tool. Its data is kept unless you pass `--purge`. |
| `hatchyard app install <recipe> --name <name>` | Install an app from a recipe; `app` also lists, upgrades (`app upgrade <name>`, to the newer revision this Hatchyard carries, with a backup first) and removes them. |
| `hatchyard template plan <name>` | Show what a stack template will create. |
| `hatchyard connect <tool>` | Connect a tool you already run, or any tool with an OpenAPI description. |
| `hatchyard keys create --name <client> --grant gitea:read,write` | Make a key for an AI client with only the permissions listed. |
| `hatchyard status` | What is installed, what is healthy, and the last calls. |
| `hatchyard logs` | The audit log of every call. |
| `hatchyard upgrade [tool]` | Upgrade a tool (`--rotate` re-issues its tokens), or the gateway when no name is given. |
| `hatchyard backup` | Set up backups, back up now, list, restore. |
| `hatchyard policy apply` | Apply a changed scan policy. |
| `hatchyard secrets` | Store or remove a tool's token. |
| `hatchyard serve` | Run the gateway. The installer runs it for you inside the cluster. |
| `hatchyard agent` | Run the installs queued in the console on this server. |
| `hatchyard console` | Run the web console. |

`hatchyard <command> --help` explains each one.

## Hatchyard and Hatch

[Hatch](https://hatchwork.dev) is an app that runs on Hatchyard: its assistant builds and deploys through the same gateway any other client uses. Hatchyard works without Hatch, for anyone who already has an AI and wants infrastructure it can operate.

## Contributing and security

Issues and pull requests are welcome. Report a security problem privately through GitHub's **Report a vulnerability** button on the Security tab, not in a public issue. Maintainers: [Releasing](docs/releasing.md).

## Licence

AGPL-3.0. See [LICENSE](LICENSE). You may run it yourself for any purpose; if you offer it to others as a hosted service, you share your changes.
