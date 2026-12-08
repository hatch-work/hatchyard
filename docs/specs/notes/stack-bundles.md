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
  Refuse `needs_platform`, `wiring` (but see wires, below), `pipeline` and `expose` in one, and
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

## Later: apps that take values from each other (built, 2026-12-08)

The owner asked to drop "make an account in one app to get an API key for
another" wherever possible: apps in one stack should get each other's keys
by themselves. Each app still brings its own database; what is shared is
a value and one port.

A component says `wire: { <need>.<field> | <setting>: <component>.<value> }`
(section 8.1 of the templates spec), only from a component written before
it, where the value is a bootstrap output of the giving app or its address
inside the cluster. The rules of what may go where live in
`internal/recipes/wire.go`, so the template checker and the gateway apply
the same ones; deny by default, and an admin password goes only into an
`app.login` a recipe explicitly needs.

Chosen over the alternatives:

- **The console reads the token and pushes it as a credential.** Refused:
  the console's operator key may never read an app's values back, and the
  only read it has (the admin login, once) is the person's. The gateway
  keeps a reference instead and opens it for the agent only, inside the
  read that already hands the agent a bound credential's value.
- **A recipe field saying what credential type an output is.** More
  general, but a recipe format change for no app in the catalog yet; the
  closed table in `wire.go` covers today's cases and can grow.
- **Opening the apps' namespaces to each other.** Refused: a wire opens one
  TCP port, one way, between two namespaces named by their app id label.

The three shipped stacks are unchanged: no app in them gives what another
needs (listmonk sends newsletters but is no mail server for Ghost;
Open WebUI needs a model provider's key, and AnythingLLM needs one too, so
wiring one to the other would only move that question). Wiring would
not make any of them simpler yet. A mail server recipe would
let a stack fill its blog's `smtp` credential itself.
