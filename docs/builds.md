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

Each build is one Kubernetes Job in the namespace `hatchyard-build`:

1. An init container (alpine/git, pinned by digest) fetches exactly that commit
   at depth 1 and checks that the context and the Dockerfile are inside the
   checkout. Symlinks are checked out as plain files, so no path in the
   repository can point outside it. Git may use https only.
2. kaniko (pinned by digest) builds the Dockerfile and pushes the image to the
   stack's own registry as
   `registry.registry.svc.cluster.local:5000/<team>/<app>:<tag>`. The pushed
   digest comes back through the container's termination message.

The only code from the repository that runs is the Dockerfile, inside kaniko.
Nothing runs `make`, scripts, hooks or package managers outside the
Dockerfile's own `RUN` steps.

## Limits

| | |
|---|---|
| Time | 20 minutes by default, 60 at most; the Job's `activeDeadlineSeconds` stops it. |
| CPU and memory | kaniko: 2 CPUs and 3 GiB; the clone: 1 CPU and 512 MiB. |
| Disk | 4 GiB for the checkout; 10 GiB of scratch space for kaniko. |
| Network | DNS, the stack's registry, and the public internet on ports 80 and 443. Every private, loopback, link-local and metadata range is blocked, so a build reaches no other pod, node, the Kubernetes API, the gateway or `169.254.169.254`. |
| Credentials | No service account token. No app secrets: the build namespace holds only the registry's push credential. |

Pod security is `baseline`: the clone runs as a non-root user with every
capability dropped and a read-only root file system; kaniko runs as root in
its own container with the runtime's default capabilities (it unpacks layers
and changes owners), never privileged and without privilege escalation.

A Dockerfile that needs more (a GPU, a bigger disk, a private network) is not
a recipe Hatchyard can build. Publish an image and use `source: image`.

## Private repositories

A team can bind a git token to the app. The token goes into a Secret that only
the clone container mounts, is sent as HTTP basic auth to the repository's
host only (redirects are not followed when a token is set), and is deleted
when the build ends. kaniko never sees it, and it is taken out of the build
log.

## Where the image goes

The `registry` bundle is a container registry inside the cluster with no
public address (see [bundles/registry/README.md](../bundles/registry/README.md)).
The agent installs it the first time an app needs a build. App pods pull from
it with a per-namespace pull Secret the engine creates.

## Named risks

- A Dockerfile's `RUN` steps run inside kaniko, which also holds the
  registry's push credential, and they can reach the internet and the
  registry. A malicious build could read that credential and push to other
  repositories in the stack's registry. Apps always run a recorded digest, so
  a tag pushed over does not change what runs; scoping the push credential to
  one repository per build is planned.
- `RUN` steps may download anything from the internet. Review the Dockerfile
  as part of the recipe.
