# Stack bundles: one-click sets of apps

Status: built (kind: app-stack; section 8 of docs/specs/2026-12-04-hatchyard-templates.md). Written with catalog wave 2 (2026-12-07).

The owner wants one-click "proven stacks": a few apps that work well together,
installed in one go. Examples:

| Stack | Apps |
|---|---|
| Automation hub | activepieces (it brings its own postgres and valkey) |
| Marketing kit | listmonk, umami, ghost |
| Private AI workspace | open-webui, anythingllm |

## Can a template do this today?

No. A stack template with no starter code (recipe components only, no Gitea
or Jenkins build) passes `internal/templates`' parser: `source` and
`needs_platform` are optional, and `Plan` skips the repository step when
there is no source. The console's runner also copes: with no built component
its plan has only the cluster step, which needs no tool key. Three things
still stop it on a real stack:

1. **The engine always applies an ArgoCD AppProject.** `engine/template.go`
   calls `ApplyAppProject` for every template install, and on a stack without
   ArgoCD that fails with "install ArgoCD first". A stack of apps should not
   need ArgoCD.
2. **A template cannot run a recipe's first-run setup.** `engine/template.go`
   refuses a recipe component with a `bootstrap:` unless the template says
   `setup: none`. Every app in the stacks above has a bootstrap that makes
   the first admin before the app gets its address. `setup: none` would
   leave that page open to whoever finds it first, so it is not an option.
3. **A template cannot give a recipe component a credential.** A component
   whose recipe needs one (open-webui needs a model key) is refused.
   An optional one (ghost's mail) has no way to be bound, so the app
   installs without it.

There is also a smaller gap: the namespace quota of a template install is
summed from its built components only.

## The smallest change

Do not grow the template path. A stack of ready-made apps is a list of
ordinary app installs, and the ordinary app path already does everything:
its own space per app, bootstrap before the address, the admin login shown
once, credential binding, upgrades and backups.

**In `internal/templates` (this repository, templates owner):**

- A template with no `source` and no built component is an *app stack*.
  Refuse `needs_platform`, `wiring`, `pipeline` and `expose` in one, and
  refuse `setup: none` on a component whose recipe has a bootstrap.
- `Plan` gives an app stack one new step kind, `StepApp`, per component, in
  the order written: `{component, recipe, version, size, config, app name}`,
  with the app name `<install>-<component>`, checked against taken apps and
  hosts as today. No namespace, repository, deploy, host or build step.
- `Plan` lists each component's credentials (required and optional) as
  `StepCredential` steps, as it does for built components now.

**In the console's template runner (`internal/console/templates_*.go`,
owned by the console session):**

- A new runner kind, `runApp`, that queues the app's install the way the
  app order page does (`gateway.InstallInput{Kind: "app", ...}` with the
  recipe, size, settings and bound credentials) and then waits for the app
  to be running or `needs-setup`, as `waitRequest` does now.
- `installSteps` makes one `runApp` step per `StepApp`; `removeSteps` for an
  app stack removes each app (newest first) and keeps their data for a week
  as app removal does.
- The admin logins each bootstrap makes are already shown on each app's own
  page; the stack's run page links to them.

That needs no engine change and no ArgoCD. The three stacks above become
three `templates/<name>/template.yaml` files with a listing, a README and
components only, for example:

```yaml
template: 1
name: marketing-kit
version: "1.0.0"
revision: 1
title: Marketing kit
headline: Newsletter, blog and visitor stats in one go
category: email
use_when: You want to publish, send a newsletter and see what readers do, all on your own domain.
components:
  - { name: mail, recipe: listmonk, version: ">=6 <7", size: small }
  - { name: blog, recipe: ghost, version: ">=6 <7", size: small }
  - { name: stats, recipe: umami, version: ">=3 <4", size: small }
```

## Not in scope

Sharing one database between the apps of a stack. Each app keeps its own,
as today: simpler upgrades, backups and removal, at the cost of a little
memory.
