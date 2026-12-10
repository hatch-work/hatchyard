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

Grants are `<building block>:<scope>`, such as `gitea:read`. Each building
block's page lists its scopes; most define `read` and `write`. A key with no grant for a tool cannot see that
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
to see the building blocks on this gateway and the tools its own key can call.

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
- **Apps** (`apps:read`, `apps:deploy`, `apps:admin`): `apps.list` and
  `apps.get` show the apps and their state. With `apps:deploy` the AI may also
  `apps.install` an app, and `apps.restart`, `apps.stop` and `apps.start` one by
  its name (`{"name": "crm"}`): a restart replaces its pods and it keeps running;
  a stopped app uses no CPU or memory and stays stopped until it is started; a
  stop is refused while other running apps use the app, and names them.
  `apps:admin` adds `apps.remove`. The AI never sees or sets a credential.
- **Scans:** read the newest scan of a repository and its findings.
- **Gateway:** `hatchyard.installed` lists the installed building blocks and your tools.
- **Templates, read** (`templates:read`): `templates.find` helps the AI pick a stack
  template: describe the project ("plain portfolio site") and it returns the
  templates that fit, best first, with when to use each and which of their
  platform tools are installed. It never installs anything.

After `hatchyard upgrade` of a building block, its new tools appear without a new key.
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

## Every call is recorded

The gateway writes one row for every call before it runs, and fills in the
outcome after: a call that cannot be recorded is not made. A row holds:

| Field | What it is |
|---|---|
| `at` | when the call started |
| `key_name` | the key that made it |
| `install_id` | the stack the gateway serves (one gateway, one stack) |
| `tool`, `bundle` | the tool, such as `gitea.repo_get`, and its building block; a request refused before it named a tool has its path here and no building block |
| `allowed` | false when the gateway refused the call itself: no grant, no such tool, a bad or revoked key, over the rate limit |
| `status`, `result` | the exact outcome (`ok`, `refused`, `upstream_error`, `upstream_timeout`, ...) and the same in four words: `ok`, `error`, `denied`, `running` |
| `upstream_status` | the HTTP status the tool's own API failed with, when it failed |
| `duration_ms` | how long the tool took |
| `args_summary` | the arguments, with anything that looks like a secret replaced by `[redacted]`, long text cut, at most 4 KiB |
| `error` | why it failed, with tokens removed, at most 500 characters |
| `trace_id` | matches the gateway's own log lines for the request |

`hatchyard logs` shows them. Rows are kept 90 days, then deleted (checked every
hour). Change that with `audit.retain_days` in `policy.yaml` or
`hatchyard serve --retain-days`. On a server installed with `hatchyard up`,
set it with `hatchyard up --retain-days 7` at install time, or later with
`hatchyard upgrade --retain-days 7`: that saves it in `policy.yaml` and
restarts the gateway, which then deletes the older rows. When the new number is
lower, upgrade says so: "Tool call records older than 7 days will be deleted."

A console changes it remotely with a policy request in the install queue
(operator key; the gateway client's `QueueRetainDays`, or `QueuePolicy` to
change the biggest app size in the same request):

```json
{ "kind": "policy", "action": "set", "set": { "retain_days": "7" }, "requested_by": "console:billing" }
```

`retain_days` is text holding a whole number from 1 to 3650. The only other
setting the request may hold is `max_size`, the biggest size an app may have
(see [App sizes](install.md#app-sizes)); nothing else may be in it. The installer agent does what
`hatchyard upgrade --retain-days` does, keeping the gateway's image: it saves
the number in `policy.yaml` and restarts the gateway. The request stays
`running` while the gateway restarts, and is `done` once it answers again,
with a message such as "Tool call records are now kept 7 days; records older
than 7 days will be deleted." When the number is already the one asked for,
nothing restarts and the message is "Already 7 days; nothing changed." The
activity API's `retain_days` shows the new number from then on.

### The activity API

For a dashboard, such as the console's. Both routes take an operator key or an
observer key (`--grant observer`, which reads and changes nothing), as
`GET /api/calls` does, and the same filter in the query string, all optional:

| Parameter | Meaning |
|---|---|
| `key` | one key's calls |
| `tool`, `bundle` | one tool, or one building block's tools |
| `result` | `ok`, `error`, `denied` or `running`, or one exact `status` |
| `since`, `until` | a time range, such as `2026-12-01T00:00:00Z`; `since` is included, `until` is not |
| `keys` | any of several keys, comma-separated, such as `claude,cursor` |
| `exclude=internal` | leave out the gateway's and console's own keys, so only members' calls count: operator and observer keys, the box's agent key, keys made for installed building blocks, the console's short-lived keys for setting up an app from a template, and requests refused before they had a key |

**`GET /api/calls/page`** lists the rows newest first, `limit` at a time (1 to
1000, default 100). To read on, send the answer's `next` back as `before` with
the same filter; the last page has no `next`.

```json
{ "install_id": "…", "next": "…",
  "calls": [ { "at": "…", "key_name": "claude", "tool": "gitea.repo_get", "bundle": "gitea", "result": "ok", "allowed": true, "status": "ok",
               "duration_ms": 41, "args_summary": "{\"owner\":\"yard\",\"repo\":\"site\"}", "trace_id": "…", "install_id": "…" } ] }
```

**`GET /api/calls/stats`** adds the rows up: for the whole range, for each tool,
and for each tool on each day (UTC). The range defaults to the last 7 days and
covers at most 366. Each set of numbers has `calls`, `ok`, `errors`, `denied`,
`running`, `error_rate` (errors over the calls that reached the tool) and
`p50_ms` and `p95_ms` (the median and 95th percentile duration of those calls).
`retain_days` says how far back rows go.

```json
{ "install_id": "…", "since": "…", "until": "…", "retain_days": 90,
  "totals": { "calls": 120, "ok": 110, "errors": 4, "denied": 6, "running": 0, "error_rate": 0.035, "p50_ms": 38, "p95_ms": 900 },
  "tools": [ { "tool": "gitea.repo_get", "bundle": "gitea", "calls": 40, "ok": 40, "errors": 0, "denied": 0, "running": 0, "error_rate": 0, "p50_ms": 30, "p95_ms": 80 } ],
  "days":  [ { "day": "2026-12-07", "tool": "gitea.repo_get", "bundle": "gitea", "calls": 12, "ok": 12, "errors": 0, "denied": 0, "running": 0, "error_rate": 0, "p50_ms": 29, "p95_ms": 75 } ] }
```

Two more parameters are for the numbers only:

- `group=key` adds `keys` (each key's numbers, with its `kind`: `member`,
  `operator`, `observer`, `agent`, `tool`, `setup`, or empty for no key) and
  `key_days` (each key's numbers on each day, all tools together).
- `days`, 1 to 30, reads the last that many UTC days, today included, from
  the gateway's daily counts instead of the rows, and answers `"daily": true`.
  Each hour the gateway counts every finished day (15 minutes after it ends)
  per key and tool, and keeps those counts 30 days, whatever `retain_days`
  is; the rows themselves are kept as long as before. The daily counts have
  no durations, so `p50_ms` and `p95_ms` are 0. `days` cannot be combined
  with `since`, `until` or `result`.

A bad parameter is answered 400 with the reason. In Go, the gateway client
(`internal/gateway/client`) has both, `CallPage` and `CallStats`, each taking a
`gateway.CallFilter`.
