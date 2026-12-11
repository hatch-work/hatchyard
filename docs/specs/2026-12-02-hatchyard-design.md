# Hatchyard: design

**Status:** design draft, 2026-12-02, written before the code.

## 1. What it is

Hatchyard is the infrastructure layer an AI operates. A person installs it on a Linux box they own, or we run it for them. It gives them:

- **A marketplace of bundles.** Each bundle installs one tool on Kubernetes and wires it in: Gitea for code, Jenkins for builds and scans, ArgoCD for deploys. More bundles later.
- **A gateway.** One MCP endpoint in front of every installed tool. Any MCP client (Claude, Claude Code, others) connects once and can create repositories, push code, run builds and deploy, with the permissions the operator granted and a log of every call.
- **An installer.** One command on a bare Linux box. It installs Kubernetes (k3s) unless pointed at a cluster that already exists, then the gateway, then the bundles the person picks.

Hatch (hatchwork.dev) is one client of Hatchyard. Today Hatch carries its own wiring to Gitea and Jenkins and its own scan scripts, and each hosting environment it runs in is different. Hatchyard takes that over: Hatch keeps being the app where people chat and approve, and talks to the gateway like any other client. Hatch does not change in this project; its migration is a later Hatch plan (section 11).

**Audience.** People who already have an AI and want a stack it can run: self-hosters, small teams, agencies. Hatch's customers are not Hatchyard's users; they never see it.

**Business.** Open source (AGPL-3.0) to self-host. Income from hosting it (same installer on our machines) and from the people who ask us to run it for them.

## 2. Decisions already made

| Decision | Choice | Why |
|---|---|---|
| Name | Hatchyard | Checked 2026-12-02: no software product or trademark hit, GitHub clean, hatchyard.dev unregistered at the time. Patchbay, Busbar and Switchyard were all taken by products in the same space. |
| Language | Go, one binary | Same as Hatch's backend, so the audit and deploy code moves over as is. Static binary for the installer and the gateway. Kubernetes tooling and the official MCP SDK are Go. |
| License | AGPL-3.0 | Same as Hatch. Anyone self-hosts; a company hosting it must share its changes. |
| Kubernetes | k3s installed by us, or an existing cluster via kubeconfig | Covers the one-box self-hoster and the team that already has a cluster. |
| v1 bundles | Gitea, Jenkins (with scans), ArgoCD | The three the marketplace starts with. Kubernetes is the substrate, not a bundle. |
| Scans | In the Jenkins bundle: gitleaks and semgrep on the repository, Trivy on the image | Every project ends as a repository and an image, whatever the language, so one pipeline covers all project types. Moved out of Hatch. |
| Scan policy | Per install, in `policy.yaml`: block on critical by default; the Hatch bundle sets warn-only | Hatch's rule is "nothing blocks, make the user aware". Hatchyard's own users get the safer default and can turn it down. |
| Hosting order | Self-host first, hosted later | Running other people's clusters brings abuse, billing and support. Hosting opens once bundles upgrade cleanly. |
| Hatch | Unchanged in this project | Hatchyard must be proven against a real app (Hatch) before strangers use it; that happens after v1. |

## 3. Pieces

```
   Claude / Claude Code / any MCP client          Hatch (later)
                 |                                     |
                 |  HTTPS, bearer client key           |
                 v                                     v
        +------------------------------------------------+
        |  hatchyard serve  (the gateway, in the cluster)|
        |   /mcp  auth -> permissions -> tool -> audit   |
        |   secret store   client keys   call log        |
        +------+-------------+---------------+-----------+
               |             |               |
           Gitea API     Jenkins API     ArgoCD API      (one adapter each, tokens held by the gateway)
               |             |               |
        +------------------------------------------------+
        |  Kubernetes (k3s or the customer's cluster)    |
        |  one namespace per bundle, Traefik + ACME TLS  |
        +------------------------------------------------+
               ^
               |  hatchyard up / add / remove / upgrade  (the CLI, on the box or the operator's machine)
```

### 3.1 The CLI (`cmd/hatchyard`)

One binary, several verbs. Plain words in every message; the person running it may not be an engineer.

| Command | What it does |
|---|---|
| `hatchyard up --domain yard.example.com --email me@example.com [--kubeconfig path]` | Installs k3s if no kubeconfig is given and none is found; installs Traefik with ACME; installs the gateway; writes `/etc/hatchyard/hatchyard.yaml` (install config) and `policy.yaml`. Prints the gateway URL and the first operator key once. |
| `hatchyard add gitea [--set key=value]` | Installs a bundle: namespace, chart or manifests, generated secrets, the setup job, the health check; registers its tools with the gateway. |
| `hatchyard remove gitea [--purge]` | Uninstalls a bundle. Data volumes are kept unless `--purge`. |
| `hatchyard upgrade [bundle]` | Upgrades the gateway and then each installed bundle with a newer version, or one bundle, to the version the marketplace lists. |
| `hatchyard keys create --name claude --grant gitea:read,write --grant argocd:deploy` | Creates a client key, prints it once. |
| `hatchyard keys list / revoke <name>` | As named. |
| `hatchyard status` | Each bundle's health, version and host; gateway health; last 5 calls. |
| `hatchyard logs [--client claude] [--since 1h]` | The audit log, filtered. |
| `hatchyard serve` | The gateway process. Run in the cluster by `up`; can run anywhere with a kubeconfig for development. |

### 3.2 The gateway (`internal/gateway`)

- **Transport.** MCP over Streamable HTTP at `/mcp`, with the official Go SDK (`github.com/modelcontextprotocol/go-sdk`). One endpoint for all tools. Tool names are prefixed by bundle: `gitea.repo_create`, `argocd.app_sync`.
- **Authentication.** `Authorization: Bearer hy_<key>`. Keys are random (32 bytes), shown once, stored as a SHA-256 hash with a name, the grants, created-at and last-used. Unauthenticated requests get 401 with no further detail.
- **Permissions.** Default deny. A key holds grants of the form `<bundle>:<scope>`. Each bundle's manifest defines its scopes (`read`, `write`, `admin`, and tool-specific ones such as `argocd:deploy`) as lists of tool names. A call is allowed when the key has a scope containing the tool. `tools/list` returns only the tools the key may call, so a client never sees what it cannot use.
- **Audit log.** Every call, allowed or refused: time, key name, tool, a redacted summary of the arguments (strings over 200 characters truncated, anything matching a secret pattern replaced), result status, duration, and the error text if any. Append-only; `hatchyard logs` reads it. Retention is a setting, default 90 days.
- **Secret store.** Tool tokens (the Gitea admin token, the Jenkins API token, the ArgoCD account token) and generated passwords are encrypted with AES-256-GCM under a key kept in a Kubernetes Secret in the gateway's namespace (`hatchyard-master-key`, created by `up`, backed up by the operator). Plaintext exists only in gateway memory while a call runs. No tool, including the audit log, ever returns a token.
- **Storage.** SQLite (pure Go driver, no cgo) on a persistent volume for keys, grants, the audit log, bundle state and scan results. One gateway, one file. Postgres is a later option for hosted installs.
- **Rate and size limits.** Per key, default 600 calls a minute and 1 MiB request bodies; refusals are logged like any other call.
- **No shell.** The gateway has no tool that runs arbitrary commands. Everything it does is a typed call to a tool's API or to the Kubernetes API with a fixed set of verbs.

### 3.3 Bundles (`internal/bundles`, `bundles/<name>/`)

A bundle is a folder in this repository. The marketplace is the list of folders, with a generated `bundles/index.yaml` naming each bundle, its version and summary. Releases ship the folders inside the binary (embedded), so an install is reproducible for a given Hatchyard version. Third-party bundles are not in v1.

```
bundles/gitea/
  hatchyard.yaml     the manifest (section 4)
  values.yaml        Helm values, templated
  setup.yaml         a Kubernetes Job that creates the service account the gateway uses
  tools.yaml         hand-written MCP tools (optional when OpenAPI covers everything)
  README.md          what the bundle gives you, in plain words
```

Install steps, in order, each one logged: create the namespace; create generated secrets; apply the chart or manifests with the templated values; wait for readiness; run the setup job and read its outputs into the secret store (the job's output Secret is deleted afterwards); run the health check; register the tools and scopes with the gateway. A failed step leaves a clear message and `hatchyard add` is safe to run again.

### 3.4 Tool adapters (`internal/tools`)

One package per tool: `gitea`, `jenkins`, `argocd`, and `kube` for the small set of cluster verbs the gateway itself exposes (list namespaces and workloads, read pod logs, restart a deployment; no apply of arbitrary manifests in v1).

Two ways a tool reaches MCP:

- **From OpenAPI.** Gitea publishes a spec. The adapter loads it at bundle install, keeps only the operations the manifest allows, and turns each into an MCP tool with the spec's parameters as the input schema and the summary as the description. Generated tools are deterministic: same spec, same tools.
- **Hand-written.** For tools without a usable spec (Jenkins) or for operations that need more than one API call (ArgoCD "deploy this repository at this revision and wait"), `tools.yaml` describes the tool: name, description, input schema, and the request sequence. Anything that cannot be described there is a Go function in the adapter.

### 3.5 Scans (the Jenkins bundle)

The audit pipeline leaves Hatch and lives here: `gitleaks` on the repository, `semgrep` on the code, Trivy on the built image, the summarizer and the notifier, driven by one Jenkinsfile for every project type. Jenkins posts each result to the gateway (`POST /api/scans`, bearer key with the `jenkins:report` scope); the gateway stores it against the repository and image digest, and exposes `scans.latest` and `scans.list` as MCP tools so an AI can read the findings and fix them.

The Jenkins bundle also carries a `build` job, started by a person or an AI (`jenkins.build_start`): kaniko builds the repository's Dockerfile in its own pod (baseline pod security, no Docker socket; kaniko fetches the source from Gitea itself), pushes the image to Gitea's container registry as `gitea.<domain>/yard/<repo>:<sha>`, Trivy scans the pushed image, the policy decides, and when it allows, the image is set by digest on the ArgoCD application and synced. A blocked image is never handed to ArgoCD and the commit status says why.

Enforcement in v1 is in the pipeline: when `policy.yaml` says `block_on: critical` and the image has a critical finding, the pipeline does not update the ArgoCD application, and the result says so. An in-cluster admission gate (Trivy Operator plus Kyverno) is a later bundle; it is the right long-term gate because it applies however an image was built, but it is not needed to ship v1.

### 3.6 TLS and hosts

Each bundle gets `<bundle>.<domain>`; the gateway is `yard.<domain>` by default. Traefik (shipped with k3s) terminates TLS with Let's Encrypt HTTP-01 certificates per host. The person points a wildcard or the individual names at the box. On an existing cluster the manifest's ingress class is a setting.

**IP mode** (owner decision 2026-12-09; design in `docs/specs/notes/ip-mode.md`). A self-hosted server with no domain runs `hatchyard up --ip <addr>` (`--domain <bare ip>` means the same). There are no names, no certificates and no Ingress: each door is a port on the server, plain http, opened by a small forwarder of our own (`hatchyard ports serve`, a one-replica host-network pod in the namespace `hatchyard-ports`, non-root, no capabilities, read-only file system, no service account token) that copies each connection to the door's Service. It reads a port table (ConfigMap `hatchyard-ports/ports`); the gateway may get and update only that ConfigMap. Every port binds one address: `127.0.0.1` by default, or the server's IP with `--listen public`, never `0.0.0.0`. The 127.0.0.1 default rests on kube-proxy's "block incoming localnet connections" rule (k3s turns `route_localnet` on), and `up` refuses when it is missing. `--listen public` prints a warning on `up` and every `status`: no TLS, so keys and setup pages can be read on the network. TLS and names are the self-hoster's own reverse proxy (nginx, Caddy), documented in `docs/install.md`. The mode, IP and listen choice live in `hatchyard.yaml`; `upgrade` and `status` follow them, and `upgrade --listen` switches.

Step 1, built: the gateway on 8080 and the setup proxy on 8081 (a listener of its own, not picked by host name). The forwarder sends the setup door a PROXY protocol line, so the setup session is tied to the client address that entered it; the cookie is `hatchyard-setup` (no `__Host-` prefix, Secure only over https from a reverse proxy on the server, HttpOnly, SameSite=Strict), and the Origin must be the scheme plus the request's own host. Browsers share one cookie jar across ports of one host, so the docs tell self-hosters to give each door a name of its own. Building blocks, apps and templates refuse in IP mode until steps 2 and 3 (doors for Gitea, ArgoCD and Jenkins with in-cluster and outside URLs; app ports 9000-9999).

## 4. The manifest: `hatchyard.yaml`

The manifest is the one format everything else reads, so it is fixed here. YAML, validated against a JSON schema in `internal/bundles/schema.json` with a test that every bundle in the repository validates.

```yaml
name: gitea                      # folder name, tool prefix, namespace
version: 1.22.6                  # the tool's version this bundle installs
revision: 1                      # bundle revision; bump on any change to this folder
summary: Git hosting with pull requests, issues and a package registry.
use_when: Your team needs a private place on its own server to keep code, review changes and track issues.   # optional, one sentence, <= 160 chars
tags: [git, code-hosting, code-review, issues]   # optional, at most 8, ^[a-z][a-z0-9-]{0,23}$, no repeats
requires: []                     # bundles that must be installed first (argocd requires: [gitea])
clusterAccess: []                # cluster-wide capabilities from the installer's closed list (jenkins: [app-pull-secrets]); see bundles/README.md

install:
  helm:
    repo: https://dl.gitea.com/charts/
    chart: gitea
    version: 10.6.0
    values: values.yaml          # templated: {{ .Domain }}, {{ .Host }}, {{ .Secret "admin-password" }}
  manifests: []                  # extra plain manifests, applied after the chart
  ingressClass: traefik          # overridable per install

secrets:                         # generated at install, kept in the gateway's secret store
  - name: admin-password
    length: 32

setup:
  job: setup.yaml                # runs once the pods are ready; least-privilege service account
  outputs: [api-token]           # keys the job writes to Secret hatchyard-setup-output; read once, then deleted

health:
  http: https://{{ .Host }}/api/healthz
  timeout: 10m

hosts:
  - name: gitea                  # gitea.<domain>
    service: gitea-http
    port: 3000

tools:
  openapi:
    url: https://{{ .Host }}/swagger.v1.json
    auth: { header: Authorization, prefix: "token ", secret: api-token }
    include: [repoCreate, repoGet, repoListForOrg, createPullRequest, ...]   # operationIds; nothing else is exposed
  custom: tools.yaml             # optional hand-written tools

scopes:                          # what a client key can be granted; each lists tool names
  read:  [repo_get, repo_list_for_org, ...]
  write: [repo_create, create_pull_request, ...]
  admin: [org_create, user_create]

policy:                          # defaults this bundle contributes to policy.yaml (optional)
  scans:
    block_on: critical
```

Rules: `name` is `[a-z][a-z0-9-]*`; tool names are the operationId in snake_case prefixed by `name.`; every tool must appear in at least one scope or it is not exposed; secrets referenced by templates must be declared; `requires` must form no cycle. `shares` lists secrets of this bundle that bundles requiring it may read during their own install, with `{{ .Shared "<bundle>" "<name>" }}`; a bundle may read only what a bundle in its `requires` shares. A shared secret is issued to a dedicated account with the least rights the consumer needs (the Gitea bundle shares a `ci-token` that can push code and images, and a read-only `argocd-token`), never the provider's admin token. Every `.Set`, `.Secret`, `.Shared` and `.Email` in a bundle's YAML ends with `| quote`. The loader reports the file, line and rule for every violation.

## 5. Install config and policy

`/etc/hatchyard/hatchyard.yaml` (written by `up`, read by every command):

```yaml
domain: yard.example.com
email: me@example.com            # for Let's Encrypt
kubeconfig: /etc/rancher/k3s/k3s.yaml
gateway:
  url: https://yard.yard.example.com
  namespace: hatchyard
bundles:                         # installed bundles and their revisions
  gitea: { version: 1.22.6, revision: 1 }
```

`/etc/hatchyard/policy.yaml`:

```yaml
scans:
  block_on: critical             # critical | high | none
  notify: [me@example.com]
audit:
  retain_days: 90
limits:
  calls_per_minute: 600
```

## 6. Security

- Tool tokens never leave the gateway; clients get client keys, not tool tokens. Client keys are hashed at rest and shown once.
- Default deny. A key sees and calls only the tools its grants cover.
- Every call is logged, including refusals. Secrets in arguments are redacted before logging.
- No arbitrary code path from a client: no shell tool, no manifest apply in v1, bundle hooks run as Kubernetes Jobs in the bundle's namespace under a least-privilege service account, never on the gateway host.
- Bundles come only from this repository, embedded in the release binary and verified by checksum in `install.sh`. No remote bundle fetch in v1.
- Each hosted customer gets their own install (own cluster or own node pool and gateway). No shared gateway in v1, so one customer's workload cannot reach another's tokens.
- Public endpoint: TLS only, HSTS, bearer auth on `/mcp` and `/api`; the health endpoint is the only unauthenticated route and says nothing but "ok".
- Secrets never pass through chat or logs during development either. The installer prints the operator key once and saves it to `/etc/hatchyard/operator.key`, readable only by root, so later `hatchyard` commands on the box can use it; the `HATCHYARD_KEY` environment variable overrides it. The gateway itself never holds the operator key, only its SHA-256, handed to it at start.

## 7. Testing

- Unit tests per package. The manifest loader has a test that every `bundles/*/hatchyard.yaml` validates and that each rule in section 4 is enforced with a named error.
- Gateway tests run against a fake tool adapter: auth, grants, `tools/list` filtering, audit rows, redaction, limits.
- Adapter tests run against recorded HTTP fixtures for Gitea, Jenkins and ArgoCD.
- A `live_test` (build tag) installs k3d in CI, runs `hatchyard up` against it, adds Gitea, and makes one call through `/mcp`. Runs on a schedule, not on every push.
- The acceptance test for v1 is the demo: Claude connects to the gateway, creates a repository, pushes a site, Jenkins builds and scans it, ArgoCD deploys it, and the site answers. Recorded, because it is also the pitch.

## 8. Repository layout

```
cmd/hatchyard/          the CLI and `serve`
internal/gateway/       MCP server, auth, grants, audit, secret store, SQLite
internal/bundles/       manifest schema and loader, install steps, embedded marketplace
internal/tools/         gitea, jenkins, argocd, kube adapters; the OpenAPI-to-MCP generator
internal/cluster/       k3s install, kubeconfig handling, Helm and manifest apply, Traefik
bundles/<name>/         the marketplace
deploy/install.sh       curl | sh: checks, downloads the release binary, verifies, runs `hatchyard up`
docs/specs/             design documents (this one first)
docs/                   the guides: install, connect your AI, write a bundle
```

## 9. Build order

Each is its own plan and ships working, tested software.

1. **Gateway core.** Client keys, grants, audit log, secret store, SQLite, `/mcp` with the Go SDK, limits, redaction, against a fake tool. `hatchyard serve` and `hatchyard keys`.
2. **Bundles and the installer.** Manifest schema and loader, embedded marketplace, install steps, `cluster` package (k3s or kubeconfig, Traefik and ACME), the Gitea bundle with OpenAPI tools, `hatchyard up / add / remove / status`.
3. **Jenkins and ArgoCD.** The Jenkins bundle with the scan pipeline moved from Hatch (`deploy/jenkins/audit`) and the build pipeline, scan results into the gateway, `policy.yaml` enforcement in the pipeline, the ArgoCD bundle with hand-written tools and the deploy-and-wait executor, the kube tools. (`hatchyard upgrade` moved to plan 2, with the installer.)
4. **Release and demo.** GitHub release pipeline (signed checksums), `deploy/install.sh`, hatchyard.dev with the install line and the guides, the recorded demo, the `live_test`.

Later, in order of pull: Hatch's migration onto the gateway (a Hatch plan), the admission-gate bundle, hosted installs, more bundles (Postgres, object storage, a mail relay), third-party bundles with signing.

## 10. Open questions

- **Jenkins or a lighter runner.** Jenkins is what exists and what the scan pipeline runs on today. It is heavy for a one-box install. v1 keeps it because moving the scans is the point; a lighter runner can be a later bundle behind the same `POST /api/scans` contract.
- **Gateway outside the cluster.** `serve` runs in the cluster in v1. A hosted multi-tenant gateway in front of many customer clusters is a different shape and is deferred with hosting.
- **Domain and trademark.** hatchyard.dev looked unregistered on 2026-12-02 and no trademark hit appeared in a web search. The domain needs registering, and a proper trademark search is due before the public announcement.

## 11. What Hatch does with it, later

Hatch gains one connection: a Hatchyard URL and a client key, set per Hatch install (self-hosted) or per customer environment (hosted by us). Hatch's calls to Gitea, Jenkins and its deploy backend go through the gateway's tools. What leaves Hatch: `deploy/jenkins` (moves here in plan 3), the Gitea and Jenkins wiring in Hatch's backend, the per-environment scan scripts. What stays in Hatch: the chat, approvals, templates, customers, previews. That migration is written as a Hatch spec when Hatchyard plan 3 is done and tested.
