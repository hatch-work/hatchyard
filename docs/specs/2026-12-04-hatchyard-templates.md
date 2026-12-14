# Hatchyard stack templates: design

**Status:** design draft, 2026-12-04. The format, the validator, the install plan, the compose importer and two templates are built (`internal/templates`, `templates/`, `hatchyard template check|plan|import`). Running a plan on a stack is not wired yet (section 7). Choices are rulings with what they cost if wrong.

## 1. What a template is
A recipe runs one program. A **template** is a whole working project: the code, the build, the deploy, the database, the address, the credentials and the AI's tools, set up together. Nobody installing it needs to know what Jenkins or ArgoCD is.

Example, the `website` template: starter code pushed into the team's Gitea, a build and security scan in Jenkins on every change, blue/green releases by ArgoCD and Argo Rollouts, `https://<install name>.<domain>` with a Let's Encrypt certificate, and an AI that can edit the code, build and deploy from the first minute.

A template adds nothing new to the cluster. It **composes** what exists:

| Template part | What runs it |
|---|---|
| `needs_platform` | platform bundles (gitea, jenkins, argocd, rollouts; a template need not list registry; it comes along because the jenkins bundle requires it), installed by Deploy if missing, with what they require (section 4) |
| `source` | a repository in the team's `yard` organisation, filled with the starter code |
| `components` with `recipe:` | recipes from the catalog (postgres, ...), run by the engine |
| `components` with `build:` | an image Jenkins builds from the repository, scans, and hands to an ArgoCD application |
| `wiring` | a Secret `<component>-env` in the install's namespace, written on the box |
| `credentials` | the team vault's bindings, by type |
| `pipeline` | Gitea's organisation webhook (set up by the gitea bundle) and the Jenkins build job |
| `ai` | the gateway tool groups the AI's key gets, and first prompts |

## 2. The file: `template.yaml`
One folder per template: `template.yaml`, `README.md`, and the starter folder. No templating, no Kubernetes YAML, no shell. Validated like recipes, with line-numbered violations and stable rule ids (`hatchyard template check`).

```yaml
template: 1                      # format version
name: web-app-postgres           # dns label, matches the folder
version: "1.0.0"                 # the template's own version, up to three dotted numbers; required when shipped
revision: 1                      # >= 1, counts changes at one version; required with version
title: Web app with a database
summary: A small web app backed by its own PostgreSQL database ...
headline: Your own web app, with its own database   # a plain outcome phrase, <= 60 chars; required when shipped
replaces: []                     # optional: up to 3 products it really stands in for, each <= 40 chars
category: web-app                # one of the closed list in the catalog spec, section 2.6; not platform
use_when: A web app that keeps its data in its own PostgreSQL database.   # one sentence, <= 160 chars; required when shipped
tags: [web-app, database, build-step, blue-green]   # at most 8, ^[a-z][a-z0-9-]{0,23}$, no repeats
upgrade:
  notes: ""                      # optional: what to do before moving to this revision, <= 300 chars
listing:                         # internal/listing.Listing, as for recipes; never verified:
  publisher: { name: Hatch Work, url: "https://github.com/hatch-work" }  # Hatch, Hatch Work, Hatchyard: shipped templates only
  source_url: https://...

needs_platform: [gitea, jenkins, argocd, rollouts]
platform_notes:                  # optional: a short note on the template's map beside each platform tool;
  gitea: your code lives here    # keys must be in needs_platform; same limits as a component's note

source:                          # exactly one of starter / git
  starter: starter               # a folder next to template.yaml, embedded
  # git: https://github.com/x/y.git  # https, public DNS name, no login, port, query or fragment;
                                     # cloned only with GitClient, which dials public addresses only
  # ref: <40-hex commit>             # never a branch
  repo_name: site                # default: the install's name
  own_repo: true                 # optional, needs starter (or own_dockerfile): templates.install may copy the team's own
                                 # public repository instead (source_repo, source_ref); it gets only
                                 # the starter's build files (Dockerfile, .dockerignore, site-build.sh,
                                 # those the starter has; only when it has no Dockerfile) and the
                                 # deploy files it lacks
  static_site:                   # optional, needs own_repo: the code is a website served as files.
    server_template: app         # An upload or source_repo that looks like a server app
                                 # (templates.ServerShape) with a Dockerfile is refused, naming this
                                 # template instead. Without a Dockerfile a server app is refused for
                                 # every template that takes code (templates.RefuseCode)
  # own_dockerfile: true         # optional, needs own_repo, no starter or git: the team's code brings
                                 # its own Dockerfile, built as it is; no build files are added, an
                                 # install must bring code (files, upload_id or source_repo), and code
                                 # without a Dockerfile, or one ending with USER root, is refused

inputs:                          # asked at install
  site_title: { default: "Guest book", describe: "The title on the page." }
  stripe_key: { secret: true }   # secret inputs never have a default

components:
  - name: db
    recipe: postgres             # a catalog recipe
    version: ">=16 <18"
    size: small
    config: { database: app }    # the recipe's own settings
    setup: recipe                # run the recipe's bootstrap: block; or none
    note: your data              # optional: a short note on the template's map, <= 24 characters,
                                 # plain text (letters, digits, spaces and , . ' / + -)
  - name: web
    build: { from: source, dockerfile: Dockerfile, context: . }
    size: small
    expose: { port: 8080 }   # <install name>.<domain>; no expose = a background worker. With
                             # own_dockerfile, port may be left out: it is the input port_input
                             # names when given, else the Dockerfile's first TCP EXPOSE (>= 1024),
                             # else 8080; the component's -env sets PORT to it, and wiring may not
    health: { path: /healthz }   # or { tcp: true }: the port takes a connection
    run: { user: 10001, readOnlyRoot: false, tmp: [] }

wiring:                          # <component>.env.<VAR> or <component>.config.<setting>
  web.env.DATABASE_URL: ${dep.db.url}
  web.env.SITE_TITLE: ${input.site_title}
  web.env.PUBLIC_URL: ${url.web}

credentials:
  - { type: smtp, for: web, required: false, env: { SMTP_HOST: host, SMTP_PASSWORD: password } }

pipeline:
  on_push: [build, scan, deploy] # default; [] turns it off
  strategy: bluegreen            # default; or recreate

ai:
  tools: [gitea, jenkins, argocd, apps]
  first_prompt_suggestions:
    - Add a name field to the guest book form, store it in the database and deploy.
```

References are the recipes' closed `${...}` grammar with the kinds a template needs: `${dep.<component>.<export>}` (an export of a recipe component), `${input.<name>}`, `${host.<component>}`, `${url.<component>}`. `$${` is a literal `${`. Anything else is a violation.

Map notes: a component's `note` and the values of `platform_notes` are drawn inside the part's box on the template's map in the marketplace, so each is at most 24 characters of plain text with no space at either end; a `platform_notes` key must be listed in `needs_platform` (rule `use-when-tags`). The page links the rest to the template's generated doc in `docs/marketplace/templates/`.

Notable rules: `use_when` (when to pick this template over the others, at most 160 characters) and `headline` (at most 60 characters) are required for a template shipped with the binary and optional elsewhere; `replaces` is at most 3 product names; `tags` are at most 8 lower-case words of letters, digits and dashes, each listed once; `upgrade.notes` is at most 300 characters (rule `use-when-tags` for all of these). `category` must be on the catalog's closed list (rule `category`). `version` (the template's own, up to three dotted numbers) and `revision` (1 or more) go together and are required for a shipped template (rule `version`); they change only what new installs get, since the team owns its repository after install. The gateway's built-in `templates.find` tool (bundle `templates`, scope `read`, granted like any other: no key gets it without `templates:read`) searches the shipped templates by these and the title and summary, and says which of a template's platform tools are installed; it never installs. The file is at most 64 KiB, with caps on title, summary, inputs, wiring and patterns; every scalar is scanned for secret-looking literals (known token shapes, URLs with a login or DSN key, long random base64, values under names like COOKIE, SALT, SIGNING, AUTH, and secrets on command lines in lists or `sh -c` strings: the value of a flag whose name says pass/pwd/secret/token/key/auth/cred/cookie, `-u user:pass`, `-p<value>`); `listing.verified` is refused (only templates shipped in the binary are verified, via `LoadShipped`), and so is a publisher named Hatch, Hatch Work or Hatchyard in any case or spacing, unless the template ships with the binary; every `FROM` in the starter's Dockerfiles is pinned by digest (or `scratch`, or a stage an earlier `FROM ... AS` made, so `FROM node AS node` is checked as the image), and the starter holds only folders and regular files, no links; a built component needs `needs_platform` to list gitea, jenkins, argocd (and rollouts for blue/green); a recipe component has no `expose`, `run`, `health` or env (the recipe owns them); a variable whose name says secret cannot hold a fixed value; values that look like real credentials (`sk_live_...`, `ghp_...`, a password in a URL) are refused; deploy needs scan and scan needs build; no template may take a reserved host (`www` included: a person who wants `www` adds it as a domain of their own); any value holding a `TODO` marker is refused (the importer's markers). `CheckCatalog` adds: the recipe exists and matches `version`, the export read exists, the setting set exists and is not secret, and a credential for a recipe component matches one of the recipe's needs.

## 3. Rulings
**T1. A template composes bundles, recipes and a starter repo; it never carries Kubernetes objects.**
- Why: one place builds objects (Go), so the security rules of recipes hold for templates by construction, and a template is a page long.
- Cost if wrong: a project that needs a part we have no recipe or bundle for waits for one. The importer drafts the missing recipes.

**T2. Code the team edits is built and deployed GitOps-style (Gitea -> Jenkins -> ArgoCD Rollout); off-the-shelf parts are recipes.**
- Why: the AI's loop already exists as MCP tools: `gitea.repo_change_files`, `jenkins.build_start`/`build_wait`, `argocd.deploy_and_wait`/`app_history`/`app_rollback`. Every change is a commit, scanned before it ships, and can be rolled back.
- Cost if wrong: a built component cannot use the engine's recipe features (generated secrets, sizes with storage). It keeps no data by design; data goes in a recipe component.

**T3. One install is one namespace, `app-<install>`. Recipe components go into it the way `requires` do (`<install>-d-<component>`, Ruling E2).**
- Why: the engine's network policy lets pods talk only inside their namespace; the web must reach its database.
- Cost if wrong: two installs never share a database. Same trade as E2.

**T4. Wiring reaches a built component as the Secret `<component>-env`, read with `envFrom` (optional). The agent writes it on the box from the recipe's exports and the vault; nothing secret is in Git, the template, or the console.**
- Why: the database password is generated on the box and must not travel. ArgoCD deploys only what Git holds, so secrets cannot come from Git.
- Cost if wrong: a change of wiring needs the agent, not a commit. Plain settings could live in Git later.

**T5. Hatchyard writes `deploy/` (Rollout or Deployment, Services, kustomization, a README) into the repository on the first push; after that the team owns it. The Ingresses are not in it (T10).**
- Why: the starter stays plain application code (any Dockerfile project works), and the AI can change replicas or probes with a commit.
- Cost if wrong: a later template change does not reach an existing repository. Acceptable: the repository is the team's.

**T8. A plan refuses what is taken.** `PlanInput.Taken` lists the stack's apps, served hosts, repositories and ArgoCD applications. The install name goes through the app-name rules (`IsReservedHost`, so `console`, `gitea`, `yard`, `www` are refused); every host the template produces, including the Ingresses Hatchyard will apply (T10) and extra domains (`CheckExtraHosts`), goes through the engine's `CheckHosts`. A built component's host is the install's name. A template's fixed `repo_name` and `expose.host` (website's `site`) belong to the first install; a later one falls back to its own name and the plan says so in `Notes`.
- Cost if wrong: the second website on a stack keeps its repository under its own name, not `site`.

**T9. The team owns `deploy/`, so ArgoCD is fenced, not the files.** Each install gets an AppProject `app-<install>`: its own repository as the only source, its own namespace as the only destination, no cluster-scoped kinds, and only Deployment, Rollout, Service, ConfigMap and PersistentVolumeClaim. A commit that adds a ClusterRoleBinding or an Ingress is refused by ArgoCD. The namespace is made first, for every template, with the engine's hardening (EnsureAppNamespace: pod security labels, NetworkPolicy with Traefik let in on the exposed ports, ResourceQuota sized for the built components with blue/green copies, LimitRange); the engine adds each recipe component's own share.
- Cost if wrong: a template needing another kind (a CronJob, say) waits for the list to grow.

**T10. Hatchyard owns every public host of an install, the way the recipe engine does.** The plan's `hosts` step carries the Ingresses (`HostIngresses`: one per host, the stack's host first, then the team's own domains) for hosts that went through `CheckHosts`; the agent checks them again and applies them, outside Git. They carry no ArgoCD tracking label, so ArgoCD never prunes them, and the AppProject has no Ingress kind, so a commit to `deploy/` cannot claim `console.<domain>` or another app's host after install. The `deploy/README.md` says how to add a domain: the console's Domains page or the AI tool, never `deploy/`.
- Why: hosts are checked once, at the one place that knows every host on the stack.
- Cost if wrong: a team wanting a path-based route or another Ingress setting asks Hatchyard for it instead of committing it.

**T6. Execution: the console runs the plan step by step over existing routes; the one step that needs the cluster (recipe components and the env Secret) is one queue request of a new kind, `template`, run by the agent with the engine.**
- Why: every other step is already a route: bundles are queue kind `bundle`, the repository and first push are the gitea tools, the ArgoCD application is `argocd.app_create`, the first build is `jenkins.build_start`, credentials are vault bindings. A whole-plan queue kind would make the agent hold Gitea, Jenkins and ArgoCD tokens it does not hold today. The console shows progress per step and can resume after a failure.
- Cost if wrong: the console must be up while a template installs (the steps resume from the stored plan when it comes back).

**T7. The importer never copies a value that looks like a secret.** It becomes a secret input, a credential (well-known names: `OPENAI_API_KEY`, `SMTP_*`, `GITHUB_TOKEN`), or the catalog recipe's generated value (`postgres://app:pw@db/app` becomes `${dep.db.url}`).
- Cost if wrong: the person types a few values at install that compose had inline.

## 4. The plan
`Template.Plan(PlanInput{Name, Domain, Installed, Available, Requires, Catalog, Vault})` is pure. It returns ordered steps, each with a plain title and, when it cannot run yet, why:

1. `platform`: each missing platform bundle (a "building block" in anything people read), with every bundle it requires at any depth (`Requires`, read from the bundle catalog's `requires:`), each after what it requires, ties in the order of `templates.Platform` (gitea, registry, rollouts, argocd, jenkins): the installer refuses a bundle whose requires are missing. A bundle this release lacks is marked waiting.
2. `credential`: each credential binding; a required type missing from the vault waits for the person.
3. `namespace`: the hardened namespace, its quota and the AppProject (T9).
4. `repo`: create `yard/<repo>` and push the starter plus the generated `deploy/` files. No per-repository Jenkins job: Gitea's organisation webhook already reaches Jenkins.
5. `components`: one request for the namespace: recipe apps (recipe, size, config, setup) and each built component's env (values keep their `${dep...}` and `${input...}` references, resolved on the box; hosts are already filled in; a literal `$${` stays `$${`, so it can never turn into a live reference on the box).
6. `deploy`: the ArgoCD application per built component in the install's project, automatic sync off.
7. `hosts`: the Ingresses per exposed built component, applied by the agent after it checks the hosts again (T10).
8. `build`: the first build per built component, which scans and hands the image to ArgoCD. It runs even with the pipeline off, since nothing is live without it.

`hatchyard template plan website --name acme --domain acme.example` prints it.

## 5. What the person and the AI see
After install the console says, from `Plan.Done`:

> Your website is live at https://acme.acme.example. Ask your AI: "Change the homepage headline to the name of my business and deploy it."

The AI's key gets the template's tool groups. Asked that, it reads `index.html` with the gitea tools, commits the change, starts the build (`jenkins.build_start`), waits for build and scan (`jenkins.build_wait`), and watches the blue/green release (`argocd.deploy_and_wait`); "roll back the last deploy" is `argocd.app_history` and `app_rollback`. The person can do the same by hand: the repository is an ordinary Gitea repository.

## 6. Importing docker-compose
`hatchyard template import docker-compose.yml` writes `template.yaml` (and `recipes/<service>/recipe.yaml` for images not in the catalog) next to the compose file, and lists in plain words what it could not convert.

| compose | becomes |
|---|---|
| `build:` | a built component; context and dockerfile kept; the compose folder is the starter |
| `image:` in the catalog (postgres) | that recipe; `POSTGRES_DB`/`POSTGRES_USER` become its settings; its password is generated |
| other `image:` | a drafted recipe (named `<service>-local` when the service's name is a catalog recipe: a local recipe never replaces a built-in one, and `check` refuses one that tries), pinned by digest through the registry API, or `TODO-pin-digest` the validator refuses. Only well-known public registries are asked (docker.io, ghcr.io, quay.io, cgr.dev, registry.k8s.io, gcr.io, public.ecr.aws, mcr.microsoft.com, registry.gitlab.com, lscr.io), over https, with every dial checked against private, loopback, link-local, CGNAT and metadata addresses, the token realm limited to the registry's own domain or known token services, no redirects off those hosts, timeouts and capped answers |
| `ports:` | `expose.port` of a built component (one public port), `run.ports` of a recipe |
| named `volumes:` | recipe volumes (and `strategy: recreate`); on a built component, a note: keep data in a database |
| `environment:` | a literal is copied only when it is a boolean, a small integer, a plain value under a well-known name (PORT, NODE_ENV, TZ, POSTGRES_DB, ...) or another service's host. Everything else becomes an input, a secret input or a credential. Addresses of other services get `${dep.<c>.host}` (or the postgres recipe's `${dep.<c>.url}`); a login in one is split into a user input and a secret password input. Compose's `$$` is a literal `$`; `${VAR:-default}` becomes an input |
| `command:`, `entrypoint:`, `healthcheck:` | copied word by word, keeping only plainly safe words: executable names, subcommands, flags without values, small integers and booleans, paths in the container, localhost URLs without userinfo. Every other word (a flag's value, `-pPW`, `-u a:b`, `--flag=value`, anything read from the host) becomes `TODO-value-removed`, which the check refuses. `template check` also looks for secrets on command lines on its own: a flag whose name says pass/pwd/secret/token/key/auth/cred/cookie followed by a value, `-u user:pass`, `-p<value>`, URL userinfo |
| `depends_on:` | wiring where values point at the service; otherwise a note |
| `healthcheck:` | `health.path` when it is an HTTP GET of localhost; a recipe's `health.exec` otherwise |
| `privileged`, `cap_add`, host networking, `env_file`, compose `secrets`, bind mounts, port ranges | not converted, with a note saying why |

## 7. What's wired, and what is not yet

Wired (a customer installs a template from the console and gets a running stack):
- **Console.** The marketplace lists the templates shipped in the binary first. A template's Install form (`/installs/{id}/market/templates/{template}/install`, admins and developers only) asks for a name, the template's `inputs` and its credentials (the same vault pickers as apps; asking an owner is not offered yet), and shows the plan in plain words; a missing credential blocks it with the reason. Missing building blocks do not: the form lists them and roughly how long installing them takes, and Deploy installs them first (owner decision 2026-12-09, below). Installing checks the name against the stack's apps and hosts, the `yard` organisation's repositories and ArgoCD's applications (read with a read-only key made for that and revoked at once), records a gateway app of kind template (`template` field, no recipe), sends the inputs as `input.<name>` and the credentials as `<type>.<field>` (so a template lists each credential type once), and writes the runner's steps to the console's database (`template_installs`, `template_steps`; a removed install frees its name). The runner (`AdvanceTemplates`, every 5 s, started by `hatchyard console`) moves each install on and records every step's state, so a restart carries on. Installs on different stacks move at the same time; those on one stack take turns of at most 3 minutes. State changes are compare-and-set, so Try again and Remove cannot interleave with a turn. A step running over 30 minutes, or a run over 2 hours, stops the install with a plain reason; a failed step stops it too, and Try again resumes from it. Steps: the cluster part (one `template` request); each ArgoCD application (`argocd.app_create` named `<org>-<repo>[-<component>]` exactly as the pipeline names it, with `source_repo: <org>/<repo>` and `project: app-<install>`); the repository (`gitea.create_org_repo` with auto-init and a description holding the install's marker, recorded as created at once, so a retry finds its own repository by the marker; then, unless main's head is the starter commit already, the starter folder, the `deploy/` files and `.hatchyard/pipeline.yaml` in one `gitea.repo_change_files`); then each first build, which is the pipeline the push started. The runner reads main's head, follows its `hatchyard/audit` and `hatchyard/build` commit statuses, then waits until `argocd.app_get` shows that commit as `hatchyard.dev/deployed-sha`, Healthy and Synced. Waiting on the push was chosen over `jenkins.build_start`: the push builds anyway, so starting another would build twice, and the statuses say why a commit was blocked. Tool steps use a client key made for the install alone (gitea read/write, argocd read/deploy; only argocd admin/read while removing). It is created with a 2 hour expiry on the gateway, sealed in the console's database, and revoked when the install is done or stops; a revoke the stack did not confirm is tried again every tick, through any team member's connection to the same stack. The finished page says where the site is live and what to ask the AI. Remove deletes the ArgoCD applications with cascade (foreground, so an application goes only after its pods), waits until none is left, then queues a template remove (purge optional) and forgets the console's record. Without purge the gateway keeps its record of the kept data, and the page says what was kept. The repository stays.
- **Gateway.** Queue kind `template` (operator key only, one open request per install): `add` carries the plan's cluster work (`TemplateWork`: namespace, quota, Traefik ports, recipe components, `<component>-env` wiring, hosts), checked with `templates.CheckWork` against the template built into the gateway. Any difference is refused, and the repository must be `yard/<install>` (or the template's repository name) in this stack's Gitea; a gateway that does not know its own domain refuses the request. `remove` carries none. Recipe requests for a template install are refused, and so are template requests for a recipe app. `POST /api/keys` takes `expires_in_seconds` (at most 30 days); an expired key is refused like a revoked one.
- **Agent and engine.** `engine.RunTemplate` checks the work again against the template built into the agent's binary, then makes, all labelled with the install's app id: the namespace through `EnsureAppNamespace`; the AppProject through its own closed path (`cluster.ApplyAppProject`: only an AppProject, only in `argocd`, only named `app-<name>`, never one Hatchyard did not make for this app id); a namespace-wide ResourceQuota (the template's quota plus each recipe component's), LimitRange and NetworkPolicy (same-namespace traffic, Traefik on the exposed ports, egress to the internet and DNS but not the blocked ranges or the node); the recipe components (the requires path, depth 1); each `<component>-env` Secret with `${dep...}` and `${input...}` resolved on the box; and the Ingresses (T10) after checking their hosts against every other namespace's. Running it again is safe; what a render no longer has is pruned. Remove deletes the project and the namespace's objects (purge deletes the data).
- **Building blocks (owner decision 2026-12-09).** When the workspace lacks building blocks the plan needs, Deploy installs them as its first runner steps (kind `block`, titled "Install <name>", one per `platform` plan step, in plan order) instead of refusing. Each queues exactly the request the Platform section queues (kind `bundle`, action `add`, `requested_by: console:template`), with the operator key, and is done only once the workspace lists the bundle (installed and its tools registered), whoever installed it; a request for it already open (409) is waited for. Steps: queued ("Queued; waiting for the workspace's installer to pick up <name>."), running (the installer's progress, "<name>: <progress>"), installed but not yet listed ("<name> is installed; waiting for its tools to be ready."), done ("<name> is installed and its tools are ready."), failed ("<name> could not be installed: <installer's last line>. The building blocks installed before it stay installed. Fix the cause, then try again from this step."). A failure stops the run; nothing is rolled back, and Try again queues the failed block again and carries on. Who may: whoever may install a tool from the Platform section (admins and developers, the same as Deploy); otherwise the form says who can. Size: on a server the console ordered, a block needing more than its size (Jenkins: 4 CPUs and 8 GB; the others 2 CPUs and 4 GB) is refused before anything is made, naming the size needed. Removing an install that stopped before its cluster part only forgets its record; the blocks stay. No tool key is made before the blocks it would grant exist.
- **ArgoCD.** After every add and upgrade of the bundle, Hatchyard moves each application in the `default` project to a project that allows what it already deploys (the demo to `yard-site`, any other to `app-<name>`), then closes `default`: no repository, destination or cluster-wide kind. When an application cannot be moved, `default` stays open and the command says why. The demo's `yard-site` project is made only by `hatchyard demo`, takes `yard/site` into `site` with the template kinds (no Ingress, no Namespace), and Hatchyard serves `site.<domain>` itself. `app_create` is a Go op. It requires a `project` other than `default`, which must exist and name the namespace among its destinations (exactly, on this cluster; a wildcard does not count). It sets `hatchyard.dev/source-repo` from `source_repo`, creates without repository validation (the repository may still be empty), and asks ArgoCD to create the namespace only when the project may hold Namespaces. An application already there with the same project, repository, namespace and source repository is a retry; another is refused. `deploy_and_wait` only syncs and waits: it refuses an application that does not exist. `app_delete` with cascade uses foreground propagation.

Not yet:
- Cloning `source.git`: no code clones yet (the console refuses such a template plainly); the cloner must use `GitClient` (go-git: `client.InstallProtocol("https", githttp.NewClient(templates.GitClient()))`), never the `git` binary, so the public-address check runs at connect time.
- Recipe components with a first-run setup (`bootstrap:`) or a credential of their own are refused by the engine with a reason; the shipped templates use neither.
- A self-hosted workspace's server size is not known to the console, so only a server the console ordered is checked against a building block's size.
- The console's Domains page and AI tool do not take a template install's built components yet.
- `listing:` is a copy of the recipe listing type; it becomes an alias of `internal/listing.Listing` once the marketplace trust work is merged. `setup: recipe` reads the recipe `bootstrap:` block once recipe bootstrap is merged.

## 8. App stacks

An **app stack** is a template of ready-made apps only, installed in one go (the design note is `docs/specs/notes/stack-bundles.md`). It is marked with `kind: app-stack`; leaving `kind` out means a project, as above. An explicit marker was chosen over "no source and no build" so a project that forgot its `source` is refused instead of quietly becoming a stack.

```yaml
template: 1
name: marketing-kit
kind: app-stack
version: "1.0.0"
revision: 1
title: Marketing kit
components:
  - { name: mail,  recipe: listmonk, version: ">=6 <7", size: small }
  - { name: stats, recipe: umami,    version: ">=3 <4", size: small }
  - { name: blog,  recipe: ghost,    version: ">=6 <7", size: small }
ai:
  tools: [apps]
```

Rules (rule `app-stack`, `kind` for an unknown kind): every component is a recipe; `source`, `needs_platform`, `platform_notes`, `inputs`, `wiring` (an app stack uses `wire:` per component, section 8.1), `credentials`, `pipeline` and `update` are refused, and so is `setup` on a component (each app runs its recipe's own first-run setup, as a single install does). The AI may get only the `apps` tools. `CheckCatalog` also checks that every recipe a component requires, at any depth, is in the catalog at a version that fits. A component's plain `config` is fixed by the stack; its secret settings and credentials are asked at install, unless the stack wires them (below).

Each app brings its own copy of what its recipe requires (one postgres per app, not shared), exactly as a single install does, and the apps are installed in the order written.

### 8.1 Wires: apps that take values from each other

The person installing a stack should not have to make an account in one app to get a key for another. A component may take values from an app written before it with `wire:`:

```yaml
components:
  - name: docs
    recipe: anythingllm          # its first-run setup makes an API token
  - name: news
    recipe: listmonk
    wire:
      admin_password: docs.api_token      # a secret setting
  - name: hub
    recipe: some-app
    wire:
      docs.value: docs.api_token          # <need>.<field> of a credential it needs
      api_base: docs.url                  # a plain setting
```

A key is `<need>.<field>` (a field of a credential the recipe needs) or a setting's name. A value is `<component>.<value>`, where `<value>` is one of that app's bootstrap outputs (`api_token`, ...) or `url`, `host` or `port`: its address inside the cluster, `http://<app>.app-<app>.svc:<port>` on its main port (its first public port, else its first port; `recipes.MainPort`).

Rules (rule `wire`; the catalog rules are `recipes.CheckWire` and `recipes.CheckWireSet`, which the gateway applies again):

- Only in an app stack (a project wires its parts with `wiring`). At most 20 per component.
- Only from a component written **before** this one, never from itself. The order written is the install order, so there are no cycles and an app never waits for one installed after it. The gateway also takes a wire only from an app that was never installed (state `new`), as every app of a stack is when the stack is recorded: no new app can be pointed at the token of an app that already runs.
- An output must be one the giving recipe's automatic first-run setup declares. A giving recipe whose setup is done by hand (`bootstrap: manual`) cannot be wired at all: until a person finishes it its setup page is open, and the taking app could reach it.
- What may go where, deny by default:
  - a plain setting (a `string` one, shown on the app's page) takes only an address, never an output; it may not also be set in `config`;
  - a secret setting takes any output except the admin login, or an address;
  - a credential field takes an address only when the field has the same name (`host`, `port`, `url`), never into an `app.login`; and an output only where the closed table in `recipes/wire.go` allows: `api_token` into `generic.api_key.value`, `admin_username` and `admin_password` only into an `app.login` credential that a recipe explicitly needs. A component's admin password goes nowhere else.
- A credential is wired whole or not at all, from one app: every field the recipe reads of that need.

**Words for the link (`says:`).** Beside `wire:`, a component may say in plain words what each link does, keyed by the giving component's name: `says: {news: {uses: sends email through, used_by: sends the email for}}`. The console's "How it fits together" draws a link between two apps only when it has these words ("Twenty sends email through listmonk"); a wire without them is still made, but not drawn. Rules (rule `wire`): only beside a `wire:`; each key names a component this component's `wire:` takes a value from; both `uses` and `used_by` are given, each plain text like a map note, at most 40 characters (`MaxSays`). When two templates give words for the same two recipes, the first template by name wins.

**What the person sees.** The form does not ask for a wired credential or secret setting; the app's step says what it takes, such as "takes the API token of team-docs, so you are not asked for them". Neither does the app's page later: its credential pickers and secret settings leave out what is wired, and Update credentials neither sends nor deletes it.

**How the value travels.** The console sends the gateway, with the taking app's record (`AppInput.Wires`), only where each value goes and which app and value it comes from (`{to, from: <app id>, value}`); the console never has the value. The gateway checks each wire against both recipes and the apps on the stack, sets a wired plain setting itself, and keeps the wires with the app (`apps.wires_json`). It opens a wired value only inside `AppSecretsFor`, the agent's read of the app's values, straight from the giving app's sealed bootstrap output: so it reaches only the taking app's Secret on the box, as a bound credential does, and is scrubbed from the engine's log. No operator or AI answer holds it, the audit names it only (`wire.<to>`), and no key may overwrite it (`PUT .../secrets/<name>` answers 409). Before the giving app's setup made the value, the agent is told to wait for it.

**The network.** Apps are walled off from each other (each app's NetworkPolicy lets in only its own namespace and Traefik). A wire opens exactly one way: the gateway's answer for the taking app gives each wire's port (the giving app's main port), and the answer for the giving app lists the apps that take from it (`reached_by`). The engine turns them into one egress rule on the taking app and one ingress rule on the giving app, each naming the other's namespace by its `hatchyard.dev/app-id` label (set only by the engine, so a later app of the same name is not let in) and that one TCP port. The giving app is installed first and its record already lists the taking app, so its rule is there before the taking app starts. Dependencies get no such rule.

**The run.** Before it queues an app, the runner checks every app it takes from: it waits while one is still installing, and stops with which app and why when one failed, waits for its own setup, was removed, or runs without the output.

Not yet: a mail server recipe, so a stack cannot yet give its blog an `smtp` credential from an app of its own; and wiring an address with a path (an API under `/api/v1`). Removing or deleting a giving app does not refuse while another app takes from it; the taking app's next deploy then stops and says which value is missing.

**Plan.** `Plan` gives a `credential` step per need of each app's recipe that is not wired (blocked when a required type is not in the vault), then one `app` step (`StepApp`) per component: `{component, app: <install>-<component>, recipe, version, size, config, brings, setup, wires}`, where a wired plain setting is already in `config`. An app name longer than 30 characters, reserved, or taken is refused, and so is a stack that would take the workspace past its app limit. No namespace, repository, deploy, host or build step, and `PlanWork` refuses an app stack's plan.

**Console.** The form asks for each app's secret settings and credentials (one picker per app and need; asking an owner is not offered). Installing records every app the way the app order page does (`recordApp`: the app record, the sealed reveal and setup tokens, the bindings, the values); if one cannot be recorded, the ones before it are taken back. The runner then queues each app's install (`kind: recipe`, the same request the app page makes) in turn and waits for it to run or wait for its setup (`runApp`). An app that fails stops the run with which app and why; the apps before it stay installed, and Try again queues the failed one again. Remove queues each app's removal, newest first (data kept for 7 days unless purged), then forgets the records. No tool key is made, and no ArgoCD is needed.

An app stack is never verified yet: it is a community entry until the catalog's smoke job installs stacks too.
