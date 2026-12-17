# Building apps from source

Most recipes run an image the upstream project publishes. When a project
publishes none, or not the variant you need, a recipe can say where its
source is instead, and Hatchyard builds the image on the stack. This page is
for recipe authors: what to write, what the build may do, and what it may
not.

## Write `source: build`

```yaml
source:
  build:
    git: https://github.com/sissbruecker/linkding.git
    ref: 2f6c0a3e9d1b4c5a6e7f8091a2b3c4d5e6f70812   # a commit, never a branch or tag
    dockerfile: docker/default.Dockerfile           # from the repository root, like docker build -f
    context: .                                      # the build context, from the repository root
```

- `git` is an `https://` URL on port 443 of a public host: no `http://`, no
  `ssh://` or `git@`, no user or password in the URL, no query. Names that only
  mean something inside a network (`localhost`, `*.local`, `*.internal`,
  `*.svc`, `*.cluster.local`, a name without a dot) and addresses in private,
  loopback, link-local or cloud metadata ranges are refused. The host is
  looked up before the build, and refused if any of its addresses is private.
- `ref` is the full 40-character commit id, lowercase. Branches and tags move,
  so they are refused; the bot that proposes upgrades opens a PR with the new
  commit.
- `dockerfile` defaults to `Dockerfile` inside `context`; `context` defaults to
  the repository root. Both are relative paths of letters, digits, `.`, `_`,
  `-` and `/`, and must stay inside the repository.
- The git server must let a client fetch a commit by its id at depth 1. GitHub,
  GitLab, Gitea and Codeberg do.

The engine builds the image once per `ref`, records its digest, and from then
on the app runs that digest. Changing `ref` (a new recipe revision) builds
again.

## What the build does

Before anything runs, the engine checks that the stack's registry is installed
and ready and that the node pulls from it; if not, it stops with "add the
registry first: run hatchyard add registry". It also refuses to build while
the registry's disk is more than 80% full, and when it cannot find the
server's own addresses ("could not find this server's addresses"): it blocks
them for the build, so a build cannot reach the server's own services.

The image is always named exactly
`registry.registry.svc.cluster.local:5000/<team>/<app>:<tag>`, two name parts,
because the build's registry token covers that one repository.

Then each build is two Kubernetes Jobs in the namespace `hatchyard-build`:

1. The build. An init container (alpine/git, pinned by digest) fetches exactly
   that commit at depth 1 and checks that the context and the Dockerfile are
   inside the checkout. Symlinks are checked out as plain files, so no path in
   the repository can point outside it. Git may use https only. Then kaniko
   (pinned by digest) builds the Dockerfile and pushes the image to the stack's
   own registry as `registry.registry.svc.cluster.local:5000/<team>/<app>:<tag>`.
   The pushed digest comes back through the container's termination message.
2. The scan. trivy (pinned by digest) pulls the image by that digest and scans
   it for known vulnerabilities and secrets, every severity. trivy never
   fails on a finding: the scan writes its counts by severity as the
   container's termination message and the vulnerability list as the last
   line of its log, and the queue records both with the scan result
   (`scans.latest`). The install's policy decides only what blocks
   (`scans.block_on` in [policy.md](policy.md)): `none` (the default) never
   blocks and only reports, `critical` blocks on a CRITICAL vulnerability or
   secret, `high` on HIGH or CRITICAL. A blocked image is not deployed, and
   the findings are in the build log. A scan that could not finish is
   recorded with the verdict `error`; under `none` the image deploys anyway,
   under `critical` or `high` it does not. Because the scan pulls by digest from the
   build's own repository, it also proves the digest is the image this build
   pushed.

The only code from the repository that runs is the Dockerfile, inside kaniko.
Nothing runs `make`, scripts, hooks or package managers outside the
Dockerfile's own `RUN` steps.

## Limits

| | |
|---|---|
| Time | 20 minutes by default, 60 at most; the Job's `activeDeadlineSeconds` stops it. The scan has 15 minutes. |
| CPU and memory | kaniko: 2 CPUs and 3 GiB; the clone: 1 CPU and 512 MiB; trivy: 1 CPU and 2 GiB. The namespace's quota allows about two builds at once. |
| Disk | 4 GiB for the checkout; 10 GiB of scratch space for kaniko. The registry is not bounded by its volume's size (local-path does not enforce it); the 80% check above is the bound. |
| Network | DNS, the stack's registry, and the public internet on ports 80 and 443. Every private, loopback, link-local and metadata range is blocked, and so are the node's own public addresses, so a build reaches no other pod, the node's Traefik, the Kubernetes API, the gateway or `169.254.169.254`. |
| Credentials | No service account token. No app secrets and no standing credential: each Job gets a Secret it owns, deleted with it, holding a registry token for its own `<team>/<app>` until its deadline (push and pull for the build, pull for the scan), and the git token if there is one. |

Pod security is `baseline`: the clone and trivy run as a non-root user with
every capability dropped and a read-only root file system. kaniko runs as
root in its own container, never privileged and without privilege
escalation, with every capability dropped except CHOWN, DAC_OVERRIDE, FOWNER,
SETUID and SETGID, which it needs to unpack layers and to run `RUN` steps as
the image's `USER`. Without FSETID, a setgid bit on a file whose group is not
root may be cleared in the built image.

A Dockerfile that needs more (a GPU, a bigger disk, a private network, raw
sockets) is not a recipe Hatchyard can build. Publish an image and use
`source: image`.

## Private repositories

A team can bind a git token to the app, together with the host it was issued
for. The recipe's URL is untrusted, so the token is used only when the URL's
host is that host; otherwise the build is refused. The token goes into the
build's own Secret, which only the clone container mounts (kaniko never sees
it), is sent as HTTP basic auth to the repository's host only (redirects are
not followed when a token is set), and is deleted with the build's Job. A
token that is mounted but cannot be read stops the clone with that message.
It is taken out of the build log, in its plain and base64 forms.

## The build queue: your own repositories

The same Jobs also build the repositories of the stack's own Gitea, in place
of Jenkins. Nothing runs between builds: the gateway keeps a queue in its
database and starts a short-lived Job for each build.

How a build starts:

- A push to `main` or `master` of a repository in the `yard` organisation.
  The gateway gives each such repository a webhook that points at itself
  (`/hooks/builds/<org>/<repo>`, inside the cluster only). Each repository
  has its own webhook secret, derived from a key kept in the gateway's
  encrypted secrets; a delivery is accepted only with a valid signature for
  the repository its path names, and only when its body names that same
  repository. Other branches, tags, branch deletes and other events build
  nothing.
- `builds.start` from an AI or the CLI, for any commit of such a repository.
- A repository that gets its webhook after its first push (a template's
  starter) is built once from its default branch.

What a build does, as the Jenkins pipeline did:

1. It reads `.hatchyard/pipeline.yaml` at that commit (the same strict format:
   `on_push`, `dockerfile`, `context`, or up to five `components`). A file
   that cannot be used turns the commit's status red with the reason;
   `on_push: audit-only` builds nothing. Each component is a build of its own.
2. The build Job clones that commit from the in-cluster Gitea with a
   read-only token (user `hatchyard-deploy`) and kaniko builds and pushes
   `registry.registry.svc.cluster.local:5000/<org>/<repo>[--c-<component>]:<commit>`.
   The pod spec, images, limits and Secret handling are the ones above.
3. The scan Job, as above; the install's `scans.block_on` decides.
4. The build ends there: built and scanned. It never deploys. Every push
   (and every `builds.start`) opens a code change for its commit, or joins
   the one already open for it; once every component's build of the commit
   has ended, the change gets the images by digest and waits for approval
   (see "Changes" in [connect-your-ai.md](connect-your-ai.md)). A failed or
   cancelled build fails the change: the site keeps the version before.
5. When the change goes live, the gateway pins the ArgoCD application
   `<org>-<repo>[-<component>]` to the commit (`targetRevision`, never a
   branch) and sets the image by digest, then asks ArgoCD to sync. Only an
   application whose annotation `hatchyard.dev/source-repo` names this
   repository, that deploys into a namespace a build may write to (never a
   platform namespace), and that is not a Helm source. The application is
   marked with `hatchyard.dev/change`, the change that put it live. ArgoCD
   tests the application's repository (at its `repoURL`, the public Gitea
   name) on every change, and refuses the image while it cannot reach it,
   for example while a new install's certificate is being issued. The
   gateway then tries again for up to 3 minutes before the change fails.
   Because the application is pinned to a commit, a push that changes only
   the manifests in `deploy/` runs nothing until its change goes live.
6. The commit gets the status `hatchyard/build` (and
   `hatchyard/build-<component>` per component): pending, then success or
   failure, or error for a cancel or a timeout.

### Settings as build args

A build gets the app's settings the way `docker build --build-arg` gives
them: each plain setting of the version put live whose name the Dockerfile
declares with `ARG` (in any stage) reaches kaniko as its own
`--build-arg=NAME=value` argument, never through a shell line. A setting the
Dockerfile does not declare is not given. A secret is never given, even when
declared; the build log says so. The log's `== settings ==` part names what
the build got, never a value:

```
== settings ==
The build gets these settings as build args: API_URL, PUBLIC_SITE_NAME.
STRIPE_SECRET_KEY is a secret, so the build doesn't get it; your app reads it when it runs.
```

Values a build uses end up in the app's image, so keep anything private a
secret. Jenkins builds get the same args and the same log lines (see below).

Each Job is deleted when its phase ends (and `ttlSecondsAfterFinished` deletes
any Job left behind). The build's log (clone, kaniko and trivy output, the
last 256 KiB, with every token taken out) and its result and digest stay in
the gateway's database; the newest 1000 builds are kept.

States are `queued`, `running`, `succeeded`, `failed` and `cancelled`. At most
two builds run at once (the namespace's quota; set
`HATCHYARD_BUILD_CONCURRENCY=1` on the gateway for one). The build has the
20-minute limit above and the scan 15 minutes. When the gateway restarts in
the middle of a build, it picks the build up where it was: it follows the
same Job if it still exists, starts the phase again if it does not (at most
three times), and fails the build after that.

The tools (grant `builds:read` and `builds:build`):

| Tool | What it does |
|---|---|
| `builds.list` | recent builds, of one repository or all |
| `builds.get` | one build, with the last 50 lines of its log |
| `builds.log` | the whole stored log |
| `builds.start` | build a commit by hand (default: the head of the default branch); answers with its change |
| `builds.wait` | wait up to 300 seconds for a build; call again while it says `running` |
| `builds.cancel` | cancel a queued or running build; its Job is deleted |

Where the Jenkins building block is installed, Jenkins builds pushes, as
before. The gateway still keeps its webhook on each repository, so every
push opens its change; Jenkins reports the images it built and scanned to
`POST /api/changes/candidates` with its `changes:report` grant, and only the
change puts them live. Jenkins no longer holds an ArgoCD token. Before kaniko
runs, the pipeline sends the commit's Dockerfile to
`POST /api/changes/build-settings` with the same grant and gets back the
build args the built-in builder would give (see "Settings as build args"),
and the log lines that go with them. The gateway answers only while the
commit's change is building, so the key reads no other app's settings, and
never sends a secret's value. Each value reaches kaniko as its own argument:
the pipeline writes them base64-encoded, one per line, to a file that is
never archived, and the kaniko pod decodes them into its argument list with
tracing off, so no value is printed or run through a shell line. `builds.start`
still works. `builds.list` then also lists Jenkins' builds under `jenkins_builds`, each
with the id minus its Jenkins number (build 10 is id -10), and `builds.get`
and `builds.log` read one by that id, so the builds tools see what a push did. Templates no longer need Jenkins: they need Gitea, the registry and
ArgoCD. Install Jenkins only if you want it.

### What the gateway may do in the cluster for builds

The installer (`hatchyard up` and `hatchyard upgrade`, domain mode) makes the
namespace `hatchyard-build`, its egress policy (with this server's own
addresses), the policy that lets build pods reach Gitea, and its quota. The
gateway only checks they are there and refuses to build if not ("run
hatchyard upgrade"); it cannot change them. Its Role in `hatchyard-build`
alone (`hatchyard-gateway-builds`) allows:

| Resource | Verbs |
|---|---|
| Jobs | create, get, list, patch, delete |
| Secrets | create (each Job's own; it cannot read or list them) |
| Pods, pods/log | get, list; get |
| NetworkPolicies, ResourceQuotas | get |

It has no rights to create pods directly, to change policies or quotas, or
to touch any other namespace for builds. The registry token it mints for a
build covers that build's own repository only. The registry's StatefulSet is
read through the gateway's existing cluster-wide read access.

### Named risks of the build queue

- The build pods of the queue may reach Gitea's HTTP port inside the cluster
  (policy `build-gitea`, only for pods labelled `hatchyard.dev/git: gitea`),
  to clone. A Dockerfile's `RUN` steps run in the same pod and can reach it
  too. They hold no Gitea token (only the clone container mounts it), so they
  see what an anonymous user of the in-cluster Gitea sees.
- The clone token is the read-only token ArgoCD also uses: it reads every
  repository of the `yard` organisation. It is mounted only in the clone
  container, never in kaniko, and is taken out of the log.
- The webhook URL has no gateway key: it is protected by each repository's
  signature only, and reachable inside the cluster and on the gateway's
  public address. A delivery without a valid signature is refused before
  anything is read.
- A cancel is noticed within a few seconds; the Job is then deleted, which
  stops its pod.

Not done yet in the queue, compared with the Jenkins pipeline:

- No source audit (gitleaks and semgrep) runs before the build, so the
  commit gets no `hatchyard/audit` status.
- The registry's disk is not checked before or during a queue build (the
  gateway cannot read the node's disk); the namespace's scratch space limit
  still applies.
- No pull Secret is written into the app's namespace: on k3s the node pulls
  from the registry with its own credential. On any other cluster, set a
  pull Secret up once with `hatchyard add registry`.
- Scan results are in the build log only, not in the scans list.

## Where the image goes

The `registry` building block is a container registry inside the cluster with no
public address (see [bundles/registry/README.md](../bundles/registry/README.md)).
App pods pull from it with a per-namespace pull Secret the engine creates;
that credential can only get pull tokens.

The gateway deletes old images once a day: never one an app runs, a waiting
change uses or a rollback needs (each app keeps its 5 newest released
versions), and nothing it first saw less than 7 days ago. An app removed with
its data loses its images; one removed without keeps them. A rollback to an
older version whose image was deleted is refused. See "Disk" in
[bundles/registry/README.md](../bundles/registry/README.md).

## Named risks

- A Dockerfile's `RUN` steps run inside kaniko, which holds the build's
  registry token. A malicious build can read it, but it allows push to its own
  repository only and expires with the build; no build token can delete (only
  the gateway's own image cleanup can). Apps always
  run a recorded digest, so a tag pushed over does not change what runs.
- A malicious build can push data into its own repository. Every 15 seconds
  while a build or scan runs, the engine checks the registry volume's file
  system and the build namespace's scratch space, and stops the Job when
  either is over 90% full ("the registry's disk is 93% full").
- Known limit, until the shared plan: on k3s the node pulls with one pull
  credential for every repository, and that credential can get a pull token
  for any repository. Any pod spec that names another team's image
  (`registry.registry.svc.cluster.local:5000/<other-team>/<app>@sha256:...`)
  gets it, and an image built from a private repository holds its source.
  On a stack with one team this is harmless; teams sharing a stack need
  per-team pull users first.
- `RUN` steps may download anything from the internet. Review the Dockerfile
  as part of the recipe.
- Builds assume a single node: registry traffic is plain HTTP inside the
  machine. Several nodes need TLS on the registry first.
- Images are never deleted yet; garbage collection is planned.
