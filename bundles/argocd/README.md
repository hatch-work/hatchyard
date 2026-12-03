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
| `argocd.app_create` | deploy | create an application for a repository folder and a namespace |
| `argocd.app_sync` | deploy | apply the repository's state now |
| `argocd.deploy_and_wait` | deploy | create if missing, sync, and wait until healthy (one call) |
| `argocd.app_delete` | admin | remove an application |

Applications may not target the system namespaces or the bundles' own
namespaces. Pruning (deleting what the repository no longer lists) is off; an
AI that wants something gone removes it from the repository and asks a person.

## How it is wired

ArgoCD reads repositories as `hatchyard-deploy`, a read-only user the Gitea
bundle creates for the `yard` organisation. The gateway holds a token for a
dedicated ArgoCD account, `hatchyard`, limited to applications and
repositories; the ArgoCD admin password made at install is deleted by the setup
job once that account exists.
