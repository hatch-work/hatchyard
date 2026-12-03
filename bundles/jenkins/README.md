# Jenkins

Builds and checks the code in your Gitea. Two jobs, both living in the image
(never in your repositories):

- **audit** runs on every push, started by Gitea's webhook. It checks the
  commit without running it: secrets, known vulnerabilities, Dockerfile
  mistakes, code findings. The verdict follows your [policy](../../docs/policy.md)
  and goes back to Gitea as the `hatchyard/audit` commit status and to the
  gateway, where your AI can read it.
- **build** is started by a person or an AI (`jenkins.build_start`). It builds
  the repository's Dockerfile inside the cluster (kaniko, no Docker socket),
  pushes the image to Gitea's registry, scans it, and when the policy allows,
  hands it to the ArgoCD application and syncs it.

## What the AI can do

| Tool | Scope | What it does |
|---|---|---|
| `jenkins.jobs_list` | read | the jobs and whether their last run passed |
| `jenkins.builds_list` | read | recent runs of a job |
| `jenkins.build_status` | read | one run: result, duration, what it built |
| `jenkins.build_log` | read | the console output of one run |
| `jenkins.build_start` | build | start the build job for a commit |

Grant example: `hatchyard keys create --name claude --grant jenkins:read,build`.

## How it is wired

Jenkins signs in to Gitea as `hatchyard-ci`, a user the Gitea bundle creates
with write access to the `yard` organisation and its registry, never as the
Gitea admin. Keep your projects in `yard`; repositories elsewhere are not
visible to CI. The gateway key Jenkins uses to post scan results has only the
`scans:report` grant.

Settings come from the bundle's `values.yaml` and the install's policy;
nothing is configured by hand in the Jenkins UI. The image is
`ghcr.io/hatch-work/hatchyard-jenkins`, built from `image/` in this folder.
