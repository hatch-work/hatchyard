# ArgoCD

Deploys your applications from Git. An application points at a folder of
manifests (plain YAML or kustomize) in a repository on your Gitea and a
namespace; ArgoCD keeps the namespace equal to the folder. The build job of the
Jenkins bundle hands it fresh images; your AI can create and sync applications
through the gateway.

## What the AI can do

| Tool | Scope | What it does |
|---|---|---|
| `argocd.app_list` | read | every application with its sync and health state |
| `argocd.app_get` | read | one application in detail |
| `argocd.app_create` | deploy | create an application for a repository folder and a namespace, in a project that already allows that namespace; `source_repo` marks it as a repository's for the pipeline |
| `argocd.app_sync` | deploy | apply the repository's state now |
| `argocd.deploy_and_wait` | deploy | sync an application that exists and wait until healthy (one call); it never creates one |
| `argocd.app_promote` | deploy | switch traffic to the new version now (Rollout action `promote-full`) |
| `argocd.app_abort` | deploy | stop a rollout in progress; traffic stays on the live version |
| `argocd.app_delete` | admin | remove an application |

## Blue/green deploys

Every deploy is blue/green. The bundle requires `rollouts` (Argo Rollouts,
its own bundle: a bundle installs one chart, so this is smaller than extending
the manifest to several; its controller's cluster-wide role comes from the Helm
chart, as for ArgoCD itself). An application's `deploy/` folder uses a
`Rollout` with `strategy.blueGreen` instead of a `Deployment`: `activeService`
is the app's service, `previewService` is `<app>-preview`,
`autoPromotionEnabled: true` and `scaleDownDelaySeconds: 600`. The new pods
start beside the old ones, the pod's readiness probe is the health check,
traffic switches when they are ready, and the old pods stay 10 minutes.
`demo/site/deploy` is the pattern.

- `deploy_and_wait` waits until ArgoCD reports the application Healthy, which
  for a Rollout means promoted, and says "new version live; previous version
  kept for 10 minutes for instant switch-back".
- `app_promote` and `app_abort` run ArgoCD's built-in Rollout resource actions
  (`promote-full`, `abort`) through its API, so the gateway needs no cluster
  access; the `hatchyard` account is allowed exactly those two actions.
- Switching back is `app_history` then `app_rollback` (one rollback tool, no
  second one): ArgoCD has no Rollout "undo" action, so the rollback redeploys
  the earlier history entry (its kustomize image override included) and the
  Rollout reuses the old, still-running version. Within the 10 minutes it is
  instant; after that it is a normal rollout of the old version. `app_rollback`
  turns automatic sync off and says so (`app_autosync` turns it back on).
- Applications made by `app_create` ignore differences in
  `spec.selector` of every Service in the application (with
  `RespectIgnoreDifferences`), because the Rollout controller edits the live
  selectors while switching and ArgoCD would otherwise show OutOfSync and
  self-heal would fight it. The cost: a selector change in Git is not applied
  by a sync to an existing Service. Applications created some other way do not
  get this; add it to them if they use a Rollout.
- Upgrading an existing install: `hatchyard add rollouts`, then
  `hatchyard upgrade argocd`; applications that still use a `Deployment` keep
  working but are not blue/green, and `app_promote`/`app_abort` say so.

## Projects

Every application lives in an ArgoCD project that names the namespaces it may
deploy into. On every install and upgrade the bundle applies `projects.yaml`
after the chart (`install.afterHelm`):

- the `default` project is fenced: no repositories, no destinations, no
  cluster-wide kinds, so nothing in it can deploy;
- `yard-site` is the demo's project: the repository `yard/site` into the
  namespace `site` only (see `docs/demo.md`).

A template install gets a project of its own, named for its namespace, made by
Hatchyard with that namespace as its only destination. `app_create` refuses the
default project, a project that does not exist, and a project whose
destinations do not name the namespace (a wildcard does not count). An
application in a project that may not hold Namespaces is created without
`CreateNamespace`.

Applications may not target the system namespaces or the bundles' own
namespaces. Pruning (deleting what the repository no longer lists) is off; an
AI that wants something gone removes it from the repository and asks a person.

## How it is wired

ArgoCD reads repositories as `hatchyard-deploy`, a read-only user the Gitea
bundle creates for the `yard` organisation. The gateway holds a token for a
dedicated ArgoCD account, `hatchyard`, limited to applications and
repositories; the ArgoCD admin password made at install is deleted by the setup
job once that account exists.
