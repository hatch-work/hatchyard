# Connect your AI to Hatchyard

Hatchyard gives your AI one address and one key. Behind them sit every tool you
installed: Gitea, Jenkins, ArgoCD and the rest. The AI sees only the tools its
key allows, and every call it makes is written to the log.

## 1. Make a key for the AI

On the machine that runs Hatchyard:

```sh
hatchyard keys create --name claude --grant gitea:read,write --grant argocd:deploy
```

The key is printed once. Copy it somewhere safe; Hatchyard keeps only a hash of it.

Grants are `bundle:scope`. Each bundle's page lists its scopes; most bundles
define `read` and `write`. A key with no grant for a tool cannot see that
tool, let alone call it.

To give it Gitea only:

```sh
hatchyard keys create --name claude --grant gitea:read,write
```

For Gitea, the scopes mean:

| Scope | What it lets an AI do |
|---|---|
| read | find and read repositories, branches, files, pull requests and issues |
| write | create repositories, files and branches, open and merge pull requests, open and comment on issues |
| admin | create organisations and users, and delete repositories |

Give `admin` only to a key you trust to delete repositories.

If Claude Code runs on the same machine, add `--claude-code` to the command.
Hatchyard hands the key straight to Claude Code, and the key is never shown.
In that case you can skip step 2 for Claude Code.

## 2. Add the gateway to your AI

Your gateway's address is `https://yard.<your domain>/mcp` (the installer prints it).

**Claude Code**

```sh
claude mcp add --transport http hatchyard https://yard.example.com/mcp --header "Authorization: Bearer hy_..."
```

**Claude (claude.ai, Desktop, Mobile)**: Settings, Connectors, Add custom connector.
Name it Hatchyard, paste the address, and under advanced settings put the key
in an `Authorization` header as `Bearer hy_...`.

**Any other MCP client**: it is a Streamable HTTP MCP server. Address as above,
bearer token in the `Authorization` header.

## 3. Try it

Ask your AI to list its Hatchyard tools, then to do something small: "Create a
repository called hello in Gitea." Then look at the log on the box:

```sh
hatchyard logs --client claude --since 1h
```

Every call is there: when, which tool, whether it was allowed, how long it took.

## What your AI can do

What it can use depends on the key's grants. Ask it to call `hatchyard.installed`
to see the bundles on this gateway and the tools its own key can call.

- **Gitea, read:** find repositories and branches; list a repository's root, read a
  file as raw text, or walk the whole tree; read commits and a branch's head
  commit; see forks; read pull requests, their changed files and reviews; read
  issues; read the combined CI status of a commit.
- **Gitea, write:** create repositories, files and branches; commit many files in
  one commit, including deletions; delete a file; fork a repository; open, edit
  and merge pull requests; comment on or request changes in a pull request (an AI
  cannot approve one; a person does that); create issues and comments.
- **Builds (Jenkins):** list jobs and runs, read a run and its console log,
  start a build for a commit (it returns a `queue_id`), and wait for that build
  with `build_wait`, which returns the result, the build number and the last 50
  log lines. It waits 50 seconds by default (at most 300); if it says the state is
  `running`, the AI calls it again with the same id.
- **Deploys (ArgoCD):** list and read applications, create them (in a project that allows their namespace) and sync them, and
  `deploy_and_wait`, which syncs an application that exists and waits (50 seconds by default, at most 600; call it
  again if it says `in progress`) until the app is healthy and returns its
  public URLs. Deploys are blue/green: the new version starts beside the old
  one and takes traffic only once it is ready, and the old one stays 10 minutes.
  `app_promote` switches now, `app_abort` stops a rollout in progress.
  `app_history` lists past deployments; `app_rollback` redeploys one and
  turns auto-sync off, because ArgoCD refuses a rollback while it is on;
  `app_autosync` turns it back on.
- **Cluster:** list namespaces and workloads, read a pod's log, restart a
  deployment, and `kube.ingress_hosts` for the public URLs in a namespace.
- **Scans:** read the newest scan of a repository and its findings.
- **Gateway:** `hatchyard.installed` lists the installed bundles and your tools.
- **Templates, read** (`templates:read`): `templates.find` helps the AI pick a stack
  template: describe the project ("plain portfolio site") and it returns the
  templates that fit, best first, with when to use each and which of their
  platform tools are installed. It never installs anything.

After `hatchyard upgrade` of a bundle, its new tools appear without a new key.
The cluster tools for URLs need the gateway's cluster role to be re-applied (run
`hatchyard up` again) so it may read Ingresses.

## If the AI should lose access

```sh
hatchyard keys revoke claude
```

The next call with that key is refused. Make a new key when you want it back.

## What the AI never gets

The tool passwords and tokens stay inside the gateway. The AI holds a Hatchyard
key, not a Gitea token, so revoking the key cuts every tool at once and nothing
needs rotating in Gitea, Jenkins or ArgoCD.
