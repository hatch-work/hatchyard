# Jenkins

Optional. Without Jenkins, the gateway's own build queue builds, scans and
deploys every push to `main` or `master` with short-lived Jobs, and nothing
runs between builds (see [the build queue](../../docs/builds.md#the-build-queue-your-own-repositories)).
Templates do not need Jenkins. Install it when you want its source audit
(gitleaks and semgrep before each build) or Jenkins itself. Once it is
installed, Jenkins builds pushes and the build queue leaves them to it;
`builds.start` still works.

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
  Docker socket), pushes the image to the in-cluster registry, scans it, and when
  the policy allows, hands it to the repository's ArgoCD application and syncs
  it. A person or an AI can also start one (`jenkins.build_start`). Pushes to
  other branches are audited only.

## Where a build may push and deploy

A push to a repository must not be able to reach anything but that repository.

- **Registry.** The build gets a token for its own image only
  (`<org>/<repo>`, or `<org>/<repo>-<component>`), push and pull, which ends with
  the build (at most an hour). It comes from the gateway: Jenkins holds a key
  with the `registry:push` grant, which can ask only `POST
  /api/registry/build-tokens` for pull or pull-and-push on one repository. The
  `org/repo` is the push's, from Gitea's webhook, never from a file in the
  repository. A Dockerfile `RUN` step can read that token, and gets nothing
  beyond its own image. The Gitea credential (which can write every repository)
  stays on the Jenkins controller: kaniko is handed a copy of the checkout, not a
  clone, so no Gitea credential is ever in the build pod.
- **Application.** The ArgoCD application is always named `<org>-<repo>`
  (`<org>-<repo>-<component>` for a component), lower-cased, `_` written `--u-` and
  `.` written `--d-`, so different Gitea names never share a name (`a_b`, `a.b` and
  `a-b` stay apart); a name that already holds `--` is refused. Cut to 63
  characters with a hash when longer.
  The repository cannot name another one. The application must also carry the
  annotation `hatchyard.dev/source-repo` naming exactly this `org/repo` (set when it
  was created: `argocd.app_create` takes `source_repo`), must not be one of the
  stack's own (`gitea`, `argocd`, `jenkins`, `registry`, `rollouts`, ...), and must
  deploy into a namespace a build may write to (not `kube-*`, not the stack's). The
  pull Secret is written only into that application's namespace, and the image
  override replaces only its own entry, keeping the others. A repository that
  does not match gets "not this repository's to deploy to" and nothing is
  touched. The check is made in the build, before every patch and sync; ArgoCD's
  own role for the pipeline is still `update` and `sync` on all applications, so
  ArgoCD itself does not enforce which repository updates which application.
  What ArgoCD does enforce is where an application deploys: each lives in a
  project that names its namespaces, and the default project allows nothing
  (see the ArgoCD bundle's README).
- **Order.** A build started by a push does not deploy over an application that
  already runs a descendant commit (recorded in the application's
  `hatchyard.dev/deployed-sha`), so two quick pushes finishing out of order leave
  the newer one running. A build started by hand always deploys.

- **Network.** The kaniko pods (label `hatchyard.dev/role: image-build`, set only by
  the image's pod template) get the engine's build policy in `network.yaml`: no
  ingress; egress to DNS, the Jenkins controller's agent ports, the registry and the
  public internet on 80 and 443, minus private, link-local, metadata and reserved
  ranges. A static manifest cannot also list this node's own public addresses, as
  the engine's policy does. The controller keeps its own access.

## Configuring a repository: `.hatchyard/pipeline.yaml`

Optional, committed in the repository (read from the checkout; strict: unknown
keys, `app:` included, and anything beyond plain `key: value` and one `components`
list are refused). A file that cannot be used turns `hatchyard/build` red on the
commit with the reason, and nothing is built.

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
    dockerfile: web/Dockerfile   # from the repository root, wherever the context is
    context: web
  - name: api
    dockerfile: api/Dockerfile
    context: api
```

One build starts per component, each deploying to its own application
(`<org>-<repo>-<component>`) and pushing
`<registry>/<org>/<repo>--c-<component>:<commit>`, with its own commit status
`hatchyard/build-<name>`. `hatchyard/build` stays as the summary of them all
(pending until every component is done, red when one failed), so a branch
protection rule on `hatchyard/build` works either way. A component's image can
never be another repository's, whether or not that repository exists yet: the
`--c-` marker is a `--`, which no repository's image name holds. With a single image the application is
`<org>-<repo>`. Paths must be relative, without `..`, and exist in the
checkout; the Dockerfile path is from the repository root, and kaniko is given
it, and the context, as absolute paths inside the checkout copy, so it does not
depend on how kaniko joins a sub-path to a Dockerfile. The `build` job also takes
`DOCKERFILE` and `CONTEXT` parameters, and `jenkins.build_start` the optional
`dockerfile` and `context`; what is passed wins over the file, even when it
spells the default. Repository names with `_` or `.` work, written as above. The branches that build are the container
variable `AUTO_BUILD_BRANCHES` (default `main,master`).

Changing the pipelines or this behaviour changes the image: rebuild it with the
`jenkins-image` workflow and pin the new digest in `values.yaml`.

## Tools

Six tools, on purpose. Jenkins is Hatchyard's pipeline engine: it holds the
Gitea credential that writes every `yard` repository and the token that deploys
through ArgoCD, and its jobs run on the build node. So its script console, job
configuration (`config.xml`) and plugin manager are root on that node, and
through those credentials on your code and deploys. Your AI changes builds the
way a person does, by pushing code through Gitea (the `Dockerfile` and
`.hatchyard/pipeline.yaml` in the repository), and every push is audited before
it is built. The rule behind this is in the catalog spec,
[section 8](../../docs/specs/2026-12-08-hatchyard-catalog.md).

| Tool | Group | What it does |
|---|---|---|
| `jenkins.jobs_list` | read | the jobs and whether their last run passed |
| `jenkins.builds_list` | read | recent runs of a job |
| `jenkins.build_status` | read | one run: result, duration, what it built |
| `jenkins.build_log` | read | the console output of one run |
| `jenkins.build_start` | build | start the build job for a commit |
| `jenkins.build_wait` | build | wait for a started build and return its result and the end of its log |

Grant example: `hatchyard keys create --name claude --grant jenkins:read,build`.

Left out, and why:

- the script console, job create, change or delete, and plugin installs:
  each runs code on the build node;
- credentials and nodes: they hold or reach the stack's secrets;
- stopping a build: not asked for yet; it would go in `build`, with a live test.

Tested: the nightly live test (`internal/livetest`) calls all six on the real
stack. It follows the demo site's push with `builds_list` and `build_wait`,
then starts a build of the same commit by hand with `build_start`, waits for it,
and reads it back with `jobs_list`, `build_status` and `build_log`.

## How it is wired

Jenkins signs in to Gitea as `hatchyard-ci`, a user the Gitea bundle creates
with write access to the `yard` organisation and its registry, never as the
Gitea admin. Keep your projects in `yard`; repositories elsewhere are not
visible to CI. The gateway key Jenkins uses to post scan results has only the
`scans:report` grant.

Settings come from the bundle's `values.yaml` and the install's policy;
nothing is configured by hand in the Jenkins UI. The image is
`ghcr.io/hatch-work/hatchyard-jenkins`, built from `image/` in this folder.
