# Hatchyard stack templates: design

**Status:** draft, 2026-12-04, for the owner's review. The format, the validator, the install plan, the compose importer and two templates are built (`internal/templates`, `templates/`, `hatchyard template check|plan|import`). Running a plan on a stack is not wired yet (section 7). Choices are rulings with what they cost if wrong.

## 1. What a template is
A recipe runs one program. A **template** is a whole working project: the code, the build, the deploy, the database, the address, the credentials and the AI's tools, set up together. Nobody installing it needs to know what Jenkins or ArgoCD is.

Example, the `website` template: starter code pushed into the team's Gitea, a build and security scan in Jenkins on every change, blue/green releases by ArgoCD and Argo Rollouts, `https://www.<domain>` with a Let's Encrypt certificate, and an AI that can edit the code, build and deploy from the first minute.

A template adds nothing new to the cluster. It **composes** what exists:

| Template part | What runs it |
|---|---|
| `needs_platform` | platform bundles (gitea, registry, jenkins, argocd, rollouts), installed if missing |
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
title: Web app with a database
summary: A small web app backed by its own PostgreSQL database ...
category: web-app
listing:                         # same shape as a recipe's listing: block
  publisher: { name: Hatch Work, url: "https://github.com/hatch-work" }
  source_url: https://...

needs_platform: [gitea, registry, jenkins, argocd, rollouts]

source:                          # exactly one of starter / git
  starter: starter               # a folder next to template.yaml, embedded
  # git: https://github.com/x/y.git
  # ref: <40-hex commit>         # never a branch
  repo_name: site                # default: the install's name

inputs:                          # asked at install
  site_title: { default: "Guest book", describe: "The title on the page." }
  stripe_key: { secret: true }   # secret inputs never have a default

components:
  - name: db
    recipe: postgres             # a catalog recipe
    version: ">=16 <18"
    size: small
    config: { database: app }    # the recipe's own settings
    setup: recipe                # run the recipe's bootstrap: block (recipe-bootstrap branch); or none
  - name: web
    build: { from: source, dockerfile: Dockerfile, context: . }
    size: small
    expose: { host: www, port: 8080 }   # no expose = a background worker
    health: { path: /healthz }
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

Notable rules: a built component needs `needs_platform` to list gitea, jenkins, argocd (and rollouts for blue/green); a recipe component has no `expose`, `run`, `health` or env (the recipe owns them); a variable whose name says secret cannot hold a fixed value; values that look like real credentials (`sk_live_...`, `ghp_...`, a password in a URL) are refused; deploy needs scan and scan needs build; `www` is the one reserved host a template may take; any value starting `TODO` is refused (the importer's markers). `CheckCatalog` adds: the recipe exists and matches `version`, the export read exists, the setting set exists and is not secret, and a credential for a recipe component matches one of the recipe's needs.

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

**T5. Hatchyard writes `deploy/` (Rollout or Deployment, Services, Ingress, kustomization) into the repository on the first push; after that the team owns it.**
- Why: the starter stays plain application code (any Dockerfile project works), and the AI can change replicas or probes with a commit.
- Cost if wrong: a later template change does not reach an existing repository. Acceptable: the repository is the team's.

**T6. Execution: the console runs the plan step by step over existing routes; the one step that needs the cluster (recipe components and the env Secret) is one queue request of a new kind, `template`, run by the agent with the engine.**
- Why: every other step is already a route: bundles are queue kind `bundle`, the repository and first push are the gitea tools, the ArgoCD application is `argocd.app_create`, the first build is `jenkins.build_start`, credentials are vault bindings. A whole-plan queue kind would make the agent hold Gitea, Jenkins and ArgoCD tokens it does not hold today. The console shows progress per step and can resume after a failure.
- Cost if wrong: the console must be up while a template installs (the steps resume from the stored plan when it comes back).

**T7. The importer never copies a value that looks like a secret.** It becomes a secret input, a credential (well-known names: `OPENAI_API_KEY`, `SMTP_*`, `GITHUB_TOKEN`), or the catalog recipe's generated value (`postgres://app:pw@db/app` becomes `${dep.db.url}`).
- Cost if wrong: the person types a few values at install that compose had inline.

## 4. The plan
`Template.Plan(PlanInput{Name, Domain, Installed, Available, Catalog, Vault})` is pure. It returns ordered steps, each with a plain title and, when it cannot run yet, why:

1. `platform`: each missing platform bundle, in install order (gitea, registry, jenkins, argocd, rollouts). A bundle this release lacks is marked waiting (Argo Rollouts today).
2. `credential`: each credential binding; a required type missing from the vault waits for the person.
3. `repo`: create `yard/<repo>` and push the starter plus the generated `deploy/` files. No per-repository Jenkins job: Gitea's organisation webhook already reaches Jenkins.
4. `components`: one request for the namespace: recipe apps (recipe, size, config, setup) and each built component's env (values keep their `${dep...}` and `${input...}` references, resolved on the box; hosts are already filled in).
5. `deploy`: the ArgoCD application per built component (repo URL, `deploy` path, namespace).
6. `build`: the first build per built component, which scans and hands the image to ArgoCD. It runs even with the pipeline off, since nothing is live without it.

`hatchyard template plan website --name acme --domain acme.example` prints it.

## 5. What the person and the AI see
After install the console says, from `Plan.Done`:

> Your website is live at https://www.acme.example. Ask your AI: "Change the homepage headline to the name of my business and deploy it."

The AI's key gets the template's tool groups. Asked that, it reads `index.html` with the gitea tools, commits the change, starts the build (`jenkins.build_start`), waits for build and scan (`jenkins.build_wait`), and watches the blue/green release (`argocd.deploy_and_wait`); "roll back the last deploy" is `argocd.app_history` and `app_rollback`. The person can do the same by hand: the repository is an ordinary Gitea repository.

## 6. Importing docker-compose
`hatchyard template import docker-compose.yml` writes `template.yaml` (and `recipes/<service>/recipe.yaml` for images not in the catalog) next to the compose file, and lists in plain words what it could not convert.

| compose | becomes |
|---|---|
| `build:` | a built component; context and dockerfile kept; the compose folder is the starter |
| `image:` in the catalog (postgres) | that recipe; `POSTGRES_DB`/`POSTGRES_USER` become its settings; its password is generated |
| other `image:` | a drafted recipe, pinned by digest through the registry API (anonymous token), or `TODO-pin-digest` the validator refuses |
| `ports:` | `expose.port` of a built component (one public port), `run.ports` of a recipe |
| named `volumes:` | recipe volumes (and `strategy: recreate`); on a built component, a note: keep data in a database |
| `environment:` | wiring; secrets become secret inputs or credentials; references to another service become `${dep.<c>.host}`/`${dep.<c>.url}`; `${VAR:-default}` becomes an input with that default |
| `depends_on:` | wiring where values point at the service; otherwise a note |
| `healthcheck:` | `health.path` when it is an HTTP GET of localhost; a recipe's `health.exec` otherwise |
| `privileged`, `cap_add`, host networking, `env_file`, compose `secrets`, bind mounts, port ranges | not converted, with a note saying why |

## 7. Not done yet
- Console: a Templates tab on the marketplace (listing shape shared with recipes), an install form for `inputs` and credentials, and a runner that executes the plan's steps against the routes in T6 and stores progress.
- Queue kind `template` in the gateway and its agent handler: install the recipe components into `app-<install>` (the engine's requires path) and write each `<component>-env` Secret with references resolved.
- Jenkins: the build job builds the repository's root `Dockerfile` and is started by a person or the AI; `on_push: [build, scan, deploy]` needs the audit job to start a build for repositories Hatchyard created, and `build:` with another dockerfile or context needs `DOCKERFILE`/`CONTEXT` parameters on `build_start`.
- An Argo Rollouts platform bundle: the engine already makes Rollouts but no bundle installs the controller.
- `listing:` is a copy of the recipe listing type; it becomes an alias of `internal/listing.Listing` when the marketplace-trust branch lands. `setup: recipe` reads the recipe `bootstrap:` block when the recipe-bootstrap branch lands.
