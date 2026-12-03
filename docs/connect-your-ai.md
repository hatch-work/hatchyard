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

For a key that can use Gitea, read and write, run:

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

## If the AI should lose access

```sh
hatchyard keys revoke claude
```

The next call with that key is refused. Make a new key when you want it back.

## What the AI never gets

The tool passwords and tokens stay inside the gateway. The AI holds a Hatchyard
key, not a Gitea token, so revoking the key cuts every tool at once and nothing
needs rotating in Gitea, Jenkins or ArgoCD.
