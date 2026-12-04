# Jenkins

Builds and checks the code in your Gitea. Two jobs, both living in the image
(never in your repositories):

- **audit** runs on every push, started by Gitea's webhook. It checks the
  commit without running it: secrets, known vulnerabilities, Dockerfile
  mistakes, code findings. The verdict follows your [policy](../../docs/policy.md)
  and goes back to Gitea as the `hatchyard/audit` commit status and to the
  gateway, where your AI can read it.
- **build** follows by itself: when the audit of a push to the default branch
  (`main` or `master`) passes the policy, the audit starts a build of the same
  commit. It builds the repository's Dockerfile inside the cluster (kaniko, no
  Docker socket), pushes the image to Gitea's registry, scans it, and when the
  policy allows, hands it to the ArgoCD application and syncs it. A person or an
  AI can also start one (`jenkins.build_start`). Pushes to other branches are
  audited only.

## Configuring a repository: `.hatchyard/pipeline.yaml`

Optional, committed in the repository (read from the checkout; strict: unknown
keys and anything beyond plain `key: value` and one `components` list are
refused, and a bad file stops the build with the reason in the log).

```yaml
on_push: build+scan+deploy   # or audit-only: never build on push
dockerfile: docker/Dockerfile # relative to the repository root, default Dockerfile
context: .                    # build context directory, default the root
```

For several images from one repository (at most 5), list components instead
(not together with `dockerfile`/`context`):

```yaml
components:
  - name: web
    dockerfile: web/Dockerfile
    context: web
  - name: api
    dockerfile: api/Dockerfile
    context: api
    app: backend              # ArgoCD application; default <repo>-<name>
```

One build starts per component, each deploying to its own application and
pushing `<registry>/<org>/<repo>-<name>:<commit>`, with its own commit status
`hatchyard/build-<name>`. With a single image the application is the
repository name. Paths must be relative, without `..`, and exist in the
checkout. The `build` job also takes `DOCKERFILE` and `CONTEXT` parameters, and
`jenkins.build_start` the optional `dockerfile` and `context`; what is passed
wins over the file. The branches that build are the container variable
`AUTO_BUILD_BRANCHES` (default `main,master`).

Changing the pipelines or this behaviour changes the image: rebuild it with the
`jenkins-image` workflow and pin the new digest in `values.yaml`.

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
